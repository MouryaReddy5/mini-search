package index

import (
	"sort"

	"github.com/MouryaReddy5/mini-search/analysis"
)

// analyzedField is one field of an analyzed document, grouped by term.
type analyzedField struct {
	terms  []string
	tfs    []uint32
	pos    []uint32 // positions of terms[0], then terms[1], ...
	length uint32   // number of indexed tokens (stopwords excluded)
}

// docAnalyzer groups analyzer output by term. Not safe for concurrent use.
type docAnalyzer struct {
	a    *analysis.Analyzer
	toks []analysis.Token
	idx  map[string]int
}

func newDocAnalyzer() *docAnalyzer {
	return &docAnalyzer{a: analysis.New(), idx: make(map[string]int)}
}

func (da *docAnalyzer) analyze(d *Document) [NumFields]analyzedField {
	var out [NumFields]analyzedField
	for f, text := range [NumFields]string{d.Title, d.Text} {
		da.toks = da.a.Append(da.toks[:0], text)
		clear(da.idx)
		af := &out[f]
		af.length = uint32(len(da.toks))
		for _, t := range da.toks {
			i, ok := da.idx[t.Term]
			if !ok {
				i = len(af.terms)
				da.idx[t.Term] = i
				af.terms = append(af.terms, t.Term)
				af.tfs = append(af.tfs, 0)
			}
			af.tfs[i]++
		}
		// lay out positions grouped by term
		starts := make([]uint32, len(af.terms))
		var sum uint32
		for i, tf := range af.tfs {
			starts[i] = sum
			sum += tf
		}
		af.pos = make([]uint32, sum)
		for _, t := range da.toks {
			i := da.idx[t.Term]
			af.pos[starts[i]] = uint32(t.Pos)
			starts[i]++
		}
	}
	return out
}

// termCounts returns, for each field, the distinct terms of d and the field
// length. It is used to keep live statistics exact when d is deleted.
func (da *docAnalyzer) termCounts(d *Document) [NumFields]analyzedField {
	return da.analyze(d)
}

// memPostings is the in-memory postings list of one term.
type memPostings struct {
	docs []uint32
	tfs  []uint32
	pos  []uint32
}

// memBuffer is an in-memory segment under construction. It is owned by one
// indexing goroutine at a time; docs and deleted are guarded by Index.mu.
type memBuffer struct {
	da       *docAnalyzer
	n        int // number of docs added (== len(docs))
	lens     []uint32
	postings [NumFields]map[string]*memPostings
	bytes    int

	docs    []Document         // guarded by Index.mu
	deleted map[int32]struct{} // guarded by Index.mu
}

func newMemBuffer() *memBuffer {
	b := &memBuffer{da: newDocAnalyzer()}
	b.reset()
	return b
}

func (b *memBuffer) reset() {
	b.n = 0
	b.lens = nil
	for f := range b.postings {
		b.postings[f] = make(map[string]*memPostings)
	}
	b.bytes = 0
	b.docs = nil
	b.deleted = map[int32]struct{}{}
}

// invert adds the postings of doc number b.n; the caller appends the stored
// document under Index.mu.
func (b *memBuffer) invert(d *Document) int32 {
	doc := uint32(b.n)
	fields := b.da.analyze(d)
	for f := range fields {
		af := &fields[f]
		b.lens = append(b.lens, af.length)
		off := 0
		for i, term := range af.terms {
			mp := b.postings[f][term]
			if mp == nil {
				mp = &memPostings{}
				b.postings[f][term] = mp
				b.bytes += len(term) + 64
			}
			tf := af.tfs[i]
			mp.docs = append(mp.docs, doc)
			mp.tfs = append(mp.tfs, tf)
			mp.pos = append(mp.pos, af.pos[off:off+int(tf)]...)
			off += int(tf)
			b.bytes += 8 + 4*int(tf)
		}
	}
	b.bytes += len(d.ID) + len(d.Title) + len(d.Text)
	b.n++
	return int32(doc)
}

// writeBufferSegment writes the live docs of b as segment name. deleted is
// a snapshot of b.deleted taken under Index.mu. It returns the segment and
// a map from buffer doc to segment doc (-1 for deleted docs); seg is nil if
// every doc was deleted.
func writeBufferSegment(dir, name string, b *memBuffer, docs []Document, deleted map[int32]struct{}) (*segment, []int32, error) {
	docMap := make([]int32, b.n)
	next := int32(0)
	for i := range docMap {
		if _, del := deleted[int32(i)]; del {
			docMap[i] = -1
		} else {
			docMap[i] = next
			next++
		}
	}
	if next == 0 {
		return nil, docMap, nil
	}
	lens := make([]uint32, 0, int(next)*NumFields)
	sw, err := newStoredWriter(dir, name)
	if err != nil {
		return nil, nil, err
	}
	for i := range docMap {
		if docMap[i] >= 0 {
			lens = append(lens, b.lens[i*NumFields:(i+1)*NumFields]...)
			sw.add(&docs[i])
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
	for f := Field(0); f < NumFields; f++ {
		terms := make([]string, 0, len(b.postings[f]))
		for t := range b.postings[f] {
			terms = append(terms, t)
		}
		sort.Strings(terms)
		for _, t := range terms {
			mp := b.postings[f][t]
			w.startTerm(f, t)
			off := 0
			for k, d := range mp.docs {
				tf := int(mp.tfs[k])
				if nd := docMap[d]; nd >= 0 {
					w.addPosting(uint32(nd), mp.pos[off:off+tf])
				}
				off += tf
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
	return seg, docMap, nil
}
