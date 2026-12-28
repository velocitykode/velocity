package jsonschema

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"regexp/syntax"
	"slices"
	"strconv"
	"strings"
	"unicode"
)

// raw is a schema as JSON, the keywords Parse takes.
type raw struct {
	Type                 jsontext.Value            `json:"type"`
	Description          string                    `json:"description"`
	Properties           map[string]*raw           `json:"properties"`
	Required             []string                  `json:"required"`
	AdditionalProperties *bool                     `json:"additionalProperties"`
	Items                *raw                      `json:"items"`
	Enum                 []jsontext.Value          `json:"enum"`
	Minimum              jsontext.Value            `json:"minimum"`
	Maximum              jsontext.Value            `json:"maximum"`
	MinLength            *int                      `json:"minLength"`
	MaxLength            *int                      `json:"maxLength"`
	MinItems             *int                      `json:"minItems"`
	MaxItems             *int                      `json:"maxItems"`
	Pattern              string                    `json:"pattern"`
	Format               string                    `json:"format"`
	Const                jsontext.Value            `json:"const"`
	OneOf                []*raw                    `json:"oneOf"`
	AnyOf                []*raw                    `json:"anyOf"`
	Ref                  *string                   `json:"$ref"`
	Defs                 map[string]*raw           `json:"$defs"`
	Title                jsontext.Value            `json:"title"`
	Ignored              map[string]jsontext.Value `json:",embed"`
}

// annotations are keywords Parse drops: they assert nothing.
var annotations = []string{"$schema", "$id", "$comment", "examples", "default", "deprecated", "readOnly", "writeOnly"}

// Limits on a schema Parse reads, which may come from an outside server.
const (
	// maxRawBytes bounds the schema's JSON.
	maxRawBytes = 64 << 10
	// maxProps bounds the properties of the whole schema.
	maxProps = 5000
	// maxEnum bounds the enum values of the whole schema.
	maxEnum = 1000
	// maxName bounds one property name, so every field path stays short.
	maxName = 64
)

// nodeBytes is what each schema node counts toward maxRawBytes beside its
// text, about the least JSON a node takes.
const nodeBytes = 8

// maxInst bounds the compiled size of every pattern of one schema, each
// $ref counted every time it is used: its instructions plus a tenth of the
// runes they hold (an instruction is about 40 bytes, a rune 4), since a
// class such as \pL is one instruction with a table of 1368 runes.
// Ordinary patterns cost 6 to 200 and [\p{L} ]{1,100} 13901, so 50000,
// about 2 MB, holds three of those.
const maxInst = 50000

// maxPattern bounds one pattern's text, so parsing it stays small.
const maxPattern = 4096

// cost is what a schema, or a part of it, counts against the limits.
type cost struct {
	props, enum, bytes, inst int
}

// budget counts what one Parse has read so far, and holds the root's
// $defs, the names being expanded, the defs already read and the patterns
// already compiled.
type budget struct {
	cost
	defs     map[string]*raw
	refs     []string
	done     map[string]*def
	patterns map[string]*pattern
	// estimate counts each pattern by its bound and builds none.
	estimate bool
}

// def is a $defs entry read once: its schema, what it cost and how deep
// it nests, so each later use counts the same without reading it again.
type def struct {
	s      *Schema
	cost   cost
	height int
}

// pattern is a pattern compiled once, with its compiled size.
type pattern struct {
	re   *regexp.Regexp
	inst int
}

// add counts c, and fails past a limit: the schema expanded by its $refs
// is held to the limits of one read whole.
func (b *budget) add(c cost) error {
	b.props += c.props
	b.enum += c.enum
	b.bytes += c.bytes
	b.inst += c.inst
	switch {
	case b.props > maxProps:
		return fmt.Errorf("jsonschema: more than %d properties", maxProps)
	case b.enum > maxEnum:
		return fmt.Errorf("jsonschema: more than %d enum values", maxEnum)
	case b.bytes > maxRawBytes:
		return fmt.Errorf("jsonschema: over %d bytes once its $refs are expanded", maxRawBytes)
	case b.inst > maxInst:
		return errCompile
	}

	return nil
}

// errCompile is a schema whose patterns cost more than maxInst.
var errCompile = fmt.Errorf("jsonschema: patterns compile to more than %d units", maxInst)

