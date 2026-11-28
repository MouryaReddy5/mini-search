# mini-search

[![CI](https://github.com/MouryaReddy5/mini-search/actions/workflows/ci.yml/badge.svg)](https://github.com/MouryaReddy5/mini-search/actions/workflows/ci.yml)

A small full-text search engine in Go, built the way Lucene and Elasticsearch
are built: documents go into an in-memory buffer, buffers are flushed to
immutable on-disk segments, a commit point names the live segments, deletes
are per-segment bitmaps, and a background policy merges small segments.
Queries are scored with BM25 over two fields, support boolean operators and
phrases, and pure disjunctions run with block-max WAND. A coordinator can
spread the index over several shard servers and answers searches with a
two-phase scatter-gather that keeps scores identical to a single index.

Go standard library only; no third-party modules.

The benchmark numbers in this README come from `results/*.json`, produced by
the commands in [Benchmarks](#benchmarks) (wall-clock times of whole runs and
peak memory were read from `/usr/bin/time`), and every behavioural claim
points to the test that checks it.

## Contents

- [Quick start](#quick-start)
- [Architecture](#architecture)
- [Text analysis](#text-analysis)
- [Index: segments, commits, deletes, merges](#index-segments-commits-deletes-merges)
- [Segment file format](#segment-file-format)
- [Query execution](#query-execution)
- [Sharding](#sharding)
- [REST API](#rest-api)
- [Tests](#tests)
- [Benchmarks](#benchmarks)
- [Running in the browser](#running-in-the-browser)
- [Limitations](#limitations)

## Quick start

```sh
# 1. Convert a Hugging Face Wikipedia parquet shard to JSONL (needs pyarrow)
python -I scripts/convert_parquet.py enwiki-20231101-train-00002-of-00041.parquet data/wiki.jsonl

# 2. Build an index from the first 20,000 articles
go build -o minisearch ./cmd/minisearch
./minisearch index -dir data/wiki.idx -input data/wiki.jsonl -limit 20000

# 3. Search from the command line
./minisearch search -dir data/wiki.idx -q '"world war" germany' -size 5

# 4. Or serve it over HTTP
./minisearch serve -dir data/wiki.idx -addr 127.0.0.1:9200
curl 'http://127.0.0.1:9200/_search?q=battle+of+hastings&size=3'
```

Two shards behind a coordinator:

```sh
./minisearch index -dir data/s0.idx -input data/wiki.jsonl -shards 2 -shard 0
./minisearch index -dir data/s1.idx -input data/wiki.jsonl -shards 2 -shard 1
./minisearch serve -dir data/s0.idx -addr 127.0.0.1:9201 &
./minisearch serve -dir data/s1.idx -addr 127.0.0.1:9202 &
./minisearch coordinator -addr 127.0.0.1:9300 -shards http://127.0.0.1:9201,http://127.0.0.1:9202
curl 'http://127.0.0.1:9300/_search?q=%22world+war%22+germany&size=3'
```

## Architecture

```mermaid
flowchart LR
    client([client]) -->|HTTP/JSON| coord[cluster.Coordinator]
    client -->|HTTP/JSON| node
    coord -->|"1: /_shard/termstats<br/>2: /_shard/search"| node[server.Node x N]
    node --> ix[index.Index]
    node --> srch[search]
    srch -->|Snapshot| ix
    ix --> an[analysis]
    ix --> disk[(segment files<br/>+ commit point)]
```

| Package | What it does |
|---|---|
| `analysis` | Tokenizer (Unicode letters/digits), lowercasing, Lucene's English stopword list, Porter stemmer (written from the paper and the reference C code). |
| `index` | In-memory buffers, segment writer/reader, postings iterators with skip tables, commit points, deletion bitmaps, merges and the merge policy, immutable snapshots. |
| `search` | Query parser, BM25, term/phrase/boolean scorers, top-k heap, block-max WAND, statistics that can be gathered across shards. |
| `server` | REST API for one index (a whole index or one shard). |
| `cluster` | Coordinator: routes documents by hash, scatters searches, merges results. |
| `cmd/minisearch` | CLI: `index`, `serve`, `coordinator`, `search`. |
| `cmd/bench` | The benchmark harness that produced `results/`. |

Write path:

```
Add(doc) ──> take a free buffer ──> analyze + invert (no global lock; one buffer per goroutine)
                                       │
                         lock: record id -> (buffer, doc); delete the old version
                                       │
             buffer full or Refresh ──> write segment files, fsync ──> install segment
                                                                         │
                                  Commit: write changed .del files, write commit.tmp,
                                          fsync, rename -> commit, fsync directory
                                                                         │
                                  background merger: pick segments, merge, swap in
```

Searches never take the writer lock: `Index.Snapshot()` returns an immutable
list of segment views (segment + a copy of its deletion bitmap) published by
the last refresh.

## Text analysis

`analysis.Analyzer` splits on anything that is not a Unicode letter, digit or
combining mark, lowercases, drops tokens longer than 64 bytes, removes the 33
Lucene English stopwords, and Porter-stems ASCII words. A removed stopword
still takes a position, so `"university of oxford"` is a two-term phrase with
a gap of one; as in Lucene, any token can fill that gap.

The stemmer follows Martin Porter's reference C implementation, including its
two departures from the paper (`bli`→`ble`, `logi`→`log`). It is tested
against 81 word/stem pairs (from the paper, Porter's published vocabulary,
and a few common words) and against 200,000 random suffix-heavy strings. The
random test was added after indexing Wikipedia crashed the first version:
step 5 measures the word up to its old end after removing a final `e`, which
the C code can do because it never shrinks its buffer.

## Index: segments, commits, deletes, merges

**Buffers.** `Index` keeps `IndexingThreads` buffers (default: GOMAXPROCS) in
a channel. `Add` takes one, analyzes and inverts the document into it without
holding the global lock, then takes the lock only to update the id map. This
is the same idea as Lucene's per-thread document writers. A buffer that
reaches `RAMBufferBytes / IndexingThreads` (default 256 MiB total) is written
out as a segment by the goroutine that filled it; `Refresh` flushes all
buffers in parallel.

**Segments** are immutable. After writing, each segment file is fsynced and
then re-opened through the normal reader, which verifies its checksum.

**Visibility and durability.** Changes become searchable on `Refresh` (the
server refreshes every second, or immediately with `?refresh=true`) and
durable on `Commit` (`POST /_flush`; the server also commits every 30 s and on
shutdown).

**Commit protocol.** A commit writes new deletion bitmaps for segments whose
deletes changed (under a new generation number, never overwriting the old
file), then writes `commit.tmp`, fsyncs it, renames it to `commit` and
fsyncs the directory. On open, only the segments and deletion generations
named in `commit` are loaded; anything else (`commit.tmp`, segments from an
unfinished flush or merge, newer `.del` generations) is deleted. Every file
ends in a CRC32-C footer that is verified on open. On macOS, Go's
`File.Sync` issues `F_FULLFSYNC`.

**Deletes and updates.** An in-memory map from external id to the live
version (`segment, doc` or `buffer, doc`) lets `Delete` set one bit in the
segment's deletion bitmap; an update is a delete plus an add. Deletes of
documents that are being flushed or merged are recorded and carried over to
the new segment when it is installed.

**Exact statistics with deletions.** BM25 needs the number of live documents,
total field lengths and document frequencies. Field lengths of deleted docs
are subtracted when a snapshot is built; for segments with deletions the live
document frequency of a term is counted from its postings the first time a
query asks for it and cached on the (immutable) snapshot. As a result scores
do not change when a merge drops deleted documents, which
`TestMergePreservesResultsAndDeletesNeverAppear` checks exactly.

**Merge policy.** A simplified tiered policy: segments are bucketed by live
size into tiers `floor(log_10(max(live, 1000) / 1000))`; when a tier holds 10
segments, its 10 smallest are merged. A segment with more than 25% deleted
docs is rewritten on its own. One merge runs at a time in a background
goroutine. The merge is a real k-way merge of the sorted term dictionaries
that re-maps doc ids and copies postings and positions; deleted docs are
dropped. `ForceMerge(n)` merges down to `n` segments.

## Segment file format

All integers are little-endian; `uv` is an unsigned LEB128 varint. Every file
starts with `magic[4] | version u32` and ends with
`0x4d534654 u32 | CRC32-C u32` (checksum of everything before the footer).
A segment named `seg_000012` has these files:

| File | Contents |
|---|---|
| `.tim` term dictionary | Entries sorted by (field, term), then `numTerms u64`. Entry: `field u8, sharedPrefix uv, suffixLen uv, suffix, df uv, totalTF uv, docOffset uv, posOffset uv, nFrontier uv, (tf uv, len uv) × nFrontier`. Terms are prefix-compressed against the previous term. |
| `.doc` postings | Per term, at `docOffset`: a skip table with one entry per block of 128 postings — `lastDoc uv, blockBytes uv, posBytes uv, nImpacts uv, (tf uv, len uv) × nImpacts` — followed by the blocks. A block is `docDelta uv, tf uv` per posting; deltas run across block boundaries and the first doc of a term is stored as-is. |
| `.pos` positions | Per posting, `tf` position deltas (`uv`), first one absolute. |
| `.len` field lengths | `maxDoc u32`, then `u32` per (doc, field): the number of indexed tokens. Exact lengths (Lucene quantizes them to one byte; this does not). |
| `.sto` stored fields | Records `idLen uv, id, titleLen uv, title, textLen uv, text`, then `offset u64` per doc, then `maxDoc u64`. Uncompressed. |
| `_<gen>.del` deletion bitmap | `u64` words, bit `d` set if doc `d` is deleted. |

The **frontier** stored for each term, and the **impacts** stored for each
block, are the Pareto frontier of the (term frequency, field length) pairs in
those postings: the pairs not beaten by another pair with a higher-or-equal
tf and a lower-or-equal length. BM25 grows with tf and shrinks with length,
so for any `k1`, `b` and average length its maximum over the postings is
attained on the frontier. This gives WAND exact upper bounds without fixing
the scoring parameters at index time (Lucene stores the same kind of
"competitive impacts"). `TestBlockImpacts` checks that every stored frontier
is exactly the Pareto frontier of its postings.

The commit point `commit` holds `gen u64, nextSegment u64, nextDelGen u64,
nSegments u32`, then per segment `nameLen uv, name, maxDoc u64, delGen u64,
delCount u64`.

Segment files are read fully into memory when a segment is opened (no mmap).

## Query execution

**Syntax.** `word`, `title:word`, `text:word`, `"a phrase"`, `title:"a
phrase"`, `AND`, `OR`, `NOT`, `-word`, parentheses. Adjacent clauses use OR
(or AND with `op=and`). Precedence: NOT > AND > OR. As in Lucene's classic
parser, a negated clause inside a disjunction excludes documents from the
whole disjunction (`york NOT new` = documents with york but not new). A word
that analyzes to several tokens (`e-mail`) becomes an OR of them.

**Scoring.** Each (field, term) clause scores

    boost_f · idf · tf·(k1+1) / (tf + k1·(1 − b + b·len/avglen_f))
    idf = ln(1 + (N − df + 0.5) / (df + 0.5))

with `k1 = 1.2`, `b = 0.75`, title boost 2 and text boost 1 by default (all
configurable per server and per request). An unqualified term is the sum
over both fields. A phrase uses its frequency (number of matching start
positions) as `tf` and the sum of its terms' idfs as `idf`. A boolean query
scores the sum of its matching clauses.

**Execution** is document-at-a-time over iterators: term scorers on top of the
postings iterator (whose `Advance` binary-searches the skip table and decodes
only the target block), leapfrog conjunction (cheapest clause leads),
disjunction, exclusion, phrase (conjunction, then a position check), and a
top-k min-heap. Ties are broken by external id, so the ranking is a total
order that does not depend on segment layout or sharding.

**Block-max WAND.** A query that is a pure disjunction of terms (the common
"type some words" case, including single terms, which are a disjunction over
two fields) runs with block-max WAND (Broder et al. 2003; Ding & Suel 2011):

1. Cursors (one per field × term) are kept sorted by current doc. Each has
   an upper bound from its term frontier.
2. The pivot is the first cursor at which the running sum of upper bounds
   reaches the current k-th best score θ; no earlier doc can make the top k.
3. Before decoding anything at the pivot doc, the bounds of the blocks that
   contain it are summed from the skip table. If they cannot reach θ, all
   cursors up to the pivot jump past the end of the nearest block.
4. Otherwise cursors move to the pivot doc; once they are all on it, it is
   fully scored and offered to the heap.

Two details keep WAND exactly equal to exhaustive evaluation, not just
approximately: a doc whose bound *equals* θ is still scored (it can win on
the id tie-break), and the clause scores are summed in the same order as the
exhaustive disjunction, so the floating-point sums are bit-identical. Bounds
are inflated by a relative 1e-9 so that summing them in a different order can
never undercut a real score. `TestWANDEqualsExhaustive` and
`TestWANDEqualsExhaustiveZipf` compare ids and scores with `==`.

With WAND the reported hit count is a lower bound (`"total_relation":
"gte"`), as in Elasticsearch.

## Sharding

Documents are routed to shard `FNV-1a(id) mod N`. Each shard is an ordinary
`server.Node`; the coordinator holds no data.

A search is two rounds:

1. **Statistics.** The coordinator parses the query, lists the (field, term)
   pairs it needs, and asks every shard (`POST /_shard/termstats`) for its
   live doc count, total field lengths, and document frequencies of those
   terms. The sums are exactly the statistics one index holding all the
   documents would have.
2. **Query.** Every shard runs the query with those global statistics
   (`POST /_shard/search`) and returns its best `from + size` hits; the
   coordinator merges them by (score desc, id asc) and applies `from/size`.

Because every shard computes the same IDFs and average lengths, and a
document's score depends only on its own field lengths and term frequencies,
sharded scores are bit-identical to single-node scores.
`TestShardedEqualsSingleNode` checks this through the real HTTP API for 2 and
3 shards (including updates and deletes sent through the coordinator), and
`TestLocalStatsWouldDiffer` checks that skipping round 1 really would change
the scores, so the first test is not passing vacuously. The shard benchmark
re-checks it on Wikipedia: 0 of 2,500 queries had a different top 10 with 2
or 4 shards.

## REST API

Same endpoints on a node and on the coordinator (the coordinator forwards or
fans out).

| Method and path | Description |
|---|---|
| `PUT /docs/{id}` | Index or replace `{"title": "...", "text": "..."}`. `?refresh=true` makes it searchable immediately. |
| `GET /docs/{id}` | Fetch a document (real-time: includes unrefreshed writes). |
| `DELETE /docs/{id}` | Delete; 404 if absent. |
| `POST /_bulk` | Newline-delimited `{"id","title","text"}` objects. |
| `GET /_search?q=&size=&from=&op=and\|or&mode=auto\|exhaustive\|wand&k1=&b=&title_boost=&text_boost=` | Search. `POST /_search` takes the same fields as JSON (`"q"`, `"size"`, `"from"`, `"default_and"`, `"mode"`, ...). |
| `GET /_stats` | Docs, deleted docs, segments, merges, bytes per file type. |
| `POST /_refresh`, `POST /_flush`, `POST /_forcemerge?max_segments=1` | Refresh, commit, force-merge. |
| `POST /_shard/termstats`, `POST /_shard/search` | Internal, used by the coordinator. |

Search response:

```json
{"took_ms": 0.277, "total": 2, "total_relation": "gte",
 "hits": [{"id": "7300880", "score": 42.32543178726756, "title": "Zzyzx (film)",
           "snippet": "Zzyzx is a 2006 thriller film produced and directed by Richard Halpern and ..."}],
 "profile": {"strategy": "wand", "postings_total": 5, "postings_decoded": 5, "docs_scored": 2}}
```

(`GET /_search?q=zzyzx&size=1` on the full benchmark index; snippet shortened
here.)

## Tests

```sh
go vet ./... && gofmt -l . && go test -race ./...
```

26 test functions, all passing under `-race`; `go vet` and `gofmt -l` are
clean. The suite was also run three times in a row with
`go test -race -count=3 ./...` with no failures.

| Claim | Test |
|---|---|
| Porter stemmer matches known stems; no panics on odd input | `analysis`: `TestPorterStem` (81 pairs), `TestStemNoPanics` |
| Postings, positions, df, field lengths round-trip exactly through flush, reopen, deletes, updates, background and forced merges | `index`: `TestRoundTripAndReopen`, `TestDeletesUpdatesAndMerges` (compares every live posting against an oracle built from the raw text) |
| `Advance` (skip table) agrees with a linear scan | `TestAdvanceMatchesLinearScan` |
| Stored frontiers/impacts are exact Pareto frontiers | `TestBlockImpacts` |
| Crash before the commit rename shows the last commit; leftovers are cleaned | `TestCrashBeforeCommitRename` |
| A process SIGKILLed at a random moment while indexing, committing and merging reopens to exactly some committed state, at least the last acknowledged one | `TestKillDuringIndexing` (4 kills per run) |
| Bit flips are detected | `TestCorruptionDetected` |
| Concurrent writers, refreshes and readers (with merges) end in the right state, race-free | `TestConcurrentWritersAndReaders` |
| BM25 matches a brute-force reference (independent BM25 + boolean/phrase evaluator over the raw tokens) within 1e-9 relative: 150 random queries for each of 3 parameter sets, checking all matches and the top 10 | `search`: `TestBM25MatchesBruteForce` |
| WAND top-k == exhaustive top-k (ids and scores with `==`), many segments with deletions and one large segment; WAND scores fewer docs | `TestWANDEqualsExhaustive` (800 queries), `TestWANDEqualsExhaustiveZipf` (300 queries) |
| A merge does not change any result; deleted docs never appear | `TestMergePreservesResultsAndDeletesNeverAppear` |
| Phrase, boolean, NOT, field and default-operator semantics | `TestPhraseAndBoolean`, `TestParse` |
| REST API: index, bulk, search, paging, update, delete, flush, reopen, errors | `server`: `TestRESTAPI` |
| Sharded results == single node over HTTP; the stats round matters | `cluster`: `TestShardedEqualsSingleNode`, `TestLocalStatsWouldDiffer`, `TestShardRouting` |

## Benchmarks

**Machine:** Apple M5 laptop, 10 cores, 24 GB RAM, macOS, Go 1.23.12.
**Data:** `enwiki-20231101-train-00002-of-00041.parquet` converted to JSONL:
all **156,289 articles, 549.5 MB of title + text** (UTF-8). Raw MB below
always means title + text bytes.

```sh
go build -o bench ./cmd/bench
./bench -phase index -docs 0                  # all docs (-docs N = first N); ~23 s wall
./bench -phase query                          # a few seconds
./bench -phase shard-build -docs 0 -shards 2  # ~11-25 s
./bench -phase shard-build -docs 0 -shards 4  # ~12 s
./bench -phase shard                          # ~12 s
```

Results: `results/index.json`, `results/query.json`, `results/shard.json`;
the exact query sets are in `results/queries.json`.

### Indexing and index size

Documents are preloaded into memory, so the time covers analysis, inversion,
segment writes with fsync, the one background merge that ran, and the final
commit; 10 indexing goroutines.

| | |
|---|---|
| Documents / raw text | 156,289 / 549.5 MB |
| Index + commit time | 5.56 s |
| Throughput | **28,127 docs/s, 98.9 MB/s** |
| Segments after commit | 43 |
| Force-merge to 1 segment (single-threaded) | 15.2 s |

Size after force-merge to one segment:

| Part | MB | × raw text |
|---|---:|---:|
| Postings `.doc` | 88.1 | |
| Positions `.pos` | 97.4 | |
| Term dictionary `.tim` | 20.6 | |
| Field lengths `.len` | 1.3 | |
| **Inverted index total** | **207.4** | **0.38×** |
| Stored fields `.sto` (uncompressed) | 552.5 | 1.01× |
| **Whole index** | **759.9** | **1.38×** |

Peak RSS of the indexing benchmark process was 4.4 GB (the corpus is held in
memory, plus buffers, plus the segments being merged).

### Query latency

One index segment (after force-merge), 156,289 docs, k = 10, one client
issuing queries sequentially in-process (no HTTP). Query sets: 500 queries
each, sampled with a fixed seed from the titles of indexed articles
(disambiguation in parentheses removed, words that analyze to a single
non-stopword term kept): one random title word for single-term, 2–5 title
words for multi-term (the same strings run as OR and as AND), and the first
two title words as a quoted phrase. Each set runs once to warm up and then
three timed passes (1,500 timings per row).

| Query set | Strategy | p50 ms | p99 ms | queries/s | postings decoded | docs fully scored |
|---|---|---:|---:|---:|---:|---:|
| single term | exhaustive | 0.027 | 0.618 | 11,396 | 100% | 2,518,230 |
| single term | block-max WAND | 0.026 | 0.142 | 27,856 | 80.4% | 222,201 |
| multi-term OR | exhaustive | 0.297 | 3.312 | 1,778 | 100% | 8,961,191 |
| multi-term OR | block-max WAND | **0.079** | **0.639** | **7,775** | 87.6% | 168,273 |
| multi-term AND | exhaustive (conjunction) | 0.033 | 0.510 | 13,917 | 52.1% | 140,351 |
| phrase | exhaustive (conjunction + positions) | 0.031 | 1.372 | 6,186 | 82.4% | 23,394 |

(postings decoded is relative to the total postings of the query terms; docs
fully scored is summed over the 500 queries.)

WAND vs exhaustive on the multi-term OR set: **3.8× faster at p50, 4.4× in
mean latency**, 98.1% fewer documents fully scored, and **12.4% of postings
never decoded**. The decoded fraction stays high because decoding happens in
128-doc blocks: once a frequent term has to be checked at a few candidate
docs per block, the whole block is decoded. The saving comes mostly from
scoring far fewer documents. All 500 queries returned identical top-10s
(ids and scores) in both modes.

### 1 vs 2 vs 4 shards

The same 156,289 docs split by `FNV-1a(id) mod N`, each shard force-merged to
one segment. **All shard servers, the coordinator and the client run in one
process on this one laptop and talk HTTP/JSON over loopback**; one client,
sequential queries; every search does both rounds (stats, then query). The 1
shard row goes through the same coordinator path, so the columns are
comparable. The extra "OR, exhaustive" set disables WAND to give each query
more CPU work.

| Query set | 1 shard p50 / p99 ms | 2 shards p50 / p99 ms | 4 shards p50 / p99 ms | q/s (1 / 2 / 4) |
|---|---|---|---|---|
| single term | 0.204 / 0.420 | 0.201 / 0.312 | 0.299 / 1.591 | 4,652 / 4,944 / 2,867 |
| multi-term OR (WAND) | 0.278 / 0.899 | 0.244 / 0.611 | 0.352 / 0.793 | 3,049 / 3,642 / 2,620 |
| multi-term AND | 0.207 / 0.725 | 0.198 / 0.475 | 0.274 / 0.522 | 4,092 / 4,669 / 3,504 |
| phrase | 0.197 / 1.591 | 0.180 / 1.004 | 0.266 / 0.935 | 3,110 / 4,025 / 3,205 |
| multi-term OR, exhaustive | 0.569 / 3.743 | 0.399 / 2.016 | 0.398 / 1.525 | 1,199 / 1,863 / 2,053 |

What this shows, and what it does not:

- The HTTP and two-round overhead is about 0.2 ms per search (compare 0.079 ms
  in-process with 0.278 ms through the 1-shard coordinator for the same OR
  queries). Most queries here take well under that, so splitting them
  across shards on one machine barely helps, and 4 shards is slower than 2
  for every cheap set.
- When a query does real work (exhaustive OR), the shards score in parallel
  and tail latency drops: p99 3.7 → 2.0 → 1.5 ms.
- It does not show scaling across machines: everything shares one CPU and
  one memory system. Individual numbers moved by up to ~20% between the
  three runs I made (the 4-shard single-term p99 was 0.45 ms in another
  run); the trends above held in each run (the exhaustive set was only in
  the last two).
- 0 of the 2,500 queries had a different top 10 with 2 or 4 shards than with
  1 shard.

## Running in the browser

`cmd/wasm` compiles the same engine to WebAssembly (`GOOS=js GOARCH=wasm`).
The `index` package is not changed: `web/memfs.js` gives Go's js/wasm runtime
an in-memory file system with the Node `fs` callback API, and the page
unpacks a prebuilt index into it before starting the program. The program
exposes `miniSearch(query, size)`, which runs the query with block-max WAND
and again exhaustively and returns the hits, timings and work counters of
both.

`web/build.sh` builds the demo: the 10,000 longest articles of the dataset,
each cut to its first sentences (about 4 MB of text), indexed with the normal
indexer and force-merged to one segment. The gzipped index is 3.2 MB and the
gzipped engine about 1 MB. A live copy runs on
[mouryareddy5.github.io](https://mouryareddy5.github.io/#systems).

## Limitations

- **No replication or failover.** A shard that is down makes searches fail;
  the coordinator is a single process with a fixed shard list; there is no
  resharding or rebalancing.
- **Sharding was only measured on one machine.** See above.
- **No write-ahead log.** Writes are durable only after a commit (every 30 s
  in `serve`, on shutdown, or `POST /_flush`). A crash loses acknowledged but
  uncommitted writes; it never exposes a half-written index (tested).
- **Whole segments are loaded into memory** with `os.ReadFile` instead of
  mmap, so memory use grows with index size.
- **Fixed schema:** `id`, `title`, `text`. No numeric fields, filters, sorting
  by fields, aggregations, or highlighting (the snippet is the first 160
  bytes of the text).
- **Simple analyzer:** English stopwords and Porter stemming only; no Unicode
  normalization (NFC/NFKC), accent folding, synonyms, or language detection.
  The stopword gap in a phrase matches any token.
- **No fuzzy, prefix, wildcard or regexp queries.** WAND is used only for pure
  disjunctions of terms; conjunctions and phrases are evaluated exhaustively
  (with skipping).
- **Stored fields are not compressed**, which is why the index is 1.38× the
  raw text; the inverted part alone is 0.38×.
- **Merging is simple:** one merge at a time, single-threaded, a simplified
  tiered policy, no I/O throttling. Force-merging the full shard to one
  segment took 15 s.
- **Deletes cost at query time:** for a segment with deletions, a term's
  live document frequency is computed by scanning its postings (once per
  snapshot and term, then cached).
- **A failed flush or merge (e.g. disk full) makes the index read-only**
  until it is reopened from the last commit.
- **No security:** no authentication, TLS, or rate limiting. `from + size` is
  capped at 10,000; there is no deep pagination.
- **Benchmarks are narrow:** one corpus, one machine, one sequential client,
  query sets derived from titles of documents that are in the index (so every
  query has matches). There is no comparison with Elasticsearch or Lucene;
  none was measured.
