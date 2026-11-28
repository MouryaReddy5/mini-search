package analysis

import (
	"math/rand"
	"reflect"
	"testing"
)

// Pairs from Porter's paper and his published vocabulary/output lists.
var stemPairs = []struct{ in, want string }{
	{"caresses", "caress"}, {"ponies", "poni"}, {"ties", "ti"}, {"caress", "caress"},
	{"cats", "cat"}, {"feed", "feed"}, {"agreed", "agre"}, {"plastered", "plaster"},
	{"bled", "bled"}, {"motoring", "motor"}, {"sing", "sing"}, {"conflated", "conflat"},
	{"troubled", "troubl"}, {"sized", "size"}, {"hopping", "hop"}, {"tanned", "tan"},
	{"falling", "fall"}, {"hissing", "hiss"}, {"fizzed", "fizz"}, {"failing", "fail"},
	{"filing", "file"}, {"happy", "happi"}, {"sky", "sky"}, {"relational", "relat"},
	{"conditional", "condit"}, {"rational", "ration"}, {"valenci", "valenc"},
	{"hesitanci", "hesit"}, {"digitizer", "digit"}, {"conformabli", "conform"},
	{"radicalli", "radic"}, {"differentli", "differ"}, {"vileli", "vile"},
	{"analogousli", "analog"}, {"vietnamization", "vietnam"}, {"predication", "predic"},
	{"operator", "oper"}, {"feudalism", "feudal"}, {"decisiveness", "decis"},
	{"hopefulness", "hope"}, {"callousness", "callous"}, {"formaliti", "formal"},
	{"sensitiviti", "sensit"}, {"sensibiliti", "sensibl"}, {"triplicate", "triplic"},
	{"formative", "form"}, {"formalize", "formal"}, {"electriciti", "electr"},
	{"electrical", "electr"}, {"hopeful", "hope"}, {"goodness", "good"},
	{"revival", "reviv"}, {"allowance", "allow"}, {"inference", "infer"},
	{"airliner", "airlin"}, {"gyroscopic", "gyroscop"}, {"adjustable", "adjust"},
	{"defensible", "defens"}, {"irritant", "irrit"}, {"replacement", "replac"},
	{"adjustment", "adjust"}, {"dependent", "depend"}, {"adoption", "adopt"},
	{"homologous", "homolog"}, {"communism", "commun"}, {"activate", "activ"},
	{"angulariti", "angular"}, {"effective", "effect"}, {"bowdlerize", "bowdler"},
	{"probate", "probat"}, {"rate", "rate"}, {"cease", "ceas"}, {"controll", "control"},
	{"roll", "roll"}, {"generalizations", "gener"}, {"oscillators", "oscil"},
	{"running", "run"}, {"universities", "univers"}, {"searching", "search"},
	{"is", "is"}, {"a", "a"},
}

func TestPorterStem(t *testing.T) {
	for _, p := range stemPairs {
		if got := Stem(p.in); got != p.want {
			t.Errorf("Stem(%q) = %q, want %q", p.in, got, p.want)
		}
	}
}

func TestStemLeavesNonASCIIAlone(t *testing.T) {
	for _, w := range []string{"café", "x86", "naïve", "1999"} {
		if got := Stem(w); got != w {
			t.Errorf("Stem(%q) = %q, want unchanged", w, got)
		}
	}
}

func TestAnalyzePositionsAndStopwords(t *testing.T) {
	got := Analyze("The University of Oxford's RUNNING-club, est. 1999!")
	want := []Token{
		{"univers", 1}, {"oxford", 3}, {"s", 4}, {"run", 5}, {"club", 6},
		{"est", 7}, {"1999", 8},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("Analyze:\n got %v\nwant %v", got, want)
	}
}

func TestAnalyzeUnicode(t *testing.T) {
	got := Analyze("Ölüdeniz — ZÜRICH café")
	want := []Token{{"ölüdeniz", 0}, {"zürich", 1}, {"café", 2}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v want %v", got, want)
	}
}

func TestAnalyzerCacheConsistent(t *testing.T) {
	a := New()
	first := a.Append(nil, "connections connected connecting")
	second := a.Append(nil, "connections connected connecting")
	if !reflect.DeepEqual(first, second) {
		t.Fatalf("cache changed result: %v vs %v", first, second)
	}
	for _, tok := range first {
		if tok.Term != "connect" {
			t.Fatalf("want connect, got %q", tok.Term)
		}
	}
}

func TestLongTokensDropped(t *testing.T) {
	long := make([]byte, MaxTokenLen+1)
	for i := range long {
		long[i] = 'x'
	}
	got := Analyze("alpha " + string(long) + " beta")
	want := []Token{{"alpha", 0}, {"beta", 2}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v want %v", got, want)
	}
}

// TestStemNoPanics stems many random lowercase strings (biased towards
// suffix-heavy endings) to catch indexing bugs in the step functions.
func TestStemNoPanics(t *testing.T) {
	r := rand.New(rand.NewSource(1))
	ends := []string{"e", "le", "lle", "ll", "ed", "ing", "ies", "sses", "y", "ational", "ness", "ion", "ous", "ize", "ement"}
	letters := "abcdeilnorstuy"
	for i := 0; i < 200000; i++ {
		n := 1 + r.Intn(8)
		b := make([]byte, n)
		for j := range b {
			b[j] = letters[r.Intn(len(letters))]
		}
		w := string(b) + ends[r.Intn(len(ends))]
		if s := Stem(w); len(s) == 0 || len(s) > len(w)+1 {
			t.Fatalf("Stem(%q) = %q", w, s)
		}
	}
}
