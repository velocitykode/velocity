// Package sqltext cleans SQL for traces and events: literals become ?,
// comments go and runs of space become one, so no value leaves the app.
package sqltext

import (
	"strings"
	"sync"
	"sync/atomic"
)

// maxLen is the longest cleaned text kept; longer text is cut.
const maxLen = 2048

// maxStatements is the most statements a Cache keeps.
const maxStatements = 4096

// Text is a statement as a span or an event shows it.
type Text struct {
	// Op is its first word in upper case, such as SELECT.
	Op string
	// Text is the statement with its literals replaced by ?, its runs of
	// space made one, and cut at maxLen.
	Text string
	// Writes is true unless the statement only reads: it starts with
	// SELECT, WITH, VALUES, TABLE, SHOW or EXPLAIN and holds none of the
	// words that change data or schema, such as INSERT, UPDATE or DROP,
	// SELECT ... FOR UPDATE and nextval included. A name in double quotes,
	// such as a column "copy", is no such word. It reads words, not what
	// a function does: a SELECT of a function that writes reads as false.
	// A comment inside a comment makes it true, as SQLite reads the text
	// after the inner */. So does such a word that shows only when [ ] holds
	// a name, as in SQLite.
	Writes bool
}

// reads are the first words of a statement that may only read.
var reads = map[string]bool{"SELECT": true, "WITH": true, "VALUES": true, "TABLE": true, "SHOW": true, "EXPLAIN": true}

// changes are the words of a statement that change data or schema.
var changes = map[string]bool{
	"INSERT": true, "UPDATE": true, "DELETE": true, "MERGE": true, "UPSERT": true, "REPLACE": true,
	"CREATE": true, "ALTER": true, "DROP": true, "TRUNCATE": true, "RENAME": true,
	"GRANT": true, "REVOKE": true, "COPY": true, "LOCK": true, "VACUUM": true, "REINDEX": true,
	"ANALYZE": true, "CLUSTER": true, "REFRESH": true, "CALL": true, "DO": true, "INTO": true,
	"NEXTVAL": true, "SETVAL": true,
}

// writes reports whether t, cleaned text with its quoted names emptied, may
// write, by its words.
func writes(op, t string) bool {
	if !reads[op] {
		return true
	}

	for w := range strings.FieldsFuncSeq(t, func(r rune) bool { return !isWord(byte(r)) || r > 127 }) {
		if changes[strings.ToUpper(w)] {
			return true
		}
	}

	return false
}

// Cache keeps the cleaned text of each statement seen, at most 4096. It is
// safe for many goroutines.
type Cache struct {
	// m holds the cleaned text by statement.
	m sync.Map
	// n counts the statements kept.
	n atomic.Int32
}

// Clean returns the cleaned text of q, kept for the next time.
func (c *Cache) Clean(q string) Text {
	if t, ok := c.m.Load(q); ok {
		return t.(Text)
	}

	// Keep it while there is room; a full cache stops counting, so the
	// count never wraps.
	t := Clean(q)
	if c.n.Load() < maxStatements && c.n.Add(1) <= maxStatements {
		c.m.Store(q, t)
	}

	return t
}

// Clean returns q with each string, dollar-quoted body and number
// replaced by ?, comments dropped and each run of space made one.
func Clean(q string) Text {
	text, words, nested := read(q, false)

	// Name the statement by its first word.
	op, _, _ := strings.Cut(text, " ")
	op = strings.ToUpper(op)
	w := writes(op, words) || nested

	// In SQLite [a'] is a name and opens no string: read it that way too.
	if !w && strings.Contains(q, "[") {
		_, words, nested = read(q, true)
		w = writes(op, words) || nested
	}

	// Cut long text.
	if len(text) > maxLen {
		text = text[:maxLen] + "..."
	}

	return Text{Op: op, Text: text, Writes: w}
}

