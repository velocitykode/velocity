// Package jsonschema builds the JSON Schema of a Go type, checks JSON
// against it, and writes it in the subset a model provider takes.
package jsonschema

import (
	"bytes"
	"cmp"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"math"
	"math/big"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"go.vel.build/velocity/problem"
	"go.vel.build/velocity/validate"
)

// maxDepth is the most levels of nesting a schema may have, the most
// OpenAI documents for structured outputs.
const maxDepth = 10

// maxReply is the most bytes of JSON Check reads, the same as validate.MaxBody.
const maxReply = validate.MaxBody

// kind is a JSON type.
type kind string

// The JSON types a schema may name.
const (
	objectKind  kind = "object"
	arrayKind   kind = "array"
	stringKind  kind = "string"
	integerKind kind = "integer"
	numberKind  kind = "number"
	booleanKind kind = "boolean"
)

// Schema is the shape and limits of one JSON value.
type Schema struct {
	kind     kind
	null     bool
	doc      string
	props    []prop
	items    *Schema
	enum     []string
	min, max string
	minLen   int
	maxLen   int // -1 is no limit
	regex    *regexp.Regexp
	format   string
	consts   []string // the JSON values allowed, compared exactly; nil is any
	labels   []string // a label per consts value, "" where it has none

	lo, hi *big.Float // min and max as Check compares them; nil is no bound

	// index is each property's place in props by name, from From or Parse;
	// nil for a schema built by hand, which is searched in order.
	index map[string]int

	// pattern is the pattern as written, when Parse or Read read it; Read
	// leaves regex nil.
	pattern string
	// patterns are the distinct patterns of a schema Read read.
	patterns []string
	// inst and bytes are what a schema Parse read cost: its patterns'
	// compiled size, in maxInst's units, and its size expanded.
	inst, bytes int
}

// Cost returns what reading s cost: its patterns' compiled size, at least
// that when Read read it, and its size with $refs expanded. A schema From
// built costs nothing.
func (s *Schema) Cost() (inst, bytes int) { return s.inst, s.bytes }

// patternText returns the pattern as the schema wrote it.
func (s *Schema) patternText() string {
	if s.pattern == "" && s.regex != nil {
		return s.regex.String()
	}

	return s.pattern
}

// prop is one property of an object.
type prop struct {
	name     string
	required bool
	schema   *Schema
}

// Dialect says which keywords a provider enforces; the rest are written
// into the description, so the model is still told.
type Dialect struct {
	Bounds  bool     // minimum and maximum
	Lengths bool     // minLength and maxLength
	Items   bool     // minItems and maxItems of any value
	Pattern bool     // pattern
	Formats []string // the format values it takes
}

// types caches From per type.
var types sync.Map

// entry is a types value.
type entry struct {
	s   *Schema
	err error
}

// From returns the schema of t, a struct, reading its tags once.
func From(t reflect.Type) (*Schema, error) {
	if v, ok := types.Load(t); ok {
		e := v.(entry)
		return e.s, e.err
	}

	// Only an object may be the root: providers take no other.
	var s *Schema
	var err error
	if t.Kind() != reflect.Struct || t == reflect.TypeFor[time.Time]() {
		err = fmt.Errorf("jsonschema: %s is not a struct", t)
	} else {
		s, err = build(t, "", 1, nil)
		if err != nil {
			err = fmt.Errorf("jsonschema: %w", err)
		}
	}

	v, _ := types.LoadOrStore(t, entry{s, err})
	e := v.(entry)

	return e.s, e.err
}