// compile returns p compiled, once per Parse, and counts its compiled size
// at each use. Its size is bounded from the parse before it is compiled,
// so a pattern over maxInst is refused before it is built.
func (b *budget) compile(p string) (*regexp.Regexp, error) {
	c := b.patterns[p]
	if c == nil {
		// Parse it as regexp would, and bound its size first.
		if len(p) > maxPattern {
			return nil, fmt.Errorf("jsonschema: a pattern is over %d bytes", maxPattern)
		}

		re, err := syntax.Parse(p, syntax.Perl)
		if err != nil {
			return nil, fmt.Errorf("jsonschema: pattern: %w", err)
		}

		left := maxInst - b.inst
		est := (bound(re, 10*left)+9)/10 + 2
		switch {
		case est > left:
			return nil, errCompile
		case b.estimate:
			b.patterns[p] = &pattern{inst: est}

			return nil, b.add(cost{inst: est})
		}

		// Then size what it builds, counted again at the end.
		prog, _ := syntax.Compile(re.Simplify())
		runes := 0
		for _, in := range prog.Inst {
			runes += len(in.Rune)
		}

		c = &pattern{inst: len(prog.Inst) + runes/10}

		if c.re, err = wrap(re); err != nil {
			return nil, err
		}

		b.patterns[p] = c
	}

	return c.re, b.add(cost{inst: c.inst})
}

// wrap builds re led by an empty group, which matches the same text but
// keeps regexp from also building a one-pass matcher, whose tables for an
// anchored class can be many times the program. The group wraps the parsed
// form, which an unclosed \Q cannot run into; one nested as deep as regexp
// allows is refused.
func wrap(re *syntax.Regexp) (*regexp.Regexp, error) {
	c, err := regexp.Compile("()(?:" + re.String() + ")")
	if err != nil {
		return nil, fmt.Errorf("jsonschema: pattern: %w", err)
	}

	return c, nil
}

// buildPattern builds pattern p as Parse does.
func buildPattern(p string) (*regexp.Regexp, error) {
	re, err := syntax.Parse(p, syntax.Perl)
	if err != nil {
		return nil, fmt.Errorf("jsonschema: pattern: %w", err)
	}

	return wrap(re)
}

// Patterns are built patterns by their text.
type Patterns map[string]*regexp.Regexp

// Build builds the patterns of a schema Read read, for CheckWith.
func (s *Schema) Build() (Patterns, error) {
	out := make(Patterns, len(s.patterns))
	for _, p := range s.patterns {
		re, err := buildPattern(p)
		if err != nil {
			return nil, err
		}

		out[p] = re
	}

	return out, nil
}

// Parse reads a schema given as JSON, such as a tool's from an MCP server.
// It refuses a keyword Check cannot enforce, and loses property order.
func Parse(b []byte) (*Schema, error) { return parse(b, false) }

// Read reads b as Parse does but builds no pattern; Build does. Its Cost is
// at least what Parse would count. It fails as Parse would, except on a
// pattern regexp cannot build, on which Build fails.
func Read(b []byte) (*Schema, error) { return parse(b, true) }

// parse reads b as Parse does; estimate bounds each pattern from its
// parse and builds none.
func parse(b []byte, estimate bool) (*Schema, error) {
	if len(b) > maxRawBytes {
		return nil, fmt.Errorf("jsonschema: schema is over %d bytes", maxRawBytes)
	}

	var r raw
	if err := json.Unmarshal(b, &r); err != nil {
		return nil, fmt.Errorf("jsonschema: %w", err)
	}

	// The root's $defs are what a $ref may name.
	bud := &budget{defs: r.Defs, done: map[string]*def{}, patterns: map[string]*pattern{}, estimate: estimate}
	r.Defs = nil
	s, err := r.schema(1, bud)
	if err != nil {
		return nil, err
	}

	if s.kind != objectKind || s.null {
		return nil, fmt.Errorf("jsonschema: the root must be an object")
	}

	s.inst, s.bytes = bud.inst, bud.bytes
	if estimate {
		s.patterns = slices.Sorted(maps.Keys(bud.patterns))
	}

	return s, nil
}

