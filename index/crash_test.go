package index

import (
	"bufio"
	"fmt"
	"math/rand"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"
)

const crashBatch = 50

// crashBatchDocs is the deterministic content of batch b: docs
// b*50 .. b*50+49, and the deletion of doc (b-1)*50.
func crashBatchDocs(b int) []Document {
	r := rand.New(rand.NewSource(int64(b)))
	out := make([]Document, crashBatch)
	for i := range out {
		out[i] = randomDoc(r, strconv.Itoa(b*crashBatch+i))
	}
	return out
}

func crashExpected(batches int) map[string]Document {
	docs := map[string]Document{}
	for b := 0; b < batches; b++ {
		for _, d := range crashBatchDocs(b) {
			docs[d.ID] = d
		}
		if b > 0 {
			delete(docs, strconv.Itoa((b-1)*crashBatch))
		}
	}
	return docs
}

// TestKillDuringIndexing runs a child process that indexes and commits in
// a loop (with background merges) and SIGKILLs it at a random moment. The
// reopened index must equal exactly the state after some whole number of
// commits, and at least the last commit the child reported.
func TestKillDuringIndexing(t *testing.T) {
	if os.Getenv("MINISEARCH_CRASH_CHILD") == "1" {
		crashChild(os.Getenv("MINISEARCH_CRASH_DIR"))
		return
	}
	if testing.Short() {
		t.Skip("spawns processes")
	}
	dir := t.TempDir()
	r := rand.New(rand.NewSource(time.Now().UnixNano()))
	for trial := 0; trial < 4; trial++ {
		cmd := exec.Command(os.Args[0], "-test.run=^TestKillDuringIndexing$")
		cmd.Env = append(os.Environ(), "MINISEARCH_CRASH_CHILD=1", "MINISEARCH_CRASH_DIR="+dir)
		out, err := cmd.StdoutPipe()
		if err != nil {
			t.Fatal(err)
		}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		reported := make(chan int, 1000)
		go func() {
			sc := bufio.NewScanner(out)
			for sc.Scan() {
				if n, ok := strings.CutPrefix(sc.Text(), "committed "); ok {
					v, _ := strconv.Atoi(n)
					reported <- v
				}
			}
			close(reported)
		}()
		time.Sleep(time.Duration(150+r.Intn(400)) * time.Millisecond)
		cmd.Process.Kill()
		cmd.Wait()
		last := -1
		for v := range reported {
			last = v
		}
		ix, err := Open(dir, Options{NoBackgroundMerges: true})
		if err != nil {
			t.Fatalf("trial %d: reopen after kill: %v", trial, err)
		}
		batches := committedBatches(ix)
		if batches < last {
			t.Fatalf("trial %d: child reported %d committed batches, index has %d", trial, last, batches)
		}
		checkIndex(t, ix.Snapshot(), crashExpected(batches))
		t.Logf("trial %d: killed after %d reported commits; index holds %d batches in %d segments", trial, last, batches, len(ix.Snapshot().Segments))
		ix.stopMerger() // close without committing anything new
	}
}

// committedBatches infers the number of committed batches from the largest
// doc ID (the last doc of a batch is never deleted).
func committedBatches(ix *Index) int {
	max := -1
	ix.mu.Lock()
	for id := range ix.ids {
		if v, _ := strconv.Atoi(id); v > max {
			max = v
		}
	}
	ix.mu.Unlock()
	return (max + 1) / crashBatch
}

func crashChild(dir string) {
	ix, err := Open(dir, Options{RAMBufferBytes: 32 << 10, IndexingThreads: 2, MergeFactor: 3, MinMergeDocs: 20})
	if err != nil {
		fmt.Println("open error:", err)
		os.Exit(1)
	}
	for b := committedBatches(ix); ; b++ {
		for _, d := range crashBatchDocs(b) {
			if err := ix.Add(d); err != nil {
				os.Exit(1)
			}
		}
		if b > 0 {
			ix.Delete(strconv.Itoa((b - 1) * crashBatch))
		}
		if err := ix.Commit(); err != nil {
			os.Exit(1)
		}
		fmt.Printf("committed %d\n", b+1)
	}
}
