package search

import (
	"fmt"
	"math"
	"sort"

	"github.com/MouryaReddy5/mini-search/index"
)

// Mode selects how a pure disjunction of terms is executed.
type Mode string

const (
	ModeAuto       Mode = "auto"       // WAND when the query allows it
	ModeExhaustive Mode = "exhaustive" // score every matching doc
	ModeWAND       Mode = "wand"       // same as auto; never changes results
)

// Request is a search request.
type Request struct {
	Query      string `json:"q"`
	Size       int    `json:"size"`
	From       int    `json:"from"`
	DefaultAnd bool   `json:"default_and"`
	Mode       Mode   `json:"mode"`
}

// Hit is one result.
type Hit struct {
	ID      string  `json:"id"`
	Score   float64 `json:"score"`
	Title   string  `json:"title"`
	Snippet string  `json:"snippet,omitempty"`
}

// Profile reports how much work a query did.
type Profile struct {
	Strategy        string `json:"strategy"` // "wand", "exhaustive" or "none"
	PostingsTotal   int64  `json:"postings_total"`
	PostingsDecoded int64  `json:"postings_decoded"`
	DocsScored      int64  `json:"docs_scored"`
}

// Result is a search result.
type Result struct {
	// Total is the number of matching docs. With WAND, docs that could not
	// reach the top k are skipped, so it is only a lower bound and
	// TotalRelation is "gte".
	Total         int64   `json:"total"`
	TotalRelation string  `json:"total_relation"`
	Hits          []Hit   `json:"hits"`
	Profile       Profile `json:"profile"`
}

// Search runs req against snap, scoring with stats (pass snap itself for
// single-node search).
func Search(snap *index.Snapshot, stats Stats, params Params, req Request) (*Result, error) {
	node, err := Parse(req.Query, req.DefaultAnd)
	if err != nil {
		return nil, err
	}
	return SearchNode(snap, stats, params, node, req)
}

// SearchNode runs an already parsed query.
func SearchNode(snap *index.Snapshot, stats Stats, params Params, node Node, req Request) (*Result, error) {
	if req.Size < 0 || req.From < 0 {
		return nil, fmt.Errorf("size and from must be >= 0")
	}
	if req.Size == 0 {
		req.Size = 10
	}
	k := req.From + req.Size
	q := &queryCtx{stats: stats, params: params, idf: map[FieldTerm]float64{}}
	q.numDocs = stats.NumDocs()
	for f := 0; f < index.NumFields; f++ {
		q.avgdl[f] = 1
		if q.numDocs > 0 {
			if a := float64(stats.SumFieldLen(index.Field(f))) / float64(q.numDocs); a > 0 {
				q.avgdl[f] = a
			}
		}
	}
	res := &Result{TotalRelation: "eq"}
	top := newTopK(k)
	leaves, isDisj := disjunctionLeaves(node)
	if node == nil {
		res.Profile.Strategy = "none"
	} else if isDisj && req.Mode != ModeExhaustive {
		res.Profile.Strategy = "wand"
		res.TotalRelation = "gte"
		for _, v := range snap.Segments {
			q.wand(v, leaves, top, res)
		}
	} else {
		res.Profile.Strategy = "exhaustive"
		for _, v := range snap.Segments {
			var sc scorer
			if isDisj {
				// the flat clause list WAND uses, so scores are bit-identical
				sc = q.compileLeaves(v, leaves)
			} else {
				sc = q.compile(node, v)
			}
			if sc == nil {
				continue
			}
			for d := sc.nextDoc(); d != noMore; d = sc.nextDoc() {
				if v.IsDeleted(d) {
					continue
				}
				res.Total++
				res.Profile.DocsScored++
				top.offer(hitEntry{score: sc.score(), view: v, doc: d})
			}
			q.account(sc, res)
		}
	}
	entries := top.sorted()
	if req.From < len(entries) {
		entries = entries[req.From:]
	} else {
		entries = nil
	}
	res.Hits = make([]Hit, 0, len(entries))
	for _, e := range entries {
		d := e.view.Document(e.doc)
		res.Hits = append(res.Hits, Hit{ID: d.ID, Score: e.score, Title: d.Title, Snippet: snippet(d.Text)})
	}
	return res, nil
}