// build returns the schema of t with the options of tag.
func build(t reflect.Type, tag string, depth int, seen []reflect.Type) (*Schema, error) {
	// Refuse what no provider can follow.
	if depth > maxDepth {
		return nil, fmt.Errorf("%s nests deeper than %d", t, maxDepth)
	}

	// A pointer is the value or null.
	s := &Schema{maxLen: -1}
	if t.Kind() == reflect.Pointer {
		s.null = true
		t = t.Elem()
	}

	if slices.Contains(seen, t) {
		return nil, fmt.Errorf("%s refers to itself", t)
	}

	// Map the Go kind to a JSON type, with the limits of its size.
	switch {
	case t == reflect.TypeFor[time.Time]():
		s.kind, s.format = stringKind, "date-time"
	case t.Kind() == reflect.Struct:
		if err := buildObject(s, t, depth, append(seen, t)); err != nil {
			return nil, err
		}
	case (t.Kind() == reflect.Slice || t.Kind() == reflect.Array) && t.Elem().Kind() == reflect.Uint8:
		return nil, fmt.Errorf("%s is base64 text in JSON, not a list; use a string", t)
	case t.Kind() == reflect.Slice || t.Kind() == reflect.Array:
		items, err := build(t.Elem(), "", depth+1, seen)
		if err != nil {
			return nil, err
		}

		s.kind, s.items = arrayKind, items
		if t.Kind() == reflect.Array {
			s.minLen, s.maxLen = t.Len(), t.Len()
		}
	case t.Kind() == reflect.String:
		s.kind = stringKind
	case t.Kind() == reflect.Bool:
		s.kind = booleanKind
	case t.Kind() >= reflect.Int && t.Kind() <= reflect.Int64:
		shift := 64 - t.Bits()
		s.kind, s.min, s.max = integerKind, strconv.FormatInt(math.MinInt64>>shift, 10), strconv.FormatInt(math.MaxInt64>>shift, 10)
		s.lo, _ = parseNum(s.min)
		s.hi, _ = parseNum(s.max)
	case t.Kind() >= reflect.Uint && t.Kind() <= reflect.Uint64:
		s.kind, s.min, s.max = integerKind, "0", strconv.FormatUint(math.MaxUint64>>(64-t.Bits()), 10)
		s.lo, _ = parseNum(s.min)
		s.hi, _ = parseNum(s.max)
	case t.Kind() == reflect.Float32 || t.Kind() == reflect.Float64:
		s.kind = numberKind
	default:
		return nil, fmt.Errorf("%s has no JSON Schema", t)
	}

	// Apply the field's own limits.
	if err := s.apply(tag); err != nil {
		return nil, fmt.Errorf("%s: %w", t, err)
	}

	return s, nil
}

// buildObject fills s with the exported fields of struct t.
func buildObject(s *Schema, t reflect.Type, depth int, seen []reflect.Type) error {
	s.kind = objectKind
	for f := range t.Fields() {
		name, opts, comma := strings.Cut(f.Tag.Get("json"), ",")
		switch {
		case name == "-" && !comma:
			continue
		case f.Anonymous:
			return fmt.Errorf("%s.%s is embedded; name the field", t, f.Name)
		case !f.IsExported():
			continue
		case strings.Contains(opts, "string") || strings.Contains(opts, "inline") || strings.Contains(opts, "unknown") ||
			strings.Contains(opts, "embed"):
			return fmt.Errorf("%s.%s has a json option the schema cannot show", t, f.Name)
		}

		ps, err := build(f.Type, f.Tag.Get("schema"), depth+1, seen)
		if err != nil {
			return fmt.Errorf("%s.%s: %w", t, f.Name, err)
		}

		// Two fields of one name would decode one way and be told another.
		name = cmp.Or(name, f.Name)
		if s.prop(name) >= 0 {
			return fmt.Errorf("%s has two fields named %q", t, name)
		}

		ps.doc = f.Tag.Get("doc")
		s.addProp(prop{name: name, required: true, schema: ps})
	}

	return nil
}

// addProp adds p to s's properties and to their index by name.
func (s *Schema) addProp(p prop) {
	if s.index == nil {
		s.index = map[string]int{}
	}

	s.index[p.name] = len(s.props)
	s.props = append(s.props, p)
}

// prop returns the place in s.props of the property name, or -1.
func (s *Schema) prop(name string) int {
	if s.index == nil {
		return slices.IndexFunc(s.props, func(p prop) bool { return p.name == name })
	}

	if i, ok := s.index[name]; ok {
		return i
	}

	return -1
}

