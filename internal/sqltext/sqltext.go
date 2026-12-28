// Package sqltext cleans SQL for traces and events: literals become ?,
// comments go and runs of space become one, so no value leaves the app. Each
// engine quotes in its own way, so the text is read as its engine reads it.
package sqltext

import (
	"strings"
	"sync"
	"sync/atomic"
)

// sqlite is the name of the SQLite engine; any other is read as Postgres.
const sqlite = "sqlite"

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
	// A comment inside a comment makes it true, and so do quotes that can
	// be read in more than one way, such as those of a SQLite name [a'].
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
	// m holds the cleaned text by statement and engine.
	m sync.Map
	// n counts the statements kept.
	n atomic.Int32
}

// Key is a statement and the engine it runs on.
type Key struct{ SQL, Engine string }

// Clean returns the cleaned text of q for engine, kept for the next time.
func (c *Cache) Clean(q, engine string) Text {
	k := Key{q, engine}
	if t, ok := c.m.Load(k); ok {
		return t.(Text)
	}

	// Keep it while there is room; a full cache stops counting, so the
	// count never wraps.
	t := Clean(q, engine)
	if c.n.Load() < maxStatements && c.n.Add(1) <= maxStatements {
		c.m.Store(k, t)
	}

	return t
}

// Clean returns q with each string, dollar-quoted body and number
// replaced by ?, comments dropped and each run of space made one. It reads q
// as engine does, postgres or sqlite.
func Clean(q, engine string) Text {
	text, words, doubt := read(q, engine == sqlite)

	// Name the statement by its first word, and cut long text.
	op, _, _ := strings.Cut(text, " ")
	op = strings.ToUpper(op)
	w := writes(op, words) || doubt
	if len(text) > maxLen {
		text = text[:maxLen] + "..."
	}

	return Text{Op: op, Text: text, Writes: w}
}

// read returns q cleaned, the same with each name in double quotes emptied,
// since it is no command, and whether its quotes can be read in more than one
// way. The cleaned text ends there: what follows may be a value.
func read(q string, lite bool) (text, words string, doubt bool) {
	var out, bare strings.Builder
	space, nested := false, false
	put := func(s, word string) {
		if space && out.Len() > 0 {
			if !doubt {
				out.WriteByte(' ')
			}

			bare.WriteByte(' ')
		}

		space = false
		if !doubt {
			out.WriteString(s)
		}

		bare.WriteString(word)
	}

	// hide puts ? for word, and hides what follows it.
	hide := func(word string) {
		put("?", word)
		doubt = true
	}

	// escapes is true after a string with backslashes: in Postgres one on a
	// later line goes on with it, at end.
	escapes, end := false, 0
	for i := 0; i < len(q); {
		// Skip space and comments. Only Postgres nests comments and ends a
		// line at a \r alone.
		s, c := q[i:], q[i]
		switch {
		case strings.IndexByte(" \t\n\r\f\v", c) >= 0:
			space = true
			i++
			continue
		case strings.HasPrefix(s, "--"):
			n := lineLen(s, lite)
			if n < len(s) && s[n] == '\r' && !strings.HasPrefix(s[n:], "\r\n") {
				hide("")
			}

			space = true
			i += n
			continue
		case strings.HasPrefix(s, "/*"):
			n, inner := commentLen(s, lite)
			if other, _ := commentLen(s, !lite); other != n && lite {
				hide("")
			}

			space, nested = true, nested || inner
			i += n
			continue
		}

		// Read one token of n bytes; after tells that it goes on with a name
		// such as é.
		after := i > 0 && q[i-1] >= 0x80
		n, again := 1, escapes && strings.ContainsAny(q[end:i], "\r\n")
		escapes = false
		switch {
		case c == '\'':
			// A backslash escapes in an E'...' of Postgres alone.
			afterE := i > 0 && (q[i-1] == 'E' || q[i-1] == 'e')
			escapes = !lite && (again || afterE && (i == 1 || !inName(q[i-2])))
			n, _ = quotedLen(s, escapes)
			end = i + n
			put("?", "?")
			other, _ := quotedLen(s, afterE)
			doubt = doubt || other != n
		case c == '"' || c == '`':
			// Postgres has no quote `.
			var closed bool
			n, closed = quotedLen(s, false)
			word := s[:n]
			if quotedName(word) {
				word = `""`
			}

			if !closed || c == '`' && !lite && !plainName(s[:n]) {
				hide(word)
			} else {
				put(s[:n], word)
			}
		case c == '[' && lite && oddName(s[:bracketLen(s)]):
			n = bracketLen(s)
			hide("[]")
		case lite && !after && oddName(s[:variableLen(s)]):
			n = variableLen(s)
			hide("$")
		case c == '$' && lite && !after && dollarTag(s) != "":
			hide("?")
		case c == '$' && dollarTag(s) != "":
			// Some read the $a$ of é$a$ as a tag, and that of $é$ as none.
			tag := dollarTag(s)
			if at := strings.Index(s[len(tag):], tag); !after {
				n = len(s)
				if at >= 0 {
					n = 2*len(tag) + at
				}
			}

			put("?", "?")
			doubt = doubt || after || strings.ContainsFunc(tag, func(r rune) bool { return r >= 0x80 })
		case isDigit(c) && (i == 0 || !isWord(q[i-1])):
			for n < len(s) && (isWord(s[n]) || s[n] == '.') {
				n++
			}

			put("?", "?")
			doubt = doubt || strings.Contains(s[:n], "$")
		case isWord(c):
			for n < len(s) && isWord(s[n]) {
				n++
			}

			// Postgres ends the word $1 before a $a$.
			if c == '$' && n > 1 && isDigit(s[1]) && strings.Contains(s[1:n], "$") {
				hide(s[:n])
			} else {
				put(s[:n], s[:n])
			}
		default:
			put(s[:1], s[:1])
		}

		i += n
	}

	return out.String(), bare.String(), doubt || nested
}