func snippet(s string) string {
	const n = 160
	if len(s) <= n {
		return s
	}
	i := n
	for i > 0 && s[i]&0xC0 == 0x80 { // don't cut a UTF-8 sequence
		i--
	}
	return s[:i] + "…"
}

type queryCtx struct {
	stats   Stats
	params  Params
	numDocs int
	avgdl   [index.NumFields]float64
	idf     map[FieldTerm]float64
	// postings opened for the current segment, for profiling
	opened []*index.Postings
}

func (q *queryCtx) idfOf(f index.Field, term string) float64 {
	ft := FieldTerm{f, term}
	if v, ok := q.idf[ft]; ok {
		return v
	}
	v := IDF(q.numDocs, q.stats.DocFreq(f, term))
	q.idf[ft] = v
	return v
}

func (q *queryCtx) simFor(f index.Field, w float64) sim {
	return sim{w: w, k1: q.params.K1, b: q.params.B, avgdl: q.avgdl[f]}
}

func (q *queryCtx) open(v *index.SegmentView, f index.Field, term string) (*index.Postings, []index.TFDL) {
	p, front := v.Postings(f, term)
	if p != nil {
		q.opened = append(q.opened, p)
	}
	return p, front
}

func (q *queryCtx) account(_ scorer, res *Result) {
	for _, p := range q.opened {
		res.Profile.PostingsTotal += int64(p.DocFreq())
		res.Profile.PostingsDecoded += int64(p.Decoded)
	}
	q.opened = q.opened[:0]
}

func fieldsOf(field int) []index.Field {
	if field == AllFields {
		fs := make([]index.Field, index.NumFields)
		for i := range fs {
			fs[i] = index.Field(i)
		}
		return fs
	}
	return []index.Field{index.Field(field)}
}

// compile builds the scorer tree of node for one segment; nil means the
// node cannot match in this segment.
func (q *queryCtx) compile(node Node, v *index.SegmentView) scorer {
	switch n := node.(type) {
	case *TermNode:
		var subs []scorer
		for _, f := range fieldsOf(n.Field) {
			if s := q.termScorer(v, f, n.Term); s != nil {
				subs = append(subs, s)
			}
		}
		return disjOf(subs)
	case *PhraseNode:
		var subs []scorer
		for _, f := range fieldsOf(n.Field) {
			if s := q.phraseScorer(v, f, n); s != nil {
				subs = append(subs, s)
			}
		}
		return disjOf(subs)
	case *MatchAllNode:
		return &matchAllScorer{doc: -1, max: int32(v.MaxDoc())}
	case *BoolNode:
		var req scorer
		if len(n.Must) > 0 {
			var subs []scorer
			for _, c := range n.Must {
				s := q.compile(c, v)
				if s == nil {
					return nil
				}
				subs = append(subs, s)
			}
			if len(subs) == 1 {
				req = subs[0]
			} else {
				req = newConj(subs)
			}
		}
		var shoulds []scorer
		for _, c := range n.Should {
			if s := q.compile(c, v); s != nil {
				shoulds = append(shoulds, s)
			}
		}
		opt := disjOf(shoulds)
		switch {
		case req == nil && opt == nil:
			return nil
		case req == nil:
			req = opt
		case opt != nil:
			req = &reqOptScorer{req: req, opt: opt}
		}
		var excl []scorer
		for _, c := range n.MustNot {
			if s := q.compile(c, v); s != nil {
				excl = append(excl, s)
			}
		}
		if ex := disjOf(excl); ex != nil {
			req = &exclScorer{req: req, excl: ex}
		}
		return req
	}
	panic(fmt.Sprintf("search: unknown node %T", node))
}

func (q *queryCtx) compileLeaves(v *index.SegmentView, leaves []leaf) scorer {
	var subs []scorer
	for _, l := range leaves {
		if s := q.termScorer(v, l.f, l.term); s != nil {
			subs = append(subs, s)
		}
	}
	return disjOf(subs)
}

func disjOf(subs []scorer) scorer {
	switch len(subs) {
	case 0:
		return nil
	case 1:
		return subs[0]
	}
	return newDisj(subs)
}

func (q *queryCtx) termScorer(v *index.SegmentView, f index.Field, term string) *termScorer {
	p, _ := q.open(v, f, term)
	if p == nil {
		return nil
	}
	return &termScorer{p: p, lens: v.Lens(), field: int(f), sim: q.simFor(f, q.params.Boost[f]*q.idfOf(f, term))}
}

