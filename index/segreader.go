package index

import (
	"encoding/binary"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
)

// segment is an open, immutable segment. All files are read fully into
// memory when the segment is opened.
type segment struct {
	name   string
	maxDoc int

	terms    [NumFields][]string
	infos    [NumFields][]termInfo
	frontier []TFDL

	doc, pos []byte
	lens     []uint32 // [doc*NumFields+field]
	totalLen [NumFields]uint64

	sto        []byte // records region
	stoOffsets []byte // uint64 per doc

	sizeBytes map[string]int64 // file extension -> bytes on disk
}

type termInfo struct {
	df       uint32
	nFront   uint32
	frontOff uint32
	totalTF  uint64
	docOff   uint64
	posOff   uint64
}

func openSegment(dir, name string) (*segment, error) {
	s := &segment{name: name, sizeBytes: map[string]int64{}}
	read := func(ext string, magic [4]byte) ([]byte, error) {
		b, err := readFile(filepath.Join(dir, segFileName(name, ext)), magic)
		if err != nil {
			return nil, err
		}
		s.sizeBytes[ext] = int64(len(b) + footerLen)
		return b, nil
	}
	var err error
	if s.doc, err = read(".doc", magicDocs); err != nil {
		return nil, err
	}
	if s.pos, err = read(".pos", magicPos); err != nil {
		return nil, err
	}
	lenData, err := read(".len", magicLens)
	if err != nil {
		return nil, err
	}
	s.maxDoc = int(binary.LittleEndian.Uint32(lenData[headerLen:]))
	raw := lenData[headerLen+4:]
	if len(raw) != s.maxDoc*NumFields*4 {
		return nil, fmt.Errorf("%w: %s.len: size mismatch", ErrCorrupt, name)
	}
	s.lens = make([]uint32, s.maxDoc*NumFields)
	for i := range s.lens {
		s.lens[i] = binary.LittleEndian.Uint32(raw[i*4:])
		s.totalLen[i%NumFields] += uint64(s.lens[i])
	}
	sto, err := read(".sto", magicStore)
	if err != nil {
		return nil, err
	}
	sto = sto[headerLen:]
	n := int(binary.LittleEndian.Uint64(sto[len(sto)-8:]))
	if n != s.maxDoc || len(sto) < 8+8*n {
		return nil, fmt.Errorf("%w: %s.sto: doc count mismatch", ErrCorrupt, name)
	}
	s.stoOffsets = sto[len(sto)-8-8*n : len(sto)-8]
	s.sto = sto[:len(sto)-8-8*n]

	tim, err := read(".tim", magicTerms)
	if err != nil {
		return nil, err
	}
	if err := s.parseTerms(tim); err != nil {
		return nil, err
	}
	return s, nil
}

func (s *segment) parseTerms(tim []byte) error {
	numTerms := binary.LittleEndian.Uint64(tim[len(tim)-8:])
	off := headerLen
	var last []byte
	for i := uint64(0); i < numTerms; i++ {
		f := Field(tim[off])
		off++
		if f >= NumFields {
			return fmt.Errorf("%w: %s.tim: bad field", ErrCorrupt, s.name)
		}
		var shared, sufLen, v uint64
		shared, off = uvarint(tim, off)
		sufLen, off = uvarint(tim, off)
		term := make([]byte, 0, int(shared+sufLen))
		term = append(term, last[:shared]...)
		term = append(term, tim[off:off+int(sufLen)]...)
		off += int(sufLen)
		last = term
		var ti termInfo
		v, off = uvarint(tim, off)
		ti.df = uint32(v)
		ti.totalTF, off = uvarint(tim, off)
		ti.docOff, off = uvarint(tim, off)
		ti.posOff, off = uvarint(tim, off)
		v, off = uvarint(tim, off)
		ti.nFront = uint32(v)
		ti.frontOff = uint32(len(s.frontier))
		for j := uint64(0); j < v; j++ {
			var tf, dl uint64
			tf, off = uvarint(tim, off)
			dl, off = uvarint(tim, off)
			s.frontier = append(s.frontier, TFDL{uint32(tf), uint32(dl)})
		}
		s.terms[f] = append(s.terms[f], string(term))
		s.infos[f] = append(s.infos[f], ti)
	}
	if off != len(tim)-8 {
		return fmt.Errorf("%w: %s.tim: trailing bytes", ErrCorrupt, s.name)
	}
	return nil
}

// lookup returns the term info for (f, term).
func (s *segment) lookup(f Field, term string) (*termInfo, bool) {
	ts := s.terms[f]
	i := sort.SearchStrings(ts, term)
	if i < len(ts) && ts[i] == term {
		return &s.infos[f][i], true
	}
	return nil, false
}

