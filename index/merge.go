package index

import (
	"errors"
	"math"
	"sort"
	"sync/atomic"
)

var errMergeAborted = errors.New("index: merge aborted")

// mergeSegments writes a new segment holding the live docs of srcs, in
// order. dels[i] is the deletion bitmap of srcs[i] (nil = none). It returns
// docMaps[i][oldDoc] = newDoc (or -1 if the doc was deleted). seg is nil if
// no doc is live.
func mergeSegments(dir, name string, srcs []*segment, dels []bitset, stop *atomic.Bool) (*segment, [][]int32, error) {
	docMaps := make([][]int32, len(srcs))
	next := int32(0)
	for i, s := range srcs {
		m := make([]int32, s.maxDoc)
		for d := range m {
			if dels[i] != nil && dels[i].has(d) {
				m[d] = -1
			} else {
				m[d] = next
				next++
			}
		}
		docMaps[i] = m
	}
	if next == 0 {
		return nil, docMaps, nil
	}

	// stored fields and lengths
	lens := make([]uint32, 0, int(next)*NumFields)
	sw, err := newStoredWriter(dir, name)
	if err != nil {
		return nil, nil, err
	}
	for i, s := range srcs {
		for d, nd := range docMaps[i] {
			if nd >= 0 {
				lens = append(lens, s.lens[d*NumFields:(d+1)*NumFields]...)
				sw.addRaw(s.storedRecord(d))
			}
		}
	}
	if err := sw.finish(); err != nil {
		sw.abort()
		return nil, nil, err
	}
	w, err := newSegmentWriter(dir, name, lens)
	if err != nil {
		removeSegmentFiles(dir, name)
		return nil, nil, err
	}

	// k-way merge of the sorted term dictionaries, field by field
	var posBuf []uint32
	cursor := make([]int, len(srcs))
	for f := Field(0); f < NumFields; f++ {
		for i := range cursor {
			cursor[i] = 0
		}
		for n := 0; ; n++ {
			if n&1023 == 0 && stop != nil && stop.Load() {
				w.abort()
				return nil, nil, errMergeAborted
			}
			// smallest current term
			term, found := "", false
			for i, s := range srcs {
				if cursor[i] < len(s.terms[f]) {
					t := s.terms[f][cursor[i]]
					if !found || t < term {
						term, found = t, true
					}
				}
			}
			if !found {
				break
			}
			w.startTerm(f, term)
			for i, s := range srcs {
				if cursor[i] >= len(s.terms[f]) || s.terms[f][cursor[i]] != term {
					continue
				}
				p := s.postings(&s.infos[f][cursor[i]])
				for d := p.Next(); d != NoMoreDocs; d = p.Next() {
					nd := docMaps[i][d]
					if nd < 0 {
						continue
					}
					posBuf = p.Positions(posBuf[:0])
					w.addPosting(uint32(nd), posBuf)
				}
				cursor[i]++
			}
			w.finishTerm()
		}
	}
	if err := w.finish(); err != nil {
		return nil, nil, err
	}
	seg, err := openSegment(dir, name)
	if err != nil {
		removeSegmentFiles(dir, name)
		return nil, nil, err
	}
	return seg, docMaps, nil
}

// mergeCandidate is what the merge policy sees of a segment.
type mergeCandidate struct {
	idx      int // position in Index.segs
	live     int
	maxDoc   int
	delCount int
}

// findMerge implements a simplified tiered merge policy:
//
//  1. a segment whose deleted fraction exceeds expungePct is rewritten on
//     its own, which drops its deleted docs;
//  2. otherwise segments are bucketed into tiers by live size,
//     tier = floor(log_mergeFactor(max(live, floor) / floor)); the first
//     (smallest) tier holding at least mergeFactor segments has its
//     mergeFactor smallest segments merged into one.
//
// It returns the indexes (into the candidates' idx) to merge, or nil.
func findMerge(cands []mergeCandidate, mergeFactor, floor, maxMergeDocs int, expungePct float64) []int {
	for _, c := range cands {
		if c.delCount > 0 && float64(c.delCount) > expungePct*float64(c.maxDoc) {
			return []int{c.idx}
		}
	}
	tiers := map[int][]mergeCandidate{}
	for _, c := range cands {
		size := c.live
		if size < floor {
			size = floor
		}
		t := int(math.Floor(math.Log(float64(size)/float64(floor)) / math.Log(float64(mergeFactor))))
		tiers[t] = append(tiers[t], c)
	}
	keys := make([]int, 0, len(tiers))
	for t := range tiers {
		keys = append(keys, t)
	}
	sort.Ints(keys)
	for _, t := range keys {
		g := tiers[t]
		if len(g) < mergeFactor {
			continue
		}
		sort.Slice(g, func(a, b int) bool { return g[a].live < g[b].live })
		g = g[:mergeFactor]
		total := 0
		out := make([]int, len(g))
		for i, c := range g {
			total += c.live
			out[i] = c.idx
		}
		if maxMergeDocs > 0 && total > maxMergeDocs {
			continue
		}
		sort.Ints(out)
		return out
	}
	return nil
}
