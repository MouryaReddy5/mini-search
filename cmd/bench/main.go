// Command bench measures indexing throughput, index size, query latency
// (exhaustive vs WAND) and sharded search on a sample of the Wikipedia
// JSONL corpus. Each phase is a separate invocation so that no single run
// is long; results are written as JSON to -out.
//
//	bench -phase index        -docs N   # build data/bench/single.idx
//	bench -phase query                  # query sets against it
//	bench -phase shard-build -shards S  # build data/bench/shards-S/*
//	bench -phase shard                  # 1 vs 2 vs 4 shards over HTTP
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"math/rand"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"runtime/pprof"
	"sort"
	"strings"
	"time"

	"github.com/MouryaReddy5/mini-search/analysis"
	"github.com/MouryaReddy5/mini-search/cluster"
	"github.com/MouryaReddy5/mini-search/index"
	"github.com/MouryaReddy5/mini-search/internal/loader"
	"github.com/MouryaReddy5/mini-search/search"
	"github.com/MouryaReddy5/mini-search/server"
)

var (
	phase    = flag.String("phase", "", "index | query | shard-build | shard")
	dataPath = flag.String("data", "data/wiki.jsonl", "JSONL corpus")
	numDocs  = flag.Int("docs", 50000, "number of documents (first N lines)")
	work     = flag.String("work", "data/bench", "directory for bench indexes")
	outDir   = flag.String("out", "results", "directory for JSON results")
	threads  = flag.Int("threads", runtime.GOMAXPROCS(0), "indexing goroutines")
	shards   = flag.Int("shards", 2, "shard count for shard-build")
	perSet   = flag.Int("queries", 500, "queries per query set")
	cpuprof  = flag.String("cpuprofile", "", "write a CPU profile")
)

func main() {
	log.SetFlags(0)
	flag.Parse()
	if *cpuprof != "" {
		f, err := os.Create(*cpuprof)
		if err != nil {
			log.Fatal(err)
		}
		pprof.StartCPUProfile(f)
		defer pprof.StopCPUProfile()
	}
	os.MkdirAll(*outDir, 0o755)
	switch *phase {
	case "index":
		benchIndex()
	case "query":
		benchQuery()
	case "shard-build":
		buildShards(*shards)
	case "shard":
		benchShards()
	default:
		log.Fatal("unknown -phase")
	}
}

func writeJSON(name string, v any) {
	b, _ := json.MarshalIndent(v, "", "  ")
	path := filepath.Join(*outDir, name)
	if err := os.WriteFile(path, append(b, '\n'), 0o644); err != nil {
		log.Fatal(err)
	}
	log.Printf("wrote %s", path)
}

func singleDir() string { return filepath.Join(*work, "single.idx") }

func machine() map[string]any {
	return map[string]any{"goos": runtime.GOOS, "goarch": runtime.GOARCH, "cpus": runtime.NumCPU(), "go": runtime.Version()}
}

// ---- indexing ------------------------------------------------------------

type indexResult struct {
	Docs          int              `json:"docs"`
	RawMB         float64          `json:"raw_text_mb"`
	Threads       int              `json:"threads"`
	IndexSeconds  float64          `json:"index_and_commit_seconds"`
	DocsPerSec    float64          `json:"docs_per_sec"`
	MBPerSec      float64          `json:"mb_per_sec"`
	SegmentsAfter int              `json:"segments_after_commit"`
	MergesDuring  int              `json:"background_merges"`
	ForceMergeSec float64          `json:"force_merge_seconds"`
	BytesByType   map[string]int64 `json:"bytes_by_file_type"`
	IndexMB       float64          `json:"index_mb"`
	InvertedMB    float64          `json:"inverted_index_mb"`
	StoredMB      float64          `json:"stored_fields_mb"`
	RatioToRaw    float64          `json:"index_to_raw_ratio"`
	InvertedToRaw float64          `json:"inverted_to_raw_ratio"`
	Machine       map[string]any   `json:"machine"`
	Note          string           `json:"note"`
}

