package index

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
)

// Options configures an Index. Zero values select the defaults.
type Options struct {
	// RAMBufferBytes is the approximate memory budget for all in-memory
	// buffers together (default 256 MiB). Each buffer flushes a segment
	// when it reaches RAMBufferBytes/IndexingThreads.
	RAMBufferBytes int
	// IndexingThreads is the number of in-memory buffers, i.e. how many
	// goroutines can invert documents in parallel (default GOMAXPROCS).
	IndexingThreads int
	// MergeFactor is the number of same-tier segments merged at once
	// (default 10).
	MergeFactor int
	// MinMergeDocs is the size below which segments count as the
	// smallest tier (default 1000 live docs).
	MinMergeDocs int
	// MaxMergeDocs caps the size of a merged segment (0 = unlimited).
	MaxMergeDocs int
	// ExpungeDeletesPct rewrites a segment once more than this fraction
	// of its docs is deleted (default 0.25).
	ExpungeDeletesPct float64
	// NoBackgroundMerges disables the background merge goroutine.
	NoBackgroundMerges bool
}

func (o *Options) setDefaults() {
	if o.RAMBufferBytes <= 0 {
		o.RAMBufferBytes = 256 << 20
	}
	if o.IndexingThreads <= 0 {
		o.IndexingThreads = runtime.GOMAXPROCS(0)
	}
	if o.MergeFactor < 2 {
		o.MergeFactor = 10
	}
	if o.MinMergeDocs <= 0 {
		o.MinMergeDocs = 1000
	}
	if o.ExpungeDeletesPct <= 0 {
		o.ExpungeDeletesPct = 0.25
	}
}

// ErrClosed is returned by operations on a closed Index.
var ErrClosed = errors.New("index: closed")

// segState is the writer-side state of a segment.
type segState struct {
	seg      *segment
	del      bitset // nil until the first delete
	delCount int
	delGen   uint64 // deletion generation in the last commit (0 = none)
	delDirty bool   // deletions changed since the last commit
	view     *SegmentView
	merging  bool
}

func (st *segState) markDeleted(doc int32) {
	if st.del == nil {
		st.del = newBitset(st.seg.maxDoc)
	}
	if st.del.has(int(doc)) {
		return
	}
	st.del.set(int(doc))
	st.delCount++
	st.delDirty = true
	st.view = nil
}

// docRef locates the current version of a document: either in a segment
// or in an in-memory buffer.
type docRef struct {
	st  *segState
	buf *memBuffer
	doc int32
}

// Index is a segmented inverted index stored in one directory.
//
// Add, Delete and Get are safe for concurrent use. Changes become visible
// to Snapshot after Refresh, and durable after Commit.
type Index struct {
	dir  string
	opts Options

	bufs   chan *memBuffer // free in-memory buffers
	perBuf int

	refreshMu sync.Mutex // serializes Refresh/Commit/ForceMerge
	mergeMu   sync.Mutex // held while a merge runs

	mu         sync.Mutex
	segs       []*segState
	ids        map[string]docRef
	pending    map[string]bool // segment names being written
	commitGen  uint64
	nextSeg    uint64
	nextDelGen uint64
	merges     int
	err        error // sticky write failure
	closed     bool

	snap atomic.Pointer[Snapshot]

	closing   atomic.Bool
	mergeWake chan struct{}
	done      chan struct{}
	wg        sync.WaitGroup

	// testBeforeCommitRename, if set, runs after commit.tmp is fsynced
	// and before it is renamed; an error aborts the commit.
	testBeforeCommitRename func() error
}

