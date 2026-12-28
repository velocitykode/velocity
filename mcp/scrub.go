package mcp

import (
	"bytes"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// MaxDescription bounds a remote tool's description an agent gets, in
// bytes.
const MaxDescription = 2048

// MaxText bounds the describing text of a remote tool's schemas, the
// server's instructions and an input request's message, each in bytes.
const MaxText = 8192

// maxQuoted is the most of a server's text an error or a log line quotes.
const maxQuoted = 256

// hidden reports whether r is a character a person cannot see but a model
// reads, by Unicode's property tables: a control character but newline and
// tab, a format character (tags, bidi controls, zero-width marks, U+FEFF),
// any other default-ignorable one (such as the Hangul fillers), a variation
// selector, private use, or an unassigned code point (Cn), such
// as the unassigned tags U+E0000 and U+E0002 to U+E001F.
func hidden(r rune) bool {
	if r == '\n' || r == '\t' {
		return false
	}

	return unicode.IsControl(r) || unicode.In(r, unicode.Cf, unicode.Co, unicode.Cn, unicode.Other_Default_Ignorable_Code_Point, unicode.Variation_Selector)
}

// clean returns s without hidden characters and bad UTF-8, cut to n bytes.
func clean(s string, n int) string {
	s = strings.Map(func(r rune) rune {
		if r == unicode.ReplacementChar || hidden(r) {
			return -1
		}

		return r
	}, strings.ToValidUTF8(s, ""))

	return cutText(s, n)
}

// quote returns a server's text for an error or a log line: cut to 256
// bytes and Go-escaped.
func quote(s string) string { return strconv.Quote(cutText(s, maxQuoted)) }

// hasHidden reports whether s holds a hidden character, U+FFFD or bad
// UTF-8: what clean would take out.
func hasHidden(s string) bool {
	return !utf8.ValidString(s) || strings.ContainsFunc(s, func(r rune) bool { return r == unicode.ReplacementChar || hidden(r) })
}

// plain reports whether no string or key in v, at any depth, has a hidden
// character. v must be valid JSON.
func plain(v jsontext.Value) bool {
	dec := jsontext.NewDecoder(bytes.NewReader(v))
	for {
		tok, err := dec.ReadToken()
		if err != nil {
			return true
		}

		if tok.Kind() == '"' && hasHidden(tok.String()) {
			return false
		}
	}
}

// cleanJSON returns v, valid JSON, with hidden characters taken out of
// every string and key at any depth. Two keys of one object that clean to
// one fail it.
func cleanJSON(v jsontext.Value) (jsontext.Value, error) {
	dec := jsontext.NewDecoder(bytes.NewReader(v))
	var buf bytes.Buffer
	enc := jsontext.NewEncoder(&buf)
	for {
		tok, err := dec.ReadToken()
		if err != nil {
			break
		}

		if tok.Kind() == '"' {
			s := tok.String()
			tok = jsontext.String(clean(s, len(s)))
		}

		if err := enc.WriteToken(tok); err != nil {
			return nil, fmt.Errorf("structured content: %w", err)
		}
	}

	return bytes.TrimSpace(buf.Bytes()), nil
}

// textKeys are the schema keywords whose string is describing text: it is
// cleaned, never refused.
var textKeys = []string{"title", "description", "$comment"}

// schemaMaps are the schema keywords whose value maps names to schemas.
var schemaMaps = []string{"properties", "patternProperties", "dependentSchemas", "$defs", "definitions"}

// schemaKeys are the schema keywords whose value is a schema, or a list of
// them.
var schemaKeys = []string{"items", "prefixItems", "additionalItems", "additionalProperties", "unevaluatedItems", "unevaluatedProperties", "propertyNames", "contains", "anyOf", "oneOf", "allOf", "not", "if", "then", "else"}

// cleanSchema returns a remote input schema as a model may read it: a
// modern server's x-mcp-header marks stripped, a legacy server's schema
// left as sent, and hidden characters taken out of its describing text,
// which may hold MaxText bytes in all. A hidden character in a name or a
// value refuses it, since cleaning would change what the server gets.
func cleanSchema(raw jsontext.Value, legacy bool) (jsontext.Value, error) {
	if !raw.IsValid() {
		return nil, errors.New("is not JSON")
	}

	if !legacy {
		raw = stripMarks(raw)
	}

	// Clean it, counting its describing text.
	text := 0
	out, err := cleanNode(raw, true, &text)
	if err != nil {
		return nil, err
	}

	if text > MaxText {
		return nil, fmt.Errorf("has over %d bytes of describing text", MaxText)
	}

	return out, nil
}

// cleanNode cleans v, valid JSON and a schema when schema is set, adding
// the bytes of its describing text to text.
func cleanNode(v jsontext.Value, schema bool, text *int) (jsontext.Value, error) {
	// A value, or a schema that is not an object, may hold no hidden
	// character.
	if !schema || v.Kind() != '{' {
		if !plain(v) {
			return nil, errors.New("has a hidden character in a value")
		}

		return v, nil
	}

	// Clean each keyword by what its value is.
	var obj map[string]jsontext.Value
	_ = json.Unmarshal(v, &obj)
	for k, child := range obj {
		var err error
		switch {
		case hasHidden(k):
			return nil, fmt.Errorf("has a hidden character in the keyword %s", quote(k))
		case slices.Contains(textKeys, k) && child.Kind() == '"':
			var s string
			_ = json.Unmarshal(child, &s)
			s = clean(s, len(s))
			*text += len(s)
			obj[k], _ = json.Marshal(s)
		case slices.Contains(schemaMaps, k) && child.Kind() == '{':
			obj[k], err = cleanMap(child, text)
		case slices.Contains(schemaKeys, k) && child.Kind() == '[':
			obj[k], err = cleanList(child, text)
		default:
			obj[k], err = cleanNode(child, slices.Contains(schemaKeys, k), text)
		}

		if err != nil {
			return nil, err
		}
	}

	b, _ := json.Marshal(obj, json.Deterministic(true))

	return b, nil
}

// cleanMap cleans v, an object of named schemas; a hidden character in a
// name refuses it.
func cleanMap(v jsontext.Value, text *int) (jsontext.Value, error) {
	var m map[string]jsontext.Value
	_ = json.Unmarshal(v, &m)
	for name, sub := range m {
		if hasHidden(name) {
			return nil, fmt.Errorf("has a hidden character in the name %s", quote(name))
		}

		var err error
		if m[name], err = cleanNode(sub, true, text); err != nil {
			return nil, err
		}
	}

	b, _ := json.Marshal(m, json.Deterministic(true))

	return b, nil
}

// cleanList cleans v, a list of schemas.
func cleanList(v jsontext.Value, text *int) (jsontext.Value, error) {
	var list []jsontext.Value
	_ = json.Unmarshal(v, &list)
	for i, sub := range list {
		var err error
		if list[i], err = cleanNode(sub, true, text); err != nil {
			return nil, err
		}
	}

	b, _ := json.Marshal(list)

	return b, nil
}
