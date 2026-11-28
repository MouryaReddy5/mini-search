//go:build js && wasm

// Command wasm runs the search engine inside a web page. The page writes the
// index files into an in-memory file system (see web/memfs.js) before
// starting this program, so the index package runs unchanged.
//
// It exposes one JavaScript function:
//
//	miniSearch(query, size) -> JSON string
//
// which runs the query twice, once scoring every match and once with
// block-max WAND, and reports the hits, timings and work counters of both.
package main

import (
	"encoding/json"
	"syscall/js"
	"time"

	"github.com/MouryaReddy5/mini-search/index"
	"github.com/MouryaReddy5/mini-search/search"
)

type run struct {
	Micros float64        `json:"micros"`
	Result *search.Result `json:"result,omitempty"`
}

type reply struct {
	Error      string `json:"error,omitempty"`
	Docs       int    `json:"docs"`
	WAND       run    `json:"wand"`
	Exhaustive run    `json:"exhaustive"`
}

func main() {
	dir := "/index"
	if v := js.Global().Get("MINISEARCH_DIR"); v.Type() == js.TypeString {
		dir = v.String()
	}
	ix, err := index.Open(dir, index.Options{NoBackgroundMerges: true})
	if err != nil {
		js.Global().Set("miniSearchError", err.Error())
		return
	}
	params := search.DefaultParams()
	numDocs := ix.Snapshot().NumDocs()

	timed := func(req search.Request) (run, error) {
		snap := ix.Snapshot()
		// Repeat short queries so the timer has something to measure.
		const reps = 20
		var res *search.Result
		t0 := time.Now()
		for i := 0; i < reps; i++ {
			var err error
			if res, err = search.Search(snap, snap, params, req); err != nil {
				return run{}, err
			}
		}
		us := float64(time.Since(t0).Microseconds()) / reps
		return run{Micros: us, Result: res}, nil
	}

	fn := js.FuncOf(func(this js.Value, args []js.Value) any {
		out := reply{Docs: numDocs}
		if len(args) == 0 {
			out.Error = "no query"
		} else {
			size := 10
			if len(args) > 1 && args[1].Type() == js.TypeNumber {
				size = args[1].Int()
			}
			req := search.Request{Query: args[0].String(), Size: size, Mode: search.ModeWAND}
			var err error
			if out.WAND, err = timed(req); err == nil {
				req.Mode = search.ModeExhaustive
				out.Exhaustive, err = timed(req)
				if out.Exhaustive.Result != nil {
					// Keep the ids so the page can show both runs agree; drop the text.
					for i := range out.Exhaustive.Result.Hits {
						out.Exhaustive.Result.Hits[i].Snippet = ""
					}
				}
			}
			if err != nil {
				out.Error = err.Error()
			}
		}
		b, _ := json.Marshal(out)
		return string(b)
	})
	js.Global().Set("miniSearch", fn)
	js.Global().Set("miniSearchReady", true)
	select {}
}
