// Package cluster implements a coordinator that spreads documents over N
// shard servers (each a server.Node) and answers searches by scatter-gather.
package cluster

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/MouryaReddy5/mini-search/index"
	"github.com/MouryaReddy5/mini-search/search"
	"github.com/MouryaReddy5/mini-search/server"
)

// ShardFor routes a document ID to a shard: FNV-1a(id) mod n.
func ShardFor(id string, n int) int {
	h := fnv.New32a()
	h.Write([]byte(id))
	return int(h.Sum32() % uint32(n))
}

// Coordinator fronts a fixed list of shards. It holds no data.
type Coordinator struct {
	shards []string // base URLs, e.g. http://127.0.0.1:9201
	client *http.Client
	params search.Params
	mux    *http.ServeMux
}

// New returns a coordinator for the given shard base URLs.
func New(shards []string, params search.Params) *Coordinator {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.MaxIdleConnsPerHost = 256
	c := &Coordinator{
		shards: shards,
		client: &http.Client{Transport: tr, Timeout: 60 * time.Second},
		params: params,
		mux:    http.NewServeMux(),
	}
	c.mux.HandleFunc("PUT /docs/{id}", c.forwardDoc)
	c.mux.HandleFunc("GET /docs/{id}", c.forwardDoc)
	c.mux.HandleFunc("DELETE /docs/{id}", c.forwardDoc)
	c.mux.HandleFunc("POST /_bulk", c.bulk)
	c.mux.HandleFunc("GET /_search", c.search)
	c.mux.HandleFunc("POST /_search", c.search)
	c.mux.HandleFunc("GET /_stats", c.stats)
	for _, p := range []string{"/_refresh", "/_flush", "/_forcemerge"} {
		c.mux.HandleFunc("POST "+p, c.broadcast)
	}
	return c
}

func (c *Coordinator) ServeHTTP(w http.ResponseWriter, r *http.Request) { c.mux.ServeHTTP(w, r) }