// schema converts r at depth.
func (r *raw) schema(depth int, bud *budget) (*Schema, error) {
	if depth > maxDepth {
		return nil, fmt.Errorf("jsonschema: nests deeper than %d", maxDepth)
	}

	// Refuse a keyword Check does not run; x- keys say nothing to it.
	if k := r.unknown(); k != "" {
		return nil, fmt.Errorf("jsonschema: keyword %q is not supported", k)
	}

	// Count the node and its description first: a reference or a union
	// keeps the description in place of its target's.
	if err := bud.add(cost{bytes: nodeBytes + len(r.Description)}); err != nil {
		return nil, err
	}

	// A reference or a nullable union stands for another schema.
	switch {
	case r.Defs != nil:
		return nil, errors.New("jsonschema: $defs is taken only at the root")
	case r.Ref != nil:
		return r.ref(depth, bud)
	case r.AnyOf != nil:
		return r.nullable(depth, bud)
	}

	// Read the values const or oneOf allows, which may name the kind.
	vals, labels, err := r.values()
	if err != nil {
		return nil, err
	}

	// Count the rest of the node's text, each time it is read.
	n := len(r.Pattern) + len(r.Minimum) + len(r.Maximum)
	for _, v := range vals {
		n += len(v)
	}

	for _, l := range labels {
		n += len(l)
	}

	for _, e := range r.Enum {
		n += len(e)
	}

	for name := range r.Properties {
		n += len(name)
	}

	if err := bud.add(cost{bytes: n}); err != nil {
		return nil, err
	}

	s := &Schema{doc: r.Description, maxLen: -1, format: r.Format}
	if r.Type == nil && vals != nil {
		if s.kind, err = kindOf(vals); err != nil {
			return nil, err
		}
	} else if err := s.readType(r.Type); err != nil {
		return nil, err
	}

	// A const or oneOf names every value allowed, so a null in the type
	// list allows nothing more.
	if vals != nil {
		s.null = false
	}

	// Refuse a keyword of another kind: Check would not run it.
	for _, k := range []struct {
		name  string
		set   bool
		kinds []kind
	}{
		{"properties", r.Properties != nil, []kind{objectKind}},
		{"required", r.Required != nil, []kind{objectKind}},
		{"additionalProperties", r.AdditionalProperties != nil, []kind{objectKind}},
		{"items", r.Items != nil, []kind{arrayKind}},
		{"minItems", r.MinItems != nil, []kind{arrayKind}},
		{"maxItems", r.MaxItems != nil, []kind{arrayKind}},
		{"minLength", r.MinLength != nil, []kind{stringKind}},
		{"maxLength", r.MaxLength != nil, []kind{stringKind}},
		{"pattern", r.Pattern != "", []kind{stringKind}},
		{"format", r.Format != "", []kind{stringKind}},
		{"minimum", r.Minimum != nil, []kind{integerKind, numberKind}},
		{"maximum", r.Maximum != nil, []kind{integerKind, numberKind}},
	} {
		switch {
		case k.set && !slices.Contains(k.kinds, s.kind):
			return nil, fmt.Errorf("jsonschema: keyword %q does not apply to a %s", k.name, s.kind)
		case k.set && vals != nil:
			return nil, fmt.Errorf("jsonschema: keyword %q does not go with const or oneOf", k.name)
		}
	}

	// Refuse a format Check does not check.
	if s.format != "" && !slices.Contains(Full.Formats, s.format) {
		return nil, fmt.Errorf("jsonschema: format %q is not checked", s.format)
	}

	// Refuse a negative count: it would read as no limit.
	for _, n := range []*int{r.MinLength, r.MaxLength, r.MinItems, r.MaxItems} {
		if n != nil && *n < 0 {
			return nil, fmt.Errorf("jsonschema: minLength, maxLength, minItems and maxItems must not be negative")
		}
	}

	// Read the keywords of the kind.
	switch s.kind {
	case objectKind:
		if r.AdditionalProperties != nil && *r.AdditionalProperties {
			return nil, fmt.Errorf("jsonschema: additionalProperties must be false")
		}

		for _, name := range r.Required {
			if _, ok := r.Properties[name]; !ok {
				return nil, fmt.Errorf("jsonschema: a required name is not a property")
			}
		}

		if err := bud.add(cost{props: len(r.Properties)}); err != nil {
			return nil, err
		}

		for _, name := range slices.Sorted(maps.Keys(r.Properties)) {
			if len(name) == 0 || len(name) > maxName || strings.ContainsFunc(name, unicode.IsControl) {
				return nil, fmt.Errorf("jsonschema: a property name is empty, over %d bytes or holds a control character", maxName)
			}

			if r.Properties[name] == nil {
				return nil, fmt.Errorf("jsonschema: a property schema is null")
			}

			ps, err := r.Properties[name].schema(depth+1, bud)
			if err != nil {
				return nil, err
			}

			s.addProp(prop{name: name, required: slices.Contains(r.Required, name), schema: ps})
		}
	case arrayKind:
		if r.Items == nil {
			return nil, fmt.Errorf("jsonschema: an array needs items")
		}

		items, err := r.Items.schema(depth+1, bud)
		if err != nil {
			return nil, err
		}

		s.items = items
		s.minLen, s.maxLen = deref(r.MinItems, 0), deref(r.MaxItems, -1)
	case stringKind:
		s.minLen, s.maxLen = deref(r.MinLength, 0), deref(r.MaxLength, -1)
		if r.Pattern != "" {
			re, err := bud.compile(r.Pattern)
			if err != nil {
				return nil, err
			}

			s.regex, s.pattern = re, r.Pattern
		}
	case integerKind, numberKind:
		var err error
		if r.Minimum != nil {
			if s.min, s.lo, err = limit(string(r.Minimum)); err != nil {
				return nil, fmt.Errorf("jsonschema: minimum: %w", err)
			}
		}

		if r.Maximum != nil {
			if s.max, s.hi, err = limit(string(r.Maximum)); err != nil {
				return nil, fmt.Errorf("jsonschema: maximum: %w", err)
			}
		}
	}

	// Read the const or oneOf values, each as JSON text the kind fits.
	if err := bud.add(cost{enum: len(vals)}); err != nil {
		return nil, err
	}

	for _, v := range vals {
		text, ok := fit(v, s.kind)
		switch {
		case !ok:
			return nil, fmt.Errorf("jsonschema: const or oneOf value %s does not fit a %s", v, s.kind)
		case len(s.consts) > 0 && s.allows(v):
			return nil, errors.New("jsonschema: oneOf lists a value twice")
		}

		s.consts = append(s.consts, text)
	}

	s.labels = labels

	// Read the enum as text.
	if err := bud.add(cost{enum: len(r.Enum)}); err != nil {
		return nil, err
	}

	for _, e := range r.Enum {
		switch {
		case s.kind == stringKind && e.Kind() == '"':
			var v string
			_ = json.Unmarshal(e, &v)
			s.enum = append(s.enum, v)
		case s.kind == integerKind && e.Kind() == '0':
			if _, err := strconv.ParseInt(string(e), 10, 64); err != nil {
				return nil, fmt.Errorf("jsonschema: enum value %s is not an integer", e)
			}

			s.enum = append(s.enum, string(e))
		default:
			return nil, fmt.Errorf("jsonschema: enum value %s does not fit a %s", e, s.kind)
		}
	}

	return s, s.checkEnum()
}

