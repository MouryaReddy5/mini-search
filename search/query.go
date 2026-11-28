// Package search parses queries and executes them against an index
// snapshot: BM25 scoring over title and text with field boosts, boolean
// operators, phrase queries, top-k collection and WAND for disjunctions.
package search

import (
	"fmt"
	"strings"
	"unicode"

	"github.com/MouryaReddy5/mini-search/analysis"
	"github.com/MouryaReddy5/mini-search/index"
)

// AllFields means a term or phrase is searched in every field.
const AllFields = -1

// Node is a parsed, analyzed query.
type Node interface{ String() string }

// TermNode matches one analyzed term.
type TermNode struct {
	Field int    // index.Field or AllFields
	Term  string `json:"term"`
}

// PhraseNode matches analyzed terms at the given relative positions.
type PhraseNode struct {
	Field int
	Terms []string
	Pos   []int // positions relative to Terms[0] (stopword gaps preserved)
}

// BoolNode combines clauses. A doc matches if it matches every Must clause
// (or, without Must clauses, at least one Should clause) and no MustNot
// clause. Its score is the sum of the scores of the matching clauses.
type BoolNode struct {
	Must, Should, MustNot []Node
}

// MatchAllNode matches every document with score 0 (used for pure NOT).
type MatchAllNode struct{}

func fieldPrefix(f int) string {
	if f == AllFields {
		return ""
	}
	return index.FieldNames[f] + ":"
}

func (n *TermNode) String() string { return fieldPrefix(n.Field) + n.Term }
func (n *PhraseNode) String() string {
	return fmt.Sprintf("%s\"%s\"", fieldPrefix(n.Field), strings.Join(n.Terms, " "))
}
func (n *MatchAllNode) String() string { return "*" }
func (n *BoolNode) String() string {
	var parts []string
	for _, c := range n.Must {
		parts = append(parts, "+"+c.String())
	}
	for _, c := range n.Should {
		parts = append(parts, c.String())
	}
	for _, c := range n.MustNot {
		parts = append(parts, "-"+c.String())
	}
	return "(" + strings.Join(parts, " ") + ")"
}

// Parse parses a query string. Syntax:
//
//	word            a term in any field (analyzed like the documents)
//	title:word      a term in one field (fields: title, text)
//	"a phrase"      a phrase; also title:"a phrase"
//	a AND b, a OR b, NOT a, -a, ( ... )
//
// Adjacent clauses without an operator are combined with OR, or with AND if
// defaultAnd is set. NOT binds tighter than AND, AND tighter than OR.
// A nil Node (with nil error) means the query matches nothing, e.g. only
// stopwords.
func Parse(q string, defaultAnd bool) (Node, error) {
	toks, err := lex(q)
	if err != nil {
		return nil, err
	}
	p := &parser{toks: toks, defaultAnd: defaultAnd, an: analysis.New()}
	n, err := p.parseOr()
	if err != nil {
		return nil, err
	}
	if p.peek().kind != tEOF {
		return nil, fmt.Errorf("query: unexpected %q", p.peek().text)
	}
	return normalize(n), nil
}

type tokKind int

const (
	tEOF tokKind = iota
	tWord
	tPhrase
	tAnd
	tOr
	tNot
	tLParen
	tRParen
)

type qtok struct {
	kind  tokKind
	text  string
	field int
}

