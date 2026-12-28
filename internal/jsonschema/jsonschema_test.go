package jsonschema

import (
	"encoding/json/jsontext"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"go.vel.build/velocity/validate"
)

// fields returns the recorded fields as "path: detail", joined by "; ".
func fields(errs *validate.Errors) string {
	err := errs.Err()
	if err == nil {
		return ""
	}

	return strings.TrimPrefix(err.Error(), "invalid input: ")
}

// kinds has a field of each Go kind a schema takes.
type kinds struct {
	S   string
	B   bool
	I   int
	I8  int8
	I16 int16
	I32 int32
	I64 int64
	U   uint
	U8  uint8
	U16 uint16
	U32 uint32
	U64 uint64
	F32 float32
	F64 float64
	T   time.Time
	P   *int
	PT  *time.Time
	L   []string
	A   [3]bool
	N   struct{ X string }
}

func TestFromKinds(t *testing.T) {
	s, err := From(reflect.TypeFor[kinds]())
	if err != nil {
		t.Fatal(err)
	}

	// Each kind maps to a JSON type with the bounds of its size.
	tests := []struct {
		name, kind, min, max string
		null                 bool
		format               string
	}{
		{"S", "string", "", "", false, ""},
		{"B", "boolean", "", "", false, ""},
		{"I", "integer", "-9223372036854775808", "9223372036854775807", false, ""},
		{"I8", "integer", "-128", "127", false, ""},
		{"I16", "integer", "-32768", "32767", false, ""},
		{"I32", "integer", "-2147483648", "2147483647", false, ""},
		{"I64", "integer", "-9223372036854775808", "9223372036854775807", false, ""},
		{"U", "integer", "0", "18446744073709551615", false, ""},
		{"U8", "integer", "0", "255", false, ""},
		{"U16", "integer", "0", "65535", false, ""},
		{"U32", "integer", "0", "4294967295", false, ""},
		{"U64", "integer", "0", "18446744073709551615", false, ""},
		{"F32", "number", "", "", false, ""},
		{"F64", "number", "", "", false, ""},
		{"T", "string", "", "", false, "date-time"},
		{"P", "integer", "-9223372036854775808", "9223372036854775807", true, ""},
		{"PT", "string", "", "", true, "date-time"},
		{"L", "array", "", "", false, ""},
		{"A", "array", "", "", false, ""},
		{"N", "object", "", "", false, ""},
	}

	if len(s.props) != len(tests) {
		t.Fatalf("got %d props, want %d", len(s.props), len(tests))
	}

	for i, tt := range tests {
		p := s.props[i]
		got := [...]any{p.name, string(p.schema.kind), p.schema.min, p.schema.max, p.schema.null, p.schema.format, p.required}
		want := [...]any{tt.name, tt.kind, tt.min, tt.max, tt.null, tt.format, true}
		if got != want {
			t.Errorf("prop %d: got %v, want %v", i, got, want)
		}
	}

	// A fixed array has its length as both counts; a slice has none.
	if a := s.props[18].schema; a.minLen != 3 || a.maxLen != 3 || a.items.kind != booleanKind {
		t.Errorf("array: got %d..%d of %s", a.minLen, a.maxLen, a.items.kind)
	}

	if l := s.props[17].schema; l.minLen != 0 || l.maxLen != -1 || l.items.kind != stringKind {
		t.Errorf("slice: got %d..%d of %s", l.minLen, l.maxLen, l.items.kind)
	}

	if n := s.props[19].schema; len(n.props) != 1 || n.props[0].name != "X" {
		t.Errorf("nested: got %+v", n.props)
	}
}

// named has json names, options, docs and skipped fields.
type named struct {
	A      string         `json:"a,omitempty" doc:"The a."`
	B      int            `json:",omitzero"`
	Hidden map[string]int `json:"-"`
	Dash   string         `json:"-,"`
	low    int
}

func TestFromNames(t *testing.T) {
	s, err := From(reflect.TypeFor[named]())
	if err != nil {
		t.Fatal(err)
	}

	// json names win, "-" skips, "-," names the field "-", unexported is skipped.
	var got []string
	for _, p := range s.props {
		got = append(got, p.name+"|"+p.schema.doc)
	}

	want := "a|The a.,B|,-|"
	if strings.Join(got, ",") != want {
		t.Errorf("got %q, want %q", strings.Join(got, ","), want)
	}

	_ = named{}.low
}

// field returns the schema of a one-field struct with field type typ and tag.
func field(t *testing.T, typ reflect.Type, tag string) (*Schema, error) {
	t.Helper()
	st := reflect.StructOf([]reflect.StructField{{Name: "F", Type: typ, Tag: reflect.StructTag(tag)}})
	s, err := From(st)
	if err != nil {
		return nil, err
	}

	return s.props[0].schema, nil
}

