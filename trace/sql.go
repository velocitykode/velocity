package trace

import "go.vel.build/velocity/internal/sqltext"

// maxStatements is the most statements whose cleaned text is kept.
const maxStatements = 4096

// maxCachedSQL is the longest statement whose cleaned text is kept.
const maxCachedSQL = 8 << 10

// cleanSQL returns the cleaned text of q, kept for the next time unless q
// is over maxCachedSQL. The app's SQL is a constant, so the set of
// statements is bounded; maxStatements caps it all the same.
func (b *builder) cleanSQL(q string) sqltext.Text {
	if t, ok := b.sql[q]; ok {
		return t
	}

	t := sqltext.Clean(q)
	if len(b.sql) < maxStatements && len(q) <= maxCachedSQL {
		b.sql[q] = t
	}

	return t
}
