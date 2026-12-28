package jsonschema

import (
	"encoding/json/jsontext"
	"slices"
	"strconv"
	"strings"
)

// Full is the dialect that enforces every keyword: the schema as Check
// reads it.
var Full = Dialect{Bounds: true, Lengths: true, Items: true, Pattern: true,
	Formats: []string{"email", "uri", "date-time"}}

// Lower writes s as JSON Schema in dialect d. A keyword d does not enforce
// is left out and said in the description instead.
func (s *Schema) Lower(d Dialect) []byte {
	w := &writer{d: d}
	w.schema(s)

	return w.out
}

// writer appends tokens of a lowered schema.
type writer struct {
	d   Dialect
	out []byte
}

// schema writes one schema; a nullable one is anyOf the value and null,
// the form every documented provider takes.
func (w *writer) schema(s *Schema) {
	if s.null {
		w.raw(`{"anyOf":[`)
		c := *s
		c.null = false
		doc := c.doc
		c.doc = ""
		w.schema(&c)
		w.raw(`,{"type":"null"}]`)
		w.desc(doc)
		w.raw(`}`)
		return
	}

	w.raw(`{"type":`)
	w.str(string(s.kind))

	// Write const and oneOf values as an enum, which every provider takes,
	// and say their labels.
	var notes []string
	if s.consts != nil {
		w.raw(`,"enum":[` + strings.Join(s.consts, ",") + `]`)
		var said []string
		for i, l := range s.labels {
			if l != "" {
				q, _ := jsontext.AppendQuote(nil, l)
				said = append(said, s.consts[i]+" is "+string(q))
			}
		}

		if said != nil {
			notes = append(notes, "Values: "+strings.Join(said, "; ")+".")
		}
	}

	// Say each limit the provider will not enforce.
	switch s.kind {
	case objectKind:
		w.raw(`,"properties":{`)
		var req []string
		for i, p := range s.props {
			if i > 0 {
				w.raw(`,`)
			}

			w.str(p.name)
			w.raw(`:`)
			w.schema(p.schema)
			if p.required {
				req = append(req, p.name)
			}
		}

		w.raw(`},"required":[`)
		for i, r := range req {
			if i > 0 {
				w.raw(`,`)
			}

			w.str(r)
		}

		w.raw(`],"additionalProperties":false`)
	case arrayKind:
		w.raw(`,"items":`)
		w.schema(s.items)
		notes = w.count("minItems", "maxItems", s.minLen, s.maxLen, w.d.Items, "items", notes)
	case stringKind:
		if len(s.enum) > 0 {
			w.raw(`,"enum":[`)
			for i, e := range s.enum {
				if i > 0 {
					w.raw(`,`)
				}

				w.str(e)
			}

			w.raw(`]`)
		}

		notes = w.count("minLength", "maxLength", s.minLen, s.maxLen, w.d.Lengths, "characters", notes)
		if s.patternText() != "" {
			if w.d.Pattern {
				w.raw(`,"pattern":`)
				w.str(s.patternText())
			} else {
				notes = append(notes, "Matches the regular expression "+s.patternText()+".")
			}
		}

		if s.format != "" {
			if slices.Contains(w.d.Formats, s.format) {
				w.raw(`,"format":`)
				w.str(s.format)
			} else {
				notes = append(notes, "Format: "+s.format+".")
			}
		}
	case integerKind, numberKind:
		if len(s.enum) > 0 {
			w.raw(`,"enum":[` + strings.Join(s.enum, ",") + `]`)
		}

		for _, b := range [][3]string{{"minimum", s.min, "At least "}, {"maximum", s.max, "At most "}} {
			switch {
			case b[1] == "":
			case w.d.Bounds:
				w.raw(`,"` + b[0] + `":` + b[1])
			default:
				notes = append(notes, b[2]+b[1]+".")
			}
		}
	}

	w.desc(strings.Join(append([]string{s.doc}, notes...), " "))
	w.raw(`}`)
}

// count writes a min and max count, or notes them.
func (w *writer) count(minKey, maxKey string, lo, hi int, enforced bool, unit string, notes []string) []string {
	if lo > 0 {
		if enforced {
			w.raw(`,"` + minKey + `":` + strconv.Itoa(lo))
		} else {
			notes = append(notes, "At least "+strconv.Itoa(lo)+" "+unit+".")
		}
	}

	if hi >= 0 {
		if enforced {
			w.raw(`,"` + maxKey + `":` + strconv.Itoa(hi))
		} else {
			notes = append(notes, "At most "+strconv.Itoa(hi)+" "+unit+".")
		}
	}

	return notes
}

// desc writes a description when there is one.
func (w *writer) desc(d string) {
	if d = strings.TrimSpace(d); d != "" {
		w.raw(`,"description":`)
		w.str(d)
	}
}

// raw appends JSON text.
func (w *writer) raw(s string) { w.out = append(w.out, s...) }

// str appends a JSON string.
func (w *writer) str(s string) { w.out, _ = jsontext.AppendQuote(w.out, s) }