func TestFromTags(t *testing.T) {
	str := reflect.TypeFor[string]()
	tests := []struct {
		name string
		typ  reflect.Type
		tag  string
		want string
	}{
		{"min max int", reflect.TypeFor[int](), `schema:"min=1,max=5"`, `{"type":"integer","minimum":1,"maximum":5}`},
		{"min max uint8", reflect.TypeFor[uint8](), `schema:"min=2,max=9"`, `{"type":"integer","minimum":2,"maximum":9}`},
		{"min max float", reflect.TypeFor[float64](), `schema:"min=-0.5,max=1e3"`, `{"type":"number","minimum":-0.5,"maximum":1e3}`},
		{"minlen maxlen string", str, `schema:"minlen=1,maxlen=5"`, `{"type":"string","minLength":1,"maxLength":5}`},
		{"minlen maxlen slice", reflect.TypeFor[[]int](), `schema:"minlen=1,maxlen=2"`, `{"type":"array","items":{"type":"integer","minimum":-9223372036854775808,"maximum":9223372036854775807},"minItems":1,"maxItems":2}`},
		{"maxlen on array", reflect.TypeFor[[4]bool](), `schema:"maxlen=6"`, `{"type":"array","items":{"type":"boolean"},"minItems":4,"maxItems":6}`},
		{"oneof string", str, `schema:"oneof=a|b c"`, `{"type":"string","enum":["a","b c"]}`},
		{"oneof int", reflect.TypeFor[int8](), `schema:"oneof=-1|0|7"`, `{"type":"integer","enum":[-1,0,7],"minimum":-128,"maximum":127}`},
		{"pattern", str, `schema:"pattern=^[a,b]+$"`, `{"type":"string","pattern":"^[a,b]+$"}`},
		{"pattern last", str, `schema:"minlen=2,pattern=^x,y$"`, `{"type":"string","minLength":2,"pattern":"^x,y$"}`},
		{"email", str, `schema:"email"`, `{"type":"string","format":"email"}`},
		{"url", str, `schema:"url"`, `{"type":"string","format":"uri"}`},
		{"pointer keeps tags", reflect.TypeFor[*string](), `schema:"maxlen=3" doc:"Short."`, `{"anyOf":[{"type":"string","maxLength":3},{"type":"null"}],"description":"Short."}`},
		{"trailing comma", str, `schema:"minlen=1,"`, `{"type":"string","minLength":1}`},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, err := field(t, tt.typ, tt.tag)
			if err != nil {
				t.Fatal(err)
			}

			if got := string(s.Lower(Full)); got != tt.want {
				t.Errorf("got  %s\nwant %s", got, tt.want)
			}
		})
	}
}

func TestFromTagRefusals(t *testing.T) {
	str, i, b := reflect.TypeFor[string](), reflect.TypeFor[int](), reflect.TypeFor[bool]()
	tests := []struct {
		name string
		typ  reflect.Type
		tag  string
		want string
	}{
		{"min on string", str, "min=1", `.F: string: schema option "min=1" does not fit a string`},
		{"max on bool", b, "max=1", `.F: bool: schema option "max=1" does not fit a boolean`},
		{"minlen on int", i, "minlen=1", `.F: int: schema option "minlen=1" does not fit a integer`},
		{"maxlen on bool", b, "maxlen=1", `.F: bool: schema option "maxlen=1" does not fit a boolean`},
		{"oneof on float", reflect.TypeFor[float64](), "oneof=1|2", `.F: float64: schema option "oneof=1|2" does not fit a number`},
		{"oneof on slice", reflect.TypeFor[[]string](), "oneof=a", `.F: []string: schema option "oneof=a" does not fit a array`},
		{"pattern on int", i, "pattern=1", `.F: int: schema option "pattern=1" does not fit a integer`},
		{"email on int", i, "email", `.F: int: schema option "email" does not fit a integer`},
		{"url on bool", b, "url", `.F: bool: schema option "url" does not fit a boolean`},
		{"email with value", str, "email=x", `.F: string: schema option "email=x" does not fit a string`},
		{"unknown option", str, "foo=1", `.F: string: schema option "foo=1" does not fit a string`},
		{"empty option", str, "minlen=1,,maxlen=2", `.F: string: schema option "" does not fit a string`},
		{"min on struct", reflect.TypeFor[struct{}](), "min=1", `.F: struct {}: schema option "min=1" does not fit a object`},
		{"min not a number", i, "min=abc", `.F: int: "abc" is not a number`},
		{"max empty", i, "max=", `.F: int: "" is not a number`},
		{"max two numbers", i, "max=1 2", `.F: int: "1 2" is not a number`},
		{"max a string", i, `max="1"`, `.F: int: "\"1\"" is not a number`},
		{"min overflows", i, "min=1e1000000000", `.F: int: "1e1000000000" is out of range`},
		{"max underflows", reflect.TypeFor[float64](), "max=1e-1000000000", `.F: float64: "1e-1000000000" is out of range`},
		{"minlen not a number", str, "minlen=x", `.F: string: strconv.Atoi: parsing "x": invalid syntax`},
		{"maxlen not a number", str, "maxlen=1.5", `.F: string: strconv.Atoi: parsing "1.5": invalid syntax`},
		{"bad pattern", str, "pattern=(", `.F: string: error parsing regexp: missing closing ): ` + "`(`"},
		{"oneof not int", i, "oneof=1|x", `.F: int: oneof value "x" is not an integer`},
		{"oneof leading zero", i, "oneof=01|2", `.F: int: oneof value "01" is not an integer`},
		{"oneof plus sign", i, "oneof=+1", `.F: int: oneof value "+1" is not an integer`},
		{"oneof case", str, "oneof=red|Blue|RED", `.F: string: oneof values "red" and "RED" differ only in case`},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := field(t, tt.typ, `schema:"`+strings.ReplaceAll(tt.tag, `"`, `\"`)+`"`)
			if err == nil {
				t.Fatal("got no error")
			}

			if got := err.Error(); !strings.HasPrefix(got, "jsonschema: struct {") || !strings.HasSuffix(got, tt.want) {
				t.Errorf("got  %s\nwant jsonschema: struct {...}%s", got, tt.want)
			}
		})
	}
}