// Open opens (or creates) the index in dir, loading the last commit point.
// Files not referenced by it (left over from a crash) are removed.
func Open(dir string, opts Options) (*Index, error) {
	opts.setDefaults()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	ix := &Index{
		dir:        dir,
		opts:       opts,
		bufs:       make(chan *memBuffer, opts.IndexingThreads),
		perBuf:     opts.RAMBufferBytes / opts.IndexingThreads,
		ids:        map[string]docRef{},
		pending:    map[string]bool{},
		nextSeg:    1,
		nextDelGen: 1,
		mergeWake:  make(chan struct{}, 1),
		done:       make(chan struct{}),
	}
	for i := 0; i < opts.IndexingThreads; i++ {
		ix.bufs <- newMemBuffer()
	}
	cp, ok, err := readCommit(dir)
	if err != nil {
		return nil, err
	}
	if ok {
		ix.commitGen, ix.nextSeg, ix.nextDelGen = cp.gen, cp.nextSeg, cp.nextDelGen
		for _, cs := range cp.segs {
			seg, err := openSegment(dir, cs.name)
			if err != nil {
				return nil, fmt.Errorf("open segment %s: %w", cs.name, err)
			}
			if uint64(seg.maxDoc) != cs.maxDoc {
				return nil, fmt.Errorf("%w: segment %s has %d docs, commit says %d", ErrCorrupt, cs.name, seg.maxDoc, cs.maxDoc)
			}
			st := &segState{seg: seg, delGen: cs.delGen}
			if cs.delGen > 0 {
				if st.del, err = readDelFile(dir, cs.name, cs.delGen, seg.maxDoc); err != nil {
					return nil, err
				}
				for d := 0; d < seg.maxDoc; d++ {
					if st.del.has(d) {
						st.delCount++
					}
				}
				if uint64(st.delCount) != cs.delCount {
					return nil, fmt.Errorf("%w: segment %s deletion count mismatch", ErrCorrupt, cs.name)
				}
			}
			ix.segs = append(ix.segs, st)
			for d := 0; d < seg.maxDoc; d++ {
				if st.del == nil || !st.del.has(d) {
					ix.ids[seg.id(d)] = docRef{st: st, doc: int32(d)}
				}
			}
		}
	}
	ix.mu.Lock()
	ix.cleanupLocked()
	ix.publishLocked()
	ix.mu.Unlock()
	if !opts.NoBackgroundMerges {
		ix.wg.Add(1)
		go ix.mergeLoop()
		ix.wakeMerger()
	}
	return ix, nil
}

// Dir returns the index directory.
func (ix *Index) Dir() string { return ix.dir }

// Snapshot returns the most recently refreshed view of the index.
func (ix *Index) Snapshot() *Snapshot { return ix.snap.Load() }

// Add indexes d, replacing any existing document with the same ID.
func (ix *Index) Add(d Document) error {
	if d.ID == "" {
		return errors.New("index: document id is empty")
	}
	b := <-ix.bufs
	defer func() { ix.bufs <- b }()
	doc := b.invert(&d) // outside the global lock: buffers invert in parallel

	ix.mu.Lock()
	b.docs = append(b.docs, d)
	if err := ix.writableLocked(); err != nil {
		b.deleted[doc] = struct{}{}
		ix.mu.Unlock()
		return err
	}
	if old, ok := ix.ids[d.ID]; ok {
		ix.deleteRefLocked(old)
	}
	ix.ids[d.ID] = docRef{buf: b, doc: doc}
	ix.mu.Unlock()

	if b.bytes >= ix.perBuf {
		return ix.flushBuffer(b)
	}
	return nil
}

// Delete removes the document with the given ID. It reports whether the
// document existed.
func (ix *Index) Delete(id string) (bool, error) {
	ix.mu.Lock()
	defer ix.mu.Unlock()
	if err := ix.writableLocked(); err != nil {
		return false, err
	}
	ref, ok := ix.ids[id]
	if !ok {
		return false, nil
	}
	ix.deleteRefLocked(ref)
	delete(ix.ids, id)
	return true, nil
}

// Get returns the current version of a document, including changes that
// are not yet refreshed.
func (ix *Index) Get(id string) (Document, bool) {
	ix.mu.Lock()
	defer ix.mu.Unlock()
	ref, ok := ix.ids[id]
	if !ok {
		return Document{}, false
	}
	if ref.buf != nil {
		return ref.buf.docs[ref.doc], true
	}
	return ref.st.seg.document(int(ref.doc)), true
}

func (ix *Index) writableLocked() error {
	if ix.closed {
		return ErrClosed
	}
	return ix.err
}

func (ix *Index) deleteRefLocked(ref docRef) {
	if ref.buf != nil {
		ref.buf.deleted[ref.doc] = struct{}{}
	} else {
		ref.st.markDeleted(ref.doc)
	}
}

func (ix *Index) newSegNameLocked() string {
	n := segName(ix.nextSeg)
	ix.nextSeg++
	ix.pending[n] = true
	return n
}

