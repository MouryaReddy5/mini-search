// Package analysis turns text into index terms: Unicode-aware tokenization,
// lowercasing, English stopword removal and Porter stemming.
package analysis

import (
	"unicode"
	"unicode/utf8"
)

// MaxTokenLen is the longest token (in bytes) that is indexed; longer runs of
// letters are dropped (they are almost always junk such as base64 blobs).
const MaxTokenLen = 64

// Token is an analyzed term and its position in the field. Removed stopwords
// still consume a position, so phrase queries keep the original gaps.
type Token struct {
	Term string
	Pos  int
}

// stopwords is Lucene's classic English stop set.
var stopwords = map[string]bool{
	"a": true, "an": true, "and": true, "are": true, "as": true, "at": true,
	"be": true, "but": true, "by": true, "for": true, "if": true, "in": true,
	"into": true, "is": true, "it": true, "no": true, "not": true, "of": true,
	"on": true, "or": true, "such": true, "that": true, "the": true,
	"their": true, "then": true, "there": true, "these": true, "they": true,
	"this": true, "to": true, "was": true, "will": true, "with": true,
}

// IsStopword reports whether the lowercase word is a stopword.
func IsStopword(w string) bool { return stopwords[w] }

// Analyzer analyzes text. It keeps a cache of stems, so it is not safe for
// concurrent use; use one Analyzer per goroutine.
type Analyzer struct {
	cache map[string]string
	buf   []byte
}

const maxCache = 1 << 18

// New returns a new Analyzer.
func New() *Analyzer { return &Analyzer{cache: make(map[string]string, 1024)} }

// Analyze is a convenience wrapper that allocates a fresh Analyzer.
func Analyze(text string) []Token { return New().Append(nil, text) }

// Append analyzes text and appends its tokens to dst.
func (a *Analyzer) Append(dst []Token, text string) []Token {
	pos := 0
	i := 0
	for i < len(text) {
		// skip separators
		r, size := rune(text[i]), 1
		if r >= utf8.RuneSelf {
			r, size = utf8.DecodeRuneInString(text[i:])
		}
		if !isTokenRune(r) {
			i += size
			continue
		}
		// collect a run of letters/digits, lowercased
		a.buf = a.buf[:0]
		for i < len(text) {
			r, size = rune(text[i]), 1
			if r >= utf8.RuneSelf {
				r, size = utf8.DecodeRuneInString(text[i:])
			}
			if !isTokenRune(r) {
				break
			}
			if r < utf8.RuneSelf {
				c := byte(r)
				if 'A' <= c && c <= 'Z' {
					c += 'a' - 'A'
				}
				a.buf = append(a.buf, c)
			} else {
				a.buf = utf8.AppendRune(a.buf, unicode.ToLower(r))
			}
			i += size
		}
		if len(a.buf) > MaxTokenLen {
			pos++
			continue
		}
		term := a.term(a.buf)
		if term != "" {
			dst = append(dst, Token{Term: term, Pos: pos})
		}
		pos++
	}
	return dst
}

// term maps a lowercased word to its index term ("" for a stopword).
func (a *Analyzer) term(w []byte) string {
	if t, ok := a.cache[string(w)]; ok { // no allocation for the lookup
		return t
	}
	word := string(w)
	t := ""
	if !stopwords[word] {
		t = Stem(word)
		if t == word {
			t = word // share the string
		}
	}
	if len(a.cache) >= maxCache {
		clear(a.cache)
	}
	a.cache[word] = t
	return t
}

func isTokenRune(r rune) bool {
	if r < utf8.RuneSelf {
		return 'a' <= r && r <= 'z' || 'A' <= r && r <= 'Z' || '0' <= r && r <= '9'
	}
	return unicode.IsLetter(r) || unicode.IsDigit(r) || unicode.Is(unicode.Mn, r)
}
