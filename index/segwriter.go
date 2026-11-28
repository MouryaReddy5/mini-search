package index

import (
	"bytes"
	"encoding/binary"
	"os"
	"path/filepath"
)

// TFDL is a (term frequency, field length) pair. Each term stores the Pareto
// frontier of these pairs over its postings: the pairs not dominated by
// another pair with higher-or-equal tf and lower-or-equal length. Because the
// BM25 term score grows with tf and shrinks with length, its maximum over
// the postings is reached on this frontier for any k1, b and average length.
// WAND uses it as an exact per-term upper bound.
type TFDL struct {
	TF, DL uint32
}

// segmentWriter writes one segment. Terms must be added in (field, term)
// order and the postings of a term in increasing doc order.
type segmentWriter struct {
	dir, name     string
	tim, doc, pos *fileWriter
	maxDoc        int
	lens          []uint32 // [doc*NumFields+field]
	numTerms      uint64
	lastTerm      string

	// current term
	field    Field
	term     string
	df       int
	totalTF  uint64
	lastDoc  uint32
	posStart int64 // pos file offset of the term
	blkPos   int64 // pos file offset where the current block started
	blkCount int
	blocks   bytes.Buffer // encoded doc blocks of the current term
	blkStart int          // offset in blocks where the current block started
	skips    []skipEntryW
	frontier []TFDL // of the whole term
	blkFront []TFDL // of the current block
	impacts  []TFDL // block frontiers of the term, concatenated
	tmp      [binary.MaxVarintLen64]byte
}

type skipEntryW struct {
	lastDoc        uint32
	docLen, posLen uint64
	nImpacts       int
}

// newSegmentWriter creates the segment files. lens holds the per-field
// lengths of every doc in the new segment, stored writes the stored-fields
// file.
func newSegmentWriter(dir, name string, lens []uint32) (w *segmentWriter, err error) {
	w = &segmentWriter{dir: dir, name: name, lens: lens, maxDoc: len(lens) / NumFields}
	defer func() {
		if err != nil {
			w.abort()
		}
	}()
	if w.tim, err = createFile(filepath.Join(dir, segFileName(name, ".tim")), magicTerms); err != nil {
		return w, err
	}
	if w.doc, err = createFile(filepath.Join(dir, segFileName(name, ".doc")), magicDocs); err != nil {
		return w, err
	}
	if w.pos, err = createFile(filepath.Join(dir, segFileName(name, ".pos")), magicPos); err != nil {
		return w, err
	}
	lf, err := createFile(filepath.Join(dir, segFileName(name, ".len")), magicLens)
	if err != nil {
		return w, err
	}
	lf.u32(uint32(w.maxDoc))
	for _, l := range lens {
		lf.u32(l)
	}
	if err = lf.finish(); err != nil {
		return w, err
	}
	return w, nil
}

// startTerm begins the postings list of (field, term).
func (w *segmentWriter) startTerm(f Field, term string) {
	w.field, w.term = f, term
	w.df = 0
	w.totalTF = 0
	w.lastDoc = 0
	w.posStart = w.pos.n
	w.blkPos = w.pos.n
	w.blkCount = 0
	w.blocks.Reset()
	w.blkStart = 0
	w.skips = w.skips[:0]
	w.frontier = w.frontier[:0]
	w.blkFront = w.blkFront[:0]
	w.impacts = w.impacts[:0]
}

func (w *segmentWriter) putUvarint(buf *bytes.Buffer, x uint64) {
	n := binary.PutUvarint(w.tmp[:], x)
	buf.Write(w.tmp[:n])
}

// addPosting appends one doc to the current term. positions must have
// len == tf and be increasing.
func (w *segmentWriter) addPosting(doc uint32, positions []uint32) {
	tf := uint32(len(positions))
	delta := doc - w.lastDoc
	w.putUvarint(&w.blocks, uint64(delta))
	w.putUvarint(&w.blocks, uint64(tf))
	prev := uint32(0)
	for _, p := range positions {
		w.pos.uvarint(uint64(p - prev))
		prev = p
	}
	w.lastDoc = doc
	w.df++
	w.totalTF += uint64(tf)
	w.blkCount++
	p := TFDL{TF: tf, DL: w.lens[int(doc)*NumFields+int(w.field)]}
	w.frontier = addFrontier(w.frontier, p)
	w.blkFront = addFrontier(w.blkFront, p)
	if w.blkCount == blockSize {
		w.endBlock()
	}
}