// flushBuffer writes b as a new segment. The caller owns b. The global lock
// is only held to snapshot and to install, not while writing.
func (ix *Index) flushBuffer(b *memBuffer) error {
	ix.mu.Lock()
	if b.n == 0 {
		ix.mu.Unlock()
		return nil
	}
	if err := ix.writableLocked(); err != nil {
		ix.mu.Unlock()
		return err
	}
	name := ix.newSegNameLocked()
	delSnap := maps.Clone(b.deleted)
	docs := b.docs
	ix.mu.Unlock()

	seg, docMap, err := writeBufferSegment(ix.dir, name, b, docs, delSnap)

	ix.mu.Lock()
	defer ix.mu.Unlock()
	delete(ix.pending, name)
	if err != nil {
		ix.err = fmt.Errorf("index: flush failed, index is read-only: %w", err)
		return ix.err
	}
	var st *segState
	if seg != nil {
		st = &segState{seg: seg}
		ix.segs = append(ix.segs, st)
		// deletes that arrived while the segment was being written
		for d := range b.deleted {
			if _, ok := delSnap[d]; !ok {
				st.markDeleted(docMap[d])
			}
		}
		for i := range docs {
			if ref, ok := ix.ids[docs[i].ID]; ok && ref.buf == b && ref.doc == int32(i) {
				ix.ids[docs[i].ID] = docRef{st: st, doc: docMap[i]}
			}
		}
		st.delDirty = st.del != nil
	}
	b.reset()
	ix.wakeMerger()
	return nil
}

// acquireAll takes every buffer, waiting for in-flight Adds to finish.
func (ix *Index) acquireAll() []*memBuffer {
	bufs := make([]*memBuffer, 0, ix.opts.IndexingThreads)
	for i := 0; i < ix.opts.IndexingThreads; i++ {
		bufs = append(bufs, <-ix.bufs)
	}
	return bufs
}

func (ix *Index) releaseAll(bufs []*memBuffer) {
	for _, b := range bufs {
		ix.bufs <- b
	}
}

// Refresh flushes all buffered documents to segments and publishes a new
// snapshot, making every acknowledged change searchable.
func (ix *Index) Refresh() error {
	ix.refreshMu.Lock()
	defer ix.refreshMu.Unlock()
	return ix.refreshLocked()
}

func (ix *Index) refreshLocked() error {
	bufs := ix.acquireAll()
	defer ix.releaseAll(bufs)
	// flush the buffers in parallel; each writes its own segment
	errs := make([]error, len(bufs))
	var wg sync.WaitGroup
	for i, b := range bufs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs[i] = ix.flushBuffer(b)
		}()
	}
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		return err
	}
	ix.mu.Lock()
	ix.publishLocked()
	ix.mu.Unlock()
	return nil
}

func (ix *Index) publishLocked() {
	views := make([]*SegmentView, len(ix.segs))
	for i, st := range ix.segs {
		if st.view == nil {
			st.view = newSegmentView(st.seg, st.del.clone(), st.delCount)
		}
		views[i] = st.view
	}
	ix.snap.Store(buildSnapshot(views))
}

// Commit refreshes and then makes the current state durable: deletion
// bitmaps that changed are written under a new generation, and a new commit
// point naming every live segment replaces the old one atomically.
func (ix *Index) Commit() error {
	ix.refreshMu.Lock()
	defer ix.refreshMu.Unlock()
	return ix.commit()
}

func (ix *Index) commit() error {
	if err := ix.refreshLocked(); err != nil {
		return err
	}
	ix.mu.Lock()
	defer ix.mu.Unlock()
	if ix.err != nil {
		return ix.err
	}
	newGens := map[*segState]uint64{}
	for _, st := range ix.segs {
		if st.delDirty && st.del != nil {
			gen := ix.nextDelGen
			ix.nextDelGen++
			if err := writeDelFile(ix.dir, st.seg.name, gen, st.del); err != nil {
				return err
			}
			newGens[st] = gen
		}
	}
	cp := commitPoint{gen: ix.commitGen + 1, nextSeg: ix.nextSeg, nextDelGen: ix.nextDelGen}
	for _, st := range ix.segs {
		gen := st.delGen
		if g, ok := newGens[st]; ok {
			gen = g
		}
		cp.segs = append(cp.segs, commitSeg{name: st.seg.name, maxDoc: uint64(st.seg.maxDoc), delGen: gen, delCount: uint64(st.delCount)})
	}
	if err := writeCommit(ix.dir, cp, ix.testBeforeCommitRename); err != nil {
		return err
	}
	ix.commitGen = cp.gen
	for _, st := range ix.segs {
		if g, ok := newGens[st]; ok {
			st.delGen = g
		}
		st.delDirty = false
	}
	ix.cleanupLocked()
	return nil
}