func lex(q string) ([]qtok, error) {
	var toks []qtok
	rs := []rune(q)
	i := 0
	for i < len(rs) {
		r := rs[i]
		switch {
		case unicode.IsSpace(r):
			i++
		case r == '(':
			toks = append(toks, qtok{kind: tLParen, text: "("})
			i++
		case r == ')':
			toks = append(toks, qtok{kind: tRParen, text: ")"})
			i++
		case r == '-' && (i+1 < len(rs) && !unicode.IsSpace(rs[i+1])):
			toks = append(toks, qtok{kind: tNot, text: "-"})
			i++
		default:
			field := AllFields
			// field prefix?
			for f, name := range index.FieldNames {
				if strings.HasPrefix(string(rs[i:]), name+":") {
					field = f
					i += len([]rune(name)) + 1
					break
				}
			}
			if i < len(rs) && rs[i] == '"' {
				j := i + 1
				for j < len(rs) && rs[j] != '"' {
					j++
				}
				if j == len(rs) {
					return nil, fmt.Errorf("query: unterminated phrase")
				}
				toks = append(toks, qtok{kind: tPhrase, text: string(rs[i+1 : j]), field: field})
				i = j + 1
				continue
			}
			j := i
			for j < len(rs) && !unicode.IsSpace(rs[j]) && rs[j] != '(' && rs[j] != ')' && rs[j] != '"' {
				j++
			}
			w := string(rs[i:j])
			i = j
			if field == AllFields {
				switch w {
				case "AND", "&&":
					toks = append(toks, qtok{kind: tAnd, text: w})
					continue
				case "OR", "||":
					toks = append(toks, qtok{kind: tOr, text: w})
					continue
				case "NOT":
					toks = append(toks, qtok{kind: tNot, text: w})
					continue
				}
			}
			toks = append(toks, qtok{kind: tWord, text: w, field: field})
		}
	}
	return append(toks, qtok{kind: tEOF}), nil
}

type parser struct {
	toks       []qtok
	i          int
	defaultAnd bool
	an         *analysis.Analyzer
}

func (p *parser) peek() qtok { return p.toks[p.i] }
func (p *parser) next() qtok { t := p.toks[p.i]; p.i++; return t }

func (p *parser) startsUnary() bool {
	switch p.peek().kind {
	case tWord, tPhrase, tNot, tLParen:
		return true
	}
	return false
}

// notNode marks a negated clause until it is placed in a BoolNode.
type notNode struct{ x Node }

func (n *notNode) String() string { return "NOT " + n.x.String() }

func (p *parser) parseOr() (Node, error) {
	var items []Node
	for {
		n, err := p.parseAnd()
		if err != nil {
			return nil, err
		}
		items = append(items, n)
		if p.peek().kind == tOr {
			p.next()
			continue
		}
		if !p.defaultAnd && p.startsUnary() {
			continue
		}
		break
	}
	if len(items) == 1 {
		return items[0], nil
	}
	// As in Lucene's classic query parser, a negated clause in a
	// disjunction ("york NOT new", "a -b") excludes docs from the whole
	// disjunction rather than adding "everything except b".
	b := &BoolNode{}
	for _, it := range items {
		if nn, ok := it.(*notNode); ok {
			b.MustNot = append(b.MustNot, nn.x)
		} else {
			b.Should = append(b.Should, it)
		}
	}
	return b, nil
}

func (p *parser) parseAnd() (Node, error) {
	var items []Node
	for {
		n, err := p.parseUnary()
		if err != nil {
			return nil, err
		}
		items = append(items, n)
		if p.peek().kind == tAnd {
			p.next()
			continue
		}
		if p.defaultAnd && p.startsUnary() {
			continue
		}
		break
	}
	if len(items) == 1 {
		return items[0], nil
	}
	return &BoolNode{Must: items}, nil
}