func loadDocs(keep func(string) bool) []index.Document {
	t := time.Now()
	docs, err := loader.ReadDocs(*dataPath, *numDocs, keep)
	if err != nil {
		log.Fatal(err)
	}
	log.Printf("loaded %d docs (%.1f MB title+text) in %v", len(docs), float64(loader.RawBytes(docs))/1e6, time.Since(t).Round(time.Millisecond))
	return docs
}

// buildIndex indexes docs into dir, commits, waits for background merges,
// then force-merges to one segment. It returns timings and sizes.
func buildIndex(dir string, docs []index.Document) indexResult {
	os.RemoveAll(dir)
	ix, err := index.Open(dir, index.Options{IndexingThreads: *threads})
	if err != nil {
		log.Fatal(err)
	}
	raw := loader.RawBytes(docs)
	t0 := time.Now()
	if err := loader.IndexAll(ix, docs, *threads); err != nil {
		log.Fatal(err)
	}
	if err := ix.Commit(); err != nil {
		log.Fatal(err)
	}
	el := time.Since(t0).Seconds()
	st := ix.Stats()
	r := indexResult{
		Docs: len(docs), RawMB: float64(raw) / 1e6, Threads: *threads,
		IndexSeconds: el, DocsPerSec: float64(len(docs)) / el, MBPerSec: float64(raw) / 1e6 / el,
		SegmentsAfter: st.Segments, MergesDuring: st.Merges,
	}
	t1 := time.Now()
	if err := ix.ForceMerge(1); err != nil {
		log.Fatal(err)
	}
	if err := ix.Commit(); err != nil {
		log.Fatal(err)
	}
	r.ForceMergeSec = time.Since(t1).Seconds()
	st = ix.Stats()
	ix.Close()
	r.BytesByType = st.BytesByType
	r.IndexMB = float64(st.TotalBytes) / 1e6
	r.StoredMB = float64(st.BytesByType[".sto"]) / 1e6
	r.InvertedMB = r.IndexMB - r.StoredMB
	r.RatioToRaw = r.IndexMB / r.RawMB
	r.InvertedToRaw = r.InvertedMB / r.RawMB
	r.Machine = machine()
	r.Note = "docs are preloaded into memory; time covers analysis, inversion, segment flushes (fsync), background merges that ran concurrently, and the final commit. Force-merge is timed separately. Sizes are after force-merge to one segment."
	return r
}

func benchIndex() {
	docs := loadDocs(nil)
	r := buildIndex(singleDir(), docs)
	log.Printf("indexed %d docs in %.2fs: %.0f docs/s, %.1f MB/s; index %.1f MB (%.2fx raw; inverted part %.2fx)",
		r.Docs, r.IndexSeconds, r.DocsPerSec, r.MBPerSec, r.IndexMB, r.RatioToRaw, r.InvertedToRaw)
	writeJSON("index.json", r)
}

// ---- query sets ------------------------------------------------------------

type querySet struct {
	Name       string      `json:"name"`
	DefaultAnd bool        `json:"default_and"`
	Mode       search.Mode `json:"mode,omitempty"`
	Queries    []string    `json:"queries"`
}

// titleWords returns the words of a title that survive analysis, in their
// original (lowercased) surface form.
func titleWords(title string) []string {
	var out []string
	for _, f := range strings.FieldsFunc(strings.ToLower(title), func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9')
	}) {
		if len(analysis.Analyze(f)) == 1 && !analysis.IsStopword(f) {
			out = append(out, f)
		}
	}
	return out
}

