package analysis

// Stem returns the Porter (1980) stem of a lowercase word. Words that are not
// pure ASCII a-z, and words of one or two letters, are returned unchanged.
//
// This follows Martin Porter's reference C implementation, including its two
// documented departures from the paper ("bli" -> "ble" and "logi" -> "log").
func Stem(word string) string {
	if len(word) <= 2 {
		return word
	}
	for i := 0; i < len(word); i++ {
		if c := word[i]; c < 'a' || c > 'z' {
			return word
		}
	}
	z := stemmer{b: []byte(word), k: len(word) - 1}
	z.step1ab()
	if z.k > 0 {
		z.step1c()
		z.step2()
		z.step3()
		z.step4()
		z.step5()
	}
	return string(z.b[:z.k+1])
}

// stemmer holds the word being stemmed in b[0..k]; j is a scratch index set
// by ends() to the position just before a matched suffix.
type stemmer struct {
	b    []byte
	k, j int
}

// setK moves the end of the word. Like the reference implementation it does
// not clear b beyond k: step5 still measures m() over the old end.
func (z *stemmer) setK(k int) { z.k = k }

// cons reports whether b[i] is a consonant. 'y' is a consonant at the start
// of the word or after a vowel.
func (z *stemmer) cons(i int) bool {
	switch z.b[i] {
	case 'a', 'e', 'i', 'o', 'u':
		return false
	case 'y':
		if i == 0 {
			return true
		}
		return !z.cons(i - 1)
	}
	return true
}

// m measures the number of VC sequences in b[0..j]: [C](VC)^m[V].
func (z *stemmer) m() int {
	n, i := 0, 0
	for {
		if i > z.j {
			return n
		}
		if !z.cons(i) {
			break
		}
		i++
	}
	i++
	for {
		for {
			if i > z.j {
				return n
			}
			if z.cons(i) {
				break
			}
			i++
		}
		i++
		n++
		for {
			if i > z.j {
				return n
			}
			if !z.cons(i) {
				break
			}
			i++
		}
		i++
	}
}

// vowelInStem reports whether b[0..j] contains a vowel.
func (z *stemmer) vowelInStem() bool {
	for i := 0; i <= z.j; i++ {
		if !z.cons(i) {
			return true
		}
	}
	return false
}

// doublec reports whether b[i-1..i] is a double consonant.
func (z *stemmer) doublec(i int) bool {
	if i < 1 || z.b[i] != z.b[i-1] {
		return false
	}
	return z.cons(i)
}

// cvc reports whether b[i-2..i] is consonant-vowel-consonant and the last
// consonant is not w, x or y (used to restore an 'e': hop(e), lov(e)).
func (z *stemmer) cvc(i int) bool {
	if i < 2 || !z.cons(i) || z.cons(i-1) || !z.cons(i-2) {
		return false
	}
	switch z.b[i] {
	case 'w', 'x', 'y':
		return false
	}
	return true
}

// ends reports whether b[0..k] ends with s, and if so sets j.
func (z *stemmer) ends(s string) bool {
	l := len(s)
	if l > z.k+1 {
		return false
	}
	if string(z.b[z.k-l+1:z.k+1]) != s {
		return false
	}
	z.j = z.k - l
	return true
}

// setto replaces b[j+1..k] with s.
func (z *stemmer) setto(s string) {
	z.b = append(z.b[:z.j+1], s...)
	z.k = z.j + len(s)
}

func (z *stemmer) r(s string) {
	if z.m() > 0 {
		z.setto(s)
	}
}

// step1ab removes plurals and -ed or -ing.
func (z *stemmer) step1ab() {
	if z.b[z.k] == 's' {
		switch {
		case z.ends("sses"):
			z.setK(z.k - 2)
		case z.ends("ies"):
			z.setto("i")
		case z.b[z.k-1] != 's':
			z.setK(z.k - 1)
		}
	}
	if z.ends("eed") {
		if z.m() > 0 {
			z.setK(z.k - 1)
		}
	} else if (z.ends("ed") || z.ends("ing")) && z.vowelInStem() {
		z.setK(z.j)
		switch {
		case z.ends("at"):
			z.setto("ate")
		case z.ends("bl"):
			z.setto("ble")
		case z.ends("iz"):
			z.setto("ize")
		case z.doublec(z.k):
			if ch := z.b[z.k]; ch != 'l' && ch != 's' && ch != 'z' {
				z.setK(z.k - 1)
			}
		case z.m() == 1 && z.cvc(z.k):
			z.setto("e")
		}
	}
}