// cleanupLocked deletes index files that neither the last commit nor any
// live or in-progress segment needs.
func (ix *Index) cleanupLocked() {
	keep := map[string]bool{commitFile: true}
	live := map[string]bool{}
	for _, st := range ix.segs {
		live[st.seg.name] = true
		if st.delGen > 0 {
			keep[delFileName(st.seg.name, st.delGen)] = true
		}
	}
	entries, err := os.ReadDir(ix.dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		n := e.Name()
		if keep[n] {
			continue
		}
		if n == commitTmpFile {
			os.Remove(filepath.Join(ix.dir, n))
			continue
		}
		if !strings.HasPrefix(n, "seg_") {
			continue
		}
		rest := n[len("seg_"):]
		i := strings.IndexAny(rest, "._")
		if i < 0 {
			continue
		}
		base := n[:len("seg_")+i]
		if strings.HasSuffix(n, ".del") {
			os.Remove(filepath.Join(ix.dir, n)) // not the committed generation
			continue
		}
		if live[base] || ix.pending[base] {
			continue
		}
		os.Remove(filepath.Join(ix.dir, n))
	}
}

func (ix *Index) wakeMerger() {
	select {
	case ix.mergeWake <- struct{}{}:
	default:
	}
}

func (ix *Index) mergeLoop() {
	defer ix.wg.Done()
	for {
		select {
		case <-ix.done:
			return
		case <-ix.mergeWake:
		}
		for !ix.closing.Load() {
			ix.mergeMu.Lock()
			ix.mu.Lock()
			pick := ix.pickMergeLocked()
			ix.mu.Unlock()
			if pick == nil {
				ix.mergeMu.Unlock()
				break
			}
			err := ix.runMerge(pick)
			ix.mergeMu.Unlock()
			if err != nil {
				break
			}
		}
	}
}

func (ix *Index) pickMergeLocked() []*segState {
	if ix.err != nil {
		return nil
	}
	var cands []mergeCandidate
	for i, st := range ix.segs {
		if !st.merging {
			cands = append(cands, mergeCandidate{idx: i, live: st.seg.maxDoc - st.delCount, maxDoc: st.seg.maxDoc, delCount: st.delCount})
		}
	}
	idxs := findMerge(cands, ix.opts.MergeFactor, ix.opts.MinMergeDocs, ix.opts.MaxMergeDocs, ix.opts.ExpungeDeletesPct)
	if idxs == nil {
		return nil
	}
	out := make([]*segState, len(idxs))
	for i, k := range idxs {
		out[i] = ix.segs[k]
	}
	return out
}

// runMerge merges sts into one new segment. The caller holds mergeMu.
func (ix *Index) runMerge(sts []*segState) error {
	ix.mu.Lock()
	srcs := make([]*segment, len(sts))
	dels := make([]bitset, len(sts))
	for i, st := range sts {
		st.merging = true
		srcs[i] = st.seg
		dels[i] = st.del.clone()
	}
	name := ix.newSegNameLocked()
	ix.mu.Unlock()

	seg, docMaps, err := mergeSegments(ix.dir, name, srcs, dels, &ix.closing)

	ix.mu.Lock()
	defer ix.mu.Unlock()
	delete(ix.pending, name)
	for _, st := range sts {
		st.merging = false
	}
	if err != nil {
		if !errors.Is(err, errMergeAborted) {
			ix.err = fmt.Errorf("index: merge failed, index is read-only: %w", err)
		}
		return err
	}
	var merged *segState
	if seg != nil {
		merged = &segState{seg: seg}
		for i, st := range sts {
			// carry over deletes that happened while merging
			if st.del != nil {
				for d := 0; d < st.seg.maxDoc; d++ {
					if st.del.has(d) && (dels[i] == nil || !dels[i].has(d)) {
						merged.markDeleted(docMaps[i][d])
					}
				}
			}
			for d, nd := range docMaps[i] {
				if nd < 0 {
					continue
				}
				id := st.seg.id(d)
				if ref, ok := ix.ids[id]; ok && ref.st == st && ref.doc == int32(d) {
					ix.ids[id] = docRef{st: merged, doc: nd}
				}
			}
		}
		merged.delDirty = merged.del != nil
	}
	inMerge := map[*segState]bool{}
	for _, st := range sts {
		inMerge[st] = true
	}
	out := make([]*segState, 0, len(ix.segs))
	for _, st := range ix.segs {
		if inMerge[st] {
			if merged != nil {
				out = append(out, merged)
				merged = nil
			}
			continue
		}
		out = append(out, st)
	}
	ix.segs = out
	ix.merges++
	ix.publishLocked()
	return nil
}

