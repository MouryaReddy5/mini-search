package index

import (
	"errors"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MouryaReddy5/mini-search/analysis"
)

// randomDoc makes a document over a small vocabulary so that terms repeat
// across many docs (exercising multi-block postings and skips).
func randomDoc(r *rand.Rand, id string) Document {
	words := func(n int) string {
		var sb strings.Builder
		for i := 0; i < n; i++ {
			if i > 0 {
				sb.WriteByte(' ')
			}
			// Zipf-ish: low numbers are common
			k := int(r.ExpFloat64() * 40)
			if r.Intn(10) == 0 {
				sb.WriteString("the ") // stopword: consumes a position
			}
			fmt.Fprintf(&sb, "w%d", k)
		}
		return sb.String()
	}
	return Document{ID: id, Title: words(1 + r.Intn(4)), Text: words(r.Intn(60))}
}

// logical is the oracle: field -> term -> id -> positions.
type logical map[Field]map[string]map[string][]uint32

func expectedLogical(docs map[string]Document) logical {
	out := logical{}
	for f := Field(0); f < NumFields; f++ {
		out[f] = map[string]map[string][]uint32{}
	}
	for id, d := range docs {
		for f, text := range []string{d.Title, d.Text} {
			for _, t := range analysis.Analyze(text) {
				m := out[Field(f)][t.Term]
				if m == nil {
					m = map[string][]uint32{}
					out[Field(f)][t.Term] = m
				}
				m[id] = append(m[id], uint32(t.Pos))
			}
		}
	}
	return out
}

// snapshotLogical reads every live posting back out of a snapshot.
func snapshotLogical(t *testing.T, s *Snapshot) logical {
	t.Helper()
	out := logical{}
	for f := Field(0); f < NumFields; f++ {
		out[f] = map[string]map[string][]uint32{}
	}
	for _, v := range s.Segments {
		for f := Field(0); f < NumFields; f++ {
			for _, term := range v.seg.terms[f] {
				p, _ := v.Postings(f, term)
				prev := int32(-1)
				for d := p.Next(); d != NoMoreDocs; d = p.Next() {
					if d <= prev {
						t.Fatalf("postings not increasing: %d after %d", d, prev)
					}
					prev = d
					if v.IsDeleted(d) {
						continue
					}
					pos := p.Positions(nil)
					if uint32(len(pos)) != p.TF() {
						t.Fatalf("tf %d but %d positions", p.TF(), len(pos))
					}
					m := out[f][term]
					if m == nil {
						m = map[string][]uint32{}
						out[f][term] = m
					}
					id := v.ID(d)
					if _, dup := m[id]; dup {
						t.Fatalf("id %s live twice for term %s", id, term)
					}
					m[id] = pos
				}
			}
		}
	}
	return out
}

func checkIndex(t *testing.T, s *Snapshot, docs map[string]Document) {
	t.Helper()
	want := expectedLogical(docs)
	got := snapshotLogical(t, s)
	if !reflect.DeepEqual(got, want) {
		for f := Field(0); f < NumFields; f++ {
			for term, m := range want[f] {
				if !reflect.DeepEqual(got[f][term], m) {
					t.Fatalf("field %d term %q:\n got %v\nwant %v", f, term, got[f][term], m)
				}
			}
			for term := range got[f] {
				if _, ok := want[f][term]; !ok {
					t.Fatalf("unexpected term %q in field %d", term, f)
				}
			}
		}
		t.Fatal("logical index mismatch")
	}
	if s.NumDocs() != len(docs) {
		t.Fatalf("NumDocs = %d, want %d", s.NumDocs(), len(docs))
	}
	var sumLen [NumFields]uint64
	for _, d := range docs {
		sumLen[0] += uint64(len(analysis.Analyze(d.Title)))
		sumLen[1] += uint64(len(analysis.Analyze(d.Text)))
	}
	for f := Field(0); f < NumFields; f++ {
		if s.SumFieldLen(f) != sumLen[f] {
			t.Fatalf("SumFieldLen(%d) = %d, want %d", f, s.SumFieldLen(f), sumLen[f])
		}
		for term, m := range want[f] {
			if df := s.DocFreq(f, term); df != len(m) {
				t.Fatalf("DocFreq(%d,%q) = %d, want %d", f, term, df, len(m))
			}
		}
	}
}

