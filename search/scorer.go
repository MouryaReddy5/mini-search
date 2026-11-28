package search

import (
	"math"

	"github.com/MouryaReddy5/mini-search/index"
)

const noMore = index.NoMoreDocs

// Params are the BM25 parameters and per-field boosts.
type Params struct {
	K1    float64                  `json:"k1"`
	B     float64                  `json:"b"`
	Boost [index.NumFields]float64 `json:"boost"` // title, text
}

// DefaultParams returns k1=1.2, b=0.75, title boost 2, text boost 1.
func DefaultParams() Params {
	return Params{K1: 1.2, B: 0.75, Boost: [index.NumFields]float64{2, 1}}
}

// Stats supplies the collection statistics used for scoring.
// *index.Snapshot implements it with local statistics; GlobalStats carries
// statistics aggregated over shards.
type Stats interface {
	NumDocs() int
	SumFieldLen(f index.Field) uint64
	DocFreq(f index.Field, term string) int
}

// IDF is the BM25 inverse document frequency (Lucene's variant, always > 0):
// ln(1 + (N - df + 0.5) / (df + 0.5)).
func IDF(numDocs, df int) float64 {
	return math.Log(1 + (float64(numDocs)-float64(df)+0.5)/(float64(df)+0.5))
}

// sim scores one (field, term) clause:
//
//	w * tf*(k1+1) / (tf + k1*(1 - b + b*dl/avgdl)),  w = boost * idf
type sim struct {
	w, k1, b, avgdl float64
}

func (s *sim) score(tf, dl uint32) float64 {
	t := float64(tf)
	return s.w * t * (s.k1 + 1) / (t + s.k1*(1-s.b+s.b*float64(dl)/s.avgdl))
}

// upperBound is the largest score any posting of the term can get: the
// maximum over the term's (tf, dl) Pareto frontier.
func (s *sim) upperBound(front []index.TFDL) float64 {
	m := 0.0
	for _, p := range front {
		if v := s.score(p.TF, p.DL); v > m {
			m = v
		}
	}
	return m
}

// scorer is a document-at-a-time iterator over matching docs of a segment.
type scorer interface {
	docID() int32
	nextDoc() int32
	advance(target int32) int32 // first doc >= target
	score() float64
	cost() int64
}

// termScorer scores one term in one field.
type termScorer struct {
	p     *index.Postings
	lens  []uint32
	field int
	sim   sim
}

func (s *termScorer) docID() int32          { return s.p.Doc() }
func (s *termScorer) nextDoc() int32        { return s.p.Next() }
func (s *termScorer) advance(t int32) int32 { return s.p.Advance(t) }
func (s *termScorer) cost() int64           { return int64(s.p.DocFreq()) }
func (s *termScorer) score() float64 {
	d := s.p.Doc()
	return s.sim.score(s.p.TF(), s.lens[int(d)*index.NumFields+s.field])
}

// disjScorer matches docs matching any sub-scorer; the score is the sum of
// the matching subs' scores, added in clause order.
type disjScorer struct {
	subs []scorer
	doc  int32
}

func newDisj(subs []scorer) *disjScorer { return &disjScorer{subs: subs, doc: -1} }

func (s *disjScorer) docID() int32   { return s.doc }
func (s *disjScorer) nextDoc() int32 { return s.advance(s.doc + 1) }
func (s *disjScorer) advance(t int32) int32 {
	m := int32(noMore)
	for _, sub := range s.subs {
		d := sub.docID()
		if d < t {
			d = sub.advance(t)
		}
		if d < m {
			m = d
		}
	}
	s.doc = m
	return m
}
func (s *disjScorer) score() float64 {
	sum := 0.0
	for _, sub := range s.subs {
		if sub.docID() == s.doc {
			sum += sub.score()
		}
	}
	return sum
}
func (s *disjScorer) cost() int64 {
	var c int64
	for _, sub := range s.subs {
		c += sub.cost()
	}
	return c
}

// conjScorer matches docs matching every sub-scorer (leapfrog intersection,
// cheapest sub leads).
type conjScorer struct {
	subs  []scorer // clause order, for scoring
	order []scorer // by increasing cost, for iteration
	doc   int32
}

func newConj(subs []scorer) *conjScorer {
	order := append([]scorer(nil), subs...)
	for i := 1; i < len(order); i++ { // insertion sort by cost
		for j := i; j > 0 && order[j].cost() < order[j-1].cost(); j-- {
			order[j], order[j-1] = order[j-1], order[j]
		}
	}
	return &conjScorer{subs: subs, order: order, doc: -1}
}

