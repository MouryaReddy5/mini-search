package search

import "github.com/MouryaReddy5/mini-search/index"

// GlobalStats carries collection statistics across processes. A sharded
// search first gathers each shard's statistics for the query's terms, sums
// them, and sends the sum back with the query, so every shard scores with
// the same IDF and average field lengths as a single index would.
type GlobalStats struct {
	Docs   int                     `json:"num_docs"`
	SumLen [index.NumFields]uint64 `json:"sum_field_len"`
	DF     map[string]int          `json:"df"` // FieldTerm.Key() -> doc freq
}

// NumDocs implements Stats.
func (g *GlobalStats) NumDocs() int { return g.Docs }

// SumFieldLen implements Stats.
func (g *GlobalStats) SumFieldLen(f index.Field) uint64 { return g.SumLen[f] }

// DocFreq implements Stats. Terms that were not gathered count as absent.
func (g *GlobalStats) DocFreq(f index.Field, term string) int {
	return g.DF[FieldTerm{f, term}.Key()]
}

// LocalStats returns snap's statistics for the given terms.
func LocalStats(snap *index.Snapshot, terms []FieldTerm) GlobalStats {
	g := GlobalStats{Docs: snap.NumDocs(), DF: make(map[string]int, len(terms))}
	for f := index.Field(0); f < index.NumFields; f++ {
		g.SumLen[f] = snap.SumFieldLen(f)
	}
	for _, t := range terms {
		g.DF[t.Key()] = snap.DocFreq(t.Field, t.Term)
	}
	return g
}

// Add accumulates o into g.
func (g *GlobalStats) Add(o GlobalStats) {
	g.Docs += o.Docs
	for f := range g.SumLen {
		g.SumLen[f] += o.SumLen[f]
	}
	if g.DF == nil {
		g.DF = map[string]int{}
	}
	for k, v := range o.DF {
		g.DF[k] += v
	}
}