func (p *parser) parseUnary() (Node, error) {
	switch t := p.peek(); t.kind {
	case tNot:
		p.next()
		x, err := p.parseUnary()
		if err != nil {
			return nil, err
		}
		return &notNode{x}, nil
	case tLParen:
		p.next()
		n, err := p.parseOr()
		if err != nil {
			return nil, err
		}
		if p.next().kind != tRParen {
			return nil, fmt.Errorf("query: missing )")
		}
		return n, nil
	case tWord:
		p.next()
		toks := p.an.Append(nil, t.text)
		switch len(toks) {
		case 0:
			return nil, nil
		case 1:
			return &TermNode{Field: t.field, Term: toks[0].Term}, nil
		}
		// "e-mail" -> e OR mail
		var sh []Node
		for _, tk := range toks {
			sh = append(sh, &TermNode{Field: t.field, Term: tk.Term})
		}
		return &BoolNode{Should: sh}, nil
	case tPhrase:
		p.next()
		toks := p.an.Append(nil, t.text)
		switch len(toks) {
		case 0:
			return nil, nil
		case 1:
			return &TermNode{Field: t.field, Term: toks[0].Term}, nil
		}
		ph := &PhraseNode{Field: t.field}
		for _, tk := range toks {
			ph.Terms = append(ph.Terms, tk.Term)
			ph.Pos = append(ph.Pos, tk.Pos-toks[0].Pos)
		}
		return ph, nil
	default:
		return nil, fmt.Errorf("query: unexpected %q", t.text)
	}
}

// normalize drops empty clauses, places negations in MustNot, and flattens
// nested pure-Should clauses (so "a b-c" becomes one disjunction a|b|c).
func normalize(n Node) Node {
	switch x := n.(type) {
	case nil:
		return nil
	case *notNode:
		inner := normalize(x.x)
		if inner == nil {
			return nil
		}
		return &BoolNode{Must: []Node{&MatchAllNode{}}, MustNot: []Node{inner}}
	case *BoolNode:
		out := &BoolNode{}
		for _, c := range x.Must {
			if nn, ok := c.(*notNode); ok {
				if inner := normalize(nn.x); inner != nil {
					out.MustNot = append(out.MustNot, inner)
				}
				continue
			}
			if c = normalize(c); c != nil {
				out.Must = append(out.Must, c)
			}
		}
		for _, c := range x.Should {
			c = normalize(c)
			if c == nil {
				continue
			}
			if b, ok := c.(*BoolNode); ok && len(b.Must) == 0 && len(b.MustNot) == 0 {
				out.Should = append(out.Should, b.Should...)
				continue
			}
			out.Should = append(out.Should, c)
		}
		for _, c := range x.MustNot {
			if c = normalize(c); c != nil {
				out.MustNot = append(out.MustNot, c)
			}
		}
		if len(out.Must) == 0 && len(out.Should) == 0 {
			if len(out.MustNot) == 0 {
				return nil
			}
			out.Must = []Node{&MatchAllNode{}}
		}
		if len(out.MustNot) == 0 && len(out.Must)+len(out.Should) == 1 {
			if len(out.Must) == 1 {
				return out.Must[0]
			}
			return out.Should[0]
		}
		return out
	default:
		return n
	}
}

// FieldTerm is a term in one field.
type FieldTerm struct {
	Field index.Field `json:"field"`
	Term  string      `json:"term"`
}

// Key returns "field:term", the key used in GlobalStats.DF.
func (ft FieldTerm) Key() string { return index.FieldNames[ft.Field] + ":" + ft.Term }

// Terms lists every (field, term) pair whose statistics scoring n needs.
func Terms(n Node) []FieldTerm {
	seen := map[FieldTerm]bool{}
	var out []FieldTerm
	add := func(field int, term string) {
		for f := index.Field(0); f < index.NumFields; f++ {
			if field != AllFields && int(f) != field {
				continue
			}
			ft := FieldTerm{f, term}
			if !seen[ft] {
				seen[ft] = true
				out = append(out, ft)
			}
		}
	}
	var walk func(Node)
	walk = func(n Node) {
		switch x := n.(type) {
		case *TermNode:
			add(x.Field, x.Term)
		case *PhraseNode:
			for _, t := range x.Terms {
				add(x.Field, t)
			}
		case *BoolNode:
			for _, l := range [][]Node{x.Must, x.Should, x.MustNot} {
				for _, c := range l {
					walk(c)
				}
			}
		}
	}
	if n != nil {
		walk(n)
	}
	return out
}