func (w *segmentWriter) endBlock() {
	if w.blkCount == 0 {
		return
	}
	w.skips = append(w.skips, skipEntryW{
		lastDoc:  w.lastDoc,
		docLen:   uint64(w.blocks.Len() - w.blkStart),
		posLen:   uint64(w.pos.n - w.blkPos),
		nImpacts: len(w.blkFront),
	})
	w.impacts = append(w.impacts, w.blkFront...)
	w.blkFront = w.blkFront[:0]
	w.blkStart = w.blocks.Len()
	w.blkPos = w.pos.n
	w.blkCount = 0
}

// addFrontier adds p to the Pareto frontier f (maximize TF, minimize DL).
func addFrontier(f []TFDL, p TFDL) []TFDL {
	for _, q := range f {
		if q.TF >= p.TF && q.DL <= p.DL {
			return f // dominated
		}
	}
	out := f[:0]
	for _, q := range f {
		if !(p.TF >= q.TF && p.DL <= q.DL) {
			out = append(out, q)
		}
	}
	return append(out, p)
}

// finishTerm writes the skip table, the doc blocks and the term dictionary
// entry. A term with no postings is dropped.
func (w *segmentWriter) finishTerm() {
	if w.df == 0 {
		return
	}
	w.endBlock()
	docOff := w.doc.n
	imp := w.impacts
	for _, s := range w.skips {
		w.doc.uvarint(uint64(s.lastDoc))
		w.doc.uvarint(s.docLen)
		w.doc.uvarint(s.posLen)
		w.doc.uvarint(uint64(s.nImpacts))
		for _, p := range imp[:s.nImpacts] {
			w.doc.uvarint(uint64(p.TF))
			w.doc.uvarint(uint64(p.DL))
		}
		imp = imp[s.nImpacts:]
	}
	w.doc.Write(w.blocks.Bytes())

	// term dictionary entry, prefix-compressed against the previous term
	shared := 0
	if w.numTerms > 0 {
		for shared < len(w.lastTerm) && shared < len(w.term) && w.lastTerm[shared] == w.term[shared] {
			shared++
		}
	}
	w.tim.Write([]byte{byte(w.field)})
	w.tim.uvarint(uint64(shared))
	w.tim.uvarint(uint64(len(w.term) - shared))
	w.tim.Write([]byte(w.term[shared:]))
	w.tim.uvarint(uint64(w.df))
	w.tim.uvarint(w.totalTF)
	w.tim.uvarint(uint64(docOff))
	w.tim.uvarint(uint64(w.posStart))
	w.tim.uvarint(uint64(len(w.frontier)))
	for _, p := range w.frontier {
		w.tim.uvarint(uint64(p.TF))
		w.tim.uvarint(uint64(p.DL))
	}
	w.lastTerm = w.term
	w.numTerms++
}

// finish completes the term files.
func (w *segmentWriter) finish() error {
	w.tim.u64(w.numTerms)
	for _, f := range []*fileWriter{w.tim, w.doc, w.pos} {
		if err := f.finish(); err != nil {
			w.abort()
			return err
		}
	}
	return nil
}

// abort removes every file of the segment.
func (w *segmentWriter) abort() {
	for _, f := range []*fileWriter{w.tim, w.doc, w.pos} {
		if f != nil {
			f.f.Close()
		}
	}
	removeSegmentFiles(w.dir, w.name)
}

func removeSegmentFiles(dir, name string) {
	for _, ext := range segExts {
		os.Remove(filepath.Join(dir, segFileName(name, ext)))
	}
}

// storedWriter writes the stored-fields file: the raw records, then an
// offset table (uint64 per doc), then the doc count.
type storedWriter struct {
	w       *fileWriter
	offsets []uint64
}

func newStoredWriter(dir, name string) (*storedWriter, error) {
	w, err := createFile(filepath.Join(dir, segFileName(name, ".sto")), magicStore)
	if err != nil {
		return nil, err
	}
	return &storedWriter{w: w}, nil
}

func (s *storedWriter) add(d *Document) {
	s.offsets = append(s.offsets, uint64(s.w.n-headerLen))
	for _, v := range []string{d.ID, d.Title, d.Text} {
		s.w.uvarint(uint64(len(v)))
		s.w.Write([]byte(v))
	}
}

// addRaw copies an already-encoded record (used by merges).
func (s *storedWriter) addRaw(rec []byte) {
	s.offsets = append(s.offsets, uint64(s.w.n-headerLen))
	s.w.Write(rec)
}

func (s *storedWriter) finish() error {
	for _, o := range s.offsets {
		s.w.u64(o)
	}
	s.w.u64(uint64(len(s.offsets)))
	return s.w.finish()
}

func (s *storedWriter) abort() { s.w.abort() }