func smallOpts() Options {
	return Options{RAMBufferBytes: 64 << 10, IndexingThreads: 2, MergeFactor: 3, MinMergeDocs: 50}
}

func TestRoundTripAndReopen(t *testing.T) {
	dir := t.TempDir()
	r := rand.New(rand.NewSource(1))
	ix, err := Open(dir, Options{NoBackgroundMerges: true, IndexingThreads: 1})
	if err != nil {
		t.Fatal(err)
	}
	docs := map[string]Document{}
	for i := 0; i < 700; i++ { // > 5 blocks of 128 for common terms
		d := randomDoc(r, fmt.Sprintf("d%d", i))
		docs[d.ID] = d
		if err := ix.Add(d); err != nil {
			t.Fatal(err)
		}
	}
	if err := ix.Commit(); err != nil {
		t.Fatal(err)
	}
	checkIndex(t, ix.Snapshot(), docs)
	if err := ix.Close(); err != nil {
		t.Fatal(err)
	}
	ix2, err := Open(dir, Options{NoBackgroundMerges: true})
	if err != nil {
		t.Fatal(err)
	}
	defer ix2.Close()
	checkIndex(t, ix2.Snapshot(), docs)
	got, ok := ix2.Get("d5")
	if !ok || got != docs["d5"] {
		t.Fatalf("Get(d5) = %v, %v", got, ok)
	}
}

func TestAdvanceMatchesLinearScan(t *testing.T) {
	dir := t.TempDir()
	r := rand.New(rand.NewSource(2))
	ix, err := Open(dir, Options{NoBackgroundMerges: true, IndexingThreads: 1})
	if err != nil {
		t.Fatal(err)
	}
	defer ix.Close()
	for i := 0; i < 2000; i++ {
		ix.Add(randomDoc(r, fmt.Sprint(i)))
	}
	ix.Refresh()
	v := ix.Snapshot().Segments[0]
	for _, term := range []string{"w0", "w1", "w5", "w30"} {
		p, _ := v.Postings(Body, term)
		var all []int32
		for d := p.Next(); d != NoMoreDocs; d = p.Next() {
			all = append(all, d)
		}
		for trial := 0; trial < 200; trial++ {
			p, _ := v.Postings(Body, term)
			cur := int32(-1)
			for {
				target := cur + 1 + int32(r.Intn(300))
				got := p.Advance(target)
				i := sort.Search(len(all), func(i int) bool { return all[i] >= target })
				want := int32(NoMoreDocs)
				if i < len(all) {
					want = all[i]
				}
				if got != want {
					t.Fatalf("term %s Advance(%d) = %d, want %d", term, target, got, want)
				}
				if got == NoMoreDocs {
					break
				}
				cur = got
				if r.Intn(3) == 0 { // mix in Next
					cur = p.Next()
					if cur == NoMoreDocs {
						break
					}
				}
			}
		}
	}
}

func TestDeletesUpdatesAndMerges(t *testing.T) {
	dir := t.TempDir()
	r := rand.New(rand.NewSource(3))
	ix, err := Open(dir, smallOpts())
	if err != nil {
		t.Fatal(err)
	}
	docs := map[string]Document{}
	for round := 0; round < 6; round++ {
		for i := 0; i < 300; i++ {
			id := fmt.Sprintf("d%d", r.Intn(1200))
			switch r.Intn(5) {
			case 0:
				if _, err := ix.Delete(id); err != nil {
					t.Fatal(err)
				}
				delete(docs, id)
			default:
				d := randomDoc(r, id)
				if err := ix.Add(d); err != nil {
					t.Fatal(err)
				}
				docs[id] = d
			}
		}
		if err := ix.Commit(); err != nil {
			t.Fatal(err)
		}
		checkIndex(t, ix.Snapshot(), docs)
	}
	ix.WaitForMerges()
	ix.Refresh()
	checkIndex(t, ix.Snapshot(), docs)
	if ix.Stats().Merges == 0 {
		t.Fatal("expected background merges to have run")
	}
	if err := ix.ForceMerge(1); err != nil {
		t.Fatal(err)
	}
	s := ix.Snapshot()
	if len(s.Segments) != 1 || s.Segments[0].HasDeletions() {
		t.Fatalf("after ForceMerge(1): %d segments, deletions=%v", len(s.Segments), s.Segments[0].HasDeletions())
	}
	checkIndex(t, s, docs)
	if err := ix.Close(); err != nil {
		t.Fatal(err)
	}
	ix2, err := Open(dir, smallOpts())
	if err != nil {
		t.Fatal(err)
	}
	defer ix2.Close()
	checkIndex(t, ix2.Snapshot(), docs)
	// only the files of the single live segment and the commit remain
	entries, _ := os.ReadDir(dir)
	if len(entries) != len(segExts)+1 {
		var names []string
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Fatalf("unexpected files left: %v", names)
	}
}

