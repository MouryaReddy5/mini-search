// Package server exposes an index over a JSON REST API. A Node serves one
// index (a whole single-node index, or one shard behind a coordinator).
package server

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/MouryaReddy5/mini-search/index"
	"github.com/MouryaReddy5/mini-search/search"
)

// SearchResponse is the body of a search reply.
type SearchResponse struct {
	TookMS float64 `json:"took_ms"`
	search.Result
}

// TermStatsRequest asks a shard for its statistics on some terms.
type TermStatsRequest struct {
	Terms []search.FieldTerm `json:"terms"`
}

// ShardSearchRequest is a search with the statistics to score with.
type ShardSearchRequest struct {
	Request search.Request     `json:"request"`
	Params  search.Params      `json:"params"`
	Stats   search.GlobalStats `json:"stats"`
}

// Node serves one index.
type Node struct {
	ix     *index.Index
	params search.Params
	mux    *http.ServeMux
}

// NewNode returns a Node serving ix with default scoring parameters params.
func NewNode(ix *index.Index, params search.Params) *Node {
	n := &Node{ix: ix, params: params, mux: http.NewServeMux()}
	n.mux.HandleFunc("PUT /docs/{id}", n.putDoc)
	n.mux.HandleFunc("GET /docs/{id}", n.getDoc)
	n.mux.HandleFunc("DELETE /docs/{id}", n.deleteDoc)
	n.mux.HandleFunc("POST /_bulk", n.bulk)
	n.mux.HandleFunc("GET /_search", n.search)
	n.mux.HandleFunc("POST /_search", n.search)
	n.mux.HandleFunc("GET /_stats", n.stats)
	n.mux.HandleFunc("POST /_refresh", n.refresh)
	n.mux.HandleFunc("POST /_flush", n.flush)
	n.mux.HandleFunc("POST /_forcemerge", n.forceMerge)
	n.mux.HandleFunc("POST /_shard/termstats", n.termStats)
	n.mux.HandleFunc("POST /_shard/search", n.shardSearch)
	return n
}

func (n *Node) ServeHTTP(w http.ResponseWriter, r *http.Request) { n.mux.ServeHTTP(w, r) }

// AutoRefresh refreshes every interval (making writes searchable) and
// commits every commitEvery, until stop is closed.
func (n *Node) AutoRefresh(interval, commitEvery time.Duration, stop <-chan struct{}) {
	rt := time.NewTicker(interval)
	defer rt.Stop()
	ct := time.NewTicker(commitEvery)
	defer ct.Stop()
	for {
		select {
		case <-stop:
			return
		case <-rt.C:
			if err := n.ix.Refresh(); err != nil {
				log.Printf("refresh: %v", err)
			}
		case <-ct.C:
			if err := n.ix.Commit(); err != nil {
				log.Printf("commit: %v", err)
			}
		}
	}
}

// WriteJSON writes v as JSON with the given status.
func WriteJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

// WriteError writes {"error": msg}.
func WriteError(w http.ResponseWriter, status int, err error) {
	WriteJSON(w, status, map[string]string{"error": err.Error()})
}

const maxBody = 256 << 20

func (n *Node) maybeRefresh(w http.ResponseWriter, r *http.Request) bool {
	if r.URL.Query().Get("refresh") == "true" {
		if err := n.ix.Refresh(); err != nil {
			WriteError(w, http.StatusInternalServerError, err)
			return false
		}
	}
	return true
}

func (n *Node) putDoc(w http.ResponseWriter, r *http.Request) {
	var d index.Document
	if err := json.NewDecoder(io.LimitReader(r.Body, maxBody)).Decode(&d); err != nil {
		WriteError(w, http.StatusBadRequest, fmt.Errorf("bad document: %w", err))
		return
	}
	d.ID = r.PathValue("id")
	if err := n.ix.Add(d); err != nil {
		WriteError(w, http.StatusInternalServerError, err)
		return
	}
	if n.maybeRefresh(w, r) {
		WriteJSON(w, http.StatusOK, map[string]string{"id": d.ID, "result": "indexed"})
	}
}

func (n *Node) getDoc(w http.ResponseWriter, r *http.Request) {
	d, ok := n.ix.Get(r.PathValue("id"))
	if !ok {
		WriteJSON(w, http.StatusNotFound, map[string]any{"id": r.PathValue("id"), "found": false})
		return
	}
	WriteJSON(w, http.StatusOK, map[string]any{"id": d.ID, "found": true, "doc": d})
}

func (n *Node) deleteDoc(w http.ResponseWriter, r *http.Request) {
	found, err := n.ix.Delete(r.PathValue("id"))
	if err != nil {
		WriteError(w, http.StatusInternalServerError, err)
		return
	}
	if !n.maybeRefresh(w, r) {
		return
	}
	status := http.StatusOK
	if !found {
		status = http.StatusNotFound
	}
	WriteJSON(w, status, map[string]any{"id": r.PathValue("id"), "found": found})
}