// step1c turns terminal y into i when there is another vowel in the stem.
func (z *stemmer) step1c() {
	if z.ends("y") && z.vowelInStem() {
		z.b[z.k] = 'i'
	}
}

// step2 maps double suffixes to single ones (-ization -> -ize, ...).
func (z *stemmer) step2() {
	type rule struct{ suf, rep string }
	var rules []rule
	switch z.b[z.k-1] {
	case 'a':
		rules = []rule{{"ational", "ate"}, {"tional", "tion"}}
	case 'c':
		rules = []rule{{"enci", "ence"}, {"anci", "ance"}}
	case 'e':
		rules = []rule{{"izer", "ize"}}
	case 'l':
		rules = []rule{{"bli", "ble"}, {"alli", "al"}, {"entli", "ent"}, {"eli", "e"}, {"ousli", "ous"}}
	case 'o':
		rules = []rule{{"ization", "ize"}, {"ation", "ate"}, {"ator", "ate"}}
	case 's':
		rules = []rule{{"alism", "al"}, {"iveness", "ive"}, {"fulness", "ful"}, {"ousness", "ous"}}
	case 't':
		rules = []rule{{"aliti", "al"}, {"iviti", "ive"}, {"biliti", "ble"}}
	case 'g':
		rules = []rule{{"logi", "log"}}
	}
	for _, ru := range rules {
		if z.ends(ru.suf) {
			z.r(ru.rep)
			return
		}
	}
}

// step3 handles -ic-, -full, -ness etc.
func (z *stemmer) step3() {
	type rule struct{ suf, rep string }
	var rules []rule
	switch z.b[z.k] {
	case 'e':
		rules = []rule{{"icate", "ic"}, {"ative", ""}, {"alize", "al"}}
	case 'i':
		rules = []rule{{"iciti", "ic"}}
	case 'l':
		rules = []rule{{"ical", "ic"}, {"ful", ""}}
	case 's':
		rules = []rule{{"ness", ""}}
	}
	for _, ru := range rules {
		if z.ends(ru.suf) {
			z.r(ru.rep)
			return
		}
	}
}

// step4 removes -ant, -ence etc. in context <c>vcvc<v>.
func (z *stemmer) step4() {
	var sufs []string
	switch z.b[z.k-1] {
	case 'a':
		sufs = []string{"al"}
	case 'c':
		sufs = []string{"ance", "ence"}
	case 'e':
		sufs = []string{"er"}
	case 'i':
		sufs = []string{"ic"}
	case 'l':
		sufs = []string{"able", "ible"}
	case 'n':
		sufs = []string{"ant", "ement", "ment", "ent"}
	case 'o':
		if z.ends("ion") && z.j >= 0 && (z.b[z.j] == 's' || z.b[z.j] == 't') {
			break
		}
		sufs = []string{"ou"}
	case 's':
		sufs = []string{"ism"}
	case 't':
		sufs = []string{"ate", "iti"}
	case 'u':
		sufs = []string{"ous"}
	case 'v':
		sufs = []string{"ive"}
	case 'z':
		sufs = []string{"ize"}
	default:
		return
	}
	if sufs != nil {
		matched := false
		for _, s := range sufs {
			if z.ends(s) {
				matched = true
				break
			}
		}
		if !matched {
			return
		}
	}
	if z.m() > 1 {
		z.setK(z.j)
	}
}

// step5 removes a final -e if m() > 1 and changes -ll to -l if m() > 1.
func (z *stemmer) step5() {
	z.j = z.k
	if z.b[z.k] == 'e' {
		a := z.m()
		if a > 1 || a == 1 && !z.cvc(z.k-1) {
			z.setK(z.k - 1)
		}
	}
	if z.b[z.k] == 'l' && z.doublec(z.k) && z.m() > 1 {
		z.setK(z.k - 1)
	}
}