// Types From refuses, each named in its error.
type (
	withMap      struct{ M map[string]int }
	withAny      struct{ X any }
	withChan     struct{ C chan int }
	withFunc     struct{ F func() }
	withComplex  struct{ C complex128 }
	withUintptr  struct{ U uintptr }
	withPtrPtr   struct{ P **int }
	withNested   struct{ In withMap }
	withList     struct{ L []map[string]int }
	Base         struct{ A string }
	withEmbed    struct{ Base }
	lower        struct{ A string }
	withEmbedLow struct{ lower }
	selfPtr      struct{ Next *selfPtr }
	selfList     struct{ Kids []selfList }
	selfDeep     struct{ Mid selfMid }
	selfMid      struct{ Back []*selfDeep }
	withString   struct {
		N int `json:"n,string"`
	}
	withInline struct {
		M jsontext.Value `json:",inline"`
	}
	withUnknown struct {
		M jsontext.Value `json:",unknown"`
	}
	withBytes    struct{ B []byte }
	withByteArr  struct{ H [4]byte }
	withByteList struct{ L [][]byte }
	withEmbedOpt struct {
		M map[string]string `json:",embed"`
	}
	dupDefault struct {
		A string
		B string `json:"A"`
	}
	caseEnum struct {
		S string `schema:"oneof=a|A"`
	}
)

// Ten levels of objects fit; an eleventh does not.
type (
	ok1  struct{ N ok2 }
	ok2  struct{ N ok3 }
	ok3  struct{ N ok4 }
	ok4  struct{ N ok5 }
	ok5  struct{ N ok6 }
	ok6  struct{ N ok7 }
	ok7  struct{ N ok8 }
	ok8  struct{ N ok9 }
	ok9  struct{ N ok10 }
	ok10 struct{}
	bad1 struct{ N bad2 }
	bad2 struct{ N bad3 }
	bad3 struct{ N bad4 }
	bad4 struct{ N bad5 }
	bad5 struct{ N bad6 }
	bad6 struct{ N bad7 }
	bad7 struct{ N bad8 }
	bad8 struct{ N bad9 }
	bad9 struct{ N [][]string }
)

