package search

import (
	"fmt"
	"math"
	"math/rand"
	"sort"
	"strings"
	"testing"

	"github.com/MouryaReddy5/mini-search/analysis"
	"github.com/MouryaReddy5/mini-search/index"
)

// ---- brute-force reference --------------------------------------------

type refDoc struct {
	id     string
	tokens [index.NumFields][]analysis.Token
}

type refIndex struct {
	docs   []refDoc
	params Params
}

func newRef(docs map[string]index.Document, p Params) *refIndex {
	r := &refIndex{params: p}
	for _, d := range docs {
		r.docs = append(r.docs, refDoc{id: d.ID, tokens: [index.NumFields][]analysis.Token{analysis.Analyze(d.Title), analysis.Analyze(d.Text)}})
	}
	return r
}

func (r *refIndex) df(f index.Field, term string) int {
	n := 0
	for _, d := range r.docs {
		for _, t := range d.tokens[f] {
			if t.Term == term {
				n++
				break
			}
		}
	}
	return n
}

func (r *refIndex) avgdl(f index.Field) float64 {
	sum := 0
	for _, d := range r.docs {
		sum += len(d.tokens[f])
	}
	if sum == 0 {
		return 1
	}
	return float64(sum) / float64(len(r.docs))
}

// bm25 is the textbook formula, written out independently of sim.score.
func (r *refIndex) bm25(f index.Field, idf float64, tf, dl int) float64 {
	k1, b := r.params.K1, r.params.B
	norm := k1 * (1 - b + b*float64(dl)/r.avgdl(f))
	return r.params.Boost[f] * idf * (float64(tf) * (k1 + 1)) / (float64(tf) + norm)
}

func (r *refIndex) idf(f index.Field, term string) float64 {
	n, df := float64(len(r.docs)), float64(r.df(f, term))
	return math.Log(1 + (n-df+0.5)/(df+0.5))
}

func (r *refIndex) eval(n Node, d *refDoc) (bool, float64) {
	switch x := n.(type) {
	case *MatchAllNode:
		return true, 0
	case *TermNode:
		ok, s := false, 0.0
		for _, f := range fieldsOf(x.Field) {
			tf := 0
			for _, t := range d.tokens[f] {
				if t.Term == x.Term {
					tf++
				}
			}
			if tf > 0 {
				ok = true
				s += r.bm25(f, r.idf(f, x.Term), tf, len(d.tokens[f]))
			}
		}
		return ok, s
	case *PhraseNode:
		ok, s := false, 0.0
		for _, f := range fieldsOf(x.Field) {
			at := map[string]map[int]bool{}
			for _, t := range d.tokens[f] {
				if at[t.Term] == nil {
					at[t.Term] = map[int]bool{}
				}
				at[t.Term][t.Pos] = true
			}
			freq := 0
			for p := range at[x.Terms[0]] {
				all := true
				for i := 1; i < len(x.Terms); i++ {
					if !at[x.Terms[i]][p+x.Pos[i]] {
						all = false
						break
					}
				}
				if all {
					freq++
				}
			}
			if freq > 0 {
				ok = true
				idf := 0.0
				for _, t := range x.Terms {
					idf += r.idf(f, t)
				}
				s += r.bm25(f, idf, freq, len(d.tokens[f]))
			}
		}
		return ok, s
	case *BoolNode:
		s := 0.0
		for _, c := range x.MustNot {
			if m, _ := r.eval(c, d); m {
				return false, 0
			}
		}
		for _, c := range x.Must {
			m, cs := r.eval(c, d)
			if !m {
				return false, 0
			}
			s += cs
		}
		any := false
		for _, c := range x.Should {
			if m, cs := r.eval(c, d); m {
				any = true
				s += cs
			}
		}
		if len(x.Must) == 0 && !any {
			return false, 0
		}
		return true, s
	}
	panic("unknown node")
}

type scored struct {
	id    string
	score float64
}

