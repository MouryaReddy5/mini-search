package index

import (
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
)

const (
	commitFile    = "commit"
	commitTmpFile = "commit.tmp"
)

// commitPoint is the durable description of the index: the live segments
// and, for each, the generation of its deletion bitmap (0 = no deletions).
type commitPoint struct {
	gen        uint64
	nextSeg    uint64
	nextDelGen uint64
	segs       []commitSeg
}

type commitSeg struct {
	name     string
	maxDoc   uint64
	delGen   uint64
	delCount uint64
}

// writeCommit makes cp the current commit point atomically:
// write commit.tmp, fsync it, rename it over "commit", fsync the directory.
// A crash at any point leaves either the old or the new commit point.
func writeCommit(dir string, cp commitPoint, beforeRename func() error) error {
	tmp := filepath.Join(dir, commitTmpFile)
	os.Remove(tmp) // leftover from an earlier crash
	w, err := createFile(tmp, magicCommit)
	if err != nil {
		return err
	}
	w.u64(cp.gen)
	w.u64(cp.nextSeg)
	w.u64(cp.nextDelGen)
	w.u32(uint32(len(cp.segs)))
	for _, s := range cp.segs {
		w.uvarint(uint64(len(s.name)))
		w.Write([]byte(s.name))
		w.u64(s.maxDoc)
		w.u64(s.delGen)
		w.u64(s.delCount)
	}
	if err := w.finish(); err != nil {
		os.Remove(tmp)
		return err
	}
	if beforeRename != nil {
		if err := beforeRename(); err != nil {
			return err
		}
	}
	if err := os.Rename(tmp, filepath.Join(dir, commitFile)); err != nil {
		return err
	}
	return syncDir(dir)
}

// readCommit reads the current commit point. ok is false if there is none.
func readCommit(dir string) (cp commitPoint, ok bool, err error) {
	data, err := readFile(filepath.Join(dir, commitFile), magicCommit)
	if os.IsNotExist(err) {
		return cp, false, nil
	}
	if err != nil {
		return cp, false, err
	}
	b := data[headerLen:]
	if len(b) < 28 {
		return cp, false, fmt.Errorf("%w: commit: too short", ErrCorrupt)
	}
	cp.gen = binary.LittleEndian.Uint64(b[0:])
	cp.nextSeg = binary.LittleEndian.Uint64(b[8:])
	cp.nextDelGen = binary.LittleEndian.Uint64(b[16:])
	n := int(binary.LittleEndian.Uint32(b[24:]))
	off := 28
	for i := 0; i < n; i++ {
		var l uint64
		l, off = uvarint(b, off)
		s := commitSeg{name: string(b[off : off+int(l)])}
		off += int(l)
		s.maxDoc = binary.LittleEndian.Uint64(b[off:])
		s.delGen = binary.LittleEndian.Uint64(b[off+8:])
		s.delCount = binary.LittleEndian.Uint64(b[off+16:])
		off += 24
		cp.segs = append(cp.segs, s)
	}
	if off != len(b) {
		return cp, false, fmt.Errorf("%w: commit: trailing bytes", ErrCorrupt)
	}
	return cp, true, nil
}