// ForceMerge merges until at most maxSegments segments remain and no
// segment has deletions. It refreshes first.
func (ix *Index) ForceMerge(maxSegments int) error {
	if maxSegments < 1 {
		maxSegments = 1
	}
	ix.refreshMu.Lock()
	defer ix.refreshMu.Unlock()
	if err := ix.refreshLocked(); err != nil {
		return err
	}
	ix.mergeMu.Lock()
	defer ix.mergeMu.Unlock()
	for {
		ix.mu.Lock()
		var pick []*segState
		if len(ix.segs) > maxSegments {
			sorted := append([]*segState(nil), ix.segs...)
			sort.SliceStable(sorted, func(a, b int) bool {
				return sorted[a].seg.maxDoc-sorted[a].delCount < sorted[b].seg.maxDoc-sorted[b].delCount
			})
			pick = sorted[:len(ix.segs)-maxSegments+1]
			// keep index order so merged doc order is stable
			order := map[*segState]int{}
			for i, st := range ix.segs {
				order[st] = i
			}
			sort.Slice(pick, func(a, b int) bool { return order[pick[a]] < order[pick[b]] })
		} else {
			for _, st := range ix.segs {
				if st.delCount > 0 {
					pick = []*segState{st}
					break
				}
			}
		}
		ix.mu.Unlock()
		if pick == nil {
			return nil
		}
		if err := ix.runMerge(pick); err != nil {
			return err
		}
	}
}

// Stats describes the index.
type Stats struct {
	Docs          int              `json:"docs"`
	DeletedDocs   int              `json:"deleted_docs"`
	Segments      int              `json:"segments"`
	SegmentDocs   []int            `json:"segment_docs"`
	Merges        int              `json:"merges"`
	CommitGen     uint64           `json:"commit_generation"`
	BytesByType   map[string]int64 `json:"bytes_by_file_type"`
	TotalBytes    int64            `json:"total_bytes"`
	PendingWrites int              `json:"unrefreshed_docs"`
}

// Stats returns statistics about the committed and refreshed state.
func (ix *Index) Stats() Stats {
	ix.mu.Lock()
	defer ix.mu.Unlock()
	s := Stats{Segments: len(ix.segs), Merges: ix.merges, CommitGen: ix.commitGen, BytesByType: map[string]int64{}}
	for _, st := range ix.segs {
		s.Docs += st.seg.maxDoc - st.delCount
		s.DeletedDocs += st.delCount
		s.SegmentDocs = append(s.SegmentDocs, st.seg.maxDoc)
		for ext, n := range st.seg.sizeBytes {
			s.BytesByType[ext] += n
			s.TotalBytes += n
		}
	}
	for _, ref := range ix.ids {
		if ref.buf != nil {
			s.PendingWrites++
		}
	}
	return s
}

// WaitForMerges blocks until the background merger has nothing to do.
func (ix *Index) WaitForMerges() {
	for {
		ix.mergeMu.Lock()
		ix.mu.Lock()
		pick := ix.pickMergeLocked()
		ix.mu.Unlock()
		if pick == nil || ix.opts.NoBackgroundMerges {
			ix.mergeMu.Unlock()
			return
		}
		err := ix.runMerge(pick)
		ix.mergeMu.Unlock()
		if err != nil {
			return
		}
	}
}

// Close stops background merges (aborting one in progress), commits, and
// closes the index. Add/Delete must not be called concurrently with Close.
func (ix *Index) Close() error {
	ix.stopMerger()
	ix.refreshMu.Lock()
	defer ix.refreshMu.Unlock()
	err := ix.commit()
	ix.mu.Lock()
	ix.closed = true
	ix.mu.Unlock()
	return err
}

func (ix *Index) stopMerger() {
	ix.mu.Lock()
	if ix.closing.Load() {
		ix.mu.Unlock()
		return
	}
	ix.closing.Store(true)
	ix.mu.Unlock()
	close(ix.done)
	ix.wg.Wait()
}
