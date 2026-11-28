// Package loader reads JSONL corpora ({"id","title","text"} per line) and
// bulk-indexes them in parallel.
package loader

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"sync"

	"github.com/MouryaReddy5/mini-search/index"
)

// ReadDocs reads up to limit documents (0 = all) from a JSONL file.
// keep, if non-nil, filters documents (used to select one shard).
func ReadDocs(path string, limit int, keep func(id string) bool) ([]index.Document, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var docs []index.Document
	err = Stream(f, limit, func(d index.Document) error {
		if keep == nil || keep(d.ID) {
			docs = append(docs, d)
		}
		return nil
	})
	return docs, err
}

// Stream decodes up to limit lines (0 = all) of r and calls fn for each
// document, in order.
func Stream(r io.Reader, limit int, fn func(index.Document) error) error {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 1<<20), 256<<20)
	n := 0
	for sc.Scan() {
		if limit > 0 && n >= limit {
			break
		}
		var d index.Document
		if err := json.Unmarshal(sc.Bytes(), &d); err != nil {
			return fmt.Errorf("line %d: %w", n+1, err)
		}
		n++
		if err := fn(d); err != nil {
			return err
		}
	}
	return sc.Err()
}

// RawBytes is the size of the indexed text (title + text, UTF-8).
func RawBytes(docs []index.Document) int64 {
	var n int64
	for _, d := range docs {
		n += int64(len(d.Title) + len(d.Text))
	}
	return n
}

// IndexAll adds docs to ix using workers goroutines.
func IndexAll(ix *index.Index, docs []index.Document, workers int) error {
	ch := make(chan int, 1024)
	errs := make(chan error, workers)
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range ch {
				if err := ix.Add(docs[i]); err != nil {
					errs <- err
					return
				}
			}
		}()
	}
	for i := range docs {
		ch <- i
	}
	close(ch)
	wg.Wait()
	select {
	case err := <-errs:
		return err
	default:
		return nil
	}
}