// read returns q cleaned, the same with each name in double quotes emptied,
// since it is no command, and whether a comment holds another. With brackets,
// a name in [ ] is emptied too.
func read(q string, brackets bool) (text, words string, nested bool) {
	var out, bare strings.Builder
	space := false
	put := func(s string) {
		if space && out.Len() > 0 {
			out.WriteByte(' ')
			bare.WriteByte(' ')
		}

		space = false
		out.WriteString(s)
		if quotedName(s) {
			s = `""`
		}

		bare.WriteString(s)
	}

	for i := 0; i < len(q); {
		c := q[i]
		switch {
		case c == ' ' || c == '\t' || c == '\n' || c == '\r':
			space = true
			i++
		case strings.HasPrefix(q[i:], "--"):
			i += lineLen(q[i:])
			space = true
		case strings.HasPrefix(q[i:], "/*"):
			n, inner := commentLen(q[i:])
			i += n
			space, nested = true, nested || inner
		case brackets && c == '[':
			n := strings.IndexByte(q[i:], ']') + 1
			if n == 0 {
				n = len(q) - i
			}

			i += n
			put("[]")
		case c == '\'':
			i += quotedLen(q[i:], i > 0 && (q[i-1] == 'E' || q[i-1] == 'e'))
			put("?")
		case c == '"' || c == '`':
			n := quotedLen(q[i:], false)
			put(q[i : i+n])
			i += n
		case c == '$' && dollarTag(q[i:]) != "":
			tag := dollarTag(q[i:])
			end := strings.Index(q[i+len(tag):], tag)
			if end < 0 {
				i = len(q)
			} else {
				i += 2*len(tag) + end
			}

			put("?")
		case isDigit(c) && (i == 0 || !isWord(q[i-1])):
			n := 1
			for n < len(q[i:]) && (isWord(q[i+n]) || q[i+n] == '.') {
				n++
			}

			i += n
			put("?")
		case isWord(c):
			n := 1
			for n < len(q[i:]) && isWord(q[i+n]) {
				n++
			}

			put(q[i : i+n])
			i += n
		default:
			put(q[i : i+1])
			i++
		}
	}

	return out.String(), bare.String(), nested
}

// quotedName reports whether s is a plain name in double quotes, other than
// a function that writes. One with a space or a sign in it is not plain: an
// engine may see its quotes elsewhere, such as SQLite in [a"].
func quotedName(s string) bool {
	if len(s) < 2 || s[0] != '"' || s[len(s)-1] != '"' {
		return false
	}

	name := s[1 : len(s)-1]
	for i := range len(name) {
		if !isWord(name[i]) {
			return false
		}
	}

	return !strings.EqualFold(name, "nextval") && !strings.EqualFold(name, "setval")
}

// lineLen returns the length of s up to its first newline, or all of s.
func lineLen(s string) int {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return i
	}

	return len(s)
}

// commentLen returns the length of the /* comment s starts with, nested
// ones included as Postgres reads them, and whether it holds one. SQLite
// ends a comment at its first */, so a nested one hides text it runs.
func commentLen(s string) (int, bool) {
	depth, nested := 0, false
	for i := 0; i < len(s)-1; i++ {
		switch s[i : i+2] {
		case "/*":
			depth++
			nested = nested || depth > 1
			i++
		case "*/":
			depth--
			i++
			if depth == 0 {
				return i + 1, nested
			}
		}
	}

	return len(s), nested
}

// quotedLen returns the length of the quoted text s starts with. A doubled
// quote stands for itself, and with backslash so does \q.
func quotedLen(s string, backslash bool) int {
	q := s[0]
	for i := 1; i < len(s); i++ {
		switch {
		case backslash && s[i] == '\\':
			i++
		case s[i] == q && i+1 < len(s) && s[i+1] == q:
			i++
		case s[i] == q:
			return i + 1
		}
	}

	return len(s)
}

// dollarTag returns the $tag$ or $$ that opens a dollar-quoted string at
// the start of s, or "" for anything else, such as the placeholder $1.
func dollarTag(s string) string {
	for i := 1; i < len(s); i++ {
		switch c := s[i]; {
		case c == '$':
			return s[:i+1]
		case c == '_' || 'a' <= c && c <= 'z' || 'A' <= c && c <= 'Z':
		case isDigit(c) && i > 1:
		default:
			return ""
		}
	}

	return ""
}

// isDigit reports whether c is a decimal digit.
func isDigit(c byte) bool { return '0' <= c && c <= '9' }

// isWord reports whether c can be in a word or a placeholder.
func isWord(c byte) bool {
	return c == '_' || c == '$' || isDigit(c) || 'a' <= c && c <= 'z' || 'A' <= c && c <= 'Z'
}