func TestCrashBeforeCommitRename(t *testing.T) {
	dir := t.TempDir()
	r := rand.New(rand.NewSource(4))
	ix, err := Open(dir, Options{NoBackgroundMerges: true, IndexingThreads: 1})
	if err != nil {
		t.Fatal(err)
	}
	committed := map[string]Document{}
	for i := 0; i < 200; i++ {
		d := randomDoc(r, fmt.Sprint(i))
		ix.Add(d)
		committed[d.ID] = d
	}
	if err := ix.Commit(); err != nil {
		t.Fatal(err)
	}
	// more changes: new docs, an update and a delete, then "crash" after
	// commit.tmp is fsynced but before it is renamed.
	for i := 200; i < 300; i++ {
		ix.Add(randomDoc(r, fmt.Sprint(i)))
	}
	ix.Add(randomDoc(r, "5"))
	ix.Delete("7")
	crash := errors.New("simulated crash")
	ix.testBeforeCommitRename = func() error { return crash }
	if err := ix.Commit(); !errors.Is(err, crash) {
		t.Fatalf("Commit err = %v, want simulated crash", err)
	}
	ix.stopMerger() // abandon without committing
	if _, err := os.Stat(filepath.Join(dir, commitTmpFile)); err != nil {
		t.Fatalf("expected a leftover commit.tmp: %v", err)
	}

	ix2, err := Open(dir, Options{NoBackgroundMerges: true})
	if err != nil {
		t.Fatal(err)
	}
	checkIndex(t, ix2.Snapshot(), committed)
	if _, err := os.Stat(filepath.Join(dir, commitTmpFile)); !os.IsNotExist(err) {
		t.Fatal("commit.tmp should be removed on open")
	}
	// orphaned segment files from the failed commit are gone
	entries, _ := os.ReadDir(dir)
	if len(entries) != len(segExts)+1 {
		t.Fatalf("expected one segment + commit, found %d files", len(entries))
	}
	ix2.Close()
}

func TestCorruptionDetected(t *testing.T) {
	dir := t.TempDir()
	ix, _ := Open(dir, Options{NoBackgroundMerges: true, IndexingThreads: 1})
	ix.Add(Document{ID: "a", Title: "hello", Text: "hello world"})
	if err := ix.Close(); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "seg_000001.doc")
	b, _ := os.ReadFile(path)
	b[headerLen] ^= 0xff
	os.WriteFile(path, b, 0o644)
	if _, err := Open(dir, Options{}); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("Open on corrupt segment: err = %v, want ErrCorrupt", err)
	}
}

