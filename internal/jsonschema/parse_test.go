package jsonschema

import (
	"encoding/json/jsontext"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"testing"

	"go.vel.build/velocity/validate"
)

// obj wraps props, a JSON object of property schemas, in a root object.
func obj(props string) string {
	return `{"type":"object","properties":{` + props + `}}`
}

func TestParse(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string // the schema lowered in Full
	}{
		{"empty object", `{"type":"object"}`, `{"type":"object","properties":{},"required":[],"additionalProperties":false}`},
		{"sorted and required", `{"type":"object","properties":{"b":{"type":"string"},"a":{"type":"boolean"}},"required":["b"],"additionalProperties":false}`,
			`{"type":"object","properties":{"a":{"type":"boolean"},"b":{"type":"string"}},"required":["b"],"additionalProperties":false}`},
		{"description", obj(`"a":{"type":"string","description":"The a."}`), `{"type":"object","properties":{"a":{"type":"string","description":"The a."}},"required":[],"additionalProperties":false}`},
		{"string limits", obj(`"a":{"type":"string","minLength":1,"maxLength":3,"pattern":"^x","format":"email"}`),
			`{"type":"object","properties":{"a":{"type":"string","minLength":1,"maxLength":3,"pattern":"^x","format":"email"}},"required":[],"additionalProperties":false}`},
		{"string enum", obj(`"a":{"type":"string","enum":["x","Y"]}`), `{"type":"object","properties":{"a":{"type":"string","enum":["x","Y"]}},"required":[],"additionalProperties":false}`},
		{"integer enum and bounds", obj(`"a":{"type":"integer","enum":[1,-2],"minimum":-5,"maximum":5}`),
			`{"type":"object","properties":{"a":{"type":"integer","enum":[1,-2],"minimum":-5,"maximum":5}},"required":[],"additionalProperties":false}`},
		{"zero bounds", obj(`"a":{"type":"number","minimum":0e-1000000000,"maximum":-0.0}`), `{"type":"object","properties":{"a":{"type":"number","minimum":0e-1000000000,"maximum":-0.0}},"required":[],"additionalProperties":false}`},
		{"number bounds", obj(`"a":{"type":"number","minimum":0.5,"maximum":1e3}`), `{"type":"object","properties":{"a":{"type":"number","minimum":0.5,"maximum":1e3}},"required":[],"additionalProperties":false}`},
		{"zero counts", obj(`"a":{"type":"array","items":{"type":"string","maxLength":0},"minItems":0,"maxItems":0}`),
			`{"type":"object","properties":{"a":{"type":"array","items":{"type":"string","maxLength":0},"maxItems":0}},"required":[],"additionalProperties":false}`},
		{"array counts", obj(`"a":{"type":"array","items":{"type":"integer"},"minItems":1,"maxItems":2}`),
			`{"type":"object","properties":{"a":{"type":"array","items":{"type":"integer"},"minItems":1,"maxItems":2}},"required":[],"additionalProperties":false}`},
		{"null first", obj(`"a":{"type":["null","string"]}`), `{"type":"object","properties":{"a":{"anyOf":[{"type":"string"},{"type":"null"}]}},"required":[],"additionalProperties":false}`},
		{"null last", obj(`"a":{"type":["integer","null"]}`), `{"type":"object","properties":{"a":{"anyOf":[{"type":"integer"},{"type":"null"}]}},"required":[],"additionalProperties":false}`},
		{"annotations dropped", `{"$schema":"x","$id":"y","$comment":"c","title":"T","examples":[1],"default":{},"deprecated":true,"readOnly":true,"writeOnly":false,"type":"object"}`,
			`{"type":"object","properties":{},"required":[],"additionalProperties":false}`},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, err := Parse([]byte(tt.in))
			if err != nil {
				t.Fatal(err)
			}

			if got := string(s.Lower(Full)); got != tt.want {
				t.Errorf("got  %s\nwant %s", got, tt.want)
			}
		})
	}
}

