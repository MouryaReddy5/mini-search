package cluster

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/MouryaReddy5/mini-search/index"
	"github.com/MouryaReddy5/mini-search/search"
	"github.com/MouryaReddy5/mini-search/server"
)

func randomText(r *rand.Rand, n int) string {
	var sb strings.Builder
	for i := 0; i < n; i++ {
		if i > 0 {
			sb.WriteByte(' ')
		}
		fmt.Fprintf(&sb, "w%d", int(r.ExpFloat64()*25))
	}
	return sb.String()
}

func randomTerm(r *rand.Rand) string { return fmt.Sprintf("w%d", int(r.ExpFloat64()*25)) }

func randomQuery(r *rand.Rand) string {
	var parts []string
	for n := 1 + r.Intn(4); n > 0; n-- {
		switch r.Intn(6) {
		case 0:
			parts = append(parts, fmt.Sprintf("\"%s %s\"", randomTerm(r), randomTerm(r)))
		case 1:
			parts = append(parts, "AND "+randomTerm(r))
		case 2:
			parts = append(parts, "NOT title:"+randomTerm(r))
		default:
			parts = append(parts, randomTerm(r))
		}
	}
	q := strings.Join(parts, " ")
	return strings.TrimPrefix(strings.TrimPrefix(q, "AND "), "NOT ")
}

type cluster struct {
	single  *index.Index
	shards  []*index.Index
	servers []*httptest.Server
	coord   *httptest.Server
	c       *Coordinator
}

func (cl *cluster) close() {
	cl.coord.Close()
	for _, s := range cl.servers {
		s.Close()
	}
	for _, ix := range cl.shards {
		ix.Close()
	}
	cl.single.Close()
}

// newCluster builds a single-node index and an n-shard cluster holding the
// same documents (indexed, updated and deleted through the coordinator's
// REST API).
func newCluster(t *testing.T, n, numDocs int, seed int64) *cluster {
	t.Helper()
	opts := index.Options{RAMBufferBytes: 64 << 10, IndexingThreads: 2, MergeFactor: 4, MinMergeDocs: 100}
	cl := &cluster{}
	var err error
	if cl.single, err = index.Open(t.TempDir(), opts); err != nil {
		t.Fatal(err)
	}
	var urls []string
	for i := 0; i < n; i++ {
		ix, err := index.Open(t.TempDir(), opts)
		if err != nil {
			t.Fatal(err)
		}
		cl.shards = append(cl.shards, ix)
		s := httptest.NewServer(server.NewNode(ix, search.DefaultParams()))
		cl.servers = append(cl.servers, s)
		urls = append(urls, s.URL)
	}
	cl.c = New(urls, search.DefaultParams())
	cl.coord = httptest.NewServer(cl.c)

	r := rand.New(rand.NewSource(seed))
	var bulk bytes.Buffer
	for i := 0; i < numDocs; i++ {
		d := index.Document{ID: fmt.Sprintf("doc-%d", i), Title: randomText(r, 1+r.Intn(4)), Text: randomText(r, r.Intn(70))}
		cl.single.Add(d)
		line, _ := json.Marshal(d)
		bulk.Write(line)
		bulk.WriteByte('\n')
	}
	resp, err := http.Post(cl.coord.URL+"/_bulk", "application/x-ndjson", &bulk)
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("bulk: %v %v", err, resp.Status)
	}
	resp.Body.Close()
	// updates and deletes through the coordinator
	for i := 0; i < numDocs/10; i++ {
		id := fmt.Sprintf("doc-%d", r.Intn(numDocs))
		if r.Intn(2) == 0 {
			cl.single.Delete(id)
			req, _ := http.NewRequest("DELETE", cl.coord.URL+"/docs/"+id, nil)
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
		} else {
			d := index.Document{ID: id, Title: randomText(r, 2), Text: randomText(r, 30)}
			cl.single.Add(d)
			body, _ := json.Marshal(d)
			req, _ := http.NewRequest("PUT", cl.coord.URL+"/docs/"+id, bytes.NewReader(body))
			resp, err := http.DefaultClient.Do(req)
			if err != nil || resp.StatusCode != 200 {
				t.Fatalf("put: %v", err)
			}
			resp.Body.Close()
		}
	}
	cl.single.Refresh()
	resp, err = http.Post(cl.coord.URL+"/_refresh", "", nil)
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("refresh: %v", err)
	}
	resp.Body.Close()
	return cl
}