// apply reads a schema tag such as "min=1,max=5" or "oneof=a|b".
// pattern takes the rest of the tag, so it must come last.
func (s *Schema) apply(tag string) error {
	for tag != "" {
		var opt string
		if strings.HasPrefix(tag, "pattern=") {
			opt, tag = tag, ""
		} else {
			opt, tag, _ = strings.Cut(tag, ",")
		}

		key, val, _ := strings.Cut(opt, "=")
		var err error
		switch {
		case key == "min" && s.numeric():
			s.min, s.lo, err = limit(val)
		case key == "max" && s.numeric():
			s.max, s.hi, err = limit(val)
		case key == "minlen" && (s.kind == stringKind || s.kind == arrayKind):
			s.minLen, err = strconv.Atoi(val)
		case key == "maxlen" && (s.kind == stringKind || s.kind == arrayKind):
			s.maxLen, err = strconv.Atoi(val)
		case key == "oneof" && (s.kind == stringKind || s.kind == integerKind):
			s.enum = strings.Split(val, "|")
			err = s.checkEnum()
		case key == "pattern" && s.kind == stringKind:
			s.regex, err = regexp.Compile(val)
		case (key == "email" || key == "url") && s.kind == stringKind && val == "":
			s.format = map[string]string{"email": "email", "url": "uri"}[key]
		default:
			err = fmt.Errorf("schema option %q does not fit a %s", opt, s.kind)
		}

		if err != nil {
			return err
		}
	}

	return nil
}

// numeric reports whether s is a number or an integer.
func (s *Schema) numeric() bool { return s.kind.numeric() }

// checkEnum refuses values that differ only in case, since Check folds
// case, and integers that are not plain JSON integers.
func (s *Schema) checkEnum() error {
	for i, v := range s.enum {
		if s.kind == integerKind {
			if _, err := strconv.ParseInt(v, 10, 64); err != nil || !jsontext.Value(v).IsValid() {
				return fmt.Errorf("oneof value %q is not an integer", v)
			}
		}

		for _, w := range s.enum[:i] {
			if strings.EqualFold(v, w) {
				return fmt.Errorf("oneof values %q and %q differ only in case", w, v)
			}
		}
	}

	return nil
}

// limit returns v and its value if v is a JSON number in range, the
// form a bound is kept in.
func limit(v string) (string, *big.Float, error) {
	if !jsontext.Value(v).IsValid() || jsontext.Value(v).Kind() != '0' {
		return "", nil, fmt.Errorf("%q is not a number", v)
	}

	x, ok := parseNum(v)
	if !ok {
		return "", nil, fmt.Errorf("%q is out of range", v)
	}

	return v, x, nil
}

// parseNum returns the value of v, a JSON number, in 256 bits. It fails
// when the exponent overflows or rounds a non-zero value to zero.
func parseNum(v string) (*big.Float, bool) {
	x, _, err := big.ParseFloat(v, 10, 256, big.ToNearestEven)
	if err != nil || x.IsInf() {
		return nil, false
	}

	// A zero result must come from zero digits, not from underflow.
	mant, _, _ := strings.Cut(strings.ToLower(v), "e")
	if x.Sign() == 0 && strings.ContainsAny(mant, "123456789") {
		return nil, false
	}

	return x, true
}

// Check reads raw, the JSON a model wrote, and records each value that
// breaks s in errs. A string enum value that differs only in case is
// rewritten to the schema's, so the returned JSON may differ from raw.
func (s *Schema) Check(raw []byte, errs *validate.Errors) []byte {
	return s.CheckWith(raw, errs, nil)
}

// CheckWith is Check of a schema Read read, with the patterns Build built.
// It builds one that built lacks for this check alone.
func (s *Schema) CheckWith(raw []byte, errs *validate.Errors, built Patterns) []byte {
	// Refuse a reply too big to read.
	if len(raw) > maxReply {
		errs.Add("", "The reply is too long.")
		return raw
	}

	// Refuse a reply that is not one JSON value, before any field is checked.
	if !jsontext.Value(raw).IsValid() {
		errs.Add("", "The reply is not valid JSON.")
		return raw
	}

	c := newChecker(raw, errs)
	c.built = built

	return c.check(s, raw)
}

// checker walks a reply that is valid JSON.
type checker struct {
	dec   *jsontext.Decoder
	errs  *validate.Errors
	n     int // details offered to errs, those already there included
	steps int // values walked and required names looked at

	built Patterns // the caller's, only read
	own   Patterns // those this check built
}

// noMatch matches no text.
var noMatch = regexp.MustCompile(`[^\x00-\x{10FFFF}]`)