func (s *conjScorer) docID() int32          { return s.doc }
func (s *conjScorer) nextDoc() int32        { return s.align(s.order[0].nextDoc()) }
func (s *conjScorer) advance(t int32) int32 { return s.align(s.order[0].advance(t)) }
func (s *conjScorer) cost() int64           { return s.order[0].cost() }
func (s *conjScorer) align(d int32) int32 {
again:
	for d != noMore {
		for _, sub := range s.order[1:] {
			x := sub.docID()
			if x < d {
				x = sub.advance(d)
			}
			if x > d {
				d = s.order[0].advance(x)
				continue again
			}
		}
		break
	}
	s.doc = d
	return d
}
func (s *conjScorer) score() float64 {
	sum := 0.0
	for _, sub := range s.subs {
		sum += sub.score()
	}
	return sum
}

// reqOptScorer matches req; opt adds to the score when it also matches.
type reqOptScorer struct {
	req, opt scorer
}

func (s *reqOptScorer) docID() int32          { return s.req.docID() }
func (s *reqOptScorer) nextDoc() int32        { return s.req.nextDoc() }
func (s *reqOptScorer) advance(t int32) int32 { return s.req.advance(t) }
func (s *reqOptScorer) cost() int64           { return s.req.cost() }
func (s *reqOptScorer) score() float64 {
	d := s.req.docID()
	sc := s.req.score()
	o := s.opt.docID()
	if o < d {
		o = s.opt.advance(d)
	}
	if o == d {
		sc += s.opt.score()
	}
	return sc
}

// exclScorer matches req but not excl.
type exclScorer struct {
	req, excl scorer
}

func (s *exclScorer) docID() int32          { return s.req.docID() }
func (s *exclScorer) nextDoc() int32        { return s.skip(s.req.nextDoc()) }
func (s *exclScorer) advance(t int32) int32 { return s.skip(s.req.advance(t)) }
func (s *exclScorer) cost() int64           { return s.req.cost() }
func (s *exclScorer) score() float64        { return s.req.score() }
func (s *exclScorer) skip(d int32) int32 {
	for d != noMore {
		x := s.excl.docID()
		if x < d {
			x = s.excl.advance(d)
		}
		if x != d {
			return d
		}
		d = s.req.nextDoc()
	}
	return d
}

// matchAllScorer matches every doc of the segment with score 0.
type matchAllScorer struct {
	doc, max int32
}

func (s *matchAllScorer) docID() int32   { return s.doc }
func (s *matchAllScorer) nextDoc() int32 { return s.advance(s.doc + 1) }
func (s *matchAllScorer) advance(t int32) int32 {
	if t >= s.max {
		s.doc = noMore
	} else {
		s.doc = t
	}
	return s.doc
}
func (s *matchAllScorer) score() float64 { return 0 }
func (s *matchAllScorer) cost() int64    { return int64(s.max) }

// phraseScorer matches docs where the terms occur at the required relative
// positions in one field. Its score is BM25 with tf = phrase frequency and
// idf = the sum of the terms' idfs.
type phraseScorer struct {
	ps    []*index.Postings
	order []int // indexes of ps by increasing df
	rel   []int
	lens  []uint32
	field int
	sim   sim
	doc   int32
	freq  uint32
	bufs  [][]uint32
}

func (s *phraseScorer) docID() int32          { return s.doc }
func (s *phraseScorer) nextDoc() int32        { return s.find(s.ps[s.order[0]].Next()) }
func (s *phraseScorer) advance(t int32) int32 { return s.find(s.ps[s.order[0]].Advance(t)) }
func (s *phraseScorer) cost() int64           { return int64(s.ps[s.order[0]].DocFreq()) }
func (s *phraseScorer) score() float64 {
	return s.sim.score(s.freq, s.lens[int(s.doc)*index.NumFields+s.field])
}

func (s *phraseScorer) find(d int32) int32 {
	lead := s.ps[s.order[0]]
outer:
	for d != noMore {
		for _, k := range s.order[1:] {
			x := s.ps[k].Doc()
			if x < d {
				x = s.ps[k].Advance(d)
			}
			if x > d {
				d = lead.Advance(x)
				continue outer
			}
		}
		if f := s.phraseFreq(); f > 0 {
			s.freq = f
			break
		}
		d = lead.Next()
	}
	s.doc = d
	return d
}

// phraseFreq counts start positions p of term 0 such that term i occurs at
// p + rel[i] for every i.
func (s *phraseScorer) phraseFreq() uint32 {
	for i, p := range s.ps {
		s.bufs[i] = p.Positions(s.bufs[i][:0])
	}
	ptr := make([]int, len(s.ps))
	var n uint32
	for _, p0 := range s.bufs[0] {
		ok := true
		for i := 1; i < len(s.ps); i++ {
			want := p0 + uint32(s.rel[i])
			b := s.bufs[i]
			for ptr[i] < len(b) && b[ptr[i]] < want {
				ptr[i]++
			}
			if ptr[i] == len(b) {
				return n
			}
			if b[ptr[i]] != want {
				ok = false
				break
			}
		}
		if ok {
			n++
		}
	}
	return n
}