func (r *refIndex) search(q string, defaultAnd bool) []scored {
	n, err := Parse(q, defaultAnd)
	if err != nil {
		panic(err)
	}
	var out []scored
	if n == nil {
		return out
	}
	for i := range r.docs {
		if ok, s := r.eval(n, &r.docs[i]); ok {
			out = append(out, scored{r.docs[i].id, s})
		}
	}
	sort.Slice(out, func(a, b int) bool {
		if out[a].score != out[b].score {
			return out[a].score > out[b].score
		}
		return out[a].id < out[b].id
	})
	return out
}

// ---- corpus helpers -----------------------------------------------------

func randomText(r *rand.Rand, n int) string {
	var sb strings.Builder
	for i := 0; i < n; i++ {
		if i > 0 {
			sb.WriteByte(' ')
		}
		if r.Intn(8) == 0 {
			sb.WriteString("of ")
		}
		fmt.Fprintf(&sb, "w%d", int(r.ExpFloat64()*25))
	}
	return sb.String()
}

func randomDoc(r *rand.Rand, id string) index.Document {
	return index.Document{ID: id, Title: randomText(r, 1+r.Intn(5)), Text: randomText(r, r.Intn(80))}
}

func randomTerm(r *rand.Rand) string { return fmt.Sprintf("w%d", int(r.ExpFloat64()*25)) }

// buildIndex creates a multi-segment index with deletions and updates and
// returns it with the final live documents.
func buildIndex(t *testing.T, seed int64, n int) (*index.Index, map[string]index.Document) {
	t.Helper()
	r := rand.New(rand.NewSource(seed))
	ix, err := index.Open(t.TempDir(), index.Options{RAMBufferBytes: 48 << 10, IndexingThreads: 2, NoBackgroundMerges: true})
	if err != nil {
		t.Fatal(err)
	}
	docs := map[string]index.Document{}
	for i := 0; i < n; i++ {
		id := fmt.Sprintf("d%04d", r.Intn(n))
		if r.Intn(6) == 0 {
			ix.Delete(id)
			delete(docs, id)
			continue
		}
		d := randomDoc(r, id)
		if err := ix.Add(d); err != nil {
			t.Fatal(err)
		}
		docs[id] = d
	}
	if err := ix.Refresh(); err != nil {
		t.Fatal(err)
	}
	if len(ix.Snapshot().Segments) < 3 {
		t.Fatalf("want several segments, got %d", len(ix.Snapshot().Segments))
	}
	return ix, docs
}