func (s *segment) frontierOf(ti *termInfo) []TFDL {
	return s.frontier[ti.frontOff : ti.frontOff+ti.nFront]
}

// storedRecord returns the raw stored record of doc.
func (s *segment) storedRecord(doc int) []byte {
	start := binary.LittleEndian.Uint64(s.stoOffsets[doc*8:])
	end := uint64(len(s.sto))
	if doc+1 < s.maxDoc {
		end = binary.LittleEndian.Uint64(s.stoOffsets[(doc+1)*8:])
	}
	return s.sto[start:end]
}

func (s *segment) document(doc int) Document {
	rec := s.storedRecord(doc)
	var vals [3]string
	off := 0
	for i := range vals {
		var l uint64
		l, off = uvarint(rec, off)
		vals[i] = string(rec[off : off+int(l)])
		off += int(l)
	}
	return Document{ID: vals[0], Title: vals[1], Text: vals[2]}
}

// id returns the external ID of doc without decoding the other fields.
func (s *segment) id(doc int) string {
	rec := s.storedRecord(doc)
	l, off := uvarint(rec, 0)
	return string(rec[off : off+int(l)])
}

func (s *segment) postings(ti *termInfo) *Postings {
	p := &Postings{data: s.doc, posData: s.pos, df: int(ti.df), blk: -1, doc: -1}
	nb := (int(ti.df) + blockSize - 1) / blockSize
	if nb <= len(p.skipBuf) {
		p.skips = p.skipBuf[:nb]
	} else {
		p.skips = make([]skipEntry, nb)
	}
	off := int(ti.docOff)
	posOff := int(ti.posOff)
	for i := range p.skips {
		var last, dl, pl, ni uint64
		last, off = uvarint(s.doc, off)
		dl, off = uvarint(s.doc, off)
		pl, off = uvarint(s.doc, off)
		ni, off = uvarint(s.doc, off)
		p.skips[i] = skipEntry{lastDoc: int32(last), docOff: int(dl), posOff: posOff, impOff: off, nImp: int32(ni)}
		for k := uint64(0); k < 2*ni; k++ { // skip the (tf, dl) pairs
			for s.doc[off] >= 0x80 {
				off++
			}
			off++
		}
		posOff += int(pl)
	}
	// convert block lengths to absolute offsets
	for i := range p.skips {
		l := p.skips[i].docOff
		p.skips[i].docOff = off
		off += l
	}
	return p
}

func (s *segment) bytesOnDisk() int64 {
	var n int64
	for _, v := range s.sizeBytes {
		n += v
	}
	return n
}

// NoMoreDocs is the doc ID returned by an exhausted iterator.
const NoMoreDocs = math.MaxInt32

type skipEntry struct {
	lastDoc int32
	nImp    int32 // number of (tf, dl) pairs in the block's frontier
	docOff  int
	posOff  int
	impOff  int // offset of the block frontier in the .doc file
}

// Postings iterates over the postings list of one term in one segment.
// Blocks of 128 postings are decoded on demand; Advance uses the skip table
// to jump over blocks without decoding them.
type Postings struct {
	data, posData []byte
	df            int
	skips         []skipEntry
	skipBuf       [2]skipEntry

	blk  int // index of the decoded block, -1 before the first
	docs [blockSize]int32
	tfs  [blockSize]uint32
	n, i int
	doc  int32

	posIdx int // index in block whose positions start at posOff
	posOff int

	// Decoded counts postings decoded from disk format (for profiling).
	Decoded int
}

// DocFreq returns the number of postings, including deleted docs.
func (p *Postings) DocFreq() int { return p.df }

// Doc returns the current doc, -1 before Next, NoMoreDocs at the end.
func (p *Postings) Doc() int32 { return p.doc }

// TF returns the term frequency in the current doc.
func (p *Postings) TF() uint32 { return p.tfs[p.i] }

func (p *Postings) loadBlock(b int) {
	p.blk = b
	prev := int32(0)
	if b > 0 {
		prev = p.skips[b-1].lastDoc
	}
	n := p.df - b*blockSize
	if n > blockSize {
		n = blockSize
	}
	off := p.skips[b].docOff
	data := p.data
	for k := 0; k < n; k++ {
		var d, tf uint64
		d, off = uvarint(data, off)
		tf, off = uvarint(data, off)
		prev += int32(d)
		p.docs[k] = prev
		p.tfs[k] = uint32(tf)
	}
	p.n = n
	p.i = 0
	p.posIdx = 0
	p.posOff = p.skips[b].posOff
	p.Decoded += n
}