// regex returns the pattern of s, built once per check when neither s nor
// the caller holds it, or nil when s has none.
func (c *checker) regex(s *Schema) *regexp.Regexp {
	if s.regex != nil || s.pattern == "" {
		return s.regex
	}

	if re := cmp.Or(c.built[s.pattern], c.own[s.pattern]); re != nil {
		return re
	}

	// Build it; one that does not build, as Build would have said, matches
	// nothing.
	re, err := buildPattern(s.pattern)
	if err != nil {
		re = noMatch
	}

	if c.own == nil {
		c.own = Patterns{}
	}

	c.own[s.pattern] = re

	return re
}

// newChecker returns a checker of raw that records in errs.
func newChecker(raw []byte, errs *validate.Errors) *checker {
	c := &checker{dec: jsontext.NewDecoder(bytes.NewReader(raw)), errs: errs}

	// Count what errs holds already; a truncated list is full.
	if f, ok := errors.AsType[*problem.Fields](errs.Err()); ok {
		c.n = len(f.List)
		if f.Truncated {
			c.n = problem.MaxFields + 1
		}
	}

	return c
}

// check walks the reply beside s and returns it rewritten. Once errs is
// full the walk stops and raw is returned: the reply is refused anyway.
func (c *checker) check(s *Schema, raw []byte) []byte {
	out := c.walk(s, nil)
	if c.full() {
		return raw
	}

	return out
}

// add records detail for key.
func (c *checker) add(key, detail string) {
	c.n++
	c.errs.Add(key, detail)
}

// full reports whether errs has dropped a detail, so no more can be kept.
// The detail past problem.MaxFields is offered first, which marks the
// list truncated.
func (c *checker) full() bool { return c.n > problem.MaxFields }

// walk checks the next value against s at path and returns it, rewritten
// where an enum's case was folded.
func (c *checker) walk(s *Schema, path []string) jsontext.Value {
	c.steps++
	key := strings.Join(path, ".")

	// An object or a list the schema expects is walked member by member.
	switch k := c.dec.PeekKind(); {
	case k == '{' && s.kind == objectKind:
		return c.object(s, path, key)
	case k == '[' && s.kind == arrayKind:
		return c.array(s, path, key)
	}

	v, _ := c.dec.ReadValue()
	v = slices.Clone(v)

	// Null fits a nullable value only.
	if v.Kind() == 'n' {
		if !s.null {
			c.add(key, "This field is required.")
		}

		return v
	}

	switch s.kind {
	case objectKind:
		c.add(key, "Must be an object.")
	case arrayKind:
		c.add(key, "Must be a list.")
	case stringKind:
		return c.string(s, v, key)
	case integerKind, numberKind:
		c.number(s, v, key)
	case booleanKind:
		switch {
		case v.Kind() != 't' && v.Kind() != 'f':
			c.add(key, "Must be true or false.")
		case !s.allows(v):
			c.add(key, "Choose one of the listed values.")
		}
	}

	return v
}

// allows reports whether v, a JSON value of s's kind, is one of s.consts,
// or s has none.
func (s *Schema) allows(v jsontext.Value) bool {
	return s.consts == nil || slices.ContainsFunc(s.consts, func(c string) bool { return equal(jsontext.Value(c), v) })
}

// equal reports whether a and b are one JSON value: text by its
// characters, numbers by value, true and false as written.
func equal(a, b jsontext.Value) bool {
	switch {
	case a.Kind() != b.Kind():
		return false
	case a.Kind() == '"':
		var x, y string
		_ = jsonUnquote(a, &x)
		_ = jsonUnquote(b, &y)

		return x == y
	case a.Kind() == '0':
		x, okx := decimalOf(string(a))
		y, oky := decimalOf(string(b))

		return okx && oky && x == y
	}

	return string(a) == string(b)
}

// decimal is a JSON number exactly: its sign, its digits with no leading or
// trailing zero, and the power of ten they are scaled by. Zero has no
// digits and no sign.
type decimal struct {
	neg    bool
	digits string
	exp    int64
}

