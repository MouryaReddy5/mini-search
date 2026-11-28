package search

import (
	"github.com/MouryaReddy5/mini-search/index"
)

// wandCursor is one (field, term) clause in WAND.
type wandCursor struct {
	p     *index.Postings
	sim   sim
	field int
	ub    float64 // upper bound of this clause's score in this segment
	idx   int     // clause order, used to sum scores exactly like disjScorer
}

// ubSlack inflates bounds so that floating-point rounding in a different
// summation order can never make a real score exceed the summed bounds.
const ubSlack = 1 + 1e-9

// wand runs WAND (Broder et al., 2003) over one segment, sharing the top-k
// heap (and therefore the threshold) across segments.
//
// Cursors are kept sorted by current doc. The pivot is the first cursor at
// which the running sum of upper bounds reaches the heap threshold; no doc
// before the pivot's doc can score enough, so every cursor before the pivot
// jumps there with Advance, which uses the skip table to step over whole
// blocks. When the first cursor already sits on the pivot doc, that doc is
// fully scored.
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
			if c.p.Doc() == noMore {
				break
			}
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
		sortCursors(curs)
		// drop exhausted cursors from the end
		for len(curs) > 0 && curs[len(curs)-1].p.Doc() == noMore {
			curs = curs[:len(curs)-1]
		}
	}
}

func sortCursors(c []*wandCursor) {
	for i := 1; i < len(c); i++ {
		for j := i; j > 0 && c[j].p.Doc() < c[j-1].p.Doc(); j-- {
			c[j], c[j-1] = c[j-1], c[j]
		}
	}
}