// makeQuerySets samples titles of indexed docs with a fixed seed.
func makeQuerySets(snap *index.Snapshot, n int) []querySet {
	r := rand.New(rand.NewSource(42))
	v := snap.Segments[0]
	var single, multi, phrase []string
	for tries := 0; tries < 200000 && (len(single) < n || len(multi) < n || len(phrase) < n); tries++ {
		title := v.Document(int32(r.Intn(v.MaxDoc()))).Title
		if i := strings.IndexByte(title, '('); i > 0 {
			title = title[:i] // drop disambiguation: "Mercury (planet)"
		}
		w := titleWords(title)
		if len(w) >= 1 && len(single) < n {
			single = append(single, w[r.Intn(len(w))])
		}
		if len(w) >= 2 && len(w) <= 5 && len(multi) < n {
			multi = append(multi, strings.Join(w, " "))
		}
		// phrases: consecutive title words without stopwords in between
		raw := strings.Fields(strings.ToLower(title))
		if len(raw) >= 2 && len(phrase) < n {
			ok := true
			for _, x := range raw[:2] {
				if len(titleWords(x)) != 1 || titleWords(x)[0] != strings.Trim(x, ",.:;'\"!?") {
					ok = false
				}
			}
			if ok {
				phrase = append(phrase, fmt.Sprintf("%q", strings.Join(raw[:2], " ")))
			}
		}
	}
	return []querySet{
		{Name: "single-term", Queries: single},
		{Name: "multi-term-or", Queries: multi},
		{Name: "multi-term-and", DefaultAnd: true, Queries: multi},
		{Name: "phrase", Queries: phrase},
	}
}

type latency struct {
	P50ms  float64 `json:"p50_ms"`
	P99ms  float64 `json:"p99_ms"`
	MeanMs float64 `json:"mean_ms"`
	QPS    float64 `json:"qps_single_client"`
}

func summarize(d []time.Duration) latency {
	s := append([]time.Duration(nil), d...)
	sort.Slice(s, func(a, b int) bool { return s[a] < s[b] })
	var sum time.Duration
	for _, x := range s {
		sum += x
	}
	pct := func(p float64) float64 {
		i := int(p*float64(len(s))+0.5) - 1
		if i < 0 {
			i = 0
		}
		if i >= len(s) {
			i = len(s) - 1
		}
		return float64(s[i].Microseconds()) / 1000
	}
	return latency{P50ms: pct(0.50), P99ms: pct(0.99), MeanMs: float64(sum.Microseconds()) / 1000 / float64(len(s)), QPS: float64(len(s)) / sum.Seconds()}
}

type queryResult struct {
	Set                     string  `json:"set"`
	Mode                    string  `json:"mode"`
	Queries                 int     `json:"queries"`
	Latency                 latency `json:"latency"`
	AvgHits                 float64 `json:"avg_total_matches"`
	PostingsTotal           int64   `json:"postings_total"`
	PostingsDecoded         int64   `json:"postings_decoded"`
	DocsScored              int64   `json:"docs_scored"`
	FractionPostingsSkipped float64 `json:"fraction_postings_not_decoded"`
}

const reps = 3 // timed passes over each query set (after one warm-up pass)

func runSet(snap *index.Snapshot, qs querySet, mode search.Mode) (queryResult, [][]search.Hit) {
	p := search.DefaultParams()
	res := queryResult{Set: qs.Name, Mode: string(mode), Queries: len(qs.Queries)}
	hits := make([][]search.Hit, len(qs.Queries))
	var lat []time.Duration
	for rep := 0; rep <= reps; rep++ {
		for i, q := range qs.Queries {
			t := time.Now()
			r, err := search.Search(snap, snap, p, search.Request{Query: q, Size: 10, DefaultAnd: qs.DefaultAnd, Mode: mode})
			el := time.Since(t)
			if err != nil {
				log.Fatalf("%q: %v", q, err)
			}
			if rep == 0 { // warm-up pass: record work counters and hits
				hits[i] = r.Hits
				res.AvgHits += float64(r.Total)
				res.PostingsTotal += r.Profile.PostingsTotal
				res.PostingsDecoded += r.Profile.PostingsDecoded
				res.DocsScored += r.Profile.DocsScored
				res.Mode = r.Profile.Strategy
				continue
			}
			lat = append(lat, el)
		}
	}
	res.AvgHits /= float64(len(qs.Queries))
	if res.PostingsTotal > 0 {
		res.FractionPostingsSkipped = 1 - float64(res.PostingsDecoded)/float64(res.PostingsTotal)
	}
	res.Latency = summarize(lat)
	return res, hits
}