// deref returns *p, or d when p is nil.
func deref(p *int, d int) int {
	if p == nil {
		return d
	}

	return *p
}

// readType reads a type: one name, or a name and "null".
func (s *Schema) readType(t jsontext.Value) error {
	var names []string
	if err := json.Unmarshal(t, &names); err != nil {
		var one string
		if err := json.Unmarshal(t, &one); err != nil {
			return errors.New("jsonschema: type must be a name or a list of names")
		}

		names = []string{one}
	}

	for _, n := range names {
		switch kind(n) {
		case objectKind, arrayKind, stringKind, integerKind, numberKind, booleanKind:
			if s.kind != "" {
				return errors.New("jsonschema: type lists two kinds")
			}

			s.kind = kind(n)
		case "null":
			s.null = true
		default:
			return fmt.Errorf("jsonschema: type %q is not supported", n)
		}
	}

	if s.kind == "" {
		return errors.New("jsonschema: type names no kind")
	}

	return nil
}

// unknown returns a keyword of r that is neither read, an annotation nor
// an x- key, or "".
func (r *raw) unknown() string {
	for k := range r.Ignored {
		if !strings.HasPrefix(k, "x-") && !slices.Contains(annotations, k) {
			return k
		}
	}

	return ""
}

// bare reports whether r sets no keyword but a description, a title,
// annotations and x- keys.
func (r *raw) bare() bool {
	return r.Type == nil && r.Properties == nil && r.Required == nil && r.AdditionalProperties == nil &&
		r.Items == nil && r.Enum == nil && r.Minimum == nil && r.Maximum == nil && r.MinLength == nil &&
		r.MaxLength == nil && r.MinItems == nil && r.MaxItems == nil && r.Pattern == "" && r.Format == "" &&
		r.Const == nil && r.OneOf == nil && r.AnyOf == nil && r.Ref == nil && r.Defs == nil
}

// errRef is a $ref Parse does not follow.
var errRef = errors.New("jsonschema: $ref must be #/$defs/ and the name of one of the root's $defs")

