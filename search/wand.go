package search

import (
	"math"

	"github.com/MouryaReddy5/mini-search/index"
)

// wandCursor is one (field, term) clause in WAND.
type wandCursor struct {
	p     *index.Postings
	sim   sim
	field int
	ub    float64   // upper bound of this clause's score in this segment
	blkUB []float64 // per-block upper bounds, computed lazily (NaN = not yet)
	idx   int       // clause order, used to sum scores exactly like disjScorer
	buf   []index.TFDL
}

// blockMax returns an upper bound on this clause's score for any doc in the
// block holding target (and that block's last doc), without decoding it.
func (c *wandCursor) blockMax(target int32) (float64, int32) {
	b := c.p.ShallowAdvance(target)
	if b < 0 {
		return 0, noMore
	}
	if c.blkUB == nil {
		c.blkUB = make([]float64, c.p.NumBlocks())
		for i := range c.blkUB {
			c.blkUB[i] = math.NaN()
		}
	}
	if math.IsNaN(c.blkUB[b]) {
		c.buf = c.p.BlockImpacts(b, c.buf[:0])
		c.blkUB[b] = c.sim.upperBound(c.buf) * ubSlack
	}
	return c.blkUB[b], c.p.BlockLastDoc(b)
}

// ubSlack inflates bounds so that floating-point rounding in a different
// summation order can never make a real score exceed the summed bounds.
const ubSlack = 1 + 1e-9

// wand runs block-max WAND (Ding & Suel, 2011, on top of Broder et al.'s
// WAND) over one segment, sharing the top-k heap (and so the threshold)
// across segments.
//
// Cursors are kept sorted by current doc. The pivot is the first cursor at
// which the running sum of term-level upper bounds reaches the heap
// threshold; no doc before the pivot doc can make the top k. Before
// decoding anything at the pivot doc, the bounds of the blocks that hold it
// are summed (read from the skip table, no decoding); if even those cannot
// reach the threshold, every cursor up to the pivot jumps past the end of
// the nearest block. Otherwise the cursors move to the pivot doc and, once
// they are all there, it is fully scored.
//
// Docs whose bound equals the threshold are still scored, because a tie on
// score can win on the ID tie-break; this keeps results identical to
// exhaustive evaluation.
func (q *queryCtx) wand(v *index.SegmentView, leaves []leaf, top *topK, res *Result) {
	lens := v.Lens()
	var curs []*wandCursor
	for i, l := range leaves {
		p, front := q.open(v, l.f, l.term)
		if p == nil {
			continue
		}
		s := q.simFor(l.f, q.params.Boost[l.f]*q.idfOf(l.f, l.term))
		c := &wandCursor{p: p, sim: s, field: int(l.f), ub: s.upperBound(front) * ubSlack, idx: i}
		p.Next()
		curs = append(curs, c)
	}
	defer q.account(nil, res)
	sortCursors(curs)
	var at []int
	for len(curs) > 0 {
		theta := top.threshold()
		acc := 0.0
		pivot := -1
		for i, c := range curs {
			acc += c.ub
			if acc >= theta {
				pivot = i
				break
			}
		}
		if pivot < 0 {
			return
		}
		pd := curs[pivot].p.Doc()
		// include every cursor sitting on the pivot doc
		for pivot+1 < len(curs) && curs[pivot+1].p.Doc() == pd {
			pivot++
		}
		// block-max check
		if !math.IsInf(theta, -1) {
			bsum := 0.0
			next := int32(noMore)
			for i := 0; i <= pivot; i++ {
				ub, last := curs[i].blockMax(pd)
				bsum += ub
				if last < noMore && last+1 < next {
					next = last + 1
				}
			}
			if bsum < theta {
				if pivot+1 < len(curs) && curs[pivot+1].p.Doc() < next {
					next = curs[pivot+1].p.Doc()
				}
				for i := 0; i <= pivot; i++ {
					if curs[i].p.Doc() < next {
						curs[i].p.Advance(next)
					}
				}
				q.resort(&curs)
				continue
			}
		}
		if curs[0].p.Doc() == pd {
			// curs[0..pivot] are all on pd: score it
			if !v.IsDeleted(pd) {
				at = at[:0]
				for i := 0; i <= pivot; i++ {
					at = append(at, i)
				}
				// sum in clause order (same as disjScorer)
				for i := 1; i < len(at); i++ {
					for j := i; j > 0 && curs[at[j]].idx < curs[at[j-1]].idx; j-- {
						at[j], at[j-1] = at[j-1], at[j]
					}
				}
				score := 0.0
				for _, i := range at {
					c := curs[i]
					score += c.sim.score(c.p.TF(), lens[int(pd)*index.NumFields+c.field])
				}
				res.Total++
				res.Profile.DocsScored++
				top.offer(hitEntry{score: score, view: v, doc: pd})
			}
			for i := 0; i <= pivot; i++ {
				curs[i].p.Next()
			}
		} else {
			for i := 0; i < pivot; i++ {
				if curs[i].p.Doc() < pd {
					curs[i].p.Advance(pd)
				}
			}
		}
		q.resort(&curs)
	}
}

// resort restores doc order and drops exhausted cursors (they sort last).
func (q *queryCtx) resort(curs *[]*wandCursor) {
	c := *curs
	for i := 1; i < len(c); i++ {
		for j := i; j > 0 && c[j].p.Doc() < c[j-1].p.Doc(); j-- {
			c[j], c[j-1] = c[j-1], c[j]
		}
	}
	for len(c) > 0 && c[len(c)-1].p.Doc() == noMore {
		c = c[:len(c)-1]
	}
	*curs = c
}

func sortCursors(c []*wandCursor) {
	for i := 1; i < len(c); i++ {
		for j := i; j > 0 && c[j].p.Doc() < c[j-1].p.Doc(); j-- {
			c[j], c[j-1] = c[j-1], c[j]
		}
	}
}