func (q *queryCtx) phraseScorer(v *index.SegmentView, f index.Field, n *PhraseNode) *phraseScorer {
	s := &phraseScorer{rel: n.Pos, lens: v.Lens(), field: int(f), doc: -1}
	idf := 0.0
	for _, t := range n.Terms {
		p, _ := q.open(v, f, t)
		if p == nil {
			return nil
		}
		s.ps = append(s.ps, p)
		idf += q.idfOf(f, t)
	}
	s.order = make([]int, len(s.ps))
	for i := range s.order {
		s.order[i] = i
	}
	sort.SliceStable(s.order, func(a, b int) bool { return s.ps[s.order[a]].DocFreq() < s.ps[s.order[b]].DocFreq() })
	s.bufs = make([][]uint32, len(s.ps))
	s.sim = q.simFor(f, q.params.Boost[f]*idf)
	return s
}

// leaf is one (field, term) clause of a flat disjunction.
type leaf struct {
	f    index.Field
	term string
}

// disjunctionLeaves reports whether node is a pure disjunction of terms
// (the case WAND handles) and returns its clauses in scoring order — the
// same order compile() sums them in.
func disjunctionLeaves(node Node) ([]leaf, bool) {
	var terms []*TermNode
	switch n := node.(type) {
	case *TermNode:
		terms = []*TermNode{n}
	case *BoolNode:
		if len(n.Must) > 0 || len(n.MustNot) > 0 {
			return nil, false
		}
		for _, c := range n.Should {
			t, ok := c.(*TermNode)
			if !ok {
				return nil, false
			}
			terms = append(terms, t)
		}
	default:
		return nil, false
	}
	var out []leaf
	for _, t := range terms {
		for _, f := range fieldsOf(t.Field) {
			out = append(out, leaf{f, t.Term})
		}
	}
	return out, true
}

// hitEntry is a candidate in the top-k heap.
type hitEntry struct {
	score float64
	view  *index.SegmentView
	doc   int32
	id    string // fetched lazily, only to break score ties
}

func (e *hitEntry) ID() string {
	if e.id == "" {
		e.id = e.view.ID(e.doc)
	}
	return e.id
}

// worse orders hits: lower score is worse; on equal scores the larger ID
// is worse. This total order makes results independent of segment layout
// and sharding.
func worse(a, b *hitEntry) bool {
	if a.score != b.score {
		return a.score < b.score
	}
	return a.ID() > b.ID()
}

// topK keeps the k best hits in a min-heap (worst hit at the root).
type topK struct {
	k int
	h []hitEntry
}

func newTopK(k int) *topK { return &topK{k: k, h: make([]hitEntry, 0, k)} }

// threshold is the score a hit must reach (ties are decided by ID) to
// enter a full heap; -Inf while the heap is not full.
func (t *topK) threshold() float64 {
	if len(t.h) < t.k {
		return math.Inf(-1)
	}
	return t.h[0].score
}

func (t *topK) offer(e hitEntry) {
	if t.k == 0 {
		return
	}
	if len(t.h) < t.k {
		t.h = append(t.h, e)
		t.up(len(t.h) - 1)
		return
	}
	if !worse(&t.h[0], &e) {
		return
	}
	t.h[0] = e
	t.down(0)
}

func (t *topK) up(i int) {
	for i > 0 {
		p := (i - 1) / 2
		if !worse(&t.h[i], &t.h[p]) {
			break
		}
		t.h[i], t.h[p] = t.h[p], t.h[i]
		i = p
	}
}

func (t *topK) down(i int) {
	n := len(t.h)
	for {
		l := 2*i + 1
		if l >= n {
			return
		}
		m := l
		if r := l + 1; r < n && worse(&t.h[r], &t.h[l]) {
			m = r
		}
		if !worse(&t.h[m], &t.h[i]) {
			return
		}
		t.h[i], t.h[m] = t.h[m], t.h[i]
		i = m
	}
}

// sorted returns the hits best first.
func (t *topK) sorted() []hitEntry {
	out := append([]hitEntry(nil), t.h...)
	sort.Slice(out, func(a, b int) bool { return worse(&out[b], &out[a]) })
	return out
}