// ref returns the schema r's $ref names at depth. The def is read once and
// shared; each use counts its cost and its depth again.
func (r *raw) ref(depth int, bud *budget) (*Schema, error) {
	// Take a description and annotations beside it, nothing else.
	c := *r
	c.Ref = nil
	if !c.bare() {
		return nil, errors.New("jsonschema: $ref takes no other keyword")
	}

	// Follow only the name of a root $defs entry, a JSON Pointer token.
	name, ok := strings.CutPrefix(*r.Ref, "#/$defs/")
	if !ok || name == "" || strings.ContainsAny(name, "/%") || badEscape(name) {
		return nil, errRef
	}

	name = strings.ReplaceAll(strings.ReplaceAll(name, "~1", "/"), "~0", "~")
	d, err := bud.read(name, depth)
	if err != nil {
		return nil, err
	}

	// Each use gets its own top node, so its description is its own.
	s := *d.s
	if r.Description != "" {
		s.doc = r.Description
	}

	return &s, nil
}

// read returns the def name, read at depth the first time and then
// shared, with its cost counted at each use.
func (b *budget) read(name string, depth int) (*def, error) {
	// A def already read counts again where it is used.
	if d := b.done[name]; d != nil {
		if depth+d.height-1 > maxDepth {
			return nil, fmt.Errorf("jsonschema: nests deeper than %d", maxDepth)
		}

		return d, b.add(d.cost)
	}

	r := b.defs[name]
	switch {
	case r == nil:
		return nil, errRef
	case slices.Contains(b.refs, name):
		return nil, errors.New("jsonschema: $ref refers to itself")
	}

	// Read it, marking the name while it is open, so a cycle is refused,
	// and keep what it cost.
	before := b.cost
	b.refs = append(b.refs, name)
	s, err := r.schema(depth, b)
	b.refs = b.refs[:len(b.refs)-1]
	if err != nil {
		return nil, err
	}

	d := &def{s: s, height: height(s), cost: cost{b.props - before.props, b.enum - before.enum, b.bytes - before.bytes, b.inst - before.inst}}
	b.done[name] = d

	return d, nil
}

// height returns how many levels s nests, 1 for a schema with no
// properties or items.
func height(s *Schema) int {
	h := 0
	if s.items != nil {
		h = height(s.items)
	}

	for _, p := range s.props {
		h = max(h, height(p.schema))
	}

	return h + 1
}

// badEscape reports whether name, a JSON Pointer token, has a ~ that is
// not ~0 or ~1 (RFC 6901, section 3).
func badEscape(name string) bool {
	for i := range len(name) {
		if name[i] == '~' && (i+1 == len(name) || name[i+1] != '0' && name[i+1] != '1') {
			return true
		}
	}

	return false
}

// errAnyOf is an anyOf Parse does not take.
var errAnyOf = errors.New(`jsonschema: anyOf must be one schema and {"type":"null"}`)

// nullable returns r, an anyOf of one schema and null, as that schema or
// null.
func (r *raw) nullable(depth int, bud *budget) (*Schema, error) {
	// Take a description and annotations beside it, nothing else.
	c := *r
	c.AnyOf = nil
	if !c.bare() || len(r.AnyOf) != 2 {
		return nil, errAnyOf
	}

	// One branch is null alone; the other is the value.
	i := slices.IndexFunc(r.AnyOf, isNull)
	if i < 0 || r.AnyOf[1-i] == nil {
		return nil, errAnyOf
	}

	s, err := r.AnyOf[1-i].schema(depth, bud)
	if err != nil {
		return nil, err
	}

	s.null = true
	if r.Description != "" {
		s.doc = r.Description
	}

	return s, nil
}

// isNull reports whether b is {"type":"null"}, annotations aside.
func isNull(b *raw) bool {
	if b == nil || b.unknown() != "" {
		return false
	}

	var t string
	c := *b
	c.Type = nil

	return json.Unmarshal(b.Type, &t) == nil && t == "null" && c.bare()
}

// errOneOf is a oneOf Parse does not take.
var errOneOf = errors.New(`jsonschema: oneOf must list {"const":value,"title":label} schemas`)

