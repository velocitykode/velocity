package db

import "strings"

// txWords are the words that start a statement which begins or ends a
// transaction, or marks a point in one.
var txWords = map[string]bool{
	"ABORT": true, "BEGIN": true, "COMMIT": true, "END": true,
	"RELEASE": true, "ROLLBACK": true, "SAVEPOINT": true, "START": true,
}

// routineWords are the words that make a CREATE statement hold a body of
// statements between BEGIN and END: a trigger or a BEGIN ATOMIC function.
var routineWords = map[string]bool{"TRIGGER": true, "FUNCTION": true, "PROCEDURE": true}

// txStatement returns the first statement in sql that begins or ends a
// transaction, and its line, skipping strings, quoted names, comments and
// the bodies of triggers and functions. Comments nest on Postgres, not on
// SQLite: e is the engine that runs sql.
func txStatement(sql string, e Engine) (string, int, bool) {
	// The scan's state: the line, whether the next word starts a
	// statement, and what the statement opened so far.
	line, start := 1, true
	var first string
	routine := false
	block, cases := 0, 0
	for i := 0; i < len(sql); {
		// A string, quoted name, comment or dollar-quoted body is skipped
		// whole, counting its lines.
		c, skip := sql[i], 0
		tag := ""
		if c == '$' {
			tag = dollarTag(sql[i:])
		}

		switch {
		case c == '\n':
			line++
			i++
		case c == '-' && strings.HasPrefix(sql[i:], "--"):
			skip = lineEnd(sql[i:])
		case c == '/' && strings.HasPrefix(sql[i:], "/*"):
			skip = skipComment(sql[i:], e == Postgres)
		case c == '\'' || c == '"' || c == '`':
			skip = skipQuoted(sql[i:], c, c == '\'' && escaped(sql, i))
		case c == '[':
			skip = skipTo(sql[i:], "]")
		case tag != "":
			skip = len(tag) + skipTo(sql[i+len(tag):], tag)
		case c == ';':
			// A semicolon in a trigger or function body does not end it.
			if block == 0 {
				start, first, routine = true, "", false
			}

			i++
		case wordStart(c):
			// Read the word.
			n := 1
			for n < len(sql[i:]) && wordByte(sql[i+n]) {
				n++
			}

			w := strings.ToUpper(sql[i : i+n])
			i += n

			// The first word of a statement says what it is.
			if start {
				if txWords[w] {
					return w, line, true
				}

				start, first = false, w
				continue
			}

			// A trigger or function body runs from BEGIN to its END; a CASE
			// in it has an END of its own.
			switch {
			case first == "CREATE" && routineWords[w]:
				routine = true
			case routine && w == "BEGIN":
				block++
			case block > 0 && w == "CASE":
				cases++
			case block > 0 && w == "END" && cases > 0:
				cases--
			case block > 0 && w == "END":
				block--
			}
		default:
			i++
		}

		line += strings.Count(sql[i:i+skip], "\n")
		i += skip
	}

	return "", 0, false
}

// lineEnd returns the length of s up to its first newline, or all of s.
func lineEnd(s string) int {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return i
	}

	return len(s)
}

// skipTo returns the length of s up to and including the first end after
// its first byte, or all of s.
func skipTo(s, end string) int {
	if i := strings.Index(s[1:], end); i >= 0 {
		return 1 + i + len(end)
	}

	return len(s)
}

// skipComment returns the length of the /* comment s starts with, nested
// ones included when nest is true, as Postgres reads them; without nest it
// ends at the first */, as SQLite reads it.
func skipComment(s string, nest bool) int {
	depth := 0
	for i := 0; i < len(s)-1; i++ {
		switch s[i : i+2] {
		case "/*":
			if depth == 0 || nest {
				depth++
			}

			i++
		case "*/":
			depth--
			i++
			if depth == 0 {
				return i + 1
			}
		}
	}

	return len(s)
}

// skipQuoted returns the length of the text quoted by q that s starts with.
// A doubled q stands for itself, and with backslash so does \q.
func skipQuoted(s string, q byte, backslash bool) int {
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

// escaped reports whether the quote at i opens a Postgres E-prefixed
// string, in which a backslash escapes.
func escaped(sql string, i int) bool {
	return i > 0 && (sql[i-1] == 'E' || sql[i-1] == 'e') && (i == 1 || !wordByte(sql[i-2]))
}

// dollarTag returns the $tag$ or $$ that opens a Postgres dollar-quoted
// string at the start of s, or "".
func dollarTag(s string) string {
	for i := 1; i < len(s); i++ {
		switch {
		case s[i] == '$':
			return s[:i+1]
		case !wordStart(s[i]) && (i == 1 || !wordByte(s[i])):
			return ""
		}
	}

	return ""
}

// wordStart reports whether c can start a word.
func wordStart(c byte) bool {
	return c == '_' || 'a' <= c && c <= 'z' || 'A' <= c && c <= 'Z'
}

// wordByte reports whether c can be in a word.
func wordByte(c byte) bool {
	return wordStart(c) || '0' <= c && c <= '9' || c == '$'
}