// decimalOf returns the decimal of n, JSON number text, or false when its
// exponent does not fit an int64.
func decimalOf(n string) (decimal, bool) {
	// Split the sign, the digits and the exponent.
	var d decimal
	n, d.neg = strings.CutPrefix(n, "-")
	mant, e, hasExp := strings.Cut(strings.ToLower(n), "e")
	if hasExp {
		var err error
		if d.exp, err = strconv.ParseInt(e, 10, 64); err != nil {
			return decimal{}, false
		}
	}

	// Drop the point, scaling by the digits after it.
	whole, frac, _ := strings.Cut(mant, ".")
	if d.exp-int64(len(frac)) > d.exp {
		return decimal{}, false
	}

	d.exp -= int64(len(frac))
	digits := strings.TrimLeft(whole+frac, "0")

	// Trailing zeros scale up instead.
	trimmed := strings.TrimRight(digits, "0")
	if d.exp+int64(len(digits)-len(trimmed)) < d.exp {
		return decimal{}, false
	}

	d.exp += int64(len(digits) - len(trimmed))
	d.digits = trimmed
	if d.digits == "" {
		return decimal{}, true
	}

	return d, true
}

// maxIntText bounds the digits of an integer a const may name.
const maxIntText = 64

// integerText returns n, JSON number text, as plain integer text, or false
// when it is not a whole number or has more than maxIntText digits.
func integerText(n string) (string, bool) {
	d, ok := decimalOf(n)
	switch {
	case !ok || d.exp < 0:
		return "", false
	case d.digits == "":
		return "0", true
	case d.exp > maxIntText || int64(len(d.digits))+d.exp > maxIntText:
		return "", false
	}

	text := d.digits + strings.Repeat("0", int(d.exp))
	if d.neg {
		text = "-" + text
	}

	return text, true
}

// object checks the object at the decoder member by member.
func (c *checker) object(s *Schema, path []string, key string) jsontext.Value {
	_, _ = c.dec.ReadToken()

	// A name is next until the object ends; a read error ends it too.
	var out bytes.Buffer
	out.WriteByte('{')
	seen := map[string]bool{}
	unknown := 0
	for !c.full() && c.dec.PeekKind() == '"' {
		tok, _ := c.dec.ReadToken()
		name := tok.String()
		i := s.prop(name)
		if i < 0 {
			// Count it; its name is the model's text, so it is never reported.
			// Past problem.MaxFields of them the reply is refused, unread.
			unknown++
			if unknown > problem.MaxFields {
				c.add(key, fmt.Sprintf("Has more than %d fields that are not in the schema.", problem.MaxFields))
				c.n = problem.MaxFields + 1
				return nil
			}

			_ = c.dec.SkipValue()
			continue
		}

		mv := c.walk(s.props[i].schema, append(path, name))
		if len(seen) > 0 {
			out.WriteByte(',')
		}

		seen[name] = true
		qn, _ := jsontext.AppendQuote(nil, name)
		out.Write(qn)
		out.WriteByte(':')
		out.Write(mv)
	}

	// Stop once errs is full; the reply is refused anyway.
	if c.full() {
		return nil
	}

	_, _ = c.dec.ReadToken()
	out.WriteByte('}')

	// Report members not in the schema by count, at the object's own path.
	switch {
	case unknown == 1:
		c.add(key, "Has 1 field that is not in the schema.")
	case unknown > 1:
		c.add(key, fmt.Sprintf("Has %d fields that are not in the schema.", unknown))
	}

	// Name each required member that is missing.
	for _, p := range s.props {
		if c.full() {
			break
		}

		c.steps++
		if p.required && !seen[p.name] {
			c.add(strings.Join(append(path, p.name), "."), "This field is required.")
		}
	}

	return out.Bytes()
}

// array checks the list at the decoder item by item.
func (c *checker) array(s *Schema, path []string, key string) jsontext.Value {
	_, _ = c.dec.ReadToken()

	// Walk items until the list ends; a read error ends it too.
	var out bytes.Buffer
	out.WriteByte('[')
	n := 0
	for k := c.dec.PeekKind(); !c.full() && k != ']' && k != 0; k = c.dec.PeekKind() {
		iv := c.walk(s.items, append(path, strconv.Itoa(n)))
		if n > 0 {
			out.WriteByte(',')
		}

		out.Write(iv)
		n++
	}

	if c.full() {
		return nil
	}

	_, _ = c.dec.ReadToken()
	out.WriteByte(']')

	// Check the count.
	switch {
	case n < s.minLen:
		c.add(key, fmt.Sprintf("List at least %d items.", s.minLen))
	case s.maxLen >= 0 && n > s.maxLen:
		c.add(key, fmt.Sprintf("List %d items or fewer.", s.maxLen))
	}

	return out.Bytes()
}