// Next moves to the next doc and returns it.
func (p *Postings) Next() int32 {
	p.i++
	if p.i < p.n {
		p.doc = p.docs[p.i]
		return p.doc
	}
	if p.blk+1 < len(p.skips) {
		p.loadBlock(p.blk + 1)
		p.doc = p.docs[0]
		return p.doc
	}
	p.i = p.n
	p.doc = NoMoreDocs
	return p.doc
}

// Advance moves to the first doc >= target and returns it.
func (p *Postings) Advance(target int32) int32 {
	if p.doc >= target {
		return p.doc
	}
	if p.blk < 0 || target > p.skips[p.blk].lastDoc {
		// find the first block whose last doc is >= target
		lo, hi := p.blk+1, len(p.skips)
		for lo < hi {
			m := int(uint(lo+hi) >> 1)
			if p.skips[m].lastDoc < target {
				lo = m + 1
			} else {
				hi = m
			}
		}
		if lo == len(p.skips) {
			p.blk = len(p.skips) - 1
			p.i = p.n
			p.doc = NoMoreDocs
			return p.doc
		}
		p.loadBlock(lo)
	}
	for p.docs[p.i] < target {
		p.i++
	}
	p.doc = p.docs[p.i]
	return p.doc
}

// NumBlocks returns the number of postings blocks.
func (p *Postings) NumBlocks() int { return len(p.skips) }

// ShallowAdvance returns the index of the block that would hold target
// (the first block whose last doc is >= target), or -1 if there is none.
// Unlike Advance it decodes nothing; block-max WAND uses it to look at
// block bounds before deciding whether to decode.
func (p *Postings) ShallowAdvance(target int32) int {
	lo := p.blk
	if lo < 0 {
		lo = 0
	}
	hi := len(p.skips)
	for lo < hi {
		m := int(uint(lo+hi) >> 1)
		if p.skips[m].lastDoc < target {
			lo = m + 1
		} else {
			hi = m
		}
	}
	if lo == len(p.skips) {
		return -1
	}
	return lo
}

// BlockLastDoc returns the last doc of block b.
func (p *Postings) BlockLastDoc(b int) int32 { return p.skips[b].lastDoc }

// BlockImpacts appends the (tf, length) frontier of block b to dst.
func (p *Postings) BlockImpacts(b int, dst []TFDL) []TFDL {
	off := p.skips[b].impOff
	for k := int32(0); k < p.skips[b].nImp; k++ {
		var tf, dl uint64
		tf, off = uvarint(p.data, off)
		dl, off = uvarint(p.data, off)
		dst = append(dst, TFDL{uint32(tf), uint32(dl)})
	}
	return dst
}

// Positions appends the positions of the current doc to dst.
func (p *Postings) Positions(dst []uint32) []uint32 {
	if p.posIdx > p.i {
		p.posIdx = 0
		p.posOff = p.skips[p.blk].posOff
	}
	off := p.posOff
	for ; p.posIdx < p.i; p.posIdx++ {
		for k := uint32(0); k < p.tfs[p.posIdx]; k++ {
			for p.posData[off] >= 0x80 {
				off++
			}
			off++
		}
	}
	p.posOff = off
	prev := uint32(0)
	for k := uint32(0); k < p.tfs[p.i]; k++ {
		var d uint64
		d, off = uvarint(p.posData, off)
		prev += uint32(d)
		dst = append(dst, prev)
	}
	return dst
}

// readDelFile loads a deletion bitmap.
func readDelFile(dir, name string, gen uint64, maxDoc int) (bitset, error) {
	data, err := readFile(filepath.Join(dir, delFileName(name, gen)), magicDel)
	if err != nil {
		return nil, err
	}
	data = data[headerLen:]
	b := newBitset(maxDoc)
	if len(data) != len(b)*8 {
		return nil, fmt.Errorf("%w: %s: deletion bitmap size mismatch", ErrCorrupt, delFileName(name, gen))
	}
	for i := range b {
		b[i] = binary.LittleEndian.Uint64(data[i*8:])
	}
	return b, nil
}

func writeDelFile(dir, name string, gen uint64, b bitset) error {
	w, err := createFile(filepath.Join(dir, delFileName(name, gen)), magicDel)
	if err != nil {
		return err
	}
	for _, x := range b {
		w.u64(x)
	}
	if err := w.finish(); err != nil {
		os.Remove(w.path)
		return err
	}
	return nil
}