func TestParseRefusals(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{"not json", `{`, `jsonschema: jsontext: unexpected EOF after offset 1`},
		{"root string", `{"type":"string"}`, "jsonschema: the root must be an object"},
		{"root nullable", `{"type":["object","null"]}`, "jsonschema: the root must be an object"},
		{"no type", `{}`, "jsonschema: type must be a name or a list of names"},
		{"type number", `{"type":5}`, "jsonschema: type must be a name or a list of names"},
		{"type null", `{"type":null}`, "jsonschema: type names no kind"},
		{"type empty list", `{"type":[]}`, "jsonschema: type names no kind"},
		{"only null", obj(`"a":{"type":"null"}`), "jsonschema: type names no kind"},
		{"two kinds", obj(`"a":{"type":["string","integer"]}`), "jsonschema: type lists two kinds"},
		{"unknown type", obj(`"a":{"type":"date"}`), `jsonschema: type "date" is not supported`},
		{"oneOf empty", obj(`"a":{"type":"string","oneOf":[]}`), `jsonschema: oneOf must list {"const":value,"title":label} schemas`},
		{"anyOf empty", obj(`"a":{"anyOf":[]}`), `jsonschema: anyOf must be one schema and {"type":"null"}`},
		{"allOf", obj(`"a":{"type":"string","allOf":[]}`), `jsonschema: keyword "allOf" is not supported`},
		{"not", obj(`"a":{"type":"string","not":{}}`), `jsonschema: keyword "not" is not supported`},
		{"if", obj(`"a":{"type":"string","if":{}}`), `jsonschema: keyword "if" is not supported`},
		{"then", obj(`"a":{"type":"string","then":{}}`), `jsonschema: keyword "then" is not supported`},
		{"ref outside $defs", obj(`"a":{"$ref":"#/x"}`), `jsonschema: $ref must be #/$defs/ and the name of one of the root's $defs`},
		{"definitions", `{"type":"object","definitions":{}}`, `jsonschema: keyword "definitions" is not supported`},
		{"uniqueItems", obj(`"a":{"type":"array","items":{"type":"string"},"uniqueItems":true}`), `jsonschema: keyword "uniqueItems" is not supported`},
		{"exclusiveMinimum", obj(`"a":{"type":"number","exclusiveMinimum":0}`), `jsonschema: keyword "exclusiveMinimum" is not supported`},
		{"multipleOf", obj(`"a":{"type":"number","multipleOf":2}`), `jsonschema: keyword "multipleOf" is not supported`},
		{"patternProperties", `{"type":"object","patternProperties":{}}`, `jsonschema: keyword "patternProperties" is not supported`},
		{"additionalProperties true", `{"type":"object","additionalProperties":true}`, "jsonschema: additionalProperties must be false"},
		{"additionalProperties schema", `{"type":"object","additionalProperties":{}}`, "jsonschema: json: cannot unmarshal JSON object into Go bool within \"/additionalProperties\""},
		{"property null", obj(`"a":null`), "jsonschema: a property schema is null"},
		{"array without items", obj(`"a":{"type":"array"}`), "jsonschema: an array needs items"},
		{"bad items", obj(`"a":{"type":"array","items":{"type":"set"}}`), `jsonschema: type "set" is not supported`},
		{"bad nested", obj(`"a":{"type":"object","properties":{"b":{"type":"set"}}}`), `jsonschema: type "set" is not supported`},
		{"bad pattern", obj(`"a":{"type":"string","pattern":"("}`), "jsonschema: pattern: error parsing regexp: missing closing ): `(`"},
		{"minimum string", obj(`"a":{"type":"integer","minimum":"1"}`), `jsonschema: minimum: "\"1\"" is not a number`},
		{"maximum null", obj(`"a":{"type":"number","maximum":null}`), `jsonschema: maximum: "null" is not a number`},
		{"minimum overflows", obj(`"a":{"type":"number","minimum":1e1000000000}`), `jsonschema: minimum: "1e1000000000" is out of range`},
		{"maximum exponent too big", obj(`"a":{"type":"integer","maximum":1e99999999999999999999}`), `jsonschema: maximum: "1e99999999999999999999" is out of range`},
		{"minimum underflows", obj(`"a":{"type":"number","minimum":-1e-1000000000}`), `jsonschema: minimum: "-1e-1000000000" is out of range`},
		{"format not checked", obj(`"a":{"type":"string","format":"hostname"}`), `jsonschema: format "hostname" is not checked`},
		{"format on integer", obj(`"a":{"type":"integer","format":"int32"}`), `jsonschema: keyword "format" does not apply to a integer`},
		{"minLength on integer", obj(`"a":{"type":"integer","minLength":1}`), `jsonschema: keyword "minLength" does not apply to a integer`},
		{"maxLength on boolean", obj(`"a":{"type":"boolean","maxLength":1}`), `jsonschema: keyword "maxLength" does not apply to a boolean`},
		{"minItems on string", obj(`"a":{"type":"string","minItems":1}`), `jsonschema: keyword "minItems" does not apply to a string`},
		{"maxItems on object", obj(`"a":{"type":"object","maxItems":1}`), `jsonschema: keyword "maxItems" does not apply to a object`},
		{"items on string", obj(`"a":{"type":"string","items":{"type":"string"}}`), `jsonschema: keyword "items" does not apply to a string`},
		{"pattern on number", obj(`"a":{"type":"number","pattern":"x"}`), `jsonschema: keyword "pattern" does not apply to a number`},
		{"minimum on string", obj(`"a":{"type":"string","minimum":1}`), `jsonschema: keyword "minimum" does not apply to a string`},
		{"maximum on array", obj(`"a":{"type":"array","items":{"type":"string"},"maximum":1}`), `jsonschema: keyword "maximum" does not apply to a array`},
		{"properties on array", obj(`"a":{"type":"array","items":{"type":"string"},"properties":{}}`), `jsonschema: keyword "properties" does not apply to a array`},
		{"required on string", obj(`"a":{"type":"string","required":[]}`), `jsonschema: keyword "required" does not apply to a string`},
		{"additionalProperties on string", obj(`"a":{"type":"string","additionalProperties":false}`), `jsonschema: keyword "additionalProperties" does not apply to a string`},
		{"required not a property", `{"type":"object","properties":{"a":{"type":"string"}},"required":["a","secretB"]}`, "jsonschema: a required name is not a property"},
		{"negative minLength", obj(`"a":{"type":"string","minLength":-1}`), "jsonschema: minLength, maxLength, minItems and maxItems must not be negative"},
		{"negative maxLength", obj(`"a":{"type":"string","maxLength":-1}`), "jsonschema: minLength, maxLength, minItems and maxItems must not be negative"},
		{"negative minItems", obj(`"a":{"type":"array","items":{"type":"string"},"minItems":-1}`), "jsonschema: minLength, maxLength, minItems and maxItems must not be negative"},
		{"negative maxItems", obj(`"a":{"type":"array","items":{"type":"string"},"maxItems":-3}`), "jsonschema: minLength, maxLength, minItems and maxItems must not be negative"},
		{"enum float", obj(`"a":{"type":"integer","enum":[1.5]}`), "jsonschema: enum value 1.5 is not an integer"},
		{"enum too big", obj(`"a":{"type":"integer","enum":[9223372036854775808]}`), "jsonschema: enum value 9223372036854775808 is not an integer"},
		{"enum text for integer", obj(`"a":{"type":"integer","enum":["1"]}`), `jsonschema: enum value "1" does not fit a integer`},
		{"enum number for text", obj(`"a":{"type":"string","enum":[1]}`), `jsonschema: enum value 1 does not fit a string`},
		{"enum on number", obj(`"a":{"type":"number","enum":[1]}`), `jsonschema: enum value 1 does not fit a number`},
		{"enum on boolean", obj(`"a":{"type":"boolean","enum":[true]}`), `jsonschema: enum value true does not fit a boolean`},
		{"enum case", obj(`"a":{"type":"string","enum":["a","A"]}`), `oneof values "a" and "A" differ only in case`},
		{"empty name", obj(`"":{"type":"string"}`), "jsonschema: a property name is empty, over 64 bytes or holds a control character"},
		{"name 65 bytes", obj(`"` + strings.Repeat("n", 65) + `":{"type":"string"}`), "jsonschema: a property name is empty, over 64 bytes or holds a control character"},
		{"name control", obj(`"a\u0001":{"type":"string"}`), "jsonschema: a property name is empty, over 64 bytes or holds a control character"},
		{"name delete", obj(`"a` + "\u007f" + `":{"type":"string"}`), "jsonschema: a property name is empty, over 64 bytes or holds a control character"},
		{"name newline", obj(`"a\n":{"type":"string"}`), "jsonschema: a property name is empty, over 64 bytes or holds a control character"},
		{"duplicate name", `{"type":"object","properties":{"a":{"type":"string"},"a":{"type":"string"}}}`, `jsonschema: jsontext: duplicate object member name "a" within "/properties"`},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, err := Parse([]byte(tt.in))
			if s != nil || err == nil {
				t.Fatalf("got %v, %v", s, err)
			}

			// json words its errors "cannot" or "unable to" at random.
			if got := strings.Replace(err.Error(), "unable to ", "cannot ", 1); got != tt.want {
				t.Errorf("got  %s\nwant %s", got, tt.want)
			}
		})
	}
}

