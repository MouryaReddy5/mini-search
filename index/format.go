// Package index implements a segmented inverted index on local disk.
//
// Documents are analyzed into an in-memory buffer; full buffers are written
// out as immutable segments. A commit point file ("commit") names the
// segments (and their deletion generations) that make up the durable index.
// See the README for the byte-level file formats.
package index

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"hash"
	"hash/crc32"
	"os"
	"path/filepath"
)

// Field identifies one of the two indexed text fields.
type Field uint8

const (
	Title Field = 0
	Body  Field = 1
	// NumFields is the number of indexed fields.
	NumFields = 2
)

// FieldNames maps a Field to its name in queries and JSON.
var FieldNames = [NumFields]string{"title", "text"}

// ParseField returns the field with the given name.
func ParseField(name string) (Field, bool) {
	for i, n := range FieldNames {
		if n == name {
			return Field(i), true
		}
	}
	return 0, false
}

// Document is the unit of indexing.
type Document struct {
	ID    string `json:"id"`
	Title string `json:"title"`
	Text  string `json:"text"`
}

// blockSize is the number of postings per block; the skip table has one
// entry per block.
const blockSize = 128

const (
	formatVersion = 1
	footerMagic   = 0x4d534654 // "MSFT"
	footerLen     = 8
	headerLen     = 8
)

// File magics, one per file kind.
var (
	magicTerms  = [4]byte{'M', 'S', 'T', 'I'}
	magicDocs   = [4]byte{'M', 'S', 'D', 'O'}
	magicPos    = [4]byte{'M', 'S', 'P', 'O'}
	magicLens   = [4]byte{'M', 'S', 'L', 'N'}
	magicStore  = [4]byte{'M', 'S', 'S', 'T'}
	magicDel    = [4]byte{'M', 'S', 'D', 'L'}
	magicCommit = [4]byte{'M', 'S', 'C', 'P'}
)

var crcTable = crc32.MakeTable(crc32.Castagnoli)

// ErrCorrupt is returned when a file fails its checksum or structure checks.
var ErrCorrupt = errors.New("index: corrupt file")

// fileWriter writes a file with a header and a checksum footer. Nothing is
// visible to a reader of the commit point until finish() has fsynced it and
// a later commit names it.
type fileWriter struct {
	path string
	f    *os.File
	bw   *bufio.Writer
	crc  hash.Hash32
	n    int64
	err  error
	tmp  [binary.MaxVarintLen64]byte
}

func createFile(path string, magic [4]byte) (*fileWriter, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		return nil, err
	}
	w := &fileWriter{path: path, f: f, bw: bufio.NewWriterSize(f, 1<<16), crc: crc32.New(crcTable)}
	w.Write(magic[:])
	w.u32(formatVersion)
	return w, nil
}

func (w *fileWriter) Write(p []byte) (int, error) {
	if w.err != nil {
		return 0, w.err
	}
	w.crc.Write(p)
	n, err := w.bw.Write(p)
	w.n += int64(n)
	w.err = err
	return n, err
}

func (w *fileWriter) uvarint(x uint64) {
	n := binary.PutUvarint(w.tmp[:], x)
	w.Write(w.tmp[:n])
}

func (w *fileWriter) u32(x uint32) {
	binary.LittleEndian.PutUint32(w.tmp[:4], x)
	w.Write(w.tmp[:4])
}

func (w *fileWriter) u64(x uint64) {
	binary.LittleEndian.PutUint64(w.tmp[:8], x)
	w.Write(w.tmp[:8])
}

// finish writes the footer, flushes, fsyncs and closes the file.
func (w *fileWriter) finish() error {
	if w.err == nil {
		var foot [footerLen]byte
		binary.LittleEndian.PutUint32(foot[0:4], footerMagic)
		binary.LittleEndian.PutUint32(foot[4:8], w.crc.Sum32())
		_, w.err = w.bw.Write(foot[:])
	}
	if w.err == nil {
		w.err = w.bw.Flush()
	}
	if w.err == nil {
		w.err = w.f.Sync()
	}
	if cerr := w.f.Close(); w.err == nil {
		w.err = cerr
	}
	return w.err
}

// abort closes and removes a partially written file.
func (w *fileWriter) abort() {
	w.f.Close()
	os.Remove(w.path)
}

// readFile reads a whole file and verifies its magic, version and checksum.
// It returns the file without the footer (header included, so that offsets
// recorded by fileWriter.n can be used directly).
func readFile(path string, magic [4]byte) ([]byte, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return checkFile(path, data, magic)
}

func checkFile(path string, data []byte, magic [4]byte) ([]byte, error) {
	if len(data) < headerLen+footerLen {
		return nil, fmt.Errorf("%w: %s: too short", ErrCorrupt, filepath.Base(path))
	}
	body := data[:len(data)-footerLen]
	foot := data[len(data)-footerLen:]
	if binary.LittleEndian.Uint32(foot[0:4]) != footerMagic {
		return nil, fmt.Errorf("%w: %s: bad footer", ErrCorrupt, filepath.Base(path))
	}
	if crc32.Checksum(body, crcTable) != binary.LittleEndian.Uint32(foot[4:8]) {
		return nil, fmt.Errorf("%w: %s: checksum mismatch", ErrCorrupt, filepath.Base(path))
	}
	if [4]byte(body[0:4]) != magic {
		return nil, fmt.Errorf("%w: %s: bad magic", ErrCorrupt, filepath.Base(path))
	}
	if v := binary.LittleEndian.Uint32(body[4:8]); v != formatVersion {
		return nil, fmt.Errorf("%w: %s: unsupported version %d", ErrCorrupt, filepath.Base(path), v)
	}
	return body, nil
}

// uvarint decodes a varint at b[off:]. Files are checksummed before use, so
// malformed input can only come from a bug; it panics rather than erroring.
func uvarint(b []byte, off int) (uint64, int) {
	var x uint64
	var s uint
	for {
		c := b[off]
		off++
		if c < 0x80 {
			return x | uint64(c)<<s, off
		}
		x |= uint64(c&0x7f) << s
		s += 7
	}
}

// syncDir fsyncs a directory so that renames and creates in it are durable.
func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	err = d.Sync()
	if cerr := d.Close(); err == nil {
		err = cerr
	}
	return err
}

// File name helpers. A segment "seg_000012" owns the files
// seg_000012.{tim,doc,pos,len,sto} and seg_000012_<gen>.del.
var segExts = []string{".tim", ".doc", ".pos", ".len", ".sto"}

func segFileName(name, ext string) string { return name + ext }

func delFileName(name string, gen uint64) string { return fmt.Sprintf("%s_%d.del", name, gen) }

func segName(n uint64) string { return fmt.Sprintf("seg_%06d", n) }

// bitset is a fixed-size set of doc IDs.
type bitset []uint64

func newBitset(n int) bitset { return make(bitset, (n+63)/64) }

func (b bitset) has(i int) bool { return b[i>>6]&(1<<(uint(i)&63)) != 0 }

func (b bitset) set(i int) { b[i>>6] |= 1 << (uint(i) & 63) }

func (b bitset) clone() bitset {
	if b == nil {
		return nil
	}
	c := make(bitset, len(b))
	copy(c, b)
	return c
}