func TestFromRefusals(t *testing.T) {
	// Two fields tagged with one name, built here so vet does not flag the tags.
	str := reflect.TypeFor[string]()
	dupNames := reflect.StructOf([]reflect.StructField{
		{Name: "A", Type: str, Tag: `json:"x"`},
		{Name: "B", Type: str, Tag: `json:"x"`},
	})

	tests := []struct {
		typ  reflect.Type
		want string
	}{
		{reflect.TypeFor[int](), "jsonschema: int is not a struct"},
		{reflect.TypeFor[*kinds](), "jsonschema: *jsonschema.kinds is not a struct"},
		{reflect.TypeFor[time.Time](), "jsonschema: time.Time is not a struct"},
		{reflect.TypeFor[withMap](), "jsonschema: jsonschema.withMap.M: map[string]int has no JSON Schema"},
		{reflect.TypeFor[withAny](), "jsonschema: jsonschema.withAny.X: interface {} has no JSON Schema"},
		{reflect.TypeFor[withChan](), "jsonschema: jsonschema.withChan.C: chan int has no JSON Schema"},
		{reflect.TypeFor[withFunc](), "jsonschema: jsonschema.withFunc.F: func() has no JSON Schema"},
		{reflect.TypeFor[withComplex](), "jsonschema: jsonschema.withComplex.C: complex128 has no JSON Schema"},
		{reflect.TypeFor[withUintptr](), "jsonschema: jsonschema.withUintptr.U: uintptr has no JSON Schema"},
		{reflect.TypeFor[withPtrPtr](), "jsonschema: jsonschema.withPtrPtr.P: *int has no JSON Schema"},
		{reflect.TypeFor[withNested](), "jsonschema: jsonschema.withNested.In: jsonschema.withMap.M: map[string]int has no JSON Schema"},
		{reflect.TypeFor[withList](), "jsonschema: jsonschema.withList.L: map[string]int has no JSON Schema"},
		{reflect.TypeFor[withEmbed](), "jsonschema: jsonschema.withEmbed.Base is embedded; name the field"},
		{reflect.TypeFor[withEmbedLow](), "jsonschema: jsonschema.withEmbedLow.lower is embedded; name the field"},
		{reflect.TypeFor[selfPtr](), "jsonschema: jsonschema.selfPtr.Next: jsonschema.selfPtr refers to itself"},
		{reflect.TypeFor[selfList](), "jsonschema: jsonschema.selfList.Kids: jsonschema.selfList refers to itself"},
		{reflect.TypeFor[selfDeep](), "jsonschema: jsonschema.selfDeep.Mid: jsonschema.selfMid.Back: jsonschema.selfDeep refers to itself"},
		{reflect.TypeFor[withString](), "jsonschema: jsonschema.withString.N has a json option the schema cannot show"},
		{reflect.TypeFor[withInline](), "jsonschema: jsonschema.withInline.M has a json option the schema cannot show"},
		{reflect.TypeFor[withUnknown](), "jsonschema: jsonschema.withUnknown.M has a json option the schema cannot show"},
		{reflect.TypeFor[withBytes](), "jsonschema: jsonschema.withBytes.B: []uint8 is base64 text in JSON, not a list; use a string"},
		{reflect.TypeFor[withByteArr](), "jsonschema: jsonschema.withByteArr.H: [4]uint8 is base64 text in JSON, not a list; use a string"},
		{reflect.TypeFor[withByteList](), "jsonschema: jsonschema.withByteList.L: []uint8 is base64 text in JSON, not a list; use a string"},
		{reflect.TypeFor[withEmbedOpt](), "jsonschema: jsonschema.withEmbedOpt.M has a json option the schema cannot show"},
		{dupNames, "jsonschema: " + dupNames.String() + ` has two fields named "x"`},
		{reflect.TypeFor[dupDefault](), `jsonschema: jsonschema.dupDefault has two fields named "A"`},
		{reflect.TypeFor[caseEnum](), `jsonschema: jsonschema.caseEnum.S: string: oneof values "a" and "A" differ only in case`},
		{reflect.TypeFor[bad1](), "jsonschema: jsonschema.bad1.N: jsonschema.bad2.N: jsonschema.bad3.N: jsonschema.bad4.N: jsonschema.bad5.N: jsonschema.bad6.N: jsonschema.bad7.N: jsonschema.bad8.N: jsonschema.bad9.N: []string nests deeper than 10"},
	}

	for _, tt := range tests {
		t.Run(tt.typ.String(), func(t *testing.T) {
			s, err := From(tt.typ)
			if s != nil || err == nil {
				t.Fatalf("got %v, %v", s, err)
			}

			if err.Error() != tt.want {
				t.Errorf("got  %s\nwant %s", err, tt.want)
			}
		})
	}
}

func TestFromDepth(t *testing.T) {
	// Ten levels of objects fit.
	s, err := From(reflect.TypeFor[ok1]())
	if err != nil {
		t.Fatal(err)
	}

	depth := 1
	for ; len(s.props) > 0; depth++ {
		s = s.props[0].schema
	}

	if depth != maxDepth {
		t.Errorf("got depth %d, want %d", depth, maxDepth)
	}
}

func TestFromCache(t *testing.T) {
	type cached struct{ A string }
	type broken struct{ M map[int]int }

	// The first call builds; the rest return the same pointer.
	first, err := From(reflect.TypeFor[cached]())
	if err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	got := make([]*Schema, 16)
	errs := make([]error, 16)
	for i := range 16 {
		wg.Go(func() {
			got[i], _ = From(reflect.TypeFor[cached]())
			_, errs[i] = From(reflect.TypeFor[broken]())
		})
	}

	wg.Wait()

	// The error is cached too: the same value each time.
	for i := range 16 {
		if got[i] != first {
			t.Errorf("call %d: got %p, want %p", i, got[i], first)
		}

		if errs[i] == nil || errs[i] != errs[0] {
			t.Errorf("call %d: got error %v, want %v", i, errs[i], errs[0])
		}
	}
}
