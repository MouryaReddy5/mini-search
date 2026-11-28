package server

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/MouryaReddy5/mini-search/index"
	"github.com/MouryaReddy5/mini-search/search"
)

func do(t *testing.T, method, url, body string) (int, map[string]any) {
	t.Helper()
	req, _ := http.NewRequest(method, url, strings.NewReader(body))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	var m map[string]any
	if err := json.Unmarshal(data, &m); err != nil {
		t.Fatalf("%s %s: bad JSON %q", method, url, data)
	}
	return resp.StatusCode, m
}

func hitIDs(m map[string]any) []string {
	var out []string
	for _, h := range m["hits"].([]any) {
		out = append(out, h.(map[string]any)["id"].(string))
	}
	return out
}

func TestRESTAPI(t *testing.T) {
	dir := t.TempDir()
	ix, err := index.Open(dir, index.Options{IndexingThreads: 2})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(NewNode(ix, search.DefaultParams()))
	defer srv.Close()
	u := srv.URL

	if c, _ := do(t, "PUT", u+"/docs/1", `{"title":"Go (programming language)","text":"Go is a statically typed, compiled language designed at Google."}`); c != 200 {
		t.Fatalf("PUT status %d", c)
	}
	bulk := `{"id":"2","title":"Rust","text":"Rust is a systems programming language."}
{"id":"3","title":"Python","text":"Python is a dynamically typed programming language."}
`
	if c, m := do(t, "POST", u+"/_bulk?refresh=true", bulk); c != 200 || m["indexed"].(float64) != 2 {
		t.Fatalf("bulk: %d %v", c, m)
	}
	c, m := do(t, "GET", u+"/_search?q=programming+language&size=10", "")
	if c != 200 || m["total"].(float64) != 3 {
		t.Fatalf("search: %d %v", c, m)
	}
	_, m = do(t, "GET", u+"/_search?q=typed+language&op=and", "")
	if ids := hitIDs(m); len(ids) != 2 {
		t.Fatalf("AND search: %v", ids)
	}
	_, m = do(t, "POST", u+"/_search", `{"q":"\"systems programming\"","size":5}`)
	if ids := hitIDs(m); len(ids) != 1 || ids[0] != "2" {
		t.Fatalf("phrase search: %v", ids)
	}
	// size/from paging
	_, all := do(t, "GET", u+"/_search?q=language&size=3", "")
	_, page := do(t, "GET", u+"/_search?q=language&size=1&from=1", "")
	if hitIDs(page)[0] != hitIDs(all)[1] {
		t.Fatalf("paging: %v vs %v", hitIDs(page), hitIDs(all))
	}
	// update changes the document; delete removes it
	do(t, "PUT", u+"/docs/3?refresh=true", `{"title":"Python","text":"A snake."}`)
	_, m = do(t, "GET", u+"/_search?q=programming", "")
	if len(hitIDs(m)) != 2 {
		t.Fatalf("after update: %v", hitIDs(m))
	}
	if c, m := do(t, "GET", u+"/docs/3", ""); c != 200 || m["doc"].(map[string]any)["text"] != "A snake." {
		t.Fatalf("get: %d %v", c, m)
	}
	if c, _ := do(t, "DELETE", u+"/docs/2?refresh=true", ""); c != 200 {
		t.Fatalf("delete status %d", c)
	}
	if c, _ := do(t, "DELETE", u+"/docs/2", ""); c != 404 {
		t.Fatalf("second delete status %d", c)
	}
	_, m = do(t, "GET", u+"/_search?q=rust", "")
	if len(hitIDs(m)) != 0 {
		t.Fatalf("deleted doc returned: %v", hitIDs(m))
	}
	if c, _ := do(t, "POST", u+"/_flush", ""); c != 200 {
		t.Fatal("flush failed")
	}
	_, m = do(t, "GET", u+"/_stats", "")
	if m["docs"].(float64) != 2 {
		t.Fatalf("stats: %v", m)
	}
	if c, _ := do(t, "GET", u+"/_search?q=%22unterminated", ""); c != 400 {
		t.Fatalf("bad query status %d", c)
	}
	if c, _ := do(t, "GET", u+"/_search?q=x&mode=bogus", ""); c != 400 {
		t.Fatalf("bad mode status %d", c)
	}
	srv.Close()
	if err := ix.Close(); err != nil {
		t.Fatal(err)
	}
	// committed state survives a reopen
	ix2, err := index.Open(dir, index.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer ix2.Close()
	if n := ix2.Snapshot().NumDocs(); n != 2 {
		t.Fatalf("reopened docs = %d", n)
	}
}