// bulk indexes newline-delimited JSON documents ({"id","title","text"}).
func (n *Node) bulk(w http.ResponseWriter, r *http.Request) {
	sc := bufio.NewScanner(io.LimitReader(r.Body, 1<<30))
	sc.Buffer(make([]byte, 1<<20), 64<<20)
	count := 0
	for sc.Scan() {
		line := sc.Bytes()
		if len(strings.TrimSpace(string(line))) == 0 {
			continue
		}
		var d index.Document
		if err := json.Unmarshal(line, &d); err != nil {
			WriteError(w, http.StatusBadRequest, fmt.Errorf("line %d: %w", count+1, err))
			return
		}
		if err := n.ix.Add(d); err != nil {
			WriteError(w, http.StatusBadRequest, fmt.Errorf("line %d: %w", count+1, err))
			return
		}
		count++
	}
	if err := sc.Err(); err != nil {
		WriteError(w, http.StatusBadRequest, err)
		return
	}
	if n.maybeRefresh(w, r) {
		WriteJSON(w, http.StatusOK, map[string]int{"indexed": count})
	}
}

// ParseSearchRequest reads a search request from the query string (GET) or
// a JSON body (POST), and applies scoring overrides to params.
func ParseSearchRequest(r *http.Request, params search.Params) (search.Request, search.Params, error) {
	var req search.Request
	if r.Method == http.MethodPost {
		var body struct {
			search.Request
			K1         *float64 `json:"k1"`
			B          *float64 `json:"b"`
			TitleBoost *float64 `json:"title_boost"`
			TextBoost  *float64 `json:"text_boost"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, maxBody)).Decode(&body); err != nil {
			return req, params, fmt.Errorf("bad search body: %w", err)
		}
		req = body.Request
		for _, o := range []struct {
			v   *float64
			dst *float64
		}{{body.K1, &params.K1}, {body.B, &params.B}, {body.TitleBoost, &params.Boost[index.Title]}, {body.TextBoost, &params.Boost[index.Body]}} {
			if o.v != nil {
				*o.dst = *o.v
			}
		}
		return req, params, nil
	}
	q := r.URL.Query()
	req.Query = q.Get("q")
	req.Mode = search.Mode(q.Get("mode"))
	req.DefaultAnd = strings.EqualFold(q.Get("op"), "and")
	var err error
	intParam := func(name string, dst *int) {
		if v := q.Get(name); v != "" && err == nil {
			*dst, err = strconv.Atoi(v)
		}
	}
	floatParam := func(name string, dst *float64) {
		if v := q.Get(name); v != "" && err == nil {
			*dst, err = strconv.ParseFloat(v, 64)
		}
	}
	intParam("size", &req.Size)
	intParam("from", &req.From)
	floatParam("k1", &params.K1)
	floatParam("b", &params.B)
	floatParam("title_boost", &params.Boost[index.Title])
	floatParam("text_boost", &params.Boost[index.Body])
	return req, params, err
}

func validate(req search.Request) error {
	switch req.Mode {
	case "", search.ModeAuto, search.ModeExhaustive, search.ModeWAND:
	default:
		return fmt.Errorf("unknown mode %q", req.Mode)
	}
	if req.Size < 0 || req.From < 0 || req.Size+req.From > 10000 {
		return errors.New("need 0 <= from, 0 <= size, from+size <= 10000")
	}
	return nil
}

func (n *Node) search(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	req, params, err := ParseSearchRequest(r, n.params)
	if err == nil {
		err = validate(req)
	}
	if err != nil {
		WriteError(w, http.StatusBadRequest, err)
		return
	}
	snap := n.ix.Snapshot()
	res, err := search.Search(snap, snap, params, req)
	if err != nil {
		WriteError(w, http.StatusBadRequest, err)
		return
	}
	WriteJSON(w, http.StatusOK, SearchResponse{TookMS: msSince(start), Result: *res})
}

func msSince(t time.Time) float64 { return float64(time.Since(t).Microseconds()) / 1000 }

func (n *Node) stats(w http.ResponseWriter, r *http.Request) {
	WriteJSON(w, http.StatusOK, n.ix.Stats())
}

func (n *Node) refresh(w http.ResponseWriter, r *http.Request) {
	if err := n.ix.Refresh(); err != nil {
		WriteError(w, http.StatusInternalServerError, err)
		return
	}
	WriteJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (n *Node) flush(w http.ResponseWriter, r *http.Request) {
	if err := n.ix.Commit(); err != nil {
		WriteError(w, http.StatusInternalServerError, err)
		return
	}
	WriteJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (n *Node) forceMerge(w http.ResponseWriter, r *http.Request) {
	max := 1
	if v := r.URL.Query().Get("max_segments"); v != "" {
		var err error
		if max, err = strconv.Atoi(v); err != nil {
			WriteError(w, http.StatusBadRequest, err)
			return
		}
	}
	if err := n.ix.ForceMerge(max); err != nil {
		WriteError(w, http.StatusInternalServerError, err)
		return
	}
	WriteJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (n *Node) termStats(w http.ResponseWriter, r *http.Request) {
	var req TermStatsRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, maxBody)).Decode(&req); err != nil {
		WriteError(w, http.StatusBadRequest, err)
		return
	}
	WriteJSON(w, http.StatusOK, search.LocalStats(n.ix.Snapshot(), req.Terms))
}

func (n *Node) shardSearch(w http.ResponseWriter, r *http.Request) {
	var req ShardSearchRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, maxBody)).Decode(&req); err != nil {
		WriteError(w, http.StatusBadRequest, err)
		return
	}
	if err := validate(req.Request); err != nil {
		WriteError(w, http.StatusBadRequest, err)
		return
	}
	res, err := search.Search(n.ix.Snapshot(), &req.Stats, req.Params, req.Request)
	if err != nil {
		WriteError(w, http.StatusBadRequest, err)
		return
	}
	WriteJSON(w, http.StatusOK, res)
}
