package trace

import "go.vel.build/velocity/internal/sqltext"

// maxStatements is the most statements whose cleaned text is kept.
const maxStatements = 4096

// maxCachedSQL is the longest statement whose cleaned text is kept.
const maxCachedSQL = 8 << 10

// cleanSQL returns the cleaned text of q for engine, kept for the next time
// unless q is over maxCachedSQL. The app's SQL is a constant, so the set of
// statements is bounded; maxStatements caps it all the same.
func (b *builder) cleanSQL(q, engine string) sqltext.Text {
	k := sqltext.Key{SQL: q, Engine: engine}
	if t, ok := b.sql[k]; ok {
		return t
	}

	t := sqltext.Clean(q, engine)
	if len(b.sql) < maxStatements && len(q) <= maxCachedSQL {
		b.sql[k] = t
	}

	return t
}
