// Command minisearch indexes JSONL files, serves indexes over HTTP and
// runs a sharding coordinator.
//
//	minisearch index -dir idx -input data/wiki.jsonl [-limit N] [-shards N -shard I]
//	minisearch serve -dir idx -addr 127.0.0.1:9200
//	minisearch coordinator -addr 127.0.0.1:9300 -shards http://127.0.0.1:9201,http://127.0.0.1:9202
//	minisearch search -dir idx -q 'query' [-size 10] [-op and] [-mode exhaustive]
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/MouryaReddy5/mini-search/cluster"
	"github.com/MouryaReddy5/mini-search/index"
	"github.com/MouryaReddy5/mini-search/internal/loader"
	"github.com/MouryaReddy5/mini-search/search"
	"github.com/MouryaReddy5/mini-search/server"
)

func usage() {
	fmt.Fprintln(os.Stderr, "usage: minisearch index|serve|coordinator|search [flags]")
	os.Exit(2)
}

func main() {
	log.SetFlags(0)
	if len(os.Args) < 2 {
		usage()
	}
	args := os.Args[2:]
	switch os.Args[1] {
	case "index":
		cmdIndex(args)
	case "serve":
		cmdServe(args)
	case "coordinator":
		cmdCoordinator(args)
	case "search":
		cmdSearch(args)
	default:
		usage()
	}
}

func paramFlags(fs *flag.FlagSet) *search.Params {
	p := search.DefaultParams()
	fs.Float64Var(&p.K1, "k1", p.K1, "BM25 k1")
	fs.Float64Var(&p.B, "b", p.B, "BM25 b")
	fs.Float64Var(&p.Boost[index.Title], "title-boost", p.Boost[index.Title], "title field boost")
	fs.Float64Var(&p.Boost[index.Body], "text-boost", p.Boost[index.Body], "text field boost")
	return &p
}

func cmdIndex(args []string) {
	fs := flag.NewFlagSet("index", flag.ExitOnError)
	dir := fs.String("dir", "", "index directory")
	input := fs.String("input", "", "JSONL file with id, title, text")
	limit := fs.Int("limit", 0, "index only the first N lines (0 = all)")
	shards := fs.Int("shards", 1, "total number of shards (for -shard)")
	shard := fs.Int("shard", 0, "index only docs routed to this shard")
	threads := fs.Int("threads", runtime.GOMAXPROCS(0), "indexing goroutines")
	merge := fs.Int("force-merge", 0, "force-merge to this many segments at the end (0 = no)")
	fs.Parse(args)
	if *dir == "" || *input == "" {
		log.Fatal("index: -dir and -input are required")
	}
	var keep func(string) bool
	if *shards > 1 {
		keep = func(id string) bool { return cluster.ShardFor(id, *shards) == *shard }
	}
	t0 := time.Now()
	docs, err := loader.ReadDocs(*input, *limit, keep)
	if err != nil {
		log.Fatal(err)
	}
	log.Printf("read %d docs (%.1f MB title+text) in %v", len(docs), float64(loader.RawBytes(docs))/1e6, time.Since(t0).Round(time.Millisecond))
	ix, err := index.Open(*dir, index.Options{IndexingThreads: *threads})
	if err != nil {
		log.Fatal(err)
	}
	t1 := time.Now()
	if err := loader.IndexAll(ix, docs, *threads); err != nil {
		log.Fatal(err)
	}
	if err := ix.Commit(); err != nil {
		log.Fatal(err)
	}
	el := time.Since(t1)
	log.Printf("indexed and committed in %v: %.0f docs/s, %.1f MB/s", el.Round(time.Millisecond),
		float64(len(docs))/el.Seconds(), float64(loader.RawBytes(docs))/1e6/el.Seconds())
	if *merge > 0 {
		t2 := time.Now()
		if err := ix.ForceMerge(*merge); err != nil {
			log.Fatal(err)
		}
		log.Printf("force-merged to %d segment(s) in %v", *merge, time.Since(t2).Round(time.Millisecond))
	}
	if err := ix.Close(); err != nil {
		log.Fatal(err)
	}
	ix, err = index.Open(*dir, index.Options{NoBackgroundMerges: true})
	if err != nil {
		log.Fatal(err)
	}
	st, _ := json.MarshalIndent(ix.Stats(), "", "  ")
	fmt.Println(string(st))
	ix.Close()
}

func serveUntilSignal(addr string, h http.Handler, onStop func()) {
	srv := &http.Server{Addr: addr, Handler: h, ReadHeaderTimeout: 10 * time.Second}
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
	go func() {
		<-sig
		srv.Close()
	}()
	log.Printf("listening on %s", addr)
	if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		log.Fatal(err)
	}
	if onStop != nil {
		onStop()
	}
}

func cmdServe(args []string) {
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	dir := fs.String("dir", "", "index directory")
	addr := fs.String("addr", "127.0.0.1:9200", "listen address")
	refresh := fs.Duration("refresh", time.Second, "refresh interval")
	commit := fs.Duration("commit", 30*time.Second, "commit interval")
	params := paramFlags(fs)
	fs.Parse(args)
	if *dir == "" {
		log.Fatal("serve: -dir is required")
	}
	ix, err := index.Open(*dir, index.Options{})
	if err != nil {
		log.Fatal(err)
	}
	node := server.NewNode(ix, *params)
	stop := make(chan struct{})
	go node.AutoRefresh(*refresh, *commit, stop)
	serveUntilSignal(*addr, node, func() {
		close(stop)
		if err := ix.Close(); err != nil {
			log.Printf("close: %v", err)
		}
	})
}

func cmdCoordinator(args []string) {
	fs := flag.NewFlagSet("coordinator", flag.ExitOnError)
	addr := fs.String("addr", "127.0.0.1:9300", "listen address")
	shards := fs.String("shards", "", "comma-separated shard base URLs, in shard order")
	params := paramFlags(fs)
	fs.Parse(args)
	if *shards == "" {
		log.Fatal("coordinator: -shards is required")
	}
	serveUntilSignal(*addr, cluster.New(strings.Split(*shards, ","), *params), nil)
}

func cmdSearch(args []string) {
	fs := flag.NewFlagSet("search", flag.ExitOnError)
	dir := fs.String("dir", "", "index directory")
	q := fs.String("q", "", "query")
	size := fs.Int("size", 10, "number of hits")
	op := fs.String("op", "or", "default operator: or|and")
	mode := fs.String("mode", "auto", "auto|exhaustive|wand")
	params := paramFlags(fs)
	fs.Parse(args)
	ix, err := index.Open(*dir, index.Options{NoBackgroundMerges: true})
	if err != nil {
		log.Fatal(err)
	}
	defer ix.Close()
	snap := ix.Snapshot()
	t0 := time.Now()
	res, err := search.Search(snap, snap, *params, search.Request{Query: *q, Size: *size, DefaultAnd: *op == "and", Mode: search.Mode(*mode)})
	if err != nil {
		log.Fatal(err)
	}
	took := time.Since(t0)
	fmt.Printf("%d hits (%s) in %v, strategy %s, decoded %d of %d postings, scored %d docs\n",
		res.Total, res.TotalRelation, took.Round(time.Microsecond), res.Profile.Strategy,
		res.Profile.PostingsDecoded, res.Profile.PostingsTotal, res.Profile.DocsScored)
	for i, h := range res.Hits {
		fmt.Printf("%2d. %.4f  %-10s %s\n", i+1, h.Score, h.ID, h.Title)
	}
}