func sameHits(a, b []search.Hit) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].ID != b[i].ID || a[i].Score != b[i].Score {
			return false
		}
	}
	return true
}

func openSingle() *index.Index {
	ix, err := index.Open(singleDir(), index.Options{NoBackgroundMerges: true})
	if err != nil {
		log.Fatalf("open %s (run -phase index first): %v", singleDir(), err)
	}
	return ix
}

func benchQuery() {
	ix := openSingle()
	defer ix.Close()
	snap := ix.Snapshot()
	sets := makeQuerySets(snap, *perSet)
	writeJSON("queries.json", sets)
	var results []queryResult
	var orEx, orW queryResult
	mismatches := 0
	for _, qs := range sets {
		if qs.Name == "multi-term-or" || qs.Name == "single-term" {
			e, he := runSet(snap, qs, search.ModeExhaustive)
			w, hw := runSet(snap, qs, search.ModeWAND)
			for i := range he {
				if !sameHits(he[i], hw[i]) {
					mismatches++
				}
			}
			results = append(results, e, w)
			if qs.Name == "multi-term-or" {
				orEx, orW = e, w
			}
			continue
		}
		r, _ := runSet(snap, qs, search.ModeAuto)
		results = append(results, r)
	}
	for _, r := range results {
		log.Printf("%-15s %-10s p50 %6.3f ms  p99 %6.3f ms  %7.0f q/s  decoded %5.1f%% of %d postings, scored %d docs",
			r.Set, r.Mode, r.Latency.P50ms, r.Latency.P99ms, r.Latency.QPS,
			100*(1-r.FractionPostingsSkipped), r.PostingsTotal, r.DocsScored)
	}
	out := map[string]any{
		"docs":                 snap.NumDocs(),
		"segments":             len(snap.Segments),
		"k":                    10,
		"timed_passes_per_set": reps,
		"results":              results,
		"wand_vs_exhaustive_multi_term_or": map[string]any{
			"p50_speedup":                   orEx.Latency.P50ms / orW.Latency.P50ms,
			"mean_speedup":                  orEx.Latency.MeanMs / orW.Latency.MeanMs,
			"fraction_postings_not_decoded": orW.FractionPostingsSkipped,
			"fraction_docs_not_scored":      1 - float64(orW.DocsScored)/float64(orEx.DocsScored),
			"queries_with_different_top10":  mismatches,
		},
		"machine": machine(),
		"note":    "single client, sequential queries, in-process (no HTTP); one warm-up pass then timed passes; size=10",
	}
	if mismatches > 0 {
		log.Printf("ERROR: %d queries where WAND and exhaustive top-10 differ", mismatches)
	}
	writeJSON("query.json", out)
}

// ---- sharding ----------------------------------------------------------------

func shardDir(n, i int) string {
	return filepath.Join(*work, fmt.Sprintf("shards-%d", n), fmt.Sprintf("shard-%d.idx", i))
}

func buildShards(n int) {
	all := loadDocs(nil)
	parts := make([][]index.Document, n)
	for _, d := range all {
		s := cluster.ShardFor(d.ID, n)
		parts[s] = append(parts[s], d)
	}
	var rs []indexResult
	t := time.Now()
	for i := 0; i < n; i++ {
		rs = append(rs, buildIndex(shardDir(n, i), parts[i]))
		log.Printf("shard %d/%d: %d docs", i+1, n, rs[i].Docs)
	}
	log.Printf("built %d shards in %v", n, time.Since(t).Round(time.Millisecond))
}

// startNode serves ix on a random localhost port.
func startNode(h http.Handler) (string, func()) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		log.Fatal(err)
	}
	srv := &http.Server{Handler: h}
	go srv.Serve(ln)
	return "http://" + ln.Addr().String(), func() { srv.Close() }
}

type shardResult struct {
	Shards  int     `json:"shards"`
	Set     string  `json:"set"`
	Latency latency `json:"latency"`
}