// forwardDoc proxies a single-document request to the owning shard.
func (c *Coordinator) forwardDoc(w http.ResponseWriter, r *http.Request) {
	shard := c.shards[ShardFor(r.PathValue("id"), len(c.shards))]
	req, err := http.NewRequestWithContext(r.Context(), r.Method, shard+r.URL.RequestURI(), r.Body)
	if err != nil {
		server.WriteError(w, http.StatusInternalServerError, err)
		return
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.client.Do(req)
	if err != nil {
		server.WriteError(w, http.StatusBadGateway, err)
		return
	}
	defer resp.Body.Close()
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(resp.StatusCode)
	io.Copy(w, resp.Body)
}

// call POSTs (or GETs, if body is nil and method is GET) to every shard in
// parallel and decodes each JSON reply into out[i].
func (c *Coordinator) call(method, pathQuery string, bodies [][]byte, out func(i int) any) error {
	errs := make([]error, len(c.shards))
	var wg sync.WaitGroup
	for i, base := range c.shards {
		wg.Add(1)
		go func(i int, base string) {
			defer wg.Done()
			var body io.Reader
			if bodies != nil {
				body = bytes.NewReader(bodies[i])
			}
			req, err := http.NewRequest(method, base+pathQuery, body)
			if err != nil {
				errs[i] = err
				return
			}
			req.Header.Set("Content-Type", "application/json")
			resp, err := c.client.Do(req)
			if err != nil {
				errs[i] = fmt.Errorf("shard %d: %w", i, err)
				return
			}
			defer resp.Body.Close()
			data, err := io.ReadAll(resp.Body)
			if err != nil {
				errs[i] = fmt.Errorf("shard %d: %w", i, err)
				return
			}
			if resp.StatusCode != http.StatusOK {
				errs[i] = fmt.Errorf("shard %d: %s: %s", i, resp.Status, strings.TrimSpace(string(data)))
				return
			}
			if out != nil {
				if dst := out(i); dst != nil {
					errs[i] = json.Unmarshal(data, dst)
				}
			}
		}(i, base)
	}
	wg.Wait()
	return errors.Join(errs...)
}

func same(b []byte, n int) [][]byte {
	out := make([][]byte, n)
	for i := range out {
		out[i] = b
	}
	return out
}

// bulk splits NDJSON documents by shard and forwards each part.
func (c *Coordinator) bulk(w http.ResponseWriter, r *http.Request) {
	parts := make([]bytes.Buffer, len(c.shards))
	sc := bufio.NewScanner(r.Body)
	sc.Buffer(make([]byte, 1<<20), 64<<20)
	for sc.Scan() {
		line := sc.Bytes()
		var d struct {
			ID string `json:"id"`
		}
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		if err := json.Unmarshal(line, &d); err != nil {
			server.WriteError(w, http.StatusBadRequest, err)
			return
		}
		p := &parts[ShardFor(d.ID, len(c.shards))]
		p.Write(line)
		p.WriteByte('\n')
	}
	if err := sc.Err(); err != nil {
		server.WriteError(w, http.StatusBadRequest, err)
		return
	}
	bodies := make([][]byte, len(parts))
	for i := range parts {
		bodies[i] = parts[i].Bytes()
	}
	counts := make([]map[string]int, len(c.shards))
	err := c.call(http.MethodPost, "/_bulk?"+r.URL.RawQuery, bodies, func(i int) any { return &counts[i] })
	if err != nil {
		server.WriteError(w, http.StatusBadGateway, err)
		return
	}
	total := 0
	for _, m := range counts {
		total += m["indexed"]
	}
	server.WriteJSON(w, http.StatusOK, map[string]int{"indexed": total})
}

func (c *Coordinator) broadcast(w http.ResponseWriter, r *http.Request) {
	if err := c.call(http.MethodPost, r.URL.RequestURI(), same(nil, len(c.shards)), nil); err != nil {
		server.WriteError(w, http.StatusBadGateway, err)
		return
	}
	server.WriteJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (c *Coordinator) stats(w http.ResponseWriter, r *http.Request) {
	st := make([]index.Stats, len(c.shards))
	if err := c.call(http.MethodGet, "/_stats", nil, func(i int) any { return &st[i] }); err != nil {
		server.WriteError(w, http.StatusBadGateway, err)
		return
	}
	total := index.Stats{BytesByType: map[string]int64{}}
	for _, s := range st {
		total.Docs += s.Docs
		total.DeletedDocs += s.DeletedDocs
		total.Segments += s.Segments
		total.Merges += s.Merges
		total.TotalBytes += s.TotalBytes
		total.PendingWrites += s.PendingWrites
		for k, v := range s.BytesByType {
			total.BytesByType[k] += v
		}
	}
	server.WriteJSON(w, http.StatusOK, map[string]any{"total": total, "shards": st})
}

// Search runs a two-phase distributed search:
//
//  1. term statistics: every shard reports its doc count, total field
//     lengths and document frequencies for the query's terms; the sums are
//     the statistics a single index holding all documents would have;
//  2. query: every shard returns its best from+size hits scored with the
//     global statistics; the coordinator merges them by (score desc, id
//     asc), the same total order a single node uses, and applies from/size.
func (c *Coordinator) Search(req search.Request, params search.Params) (*search.Result, error) {
	node, err := search.Parse(req.Query, req.DefaultAnd)
	if err != nil {
		return nil, err
	}
	if req.Size == 0 {
		req.Size = 10
	}
	tsBody, _ := json.Marshal(server.TermStatsRequest{Terms: search.Terms(node)})
	parts := make([]search.GlobalStats, len(c.shards))
	if err := c.call(http.MethodPost, "/_shard/termstats", same(tsBody, len(c.shards)), func(i int) any { return &parts[i] }); err != nil {
		return nil, err
	}
	var global search.GlobalStats
	for _, p := range parts {
		global.Add(p)
	}
	shardReq := req
	shardReq.Size = req.From + req.Size
	shardReq.From = 0
	body, _ := json.Marshal(server.ShardSearchRequest{Request: shardReq, Params: params, Stats: global})
	results := make([]search.Result, len(c.shards))
	if err := c.call(http.MethodPost, "/_shard/search", same(body, len(c.shards)), func(i int) any { return &results[i] }); err != nil {
		return nil, err
	}
	out := &search.Result{TotalRelation: "eq"}
	var hits []search.Hit
	for _, r := range results {
		hits = append(hits, r.Hits...)
		out.Total += r.Total
		if r.TotalRelation == "gte" {
			out.TotalRelation = "gte"
		}
		out.Profile.Strategy = r.Profile.Strategy
		out.Profile.PostingsTotal += r.Profile.PostingsTotal
		out.Profile.PostingsDecoded += r.Profile.PostingsDecoded
		out.Profile.DocsScored += r.Profile.DocsScored
	}
	sort.Slice(hits, func(a, b int) bool {
		if hits[a].Score != hits[b].Score {
			return hits[a].Score > hits[b].Score
		}
		return hits[a].ID < hits[b].ID
	})
	if req.From < len(hits) {
		hits = hits[req.From:]
	} else {
		hits = nil
	}
	if len(hits) > req.Size {
		hits = hits[:req.Size]
	}
	out.Hits = hits
	if out.Hits == nil {
		out.Hits = []search.Hit{}
	}
	return out, nil
}

func (c *Coordinator) search(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	req, params, err := server.ParseSearchRequest(r, c.params)
	if err == nil {
		_, err = search.Parse(req.Query, req.DefaultAnd)
	}
	if err != nil {
		server.WriteError(w, http.StatusBadRequest, err)
		return
	}
	res, err := c.Search(req, params)
	if err != nil {
		server.WriteError(w, http.StatusBadGateway, err)
		return
	}
	server.WriteJSON(w, http.StatusOK, server.SearchResponse{TookMS: float64(time.Since(start).Microseconds()) / 1000, Result: *res})
}