// inName reports whether c can be in a name of Postgres.
func inName(c byte) bool { return isWord(c) || c >= 0x80 }

// plainName reports whether s, a name in quotes, holds letters, digits and
// spaces alone.
func plainName(s string) bool {
	return !strings.ContainsFunc(s[1:max(1, len(s)-1)], func(r rune) bool { return r < 0x80 && r != ' ' && !isWord(byte(r)) })
}

// bracketLen returns the length of the [name] s starts with, or all of s
// when it is not closed. SQLite ends it at the first ].
func bracketLen(s string) int {
	if i := strings.IndexByte(s, ']'); i >= 0 {
		return i + 1
	}

	return len(s)
}

// oddName reports whether s, a [name] or a variable, is not closed or holds
// what opens a string or a comment elsewhere.
func oddName(s string) bool {
	if s == "" {
		return false
	}

	last := s[len(s)-1]

	return last != ']' && last != ')' || strings.ContainsAny(s, "'\"`") || strings.Contains(s, "--") || strings.Contains(s, "/*")
}

// variableLen returns the length of the variable s starts with when it ends
// in ( ), as in $a(b), or 0 for any other. SQLite takes any byte but a space
// in there; what follows one that is not closed is not read.
func variableLen(s string) int {
	if !strings.ContainsRune("$@:#", rune(s[0])) {
		return 0
	}

	n := 1
	for n < len(s) && (isWord(s[n]) || s[n] >= 0x80 || strings.HasPrefix(s[n:], "::")) {
		if s[n] == ':' {
			n++
		}

		n++
	}

	if n == 1 || n == len(s) || s[n] != '(' {
		return 0
	}

	if i := strings.IndexAny(s[n:], ") \t\n\f\r"); i >= 0 && s[n+i] == ')' {
		return n + i + 1
	}

	return len(s)
}

// quotedName reports whether s is a plain name in double quotes, other than
// a function that writes. One with a space or a sign in it is not plain.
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

// lineLen returns the length of s up to the end of its first line, or all
// of s. A \r alone ends a line in Postgres and not in SQLite.
func lineLen(s string, lite bool) int {
	ends := "\r\n"
	if lite {
		ends = "\n"
	}

	if i := strings.IndexAny(s, ends); i >= 0 {
		return i
	}

	return len(s)
}

// commentLen returns the length of the /* comment s starts with, and whether
// it holds another. Postgres nests them; SQLite ends one at its first */.
func commentLen(s string, lite bool) (int, bool) {
	if lite {
		n := len(s)
		if i := strings.Index(s[2:], "*/"); i >= 0 {
			n = i + 4
		}

		return n, strings.Contains(s[2:n], "/*")
	}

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

// quotedLen returns the length of the quoted text s starts with, and whether
// it is closed. A doubled quote stands for itself, and with backslash so does
// \q.
func quotedLen(s string, backslash bool) (int, bool) {
	q := s[0]
	for i := 1; i < len(s); i++ {
		switch {
		case backslash && s[i] == '\\':
			i++
		case s[i] == q && i+1 < len(s) && s[i+1] == q:
			i++
		case s[i] == q:
			return i + 1, true
		}
	}

	return len(s), false
}

// dollarTag returns the $tag$ or $$ that opens a dollar-quoted string at
// the start of s, or "" for anything else, such as the placeholder $1.
func dollarTag(s string) string {
	for i := 1; i < len(s); i++ {
		switch c := s[i]; {
		case c == '$':
			return s[:i+1]
		case c == '_' || c >= 0x80 || 'a' <= c && c <= 'z' || 'A' <= c && c <= 'Z':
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
