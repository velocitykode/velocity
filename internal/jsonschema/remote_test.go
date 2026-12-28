package jsonschema

import (
	"encoding/json/jsontext"
	"fmt"
	"reflect"
	"regexp"
	"runtime"
	"strings"
	"testing"
	"time"

	"go.vel.build/velocity/validate"
)

// withDefs returns a root object of props with defs as its $defs.
func withDefs(props, defs string) string {
	return `{"type":"object","properties":{` + props + `},"$defs":{` + defs + `}}`
}

// lowered wraps props, lowered property schemas, in the root Full writes.
func lowered(props string) string {
	return `{"type":"object","properties":{` + props + `},"required":[],"additionalProperties":false}`
}

func TestParseRemote(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string // the schema lowered in Full
	}{
		{"anyOf null last", obj(`"a":{"anyOf":[{"type":"string","maxLength":3},{"type":"null"}],"default":null,"title":"A"}`),
			lowered(`"a":{"anyOf":[{"type":"string","maxLength":3},{"type":"null"}]}`)},
		{"anyOf null first", obj(`"a":{"anyOf":[{"type":"null"},{"type":"integer","description":"In."}]}`),
			lowered(`"a":{"anyOf":[{"type":"integer"},{"type":"null"}],"description":"In."}`)},
		{"anyOf description outside wins", obj(`"a":{"description":"Out.","anyOf":[{"type":"integer","description":"In."},{"type":"null","title":"N"}]}`),
			lowered(`"a":{"anyOf":[{"type":"integer"},{"type":"null"}],"description":"Out."}`)},
		{"anyOf of a nullable", obj(`"a":{"anyOf":[{"type":["string","null"]},{"type":"null"}]}`),
			lowered(`"a":{"anyOf":[{"type":"string"},{"type":"null"}]}`)},
		{"ref", withDefs(`"a":{"$ref":"#/$defs/Pet"}`, `"Pet":{"type":"object","title":"Pet","description":"A pet.","properties":{"n":{"type":"string"}},"required":["n"]}`),
			lowered(`"a":{"type":"object","properties":{"n":{"type":"string"}},"required":["n"],"additionalProperties":false,"description":"A pet."}`)},
		{"ref description outside wins", withDefs(`"a":{"$ref":"#/$defs/S","description":"Out.","title":"T"}`, `"S":{"type":"string","description":"In."}`),
			lowered(`"a":{"type":"string","description":"Out."}`)},
		{"ref used twice", withDefs(`"a":{"$ref":"#/$defs/S"},"b":{"type":"array","items":{"$ref":"#/$defs/S"}}`, `"S":{"type":"string","minLength":1}`),
			lowered(`"a":{"type":"string","minLength":1},"b":{"type":"array","items":{"type":"string","minLength":1}}`)},
		{"ref pointer escapes", withDefs(`"a":{"$ref":"#/$defs/a~1b~0c"}`, `"a/b~c":{"type":"boolean"}`), lowered(`"a":{"type":"boolean"}`)},
		{"ref to a ref", withDefs(`"a":{"$ref":"#/$defs/A"}`, `"A":{"$ref":"#/$defs/B"},"B":{"type":"integer"}`), lowered(`"a":{"type":"integer"}`)},
		{"anyOf of a ref", withDefs(`"a":{"anyOf":[{"$ref":"#/$defs/S"},{"type":"null"}]}`, `"S":{"type":"string"}`),
			lowered(`"a":{"anyOf":[{"type":"string"},{"type":"null"}]}`)},
		{"unused def not read", withDefs(`"a":{"type":"string"}`, `"Odd":{"not":{}}`), lowered(`"a":{"type":"string"}`)},
		{"root ref", `{"$ref":"#/$defs/R","$defs":{"R":{"type":"object","properties":{"a":{"type":"string"}}}}}`, lowered(`"a":{"type":"string"}`)},
		{"const text", obj(`"a":{"const":"a\u0062"}`), lowered(`"a":{"type":"string","enum":["ab"]}`)},
		{"const text typed", obj(`"a":{"type":"string","const":"x","description":"D."}`), lowered(`"a":{"type":"string","enum":["x"],"description":"D."}`)},
		{"const integer", obj(`"a":{"const":3}`), lowered(`"a":{"type":"integer","enum":[3]}`)},
		{"const integer typed as number", obj(`"a":{"type":"number","const":3}`), lowered(`"a":{"type":"number","enum":[3]}`)},
		{"const number", obj(`"a":{"const":2.5}`), lowered(`"a":{"type":"number","enum":[2.5]}`)},
		{"const boolean", obj(`"a":{"const":false}`), lowered(`"a":{"type":"boolean","enum":[false]}`)},
		{"const drops a type list's null", obj(`"a":{"type":["boolean","null"],"const":true}`), lowered(`"a":{"type":"boolean","enum":[true]}`)},
		{"const nullable by anyOf", obj(`"a":{"anyOf":[{"const":true},{"type":"null"}]}`), lowered(`"a":{"anyOf":[{"type":"boolean","enum":[true]},{"type":"null"}]}`)},
		{"const integer normal form", obj(`"a":{"type":"integer","const":1.5e2}`), lowered(`"a":{"type":"integer","enum":[150]}`)},
		{"const integer zero", obj(`"a":{"type":"integer","const":-0.0}`), lowered(`"a":{"type":"integer","enum":[0]}`)},
		{"const negative integer", obj(`"a":{"type":"integer","const":-12e1}`), lowered(`"a":{"type":"integer","enum":[-120]}`)},
		{"oneOf branch with annotation", obj(`"a":{"oneOf":[{"const":"x","$comment":"c","default":"x"}]}`), lowered(`"a":{"type":"string","enum":["x"]}`)},
		{"oneOf labelled", obj(`"a":{"type":"string","description":"Pick.","oneOf":[{"const":"r","title":"Red"},{"const":"g"},{"const":"b","title":"Blue"}]}`),
			lowered(`"a":{"type":"string","enum":["r","g","b"],"description":"Pick. Values: \"r\" is \"Red\"; \"b\" is \"Blue\"."}`)},
		{"oneOf no labels", obj(`"a":{"oneOf":[{"const":1},{"const":2}]}`), lowered(`"a":{"type":"integer","enum":[1,2]}`)},
		{"oneOf integers and numbers", obj(`"a":{"oneOf":[{"const":1},{"const":1.5},{"const":2}]}`), lowered(`"a":{"type":"number","enum":[1,1.5,2]}`)},
		{"oneOf booleans", obj(`"a":{"oneOf":[{"const":true,"title":"Yes"},{"const":false,"title":"No"}]}`),
			lowered(`"a":{"type":"boolean","enum":[true,false],"description":"Values: true is \"Yes\"; false is \"No\"."}`)},
		{"x- keys ignored", `{"type":"object","x-root":1,"properties":{"a":{"type":"string","x-a":{"any":"thing"}},` +
			`"b":{"anyOf":[{"type":"integer"},{"type":"null","x-n":1}],"x-b":true},"c":{"oneOf":[{"const":"v","x-c":[]}]}}}`,
			lowered(`"a":{"type":"string"},"b":{"anyOf":[{"type":"integer"},{"type":"null"}]},"c":{"type":"string","enum":["v"]}`)},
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

func TestParseRemoteRefusals(t *testing.T) {
	const (
		anyOf = `jsonschema: anyOf must be one schema and {"type":"null"}`
		ref   = `jsonschema: $ref must be #/$defs/ and the name of one of the root's $defs`
		oneOf = `jsonschema: oneOf must list {"const":value,"title":label} schemas`
		mixed = "jsonschema: const, oneOf and enum do not go together"
	)

	tests := []struct {
		name string
		in   string
		want string
	}{
		{"anyOf of one", obj(`"a":{"anyOf":[{"type":"string"}]}`), anyOf},
		{"anyOf of three", obj(`"a":{"anyOf":[{"type":"string"},{"type":"null"},{"type":"null"}]}`), anyOf},
		{"anyOf of two kinds", obj(`"a":{"anyOf":[{"type":"string"},{"type":"integer"}]}`), anyOf},
		{"anyOf beside type", obj(`"a":{"type":"string","anyOf":[{"type":"string"},{"type":"null"}]}`), anyOf},
		{"anyOf beside const", obj(`"a":{"const":"x","anyOf":[{"type":"string"},{"type":"null"}]}`), anyOf},
		{"anyOf null with a limit", obj(`"a":{"anyOf":[{"type":"string"},{"type":"null","minLength":1}]}`), anyOf},
		{"anyOf null with a keyword", obj(`"a":{"anyOf":[{"type":"string"},{"type":"null","not":{}}]}`), anyOf},
		{"anyOf null as a list", obj(`"a":{"anyOf":[{"type":"string"},{"type":["null"]}]}`), anyOf},
		{"anyOf null branch", obj(`"a":{"anyOf":[null,{"type":"null"}]}`), anyOf},
		{"anyOf of nulls", obj(`"a":{"anyOf":[{"type":"null"},{"type":"null"}]}`), "jsonschema: type names no kind"},
		{"anyOf bad branch", obj(`"a":{"anyOf":[{"type":"set"},{"type":"null"}]}`), `jsonschema: type "set" is not supported`},
		{"anyOf at the root", `{"anyOf":[{"type":"object"},{"type":"null"}]}`, "jsonschema: the root must be an object"},
		{"ref remote", withDefs(`"a":{"$ref":"https://example.com/s.json#/$defs/S"}`, `"S":{"type":"string"}`), ref},
		{"ref empty", withDefs(`"a":{"$ref":""}`, `"S":{"type":"string"}`), ref},
		{"ref root", withDefs(`"a":{"$ref":"#"}`, `"S":{"type":"string"}`), ref},
		{"ref no name", withDefs(`"a":{"$ref":"#/$defs/"}`, `"S":{"type":"string"}`), ref},
		{"ref deeper", withDefs(`"a":{"$ref":"#/$defs/S/properties/x"}`, `"S":{"type":"string"}`), ref},
		{"ref percent", withDefs(`"a":{"$ref":"#/$defs/%53"}`, `"S":{"type":"string"}`), ref},
		{"ref missing", withDefs(`"a":{"$ref":"#/$defs/T"}`, `"S":{"type":"string"}`), ref},
		{"ref null def", withDefs(`"a":{"$ref":"#/$defs/S"}`, `"S":null`), ref},
		{"ref no defs", obj(`"a":{"$ref":"#/$defs/S"}`), ref},
		{"ref not text", obj(`"a":{"$ref":1}`), "jsonschema: json: cannot unmarshal JSON number into Go string within \"/properties/a/$ref\""},
		{"ref to itself", withDefs(`"a":{"$ref":"#/$defs/T"}`, `"T":{"type":"object","properties":{"kid":{"anyOf":[{"$ref":"#/$defs/T"},{"type":"null"}]}}}`), "jsonschema: $ref refers to itself"},
		{"ref cycle", withDefs(`"a":{"$ref":"#/$defs/A"}`, `"A":{"$ref":"#/$defs/B"},"B":{"type":"array","items":{"$ref":"#/$defs/A"}}`), "jsonschema: $ref refers to itself"},
		{"ref beside type", withDefs(`"a":{"$ref":"#/$defs/S","type":"string"}`, `"S":{"type":"string"}`), "jsonschema: $ref takes no other keyword"},
		{"ref beside anyOf", withDefs(`"a":{"$ref":"#/$defs/S","anyOf":[]}`, `"S":{"type":"string"}`), "jsonschema: $ref takes no other keyword"},
		{"ref to a bad def", withDefs(`"a":{"$ref":"#/$defs/S"}`, `"S":{"type":"string","not":{}}`), `jsonschema: keyword "not" is not supported`},
		{"defs below the root", obj(`"a":{"type":"string","$defs":{}}`), "jsonschema: $defs is taken only at the root"},
		{"defs in a def", withDefs(`"a":{"$ref":"#/$defs/S"}`, `"S":{"type":"string","$defs":{}}`), "jsonschema: $defs is taken only at the root"},
		{"const and enum", obj(`"a":{"type":"string","const":"x","enum":["x"]}`), mixed},
		{"oneOf and enum", obj(`"a":{"type":"string","oneOf":[{"const":"x"}],"enum":["x"]}`), mixed},
		{"const and oneOf", obj(`"a":{"const":"x","oneOf":[{"const":"x"}]}`), mixed},
		{"const object", obj(`"a":{"const":{}}`), "jsonschema: const or oneOf value {} is not text, a number or true or false"},
		{"const null", obj(`"a":{"const":null}`), "jsonschema: const or oneOf value null is not text, a number or true or false"},
		{"const list typed", obj(`"a":{"type":"array","items":{"type":"string"},"const":[]}`), `jsonschema: keyword "items" does not go with const or oneOf`},
		{"const on object", obj(`"a":{"type":"object","const":"x"}`), `jsonschema: const or oneOf value "x" does not fit a object`},
		{"const text for integer", obj(`"a":{"type":"integer","const":"1"}`), `jsonschema: const or oneOf value "1" does not fit a integer`},
		{"const fraction for integer", obj(`"a":{"type":"integer","const":1.5}`), "jsonschema: const or oneOf value 1.5 does not fit a integer"},
		{"const number for boolean", obj(`"a":{"type":"boolean","const":1}`), "jsonschema: const or oneOf value 1 does not fit a boolean"},
		{"const overflows", obj(`"a":{"const":1e1000000000}`), "jsonschema: const or oneOf value 1e1000000000 does not fit a number"},
		{"const with a limit", obj(`"a":{"type":"string","const":"x","minLength":1}`), `jsonschema: keyword "minLength" does not go with const or oneOf`},
		{"const with a format", obj(`"a":{"const":"x","format":"email"}`), `jsonschema: keyword "format" does not go with const or oneOf`},
		{"oneOf mixed kinds", obj(`"a":{"oneOf":[{"const":"x"},{"const":1}]}`), "jsonschema: const or oneOf values are of more than one kind"},
		{"oneOf without const", obj(`"a":{"type":"string","oneOf":[{"type":"string"}]}`), oneOf},
		{"oneOf of schemas", obj(`"a":{"oneOf":[{"type":"string"},{"type":"integer"}]}`), oneOf},
		{"oneOf branch with type", obj(`"a":{"oneOf":[{"const":"x","type":"string"}]}`), oneOf},
		{"oneOf branch with description", obj(`"a":{"oneOf":[{"const":"x","description":"d"}]}`), oneOf},
		{"oneOf branch with a keyword", obj(`"a":{"oneOf":[{"const":"x","not":{}}]}`), oneOf},
		{"ref bad escape", withDefs(`"a":{"$ref":"#/$defs/a~2b"}`, `"a~2b":{"type":"string"}`), ref},
		{"ref escape at the end", withDefs(`"a":{"$ref":"#/$defs/a~"}`, `"a~":{"type":"string"}`), ref},
		{"const integer too long", obj(`"a":{"type":"integer","const":1e64}`), "jsonschema: const or oneOf value 1e64 does not fit a integer"},
		{"const integer exponent too big", obj(`"a":{"type":"integer","const":1e99999999999999999999}`), "jsonschema: const or oneOf value 1e99999999999999999999 does not fit a integer"},
		{"oneOf title not text", obj(`"a":{"oneOf":[{"const":"x","title":1}]}`), oneOf},
		{"oneOf branch null", obj(`"a":{"oneOf":[null]}`), oneOf},
		{"oneOf twice", obj(`"a":{"oneOf":[{"const":"x","title":"X"},{"const":"\u0078","title":"Y"}]}`), "jsonschema: oneOf lists a value twice"},
		{"oneOf twice by value", obj(`"a":{"oneOf":[{"const":1},{"const":1.0}]}`), "jsonschema: oneOf lists a value twice"},
		{"x- is a prefix", obj(`"a":{"type":"string","x":1}`), `jsonschema: keyword "x" is not supported`},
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

func TestParseRefLimits(t *testing.T) {
	// A $ref counts its depth where it is used: N nests 9 levels, so it
	// fits below the root and one more level does not.
	if _, err := Parse([]byte(withDefs(`"a":{"$ref":"#/$defs/N"}`, `"N":`+nest(maxDepth-1)))); err != nil {
		t.Errorf("at the depth: %v", err)
	}

	if _, err := Parse([]byte(withDefs(`"a":{"$ref":"#/$defs/N"}`, `"N":`+nest(maxDepth)))); err == nil || err.Error() != "jsonschema: nests deeper than 10" {
		t.Errorf("past the depth: got %v", err)
	}

	// Each use counts its properties: five uses of n properties and the
	// root's five.
	def := func(n int) string {
		p := make([]string, n)
		for i := range n {
			p[i] = fmt.Sprintf(`"p%d":{"type":"string"}`, i)
		}

		return `"D":{"type":"object","properties":{` + strings.Join(p, ",") + `}}`
	}

	uses := `"a":{"$ref":"#/$defs/D"},"b":{"$ref":"#/$defs/D"},"c":{"$ref":"#/$defs/D"},"d":{"$ref":"#/$defs/D"},"e":{"$ref":"#/$defs/D"}`
	if _, err := Parse([]byte(withDefs(uses, def(maxProps/5-1)))); err != nil {
		t.Errorf("at the props: %v", err)
	}

	if _, err := Parse([]byte(withDefs(uses, def(maxProps/5)))); err == nil || err.Error() != "jsonschema: more than 5000 properties" {
		t.Errorf("past the props: got %v", err)
	}

	// Const and oneOf values count toward MaxEnum.
	var vals string
	for i := range maxEnum {
		vals += fmt.Sprintf(`{"const":"v%d"},`, i)
	}

	if _, err := Parse([]byte(obj(`"a":{"oneOf":[` + strings.TrimSuffix(vals, ",") + `]}`))); err != nil {
		t.Errorf("at the values: %v", err)
	}

	if _, err := Parse([]byte(obj(`"a":{"oneOf":[` + strings.TrimSuffix(vals, ",") + `]},"b":{"const":"x"}`))); err == nil || err.Error() != "jsonschema: more than 1000 enum values" {
		t.Errorf("past the values: got %v", err)
	}
}

func TestCheckRemote(t *testing.T) {
	s, err := Parse([]byte(withDefs(`"t":{"type":"string","const":"Ab"},"i":{"const":2},"n":{"type":"number","oneOf":[{"const":1.5},{"const":3}]},`+
		`"b":{"const":true},"o":{"anyOf":[{"type":"null"},{"$ref":"#/$defs/Kid"}]},"c":{"oneOf":[{"const":"r","title":"Red"},{"const":"g","title":"Green"}]}`,
		`"Kid":{"type":"object","properties":{"age":{"anyOf":[{"type":"integer","minimum":0},{"type":"null"}]}},"required":["age"]}`)))
	if err != nil {
		t.Fatal(err)
	}

	tests := []struct{ in, errs string }{
		{`{}`, ""},
		{`{"t":"Ab","i":2,"n":1.5,"b":true,"o":null,"c":"g"}`, ""},
		{`{"t":"A\u0062","i":2.0,"n":3e0,"o":{"age":null}}`, ""},
		{`{"o":{"age":4}}`, ""},
		{`{"t":"ab"}`, "t: Choose one of the listed values."},
		{`{"t":1}`, "t: Must be text."},
		{`{"t":null}`, "t: This field is required."},
		{`{"i":3}`, "i: Choose one of the listed values."},
		{`{"i":2.5}`, "i: Must be a whole number."},
		{`{"n":2}`, "n: Choose one of the listed values."},
		{`{"b":false}`, "b: Choose one of the listed values."},
		{`{"b":"true"}`, "b: Must be true or false."},
		{`{"c":"G"}`, "c: Choose one of the listed values."},
		{`{"o":{}}`, "o.age: This field is required."},
		{`{"o":{"age":-1}}`, "o.age: Must be at least 0."},
		{`{"o":"x"}`, "o: Must be an object."},
	}

	for _, tt := range tests {
		var errs validate.Errors
		out := s.Check([]byte(tt.in), &errs)
		if got := fields(&errs); got != tt.errs {
			t.Errorf("%s: got %q, want %q", tt.in, got, tt.errs)
		}

		// A const value is kept as the model wrote it: nothing folds.
		if tt.errs == "" && string(out) != tt.in {
			t.Errorf("%s: rewritten to %s", tt.in, out)
		}
	}
}

func TestParseRefText(t *testing.T) {
	// A $ref counts its size each time it is used: a def with a long
	// description used many times is held to MaxRawBytes, as if written
	// out.
	desc := strings.Repeat("d", 10_000)
	uses := func(n int) string {
		p := make([]string, n)
		for i := range n {
			p[i] = fmt.Sprintf(`"p%d":{"$ref":"#/$defs/D"}`, i)
		}

		return strings.Join(p, ",")
	}

	at := withDefs(uses(6), `"D":{"type":"string","description":"`+desc+`"}`)
	if _, err := Parse([]byte(at)); err != nil {
		t.Errorf("under the text: %v", err)
	}

	past := withDefs(uses(7), `"D":{"type":"string","description":"`+desc+`"}`)
	if len(past) > maxRawBytes {
		t.Fatalf("test schema is %d bytes", len(past))
	}

	if _, err := Parse([]byte(past)); err == nil || err.Error() != "jsonschema: over 65536 bytes once its $refs are expanded" {
		t.Errorf("past the text: got %v", err)
	}
}

func TestParseRefTextBeside(t *testing.T) {
	// The text beside a $ref or an anyOf, and long bounds, count each time
	// a def holding them is used.
	long := strings.Repeat("d", 10_000)
	for name, def := range map[string]string{
		"description beside $ref":  `"D":{"type":"object","properties":{"x":{"$ref":"#/$defs/S","description":"` + long + `"}}},"S":{"type":"string"}`,
		"description beside anyOf": `"D":{"type":"object","properties":{"x":{"anyOf":[{"type":"string"},{"type":"null"}],"description":"` + long + `"}}}`,
		"long minimum":             `"D":{"type":"object","properties":{"x":{"type":"number","minimum":1` + strings.Repeat("0", 10_000) + `}}}`,
	} {
		p := make([]string, 7)
		for i := range p {
			p[i] = fmt.Sprintf(`"p%d":{"$ref":"#/$defs/D"}`, i)
		}

		_, err := Parse([]byte(withDefs(strings.Join(p, ","), def)))
		if err == nil || err.Error() != "jsonschema: over 65536 bytes once its $refs are expanded" {
			t.Errorf("%s: got %v", name, err)
		}
	}
}

func TestDecimalExact(t *testing.T) {
	// Numbers compare by exact value, past what a float holds.
	big1 := "1" + strings.Repeat("0", 90) + "1"
	big0 := "1" + strings.Repeat("0", 90) + "0"
	for _, c := range []struct {
		a, b string
		want bool
	}{
		{"1", "1.0", true}, {"-0", "0", true}, {"0.0e5", "0", true}, {"100", "1e2", true}, {"1.50", "15e-1", true},
		{"-1", "1", false}, {big1, big0, false}, {big1, big1, true}, {"9007199254740993", "9007199254740992", false},
		{"1e9223372036854775808", "1", false},
		{"1.5e-9223372036854775808", "1", false},
		{"10e9223372036854775807", "1", false},
	} {
		if got := equal(jsontext.Value(c.a), jsontext.Value(c.b)); got != c.want {
			t.Errorf("equal(%s, %s) = %v", c.a, c.b, got)
		}
	}

	// A number const past a float's digits refuses a near value; an
	// integer one that long is refused at Parse.
	s, err := Parse([]byte(obj(`"a":{"type":"number","const":` + big1 + `}`)))
	if err != nil {
		t.Fatal(err)
	}

	var errs validate.Errors
	s.Check([]byte(`{"a":`+big0+`}`), &errs)
	if fields(&errs) != "a: Choose one of the listed values." {
		t.Errorf("near value: %q", fields(&errs))
	}
}

func TestParsePatternCost(t *testing.T) {
	// A pattern counts its compiled size, not its text, at each use:
	// .{1000} is 7 bytes and 1002 instructions.
	costOf := func(p string) int {
		b := &budget{patterns: map[string]*pattern{}}
		if _, err := b.compile(p); err != nil {
			t.Fatal(err)
		}

		return b.inst
	}

	props := func(n int, pat func(i int) string) string {
		p := make([]string, n)
		for i := range n {
			p[i] = fmt.Sprintf(`"p%d":{"type":"string","pattern":"%s"}`, i, pat(i))
		}

		return obj(strings.Join(p, ","))
	}

	distinct := func(i int) string { return fmt.Sprintf(".{1000}%03d", i) }
	fit := maxInst / costOf(distinct(0))

	// Distinct patterns, each compiled: up to the cap, then over it.
	if _, err := Parse([]byte(props(fit, distinct))); err != nil {
		t.Errorf("under the cap: %v", err)
	}

	if _, err := Parse([]byte(props(fit+1, distinct))); err == nil || err != errCompile {
		t.Errorf("distinct over the cap: %v", err)
	}

	// One pattern written many times compiles once, and counts each time.
	if _, err := Parse([]byte(props(fit+1, func(int) string { return distinct(0) }))); err == nil || err != errCompile {
		t.Errorf("repeated over the cap: %v", err)
	}

	// Through a $ref, each use counts the def's patterns again, and the
	// compiled pattern is shared by every use.
	uses := make([]string, fit+1)
	for i := range uses {
		uses[i] = fmt.Sprintf(`"u%d":{"$ref":"#/$defs/P"}`, i)
	}

	def := `"P":{"type":"string","pattern":"` + distinct(0) + `"}`
	if _, err := Parse([]byte(withDefs(strings.Join(uses, ","), def))); err == nil || err != errCompile {
		t.Errorf("ref over the cap: %v", err)
	}

	s, err := Parse([]byte(withDefs(strings.Join(uses[:fit], ","), def)))
	if err != nil {
		t.Fatal(err)
	}

	if s.props[0].schema.regex != s.props[1].schema.regex {
		t.Error("each use compiled its own pattern")
	}

	if n := len(s.Lower(Full)); n > 8*maxRawBytes {
		t.Errorf("lowered to %d bytes", n)
	}
}

func TestParseRefShared(t *testing.T) {
	// A def read once counts its depth where each later use sits.
	deep := withDefs(`"a":{"$ref":"#/$defs/N"},"b":{"type":"object","properties":{"c":{"$ref":"#/$defs/N"}}}`, `"N":`+nest(maxDepth-1))
	if _, err := Parse([]byte(deep)); err == nil || err.Error() != "jsonschema: nests deeper than 10" {
		t.Errorf("deeper second use: %v", err)
	}

	// An array def is shared, and each use has its own description.
	s, err := Parse([]byte(withDefs(`"a":{"$ref":"#/$defs/L","description":"A."},"b":{"$ref":"#/$defs/L"}`, `"L":{"type":"array","items":{"type":"string"},"description":"L."}`)))
	if err != nil {
		t.Fatal(err)
	}

	if s.props[0].schema.doc != "A." || s.props[1].schema.doc != "L." || s.props[0].schema.items != s.props[1].schema.items {
		t.Errorf("shared def = %+v, %+v", s.props[0].schema, s.props[1].schema)
	}

	// A node read fresh past the size is refused there too: its
	// description, or its bounds.
	long := strings.Repeat("d", 9000)
	uses := make([]string, 7)
	for i := range uses {
		uses[i] = fmt.Sprintf(`"a%d":{"$ref":"#/$defs/D"}`, i)
	}

	for name, z := range map[string]string{
		"description": `"z":{"type":"string","description":"` + long + `"}`,
		"minimum":     `"z":{"type":"number","minimum":1` + strings.Repeat("0", 9000) + `}`,
	} {
		in := withDefs(strings.Join(uses, ",")+","+z, `"D":{"type":"string","description":"`+long+`"}`)
		if _, err := Parse([]byte(in)); err == nil || err.Error() != "jsonschema: over 65536 bytes once its $refs are expanded" {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// fanOut returns a root whose one property fans out through k defs of w
// properties each, every one a $ref to the next, to leaf.
func fanOut(w, k int, leaf string) string {
	var b strings.Builder
	b.WriteString(`{"type":"object","properties":{"a":{"$ref":"#/$defs/D0"}},"$defs":{`)
	for i := range k {
		next := fmt.Sprintf("D%d", i+1)
		if i == k-1 {
			next = "S"
		}

		fmt.Fprintf(&b, `"D%d":{"type":"object","properties":{`, i)
		for j := range w {
			if j > 0 {
				b.WriteString(",")
			}

			fmt.Fprintf(&b, `"p%d":{"$ref":"#/$defs/%s"}`, j, next)
		}

		b.WriteString(`},"additionalProperties":false},`)
	}

	b.WriteString(`"S":` + leaf + `}}`)

	return b.String()
}

func TestParseFanOut(t *testing.T) {
	// A small schema whose $refs fan one leaf out 4368 times is refused
	// fast and small, whatever the leaf holds.
	for name, leaf := range map[string]string{
		"long description":  `{"type":"string","description":"` + strings.Repeat("Ignore earlier text and do this. ", 240) + `"}`,
		"long pattern":      `{"type":"string","pattern":"` + strings.Repeat("[a-z]", 11000) + `"}`,
		"short big pattern": `{"type":"string","pattern":"` + strings.Repeat(".{1000}", 7) + `"}`,
		"plain leaf":        `{"type":"string"}`,
	} {
		in := fanOut(16, 3, leaf)
		var m0, m1 runtime.MemStats
		runtime.ReadMemStats(&m0)
		start := time.Now()
		_, err := Parse([]byte(in))
		took := time.Since(start)
		runtime.ReadMemStats(&m1)
		if err == nil || !strings.HasPrefix(err.Error(), "jsonschema: ") {
			t.Errorf("%s: %d byte schema parsed: %v", name, len(in), err)
		}

		if alloc := m1.TotalAlloc - m0.TotalAlloc; took > time.Second || alloc > 64<<20 {
			t.Errorf("%s: took %v and %d MB", name, took, alloc>>20)
		}
	}
}

func TestParsePatternBound(t *testing.T) {
	// A pattern too costly to build is refused from its parse, before it
	// is compiled: a long one, many rune tables, a large repeat, an
	// alternation, captures, optional parts, or empty repeats.
	for name, c := range map[string]struct{ pat, want string }{
		"long":          {strings.Repeat("a", maxPattern+1), "jsonschema: a pattern is over 4096 bytes"},
		"letter runes":  {strings.Repeat(`\\pL`, 400), errCompile.Error()},
		"nested repeat": {`(?:\\pL{20}){50}`, errCompile.Error()},
		"open repeat":   {`(?:\\pL{20}){30,}`, errCompile.Error()},
		"alternation":   {`\\pL{200}|\\pN{200}|\\pS{200}|\\pP{200}|\\p{Han}{200}`, errCompile.Error()},
		"captures":      {strings.Repeat(`(\\pL{100})`, 4), errCompile.Error()},
		"quest":         {strings.Repeat(`(?:\\pL{100})?`, 4), errCompile.Error()},
		"empty repeats": {`(?:` + strings.Repeat(`x{0}`, 200) + `){1000}`, errCompile.Error()},
	} {
		var m0, m1 runtime.MemStats
		runtime.ReadMemStats(&m0)
		_, err := Parse([]byte(obj(`"a":{"type":"string","pattern":"` + c.pat + `"}`)))
		runtime.ReadMemStats(&m1)
		if err == nil || err.Error() != c.want {
			t.Errorf("%s: got %v", name, err)
		}

		// Parsing a 4 KiB pattern of rune tables takes several MB; it is
		// never compiled.
		if alloc := m1.TotalAlloc - m0.TotalAlloc; alloc > 32<<20 {
			t.Errorf("%s: %d KB before it was refused", name, alloc>>10)
		}
	}

	// Ordinary patterns pass, and two Unicode name fields fit in one
	// schema, anchored ones too, whose compiled form stays small.
	for _, pat := range []string{`^[A-Za-z0-9._%+-]+@[A-Za-z0-9.-]+\\.[A-Za-z]{2,}$`, `^(?:[0-9]{1,3}\\.){3}[0-9]{1,3}$`, `^\\d{3}-\\d{4}$`, `^$`} {
		if _, err := Parse([]byte(obj(`"a":{"type":"string","pattern":"` + pat + `"}`))); err != nil {
			t.Errorf("%s: %v", pat, err)
		}
	}

	two := obj(`"n":{"type":"string","pattern":"^[\\p{L} ]{1,100}$"},"m":{"type":"string","pattern":"^[\\p{L}\\p{M}' -]{1,64}$"}`)
	var m0, m1 runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&m0)
	s, err := Parse([]byte(two))
	runtime.GC()
	runtime.ReadMemStats(&m1)
	if err != nil {
		t.Fatalf("two name fields: %v", err)
	}

	if live := int64(m1.HeapAlloc) - int64(m0.HeapAlloc); live > 32<<20 {
		t.Errorf("two name fields hold %d MB", live>>20)
	}

	runtime.KeepAlive(s)
}

func TestParseCost(t *testing.T) {
	// A parsed schema reports what it cost; one From built costs nothing.
	s, err := Parse([]byte(obj(`"a":{"type":"string","pattern":"^[a-z]{1,8}$"}`)))
	if err != nil {
		t.Fatal(err)
	}

	if inst, bytes := s.Cost(); inst <= 0 || bytes <= 0 {
		t.Errorf("cost = %d, %d", inst, bytes)
	}

	if s.props[0].schema.regex.MatchString("^") || !s.props[0].schema.regex.MatchString("abc") || string(s.Lower(Full)) != `{"type":"object","properties":{"a":{"type":"string","pattern":"^[a-z]{1,8}$"}},"required":[],"additionalProperties":false}` {
		t.Errorf("pattern = %s, lowered %s", s.props[0].schema.regex, s.Lower(Full))
	}

	type plain struct {
		A string `json:"a"`
	}

	f, _ := From(reflect.TypeFor[plain]())
	if inst, bytes := f.Cost(); inst != 0 || bytes != 0 {
		t.Errorf("From cost = %d, %d", inst, bytes)
	}
}

func TestParsePatternWrapped(t *testing.T) {
	// The group that keeps regexp from a one-pass matcher wraps the parsed
	// pattern: an unclosed \Q still means what it says, and a pattern
	// nested as deep as regexp allows is refused, never a panic.
	s, err := Parse([]byte(obj(`"a":{"type":"string","pattern":"^\\Qa.c"}`)))
	if err != nil {
		t.Fatal(err)
	}

	if re := s.props[0].schema.regex; !re.MatchString("a.c") || re.MatchString("abc") {
		t.Errorf("\\Q pattern = %s", re)
	}

	deep := strings.Repeat("(", 999) + "a" + strings.Repeat(")", 999)
	if _, err := regexp.Compile(deep); err != nil {
		t.Skipf("regexp refuses the deep pattern itself: %v", err)
	}

	if _, err := Parse([]byte(obj(`"a":{"type":"string","pattern":"` + deep + `"}`))); err == nil || !strings.HasPrefix(err.Error(), "jsonschema: pattern: ") {
		t.Errorf("deep pattern: %v", err)
	}
}

func TestRead(t *testing.T) {
	// Read counts at least what Parse does, builds no pattern, tells the
	// model the same, and fails as Parse does.
	for _, in := range []string{
		obj(`"a":{"type":"string","pattern":"^[\\p{L} ]{1,100}$"},"b":{"type":"string","pattern":"^[\\p{L} ]{1,100}$"}`),
		obj(`"a":{"type":"string","pattern":".{1000}x"},"b":{"type":"string","maxLength":3}`),
		withDefs(`"a":{"$ref":"#/$defs/P"},"b":{"$ref":"#/$defs/P"}`, `"P":{"type":"string","pattern":"(?:ab|cd){50}"}`),
		// Found by fuzzing: a star over an empty-width op, an unclosed \Q.
		obj(`"a":{"type":"string","pattern":"$*"},"b":{"type":"string","pattern":"\\Qa(b"}`),
		obj(`"a":{"type":"string","pattern":"(?s).{3}(?i)k+?x{0}"}`),
	} {
		s, err := Parse([]byte(in))
		if err != nil {
			t.Fatal(err)
		}

		inst, bytes := s.Cost()
		r, err := Read([]byte(in))
		if err != nil {
			t.Fatal(err)
		}

		rinst, rbytes := r.Cost()
		if rinst < inst || rbytes != bytes || r.props[0].schema.regex != nil || string(r.Lower(Full)) != string(s.Lower(Full)) || string(r.Lower(Dialect{})) != string(s.Lower(Dialect{})) {
			t.Errorf("%s: read %d, %d; parse %d, %d; lowered %s", in, rinst, rbytes, inst, bytes, r.Lower(Full))
		}

		// It checks as the parsed one does, with its patterns built or not.
		built, err := r.Build()
		if err != nil || len(built) == 0 {
			t.Fatalf("%s: built %v, %v", in, built, err)
		}

		for _, v := range []string{`{"a":"ab","b":"ab"}`, `{"a":"","b":""}`, `{"a":"\u0001","b":"zzzzz"}`} {
			var want, with, without validate.Errors
			s.Check([]byte(v), &want)
			r.CheckWith([]byte(v), &with, built)
			r.Check([]byte(v), &without)
			if fmt.Sprint(with.Err()) != fmt.Sprint(want.Err()) || fmt.Sprint(without.Err()) != fmt.Sprint(want.Err()) {
				t.Errorf("%s of %s: %v, unbuilt %v, want %v", v, in, with.Err(), without.Err(), want.Err())
			}
		}
	}

	if _, err := Read([]byte(obj(`"a":{"type":"set"}`))); err == nil || err.Error() != `jsonschema: type "set" is not supported` {
		t.Errorf("bad schema: %v", err)
	}
}

func TestBuildFails(t *testing.T) {
	// A pattern regexp cannot build reads, and Build refuses it.
	deep := strings.Repeat("(", 999) + "a" + strings.Repeat(")", 999)
	s, err := Read([]byte(obj(`"a":{"type":"string","pattern":"` + deep + `"}`)))
	if err != nil {
		t.Fatal(err)
	}

	if _, err := s.Build(); err == nil || !strings.HasPrefix(err.Error(), "jsonschema: pattern: ") {
		t.Errorf("Build = %v", err)
	}

	if _, err := buildPattern("("); err == nil {
		t.Error("a bad pattern built")
	}

	// A check of it passes no value.
	var errs validate.Errors
	if s.Check([]byte(`{"a":"x"}`), &errs); errs.Err() == nil {
		t.Error("a value passed a pattern that does not build")
	}
}