func TestParseName(t *testing.T) {
	// A 64-byte name is the longest taken, multi-byte runes counted in bytes.
	for _, name := range []string{strings.Repeat("n", 64), strings.Repeat("é", 32)} {
		s, err := Parse([]byte(obj(`"` + name + `":{"type":"string"}`)))
		if err != nil {
			t.Fatalf("%d bytes: %v", len(name), err)
		}

		if s.props[0].name != name {
			t.Errorf("got %q", s.props[0].name)
		}
	}

	// 33 two-byte runes are 66 bytes.
	if _, err := Parse([]byte(obj(`"` + strings.Repeat("é", 33) + `":{"type":"string"}`))); err == nil {
		t.Error("66 bytes: got no error")
	}
}

// nest returns n levels of objects, each with one property "a".
func nest(n int) string {
	return strings.Repeat(`{"type":"object","properties":{"a":`, n-1) + `{"type":"object"}` + strings.Repeat(`}}`, n-1)
}

func TestParseDepth(t *testing.T) {
	// MaxDepth levels fit.
	if _, err := Parse([]byte(nest(maxDepth))); err != nil {
		t.Errorf("%d levels: %v", maxDepth, err)
	}

	// One more does not.
	if _, err := Parse([]byte(nest(maxDepth + 1))); err == nil || err.Error() != "jsonschema: nests deeper than 10" {
		t.Errorf("%d levels: got %v", maxDepth+1, err)
	}

	// Items count as a level too.
	deep := strings.Replace(nest(maxDepth), `{"type":"object"}`, `{"type":"array","items":{"type":"string"}}`, 1)
	if _, err := Parse([]byte(deep)); err == nil || err.Error() != "jsonschema: nests deeper than 10" {
		t.Errorf("items past the depth: got %v", err)
	}
}