func benchShards() {
	sets := makeQuerySetsFromFile()
	// A CPU-heavier variant: the OR queries scored exhaustively (no WAND),
	// to show the case where splitting the work across shards can pay off.
	for _, qs := range sets {
		if qs.Name == "multi-term-or" {
			heavy := qs
			heavy.Name = "multi-term-or-exhaustive"
			heavy.Mode = search.ModeExhaustive
			sets = append(sets, heavy)
			break
		}
	}
	var results []shardResult
	var baseline map[string][][]search.Hit
	mismatches := 0
	for _, n := range []int{1, 2, 4} {
		var dirs []string
		if n == 1 {
			dirs = []string{singleDir()}
		} else {
			for i := 0; i < n; i++ {
				dirs = append(dirs, shardDir(n, i))
			}
		}
		var urls []string
		var stops []func()
		var ixs []*index.Index
		for _, d := range dirs {
			ix, err := index.Open(d, index.Options{NoBackgroundMerges: true})
			if err != nil {
				log.Fatalf("open %s (run shard-build first): %v", d, err)
			}
			ixs = append(ixs, ix)
			u, stop := startNode(server.NewNode(ix, search.DefaultParams()))
			urls = append(urls, u)
			stops = append(stops, stop)
		}
		coord := cluster.New(urls, search.DefaultParams())
		cu, cstop := startNode(coord)
		client := &http.Client{Transport: &http.Transport{MaxIdleConnsPerHost: 16}}
		got := map[string][][]search.Hit{}
		for _, qs := range sets {
			var lat []time.Duration
			hits := make([][]search.Hit, len(qs.Queries))
			for rep := 0; rep <= reps; rep++ {
				for i, q := range qs.Queries {
					body, _ := json.Marshal(search.Request{Query: q, Size: 10, DefaultAnd: qs.DefaultAnd, Mode: qs.Mode})
					t := time.Now()
					resp, err := client.Post(cu+"/_search", "application/json", strings.NewReader(string(body)))
					if err != nil {
						log.Fatal(err)
					}
					var sr server.SearchResponse
					err = json.NewDecoder(resp.Body).Decode(&sr)
					resp.Body.Close()
					el := time.Since(t)
					if err != nil || resp.StatusCode != 200 {
						log.Fatalf("%q: status %d err %v", q, resp.StatusCode, err)
					}
					if rep == 0 {
						hits[i] = sr.Hits
						continue
					}
					lat = append(lat, el)
				}
			}
			got[qs.Name] = hits
			r := shardResult{Shards: n, Set: qs.Name, Latency: summarize(lat)}
			results = append(results, r)
			log.Printf("%d shard(s) %-24s p50 %6.3f ms  p99 %6.3f ms  %7.0f q/s", n, qs.Name, r.Latency.P50ms, r.Latency.P99ms, r.Latency.QPS)
		}
		if baseline == nil {
			baseline = got
		} else {
			for name, hs := range got {
				for i := range hs {
					if !sameHits(hs[i], baseline[name][i]) {
						mismatches++
					}
				}
			}
		}
		cstop()
		for i := range stops {
			stops[i]()
			ixs[i].Close()
		}
	}
	log.Printf("queries whose top-10 differs from the 1-shard result: %d", mismatches)
	writeJSON("shard.json", map[string]any{
		"results":                        results,
		"queries_differing_from_1_shard": mismatches,
		"machine":                        machine(),
		"note":                           "all shard servers, the coordinator and the client run in one process on one machine and talk HTTP over loopback; single client, sequential queries; 1 shard = the same coordinator path with one shard",
	})
}

func makeQuerySetsFromFile() []querySet {
	b, err := os.ReadFile(filepath.Join(*outDir, "queries.json"))
	if err != nil {
		log.Fatal("run -phase query first (it writes queries.json): ", err)
	}
	var sets []querySet
	if err := json.Unmarshal(b, &sets); err != nil {
		log.Fatal(err)
	}
	return sets
}