func TestConcurrentWritersAndReaders(t *testing.T) {
	dir := t.TempDir()
	ix, err := Open(dir, smallOpts())
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	docs := map[string]Document{}
	var wg sync.WaitGroup
	for w := 0; w < 4; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			r := rand.New(rand.NewSource(int64(w)))
			for i := 0; i < 400; i++ {
				// each writer owns its own ID range so the final state is known
				id := fmt.Sprintf("w%d-%d", w, r.Intn(150))
				if r.Intn(4) == 0 {
					ix.Delete(id)
					mu.Lock()
					delete(docs, id)
					mu.Unlock()
				} else {
					d := randomDoc(r, id)
					if err := ix.Add(d); err != nil {
						t.Error(err)
						return
					}
					mu.Lock()
					docs[id] = d
					mu.Unlock()
				}
			}
		}(w)
	}
	stop := make(chan struct{})
	var rg sync.WaitGroup
	rg.Add(1)
	go func() { // concurrent refresh + reads
		defer rg.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			time.Sleep(5 * time.Millisecond) // a refresh fsyncs a segment; don't spin
			ix.Refresh()
			s := ix.Snapshot()
			n := 0
			for _, v := range s.Segments {
				n += v.LiveDocs()
				s.DocFreq(Body, "w1")
			}
			if n != s.NumDocs() {
				t.Error("snapshot doc count inconsistent")
			}
		}
	}()
	wg.Wait()
	close(stop)
	rg.Wait()
	ix.Commit()
	ix.WaitForMerges()
	ix.Refresh()
	checkIndex(t, ix.Snapshot(), docs)
	ix.Close()
}

func TestMergePolicy(t *testing.T) {
	c := func(idx, live int) mergeCandidate { return mergeCandidate{idx: idx, live: live, maxDoc: live} }
	// three tiny segments with factor 3 -> merge them
	got := findMerge([]mergeCandidate{c(0, 10), c(1, 5000), c(2, 20), c(3, 30)}, 3, 100, 0, 0.25)
	if !reflect.DeepEqual(got, []int{0, 2, 3}) {
		t.Fatalf("got %v", got)
	}
	// different tiers, nothing to do
	if got := findMerge([]mergeCandidate{c(0, 10), c(1, 5000), c(2, 20)}, 3, 100, 0, 0.25); got != nil {
		t.Fatalf("got %v, want nil", got)
	}
	// heavy deletions -> singleton expunge
	got = findMerge([]mergeCandidate{{idx: 0, live: 50, maxDoc: 100, delCount: 50}}, 3, 100, 0, 0.25)
	if !reflect.DeepEqual(got, []int{0}) {
		t.Fatalf("got %v", got)
	}
}

// Each block's stored impacts must be exactly the Pareto frontier of the
// block's (tf, length) pairs: every posting is dominated by some impact and
// every impact is a real posting.
func TestBlockImpacts(t *testing.T) {
	r := rand.New(rand.NewSource(8))
	ix, err := Open(t.TempDir(), Options{NoBackgroundMerges: true, IndexingThreads: 1})
	if err != nil {
		t.Fatal(err)
	}
	defer ix.Close()
	for i := 0; i < 1500; i++ {
		ix.Add(randomDoc(r, fmt.Sprint(i)))
	}
	ix.Refresh()
	v := ix.Snapshot().Segments[0]
	for f := Field(0); f < NumFields; f++ {
		for _, term := range v.seg.terms[f] {
			p, termFront := v.Postings(f, term)
			var all []TFDL
			for b := 0; b < p.NumBlocks(); b++ {
				imp := p.BlockImpacts(b, nil)
				var pairs []TFDL
				for i := 0; i < blockSize; i++ {
					d := p.Next()
					if d == NoMoreDocs {
						break
					}
					pairs = append(pairs, TFDL{p.TF(), v.Lens()[int(d)*NumFields+int(f)]})
					if d == p.BlockLastDoc(b) {
						break
					}
				}
				all = append(all, pairs...)
				checkFrontier(t, imp, pairs)
			}
			checkFrontier(t, termFront, all)
		}
	}
}

func checkFrontier(t *testing.T, front, pairs []TFDL) {
	t.Helper()
	present := map[TFDL]bool{}
	for _, p := range pairs {
		present[p] = true
	}
	for _, q := range front {
		if !present[q] {
			t.Fatalf("frontier point %v is not a posting", q)
		}
	}
	for _, p := range pairs {
		dominated := false
		for _, q := range front {
			if q.TF >= p.TF && q.DL <= p.DL {
				dominated = true
			}
		}
		if !dominated {
			t.Fatalf("posting %v not dominated by frontier %v", p, front)
		}
	}
}
