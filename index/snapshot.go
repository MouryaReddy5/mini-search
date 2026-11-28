package index

import (
	"math/bits"
	"sync"
)

// Snapshot is an immutable, point-in-time view of the searchable index.
// Statistics are exact over live (non-deleted) documents.
type Snapshot struct {
	Segments []*SegmentView
	numDocs  int
	sumLen   [NumFields]uint64
}

// NumDocs returns the number of live documents.
func (s *Snapshot) NumDocs() int { return s.numDocs }

// SumFieldLen returns the total length of field f over live documents.
func (s *Snapshot) SumFieldLen(f Field) uint64 { return s.sumLen[f] }

// DocFreq returns the number of live documents containing term in field f.
func (s *Snapshot) DocFreq(f Field, term string) int {
	n := 0
	for _, v := range s.Segments {
		n += v.LiveDocFreq(f, term)
	}
	return n
}

// SegmentView is one segment plus its deletions as of a snapshot.
type SegmentView struct {
	seg      *segment
	del      bitset
	delCount int
	delLen   [NumFields]uint64

	dfCache sync.Map // fieldTerm -> int (live doc freq), only with deletions
}

type fieldTerm struct {
	f Field
	t string
}

func newSegmentView(seg *segment, del bitset, delCount int) *SegmentView {
	v := &SegmentView{seg: seg, del: del, delCount: delCount}
	for w, word := range del {
		for word != 0 {
			d := w*64 + bits.TrailingZeros64(word)
			word &= word - 1
			for f := 0; f < NumFields; f++ {
				v.delLen[f] += uint64(seg.lens[d*NumFields+f])
			}
		}
	}
	return v
}

// Name returns the segment name.
func (v *SegmentView) Name() string { return v.seg.name }

// MaxDoc returns the number of docs in the segment, including deleted ones.
func (v *SegmentView) MaxDoc() int { return v.seg.maxDoc }

// LiveDocs returns the number of non-deleted docs.
func (v *SegmentView) LiveDocs() int { return v.seg.maxDoc - v.delCount }

// IsDeleted reports whether doc is deleted.
func (v *SegmentView) IsDeleted(doc int32) bool { return v.del != nil && v.del.has(int(doc)) }

// HasDeletions reports whether any doc is deleted.
func (v *SegmentView) HasDeletions() bool { return v.delCount > 0 }

// Lens returns the field lengths, indexed [doc*NumFields+field].
func (v *SegmentView) Lens() []uint32 { return v.seg.lens }

// Postings returns an iterator over the postings of (f, term) and the
// term's (tf, length) frontier, or nil if the term does not occur.
func (v *SegmentView) Postings(f Field, term string) (*Postings, []TFDL) {
	ti, ok := v.seg.lookup(f, term)
	if !ok {
		return nil, nil
	}
	return v.seg.postings(ti), v.seg.frontierOf(ti)
}

// LiveDocFreq returns the number of live docs in this segment containing
// (f, term). With deletions it counts once per snapshot and caches.
func (v *SegmentView) LiveDocFreq(f Field, term string) int {
	ti, ok := v.seg.lookup(f, term)
	if !ok {
		return 0
	}
	if v.delCount == 0 {
		return int(ti.df)
	}
	key := fieldTerm{f, term}
	if n, ok := v.dfCache.Load(key); ok {
		return n.(int)
	}
	p := v.seg.postings(ti)
	n := 0
	for d := p.Next(); d != NoMoreDocs; d = p.Next() {
		if !v.del.has(int(d)) {
			n++
		}
	}
	v.dfCache.Store(key, n)
	return n
}

// Document returns the stored document.
func (v *SegmentView) Document(doc int32) Document { return v.seg.document(int(doc)) }

// ID returns the external ID of doc.
func (v *SegmentView) ID(doc int32) string { return v.seg.id(int(doc)) }

func buildSnapshot(views []*SegmentView) *Snapshot {
	s := &Snapshot{Segments: views}
	for _, v := range views {
		s.numDocs += v.LiveDocs()
		for f := 0; f < NumFields; f++ {
			s.sumLen[f] += v.seg.totalLen[f] - v.delLen[f]
		}
	}
	return s
}