func TestParseSize(t *testing.T) {
	// pad returns a root schema of n bytes.
	pad := func(n int) []byte {
		head := `{"type":"object","description":"`
		return []byte(head + strings.Repeat("d", n-len(head)-2) + `"}`)
	}

	// MaxRawBytes bytes are read.
	if _, err := Parse(pad(maxRawBytes)); err != nil {
		t.Errorf("at the cap: %v", err)
	}

	// One more is refused.
	if _, err := Parse(pad(maxRawBytes + 1)); err == nil || err.Error() != "jsonschema: schema is over 65536 bytes" {
		t.Errorf("over the cap: got %v", err)
	}
}

// enums returns n distinct JSON enum values, as text or as integers.
func enums(n int, text bool) string {
	vals := make([]string, n)
	for i := range n {
		vals[i] = strconv.Itoa(i)
		if text {
			vals[i] = `"v` + vals[i] + `"`
		}
	}

	return strings.Join(vals, ",")
}

func TestParseEnumBudget(t *testing.T) {
	// schema splits n values over two properties, one nested.
	schema := func(n int) []byte {
		return []byte(obj(`"a":{"type":"string","enum":[` + enums(600, true) + `]},` +
			`"b":{"type":"object","properties":{"c":{"type":"integer","enum":[` + enums(n-600, false) + `]}}}`))
	}

	// MaxEnum values across the schema fit.
	s, err := Parse(schema(maxEnum))
	if err != nil {
		t.Fatal(err)
	}

	if got := len(s.props[0].schema.enum) + len(s.props[1].schema.props[0].schema.enum); got != maxEnum {
		t.Errorf("got %d values", got)
	}

	// One more does not.
	if _, err := Parse(schema(maxEnum + 1)); err == nil || err.Error() != "jsonschema: more than 1000 enum values" {
		t.Errorf("over: got %v", err)
	}
}