// values returns the values r's const or oneOf allows, with oneOf's
// labels, "" where a value has none.
func (r *raw) values() ([]jsontext.Value, []string, error) {
	switch {
	case r.Const == nil && r.OneOf == nil:
		return nil, nil, nil
	case r.Const != nil && r.OneOf != nil || r.Enum != nil:
		return nil, nil, errors.New("jsonschema: const, oneOf and enum do not go together")
	case r.Const != nil:
		return []jsontext.Value{r.Const}, []string{""}, nil
	case len(r.OneOf) == 0:
		return nil, nil, errOneOf
	}

	// Each branch is a value and its label, nothing else.
	vals := make([]jsontext.Value, 0, len(r.OneOf))
	labels := make([]string, 0, len(r.OneOf))
	for _, b := range r.OneOf {
		if !labelled(b) {
			return nil, nil, errOneOf
		}

		var t string
		_ = json.Unmarshal(b.Title, &t)
		vals = append(vals, b.Const)
		labels = append(labels, t)
	}

	return vals, labels, nil
}

// labelled reports whether b is {"const":v} with a text title or none,
// annotations and x- keys aside.
func labelled(b *raw) bool {
	if b == nil || b.Const == nil || b.Title != nil && b.Title.Kind() != '"' || b.Description != "" || b.unknown() != "" {
		return false
	}

	c := *b
	c.Const = nil

	return c.bare()
}

// kindOf returns the kind of const or oneOf values given with no type:
// integers and other numbers together are numbers.
func kindOf(vals []jsontext.Value) (kind, error) {
	var k kind
	for _, v := range vals {
		var vk kind
		switch v.Kind() {
		case '"':
			vk = stringKind
		case 't', 'f':
			vk = booleanKind
		case '0':
			vk = numberKind
			if x, ok := parseNum(string(v)); ok && x.IsInt() {
				vk = integerKind
			}
		default:
			return "", fmt.Errorf("jsonschema: const or oneOf value %s is not text, a number or true or false", v)
		}

		switch {
		case k == "" || k == vk:
		case k.numeric() && vk.numeric():
			vk = numberKind
		default:
			return "", errors.New("jsonschema: const or oneOf values are of more than one kind")
		}

		k = vk
	}

	return k, nil
}

// numeric reports whether k is a number or an integer.
func (k kind) numeric() bool { return k == integerKind || k == numberKind }

// fit returns v as the JSON text a const of kind k keeps, or false when
// v does not fit k.
func fit(v jsontext.Value, k kind) (string, bool) {
	switch {
	case k == stringKind && v.Kind() == '"':
		var str string
		_ = json.Unmarshal(v, &str)
		q, _ := jsontext.AppendQuote(nil, str)

		return string(q), true
	case k == integerKind && v.Kind() == '0':
		return integerText(string(v))
	case k == numberKind && v.Kind() == '0':
		if _, ok := parseNum(string(v)); !ok {
			return "", false
		}

		return string(v), true
	case k == booleanKind && (v.Kind() == 't' || v.Kind() == 'f'):
		return string(v), true
	}

	return "", false
}

// bound returns at least the compiled size of re, in tenths of maxInst's
// units (ten per instruction, one per rune it holds), or more than limit
// when that is over limit. It reads the parse, before Simplify writes out
// each repeat, so a large pattern costs nothing to refuse: x{n,m} counts n
// copies of x and m-n optional ones, each with its split.
func bound(re *syntax.Regexp, limit int) int {
	// add and mul keep a count from passing limit+1.
	add := func(a, b int) int { return min(a+b, limit+1) }
	mul := func(a, b int) int {
		if a > 0 && b > (limit+1)/a {
			return limit + 1
		}

		return min(a*b, limit+1)
	}

	switch re.Op {
	case syntax.OpLiteral:
		// One instruction of one rune each.
		return max(10, mul(len(re.Rune), 11))
	case syntax.OpCharClass:
		return add(10, len(re.Rune))
	case syntax.OpAnyChar:
		return 12
	case syntax.OpAnyCharNotNL:
		return 14
	case syntax.OpCapture:
		return add(20, bound(re.Sub[0], limit))
	case syntax.OpStar, syntax.OpPlus, syntax.OpQuest:
		// A split, and a no-op when x can match empty.
		return add(20, bound(re.Sub[0], limit))
	case syntax.OpRepeat:
		sub := bound(re.Sub[0], limit)
		if re.Max < 0 {
			return add(mul(max(re.Min, 1), sub), 10)
		}

		// x{0} still compiles to one instruction.
		return max(10, add(mul(re.Min, sub), mul(re.Max-re.Min, sub+10)))
	case syntax.OpConcat, syntax.OpAlternate:
		n := 10 * (len(re.Sub) - 1)
		if re.Op == syntax.OpConcat {
			n = 0
		}

		for _, sub := range re.Sub {
			n = add(n, bound(sub, limit))
		}

		return n
	}

	return 10
}