func coordSearch(t *testing.T, url string, req search.Request) server.SearchResponse {
	t.Helper()
	body, _ := json.Marshal(req)
	resp, err := http.Post(url+"/_search", "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("search %q: status %d", req.Query, resp.StatusCode)
	}
	var out server.SearchResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestShardedEqualsSingleNode(t *testing.T) {
	for _, n := range []int{2, 3} {
		cl := newCluster(t, n, 2500, int64(n))
		total := 0
		for _, s := range cl.shards {
			total += s.Snapshot().NumDocs()
		}
		if total != cl.single.Snapshot().NumDocs() {
			t.Fatalf("shards hold %d docs, single node %d", total, cl.single.Snapshot().NumDocs())
		}
		r := rand.New(rand.NewSource(99))
		for i := 0; i < 200; i++ {
			req := search.Request{Query: randomQuery(r), Size: []int{1, 5, 10, 30}[r.Intn(4)], DefaultAnd: r.Intn(3) == 0}
			if r.Intn(4) == 0 {
				req.From = r.Intn(8)
			}
			snap := cl.single.Snapshot()
			want, err := search.Search(snap, snap, search.DefaultParams(), req)
			if err != nil {
				t.Fatal(err)
			}
			got := coordSearch(t, cl.coord.URL, req)
			if len(got.Hits) != len(want.Hits) {
				t.Fatalf("%d shards %q: %d hits, single node %d", n, req.Query, len(got.Hits), len(want.Hits))
			}
			for j := range want.Hits {
				if got.Hits[j].ID != want.Hits[j].ID || got.Hits[j].Score != want.Hits[j].Score {
					t.Fatalf("%d shards %q rank %d: sharded %s %v, single %s %v", n, req.Query, j, got.Hits[j].ID, got.Hits[j].Score, want.Hits[j].ID, want.Hits[j].Score)
				}
			}
			if want.TotalRelation == "eq" && got.Total != want.Total {
				t.Fatalf("%q: total %d vs %d", req.Query, got.Total, want.Total)
			}
		}
		cl.close()
	}
}

// Without the statistics round, each shard would score with its own IDF and
// the merged ranking would differ from a single index. This checks that the
// test above is not passing vacuously.
func TestLocalStatsWouldDiffer(t *testing.T) {
	cl := newCluster(t, 3, 1500, 7)
	defer cl.close()
	q := "w3 w17 w40"
	snap := cl.single.Snapshot()
	want, _ := search.Search(snap, snap, search.DefaultParams(), search.Request{Query: q, Size: 10})
	var naive []search.Hit
	for _, s := range cl.shards {
		ss := s.Snapshot()
		res, _ := search.Search(ss, ss, search.DefaultParams(), search.Request{Query: q, Size: 10})
		naive = append(naive, res.Hits...)
	}
	differs := false
	for _, h := range naive {
		for _, w := range want.Hits {
			if h.ID == w.ID && h.Score != w.Score {
				differs = true
			}
		}
	}
	if !differs {
		t.Fatal("expected shard-local scores to differ from single-node scores")
	}
}

func TestShardRouting(t *testing.T) {
	counts := make([]int, 4)
	for i := 0; i < 10000; i++ {
		counts[ShardFor(fmt.Sprint(i), 4)]++
	}
	for _, c := range counts {
		if c < 2200 || c > 2800 {
			t.Fatalf("unbalanced routing: %v", counts)
		}
	}
}