// props returns a raw object with n string properties, plus nested when set.
func props(n int, nested *raw) *raw {
	r := &raw{Type: jsontext.Value(`"object"`), Properties: map[string]*raw{}}
	for i := range n {
		r.Properties[fmt.Sprint("p", i)] = &raw{Type: jsontext.Value(`"string"`)}
	}

	if nested != nil {
		r.Properties["nested"] = nested
	}

	return r
}

func TestParsePropBudget(t *testing.T) {
	// MaxProps can not be reached through Parse: MaxRawBytes holds about
	// 3,000 properties. So the budget is checked on raw directly.
	s, err := props(2999, props(2000, nil)).schema(1, &budget{})
	if err != nil {
		t.Fatal(err)
	}

	if got := len(s.props) + len(s.props[slices.IndexFunc(s.props, func(p prop) bool { return p.name == "nested" })].schema.props); got != maxProps {
		t.Errorf("got %d properties", got)
	}

	// One more, counted across nesting, does not fit.
	if _, err := props(2999, props(2001, nil)).schema(1, &budget{}); err == nil || err.Error() != "jsonschema: more than 5000 properties" {
		t.Errorf("over: got %v", err)
	}

	// The same holds at the root alone.
	if _, err := props(maxProps+1, nil).schema(1, &budget{}); err == nil || err.Error() != "jsonschema: more than 5000 properties" {
		t.Errorf("root over: got %v", err)
	}
}

func TestParseCheck(t *testing.T) {
	// A parsed schema checks a reply: optional members may be missing.
	s, err := Parse([]byte(`{"type":"object","properties":{"n":{"type":"integer","enum":[1,2]},"t":{"type":["string","null"],"enum":["Yes"]},"m":{"type":"integer","minimum":1}},"required":["n"]}`))
	if err != nil {
		t.Fatal(err)
	}

	tests := []struct{ in, errs, out string }{
		{`{"n":1}`, "", `{"n":1}`},
		{`{"n":1,"m":99999999999999999999999}`, "", `{"n":1,"m":99999999999999999999999}`},
		{`{"n":1,"m":0}`, "m: Must be at least 1.", `{"n":1,"m":0}`},
		{`{"n":2,"t":"yes"}`, "", `{"n":2,"t":"Yes"}`},
		{`{"n":2,"t":null}`, "", `{"n":2,"t":null}`},
		{`{"n":3}`, "n: Choose one of the listed values.", `{"n":3}`},
		{`{"t":"no"}`, "t: Choose one of the listed values.; n: This field is required.", `{"t":"no"}`},
	}

	for _, tt := range tests {
		var errs validate.Errors
		out := s.Check([]byte(tt.in), &errs)
		if got := fields(&errs); got != tt.errs || string(out) != tt.out {
			t.Errorf("%s: got %q, %s; want %q, %s", tt.in, got, out, tt.errs, tt.out)
		}
	}
}