// string checks a string value, folding an enum's case.
func (c *checker) string(s *Schema, v jsontext.Value, key string) jsontext.Value {
	if v.Kind() != '"' {
		c.add(key, "Must be text.")
		return v
	}

	// A const value matches exactly.
	if !s.allows(v) {
		c.add(key, "Choose one of the listed values.")
		return v
	}

	var str string
	_ = jsonUnquote(v, &str)

	// An enum value matches without regard to case, and takes the schema's.
	if len(s.enum) > 0 {
		i := slices.IndexFunc(s.enum, func(e string) bool { return strings.EqualFold(e, str) })
		if i < 0 {
			c.add(key, "Choose one of the listed values.")
			return v
		}

		q, _ := jsontext.AppendQuote(nil, s.enum[i])
		return q
	}

	// Check the length, the pattern and the format.
	if d := cmp.Or(minLen(str, s.minLen), maxLen(str, s.maxLen), match(str, c.regex(s)), format(str, s.format)); d != "" {
		c.add(key, d)
	}

	return v
}

// maxNumber is the longest number Check reads, in characters.
const maxNumber = 1000

// number checks a number against the kind and the bounds.
func (c *checker) number(s *Schema, v jsontext.Value, key string) {
	if v.Kind() != '0' {
		c.add(key, "Must be a number.")
		return
	}

	// Refuse a number too long to read cheaply: its cost grows with the
	// square of its digits.
	if len(v) > maxNumber {
		c.add(key, fmt.Sprintf("Must be a number of at most %d characters.", maxNumber))
		return
	}

	// Compare exactly, so 64-bit integers keep every digit.
	x, ok := parseNum(string(v))
	if !ok {
		c.add(key, "Must be a number.")
		return
	}

	switch {
	case s.kind == integerKind && !x.IsInt():
		c.add(key, "Must be a whole number.")
	case !s.allows(v):
		c.add(key, "Choose one of the listed values.")
	case len(s.enum) > 0 && !slices.ContainsFunc(s.enum, func(e string) bool { return x.Cmp(bigOf(e)) == 0 }):
		c.add(key, "Choose one of the listed values.")
	case s.lo != nil && x.Cmp(s.lo) < 0:
		c.add(key, "Must be at least "+s.min+".")
	case s.hi != nil && x.Cmp(s.hi) > 0:
		c.add(key, "Must be at most "+s.max+".")
	}
}

// bigOf returns the value of an enum integer, which checkEnum checked.
func bigOf(n string) *big.Float {
	x, _ := parseNum(n)
	return x
}

// jsonUnquote reads a JSON string.
func jsonUnquote(v jsontext.Value, s *string) error {
	tok, err := jsontext.NewDecoder(bytes.NewReader(v)).ReadToken()
	*s = tok.String()

	return err
}

// minLen fails a string under n runes, empty included.
func minLen(s string, n int) string {
	if utf8.RuneCountInString(s) < n {
		return "Use at least " + strconv.Itoa(n) + " characters."
	}

	return ""
}

// maxLen fails a string over n runes; -1 is no limit.
func maxLen(s string, n int) string {
	if n < 0 {
		return ""
	}

	return validate.MaxLen(s, n)
}

// match fails a string the pattern does not match.
func match(s string, re *regexp.Regexp) string {
	if re != nil && !re.MatchString(s) {
		return "Must match the pattern " + re.String() + "."
	}

	return ""
}

// format fails a string that is not of the format.
func format(s, f string) string {
	switch f {
	case "email":
		return cmp.Or(validate.Required(s), validate.Email(s))
	case "uri":
		return cmp.Or(validate.Required(s), validate.URL(s))
	case "date-time":
		if _, err := time.Parse(time.RFC3339Nano, s); err != nil {
			return "Use a date and time such as 2026-01-02T15:04:05Z."
		}
	}

	return ""
}