func run(t *testing.T, ix *index.Index, p Params, req Request) *Result {
	t.Helper()
	s := ix.Snapshot()
	res, err := Search(s, s, p, req)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func approxEqual(a, b float64) bool {
	return math.Abs(a-b) <= 1e-9*math.Max(1, math.Abs(a))
}

// ---- tests ---------------------------------------------------------------

func randomQuery(r *rand.Rand) string {
	clause := func() string {
		switch r.Intn(6) {
		case 0:
			return fmt.Sprintf("\"%s %s\"", randomTerm(r), randomTerm(r))
		case 1:
			return "title:" + randomTerm(r)
		case 2:
			return fmt.Sprintf("(%s OR %s)", randomTerm(r), randomTerm(r))
		default:
			return randomTerm(r)
		}
	}
	var parts []string
	n := 1 + r.Intn(4)
	for i := 0; i < n; i++ {
		c := clause()
		if i > 0 {
			switch r.Intn(5) {
			case 0:
				c = "AND " + c
			case 1:
				c = "NOT " + c
			case 2:
				c = "OR " + c
			}
		}
		parts = append(parts, c)
	}
	return strings.Join(parts, " ")
}

func TestBM25MatchesBruteForce(t *testing.T) {
	ix, docs := buildIndex(t, 11, 600)
	defer ix.Close()
	for _, p := range []Params{DefaultParams(), {K1: 0.9, B: 0.4, Boost: [2]float64{3, 0.5}}, {K1: 2, B: 1, Boost: [2]float64{1, 1}}} {
		ref := newRef(docs, p)
		r := rand.New(rand.NewSource(5))
		for i := 0; i < 150; i++ {
			q := randomQuery(r)
			defAnd := r.Intn(2) == 0
			want := ref.search(q, defAnd)
			// all matches, exhaustive: same set, same scores
			res := run(t, ix, p, Request{Query: q, DefaultAnd: defAnd, Size: len(docs) + 1, Mode: ModeExhaustive})
			if int(res.Total) != len(want) || len(res.Hits) != len(want) {
				t.Fatalf("%q (and=%v): total %d hits %d, reference %d", q, defAnd, res.Total, len(res.Hits), len(want))
			}
			refScore := map[string]float64{}
			for _, w := range want {
				refScore[w.id] = w.score
			}
			for j, h := range res.Hits {
				rs, ok := refScore[h.ID]
				if !ok || !approxEqual(rs, h.Score) {
					t.Fatalf("%q: hit %s score %.12f, reference %.12f (present=%v)", q, h.ID, h.Score, rs, ok)
				}
				if !approxEqual(want[j].score, h.Score) {
					t.Fatalf("%q: rank %d score %.12f, reference %.12f", q, j, h.Score, want[j].score)
				}
			}
			// top 10 in default mode (WAND where applicable)
			res = run(t, ix, p, Request{Query: q, DefaultAnd: defAnd, Size: 10})
			for j, h := range res.Hits {
				if !approxEqual(want[j].score, h.Score) || !approxEqual(refScore[h.ID], h.Score) {
					t.Fatalf("%q top10: rank %d got %s %.12f, reference %s %.12f", q, j, h.ID, h.Score, want[j].id, want[j].score)
				}
			}
		}
	}
}

func TestWANDEqualsExhaustive(t *testing.T) {
	ix, _ := buildIndex(t, 12, 4000)
	defer ix.Close()
	r := rand.New(rand.NewSource(6))
	compare := func() (decodedE, decodedW, scoredE, scoredW int64) {
		for i := 0; i < 400; i++ {
			var terms []string
			for n := 1 + r.Intn(6); n > 0; n-- {
				t := randomTerm(r)
				if r.Intn(5) == 0 {
					t = "title:" + t
				}
				terms = append(terms, t)
			}
			q := strings.Join(terms, " ")
			k := []int{1, 3, 10, 50}[r.Intn(4)]
			from := 0
			if r.Intn(4) == 0 {
				from = r.Intn(10)
			}
			e := run(t, ix, DefaultParams(), Request{Query: q, Size: k, From: from, Mode: ModeExhaustive})
			w := run(t, ix, DefaultParams(), Request{Query: q, Size: k, From: from, Mode: ModeWAND})
			if w.Profile.Strategy != "wand" || e.Profile.Strategy != "exhaustive" {
				t.Fatalf("%q: strategies %s / %s", q, e.Profile.Strategy, w.Profile.Strategy)
			}
			if len(e.Hits) != len(w.Hits) {
				t.Fatalf("%q k=%d: %d vs %d hits", q, k, len(e.Hits), len(w.Hits))
			}
			for j := range e.Hits {
				if e.Hits[j].ID != w.Hits[j].ID || e.Hits[j].Score != w.Hits[j].Score {
					t.Fatalf("%q k=%d rank %d: exhaustive %s %v, wand %s %v", q, k, j, e.Hits[j].ID, e.Hits[j].Score, w.Hits[j].ID, w.Hits[j].Score)
				}
			}
			if w.Total > e.Total {
				t.Fatalf("WAND total %d exceeds exhaustive %d", w.Total, e.Total)
			}
			decodedE += e.Profile.PostingsDecoded
			decodedW += w.Profile.PostingsDecoded
			scoredE += e.Profile.DocsScored
			scoredW += w.Profile.DocsScored
		}
		return
	}
	// many small segments with deletions
	compare()
	// one large segment: postings span many 128-doc blocks, so WAND can
	// skip blocks and must decode fewer postings
	if err := ix.ForceMerge(1); err != nil {
		t.Fatal(err)
	}
	de, dw, se, sw := compare()
	t.Logf("one segment: postings decoded exhaustive %d wand %d; docs scored exhaustive %d wand %d", de, dw, se, sw)
	if dw > de || sw >= se {
		t.Fatalf("expected WAND to decode and score less")
	}
}

func TestMergePreservesResultsAndDeletesNeverAppear(t *testing.T) {
	ix, docs := buildIndex(t, 13, 2000)
	defer ix.Close()
	r := rand.New(rand.NewSource(7))
	var queries []string
	for i := 0; i < 200; i++ {
		queries = append(queries, randomQuery(r))
	}
	// delete some more docs right before the merge
	deleted := map[string]bool{}
	for id := range docs {
		if r.Intn(10) == 0 {
			ix.Delete(id)
			deleted[id] = true
		}
	}
	ix.Refresh()
	before := make([]*Result, len(queries))
	for i, q := range queries {
		before[i] = run(t, ix, DefaultParams(), Request{Query: q, Size: 20})
		for _, h := range before[i].Hits {
			if deleted[h.ID] {
				t.Fatalf("deleted doc %s returned for %q", h.ID, q)
			}
		}
	}
	segsBefore := len(ix.Snapshot().Segments)
	if err := ix.ForceMerge(1); err != nil {
		t.Fatal(err)
	}
	if n := len(ix.Snapshot().Segments); n != 1 || segsBefore < 3 {
		t.Fatalf("segments before %d after %d", segsBefore, n)
	}
	for i, q := range queries {
		after := run(t, ix, DefaultParams(), Request{Query: q, Size: 20})
		if len(after.Hits) != len(before[i].Hits) {
			t.Fatalf("%q: %d hits before merge, %d after", q, len(before[i].Hits), len(after.Hits))
		}
		for j := range after.Hits {
			a, b := after.Hits[j], before[i].Hits[j]
			if a.ID != b.ID || a.Score != b.Score {
				t.Fatalf("%q rank %d: before %s %v, after %s %v", q, j, b.ID, b.Score, a.ID, a.Score)
			}
		}
	}
}

func TestPhraseAndBoolean(t *testing.T) {
	ix, err := index.Open(t.TempDir(), index.Options{NoBackgroundMerges: true, IndexingThreads: 1})
	if err != nil {
		t.Fatal(err)
	}
	defer ix.Close()
	docs := []index.Document{
		{ID: "1", Title: "University of Oxford", Text: "The University of Oxford is a collegiate research university in Oxford, England."},
		{ID: "2", Title: "Oxford University Press", Text: "Oxford University Press is the publishing house of the University of Oxford."},
		{ID: "3", Title: "Cambridge", Text: "Cambridge is a university city. Oxford and Cambridge are old universities."},
		{ID: "4", Title: "New York", Text: "New York City is in New York State. York is in England."},
		{ID: "5", Title: "York", Text: "York is a city in England, not to be confused with New York."},
	}
	for _, d := range docs {
		ix.Add(d)
	}
	ix.Refresh()
	ids := func(q string, and bool) []string {
		s := ix.Snapshot()
		res, err := Search(s, s, DefaultParams(), Request{Query: q, Size: 10, DefaultAnd: and})
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, h := range res.Hits {
			out = append(out, h.ID)
		}
		sort.Strings(out)
		return out
	}
	cases := []struct {
		q    string
		and  bool
		want []string
	}{
		// A removed stopword leaves a one-position gap that any token can fill
		// (as in Lucene): doc 3 has "university city. Oxford".
		{`"university of oxford"`, false, []string{"1", "2", "3"}},
		{`"oxford university"`, false, []string{"2"}},         // order matters
		{`title:"oxford university"`, false, []string{"2"}},   // field-restricted
		{`"new york city"`, false, []string{"4"}},             // three terms
		{`"york new"`, false, nil},                            // reversed
		{`oxford AND cambridge`, false, []string{"3"}},        // conjunction
		{`oxford cambridge`, true, []string{"3"}},             // default AND
		{`oxford cambridge`, false, []string{"1", "2", "3"}},  // default OR
		{`york NOT new`, false, nil},                          // both York docs contain "new"
		{`york -"new york"`, false, nil},                      // both mention the phrase
		{`england AND NOT oxford`, false, []string{"4", "5"}}, // AND NOT
		{`(oxford OR york) AND city`, false, []string{"3", "4", "5"}},
		{`NOT university`, false, []string{"4", "5"}}, // pure negation
		{`title:york`, false, []string{"4", "5"}},
		{`the of and`, false, nil}, // only stopwords
	}
	for _, c := range cases {
		got := ids(c.q, c.and)
		if strings.Join(got, ",") != strings.Join(c.want, ",") {
			t.Errorf("%q (and=%v) = %v, want %v", c.q, c.and, got, c.want)
		}
	}
	// title boost: "oxford" ranks title matches first
	s := ix.Snapshot()
	res, _ := Search(s, s, DefaultParams(), Request{Query: "york", Size: 10})
	if res.Hits[0].ID != "5" {
		t.Errorf("york: top hit %s, want 5 (short title match)", res.Hits[0].ID)
	}
}

func TestParse(t *testing.T) {
	cases := map[string]string{
		`x y`:                             "(x y)",
		`x AND y OR z`:                    "((+x +y) z)",
		`x OR y AND z`:                    "(x (+y +z))",
		`x -y`:                            "(x -y)",
		`x y NOT z`:                       "(x y -z)",
		`NOT x`:                           "(+* -x)",
		`x AND -y`:                        "(+x -y)",
		`title:Running "the quick foxes"`: `(title:run "quick fox")`,
		`e-mail`:                          "(e mail)",
		`(x OR y) AND z`:                  "(+(x y) +z)",
	}
	for q, want := range cases {
		n, err := Parse(q, false)
		if err != nil {
			t.Fatalf("%q: %v", q, err)
		}
		if n.String() != want {
			t.Errorf("Parse(%q) = %s, want %s", q, n, want)
		}
	}
	for _, bad := range []string{`"open`, `(a b`, `a )`} {
		if _, err := Parse(bad, false); err == nil {
			t.Errorf("Parse(%q): want error", bad)
		}
	}
}

// TestWANDEqualsExhaustiveZipf repeats the comparison on a corpus with a
// large Zipfian vocabulary, where postings are sparse and block-max WAND
// skips whole blocks.
func TestWANDEqualsExhaustiveZipf(t *testing.T) {
	r := rand.New(rand.NewSource(21))
	z := rand.NewZipf(r, 1.1, 2, 20000)
	words := func(n int) string {
		var sb strings.Builder
		for i := 0; i < n; i++ {
			fmt.Fprintf(&sb, "z%d ", z.Uint64())
		}
		return sb.String()
	}
	ix, err := index.Open(t.TempDir(), index.Options{IndexingThreads: 2, NoBackgroundMerges: true})
	if err != nil {
		t.Fatal(err)
	}
	defer ix.Close()
	for i := 0; i < 20000; i++ {
		ix.Add(index.Document{ID: fmt.Sprint(i), Title: words(1 + r.Intn(4)), Text: words(20 + r.Intn(150))})
	}
	for i := 0; i < 1000; i++ {
		ix.Delete(fmt.Sprint(r.Intn(20000)))
	}
	if err := ix.ForceMerge(2); err != nil {
		t.Fatal(err)
	}
	var de, dw, se, sw int64
	for i := 0; i < 300; i++ {
		var terms []string
		for n := 2 + r.Intn(4); n > 0; n-- {
			terms = append(terms, fmt.Sprintf("z%d", z.Uint64()))
		}
		q := strings.Join(terms, " ")
		k := []int{1, 10, 100}[r.Intn(3)]
		e := run(t, ix, DefaultParams(), Request{Query: q, Size: k, Mode: ModeExhaustive})
		w := run(t, ix, DefaultParams(), Request{Query: q, Size: k, Mode: ModeWAND})
		if len(e.Hits) != len(w.Hits) {
			t.Fatalf("%q: %d vs %d hits", q, len(e.Hits), len(w.Hits))
		}
		for j := range e.Hits {
			if e.Hits[j] != w.Hits[j] {
				t.Fatalf("%q k=%d rank %d: exhaustive %+v, wand %+v", q, k, j, e.Hits[j], w.Hits[j])
			}
		}
		de += e.Profile.PostingsDecoded
		dw += w.Profile.PostingsDecoded
		se += e.Profile.DocsScored
		sw += w.Profile.DocsScored
	}
	t.Logf("postings decoded exhaustive %d wand %d; docs scored exhaustive %d wand %d", de, dw, se, sw)
	if dw >= de || sw >= se {
		t.Fatal("expected WAND to decode and score less")
	}
}
