package jsonschema

import (
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"go.vel.build/velocity/problem"
	"go.vel.build/velocity/validate"
)

// item is one line of an order.
type item struct {
	Name string `json:"name" schema:"minlen=2,maxlen=5"`
	Qty  int    `json:"qty" schema:"min=1,max=9"`
}

// order has a field for each rule Check runs.
type order struct {
	ID    string    `json:"id" schema:"pattern=^o-[0-9]+$"`
	Email string    `json:"email" schema:"email"`
	Site  string    `json:"site" schema:"url"`
	Color string    `json:"color" schema:"oneof=Red|Green"`
	Size  int       `json:"size" schema:"oneof=1|2|3"`
	Price float64   `json:"price" schema:"min=0.5,max=100"`
	OK    bool      `json:"ok"`
	At    time.Time `json:"at"`
	Note  *string   `json:"note"`
	Tags  []string  `json:"tags" schema:"minlen=1,maxlen=2"`
	Items []item    `json:"items"`
	Big   int64     `json:"big"`
	UBig  uint64    `json:"ubig"`
	Small int8      `json:"small"`
}

// base is a valid order, member by member.
var base = [][2]string{
	{"id", `"o-1"`},
	{"email", `"a@example.com"`},
	{"site", `"https://example.com"`},
	{"color", `"Red"`},
	{"size", `2`},
	{"price", `9.5`},
	{"ok", `true`},
	{"at", `"2026-01-02T15:04:05Z"`},
	{"note", `null`},
	{"tags", `["a"]`},
	{"items", `[{"name":"ab","qty":1}]`},
	{"big", `1`},
	{"ubig", `1`},
	{"small", `1`},
}

// doc returns base as JSON with each name in over set to its value, or
// left out when the value is "-". A name not in base is added at the end.
func doc(over ...string) string {
	set := map[string]string{}
	var extra []string
	for i := 0; i < len(over); i += 2 {
		set[over[i]] = over[i+1]
		extra = append(extra, over[i])
	}

	var b strings.Builder
	b.WriteByte('{')
	write := func(name, val string) {
		if val == "-" {
			return
		}

		if b.Len() > 1 {
			b.WriteByte(',')
		}

		b.WriteString(`"` + name + `":` + val)
	}

	for _, m := range base {
		v, ok := set[m[0]]
		if !ok {
			v = m[1]
		}

		write(m[0], v)
		delete(set, m[0])
	}

	for _, name := range extra {
		if v, ok := set[name]; ok {
			write(name, v)
		}
	}

	b.WriteByte('}')

	return b.String()
}

// mustFrom returns the schema of T.
func mustFrom[T any](t *testing.T) *Schema {
	t.Helper()
	s, err := From(reflect.TypeFor[T]())
	if err != nil {
		t.Fatal(err)
	}

	return s
}

func TestCheck(t *testing.T) {
	s := mustFrom[order](t)
	tests := []struct {
		name string
		in   string
		errs string
		out  string // "" is the input unchanged
	}{
		{"valid", doc(), "", ""},
		{"pattern", doc("id", `"x"`), "id: Must match the pattern ^o-[0-9]+$.", ""},
		{"email", doc("email", `"nope"`), "email: Enter an email address such as name@example.com.", ""},
		{"email empty", doc("email", `""`), "email: This field is required.", ""},
		{"url", doc("site", `"ftp://x"`), "site: Enter a web address that starts with https://.", ""},
		{"url empty", doc("site", `" "`), "site: This field is required.", ""},
		{"enum fold", doc("color", `"gREEN"`), "", doc("color", `"Green"`)},
		{"enum escaped", doc("color", `"gr\u0065en"`), "", doc("color", `"Green"`)},
		{"enum miss", doc("color", `"Blue"`), "color: Choose one of the listed values.", ""},
		{"not text", doc("color", `5`), "color: Must be text.", ""},
		{"int enum", doc("size", `3`), "", ""},
		{"int enum as float", doc("size", `2.0`), "", ""},
		{"int enum miss", doc("size", `4`), "size: Choose one of the listed values.", ""},
		{"whole number", doc("size", `2.5`), "size: Must be a whole number.", ""},
		{"not a number", doc("size", `"2"`), "size: Must be a number.", ""},
		{"number low", doc("price", `0.4`), "price: Must be at least 0.5.", ""},
		{"number edge low", doc("price", `0.5`), "", ""},
		{"number edge high", doc("price", `1e2`), "", ""},
		{"number high", doc("price", `100.000001`), "price: Must be at most 100.", ""},
		{"number overflow", doc("price", `1e99999999999999999999`), "price: Must be a number.", ""},
		{"number underflow", doc("price", `-1e-1000000000`), "price: Must be a number.", ""},
		{"number infinite", doc("price", `1e1000000000`), "price: Must be a number.", ""},
		{"bool", doc("ok", `"yes"`), "ok: Must be true or false.", ""},
		{"bool false", doc("ok", `false`), "", ""},
		{"null not nullable", doc("ok", `null`), "ok: This field is required.", ""},
		{"date-time", doc("at", `"2026-01-02"`), "at: Use a date and time such as 2026-01-02T15:04:05Z.", ""},
		{"nullable text", doc("note", `"hi"`), "", ""},
		{"nullable wrong", doc("note", `1`), "note: Must be text.", ""},
		{"list short", doc("tags", `[]`), "tags: List at least 1 items.", ""},
		{"list long", doc("tags", `["a","b","c"]`), "tags: List 2 items or fewer.", ""},
		{"not a list", doc("tags", `"a"`), "tags: Must be a list.", ""},
		{"nested path", doc("items", `[{"name":"ab","qty":1},{"name":"ab","qty":1},{"name":"ab","qty":1},{"name":"a","qty":1}]`), "items.3.name: Use at least 2 characters.", ""},
		{"nested empty", doc("items", `[{"name":"","qty":1}]`), "items.0.name: Use at least 2 characters.", ""},
		{"nested long", doc("items", `[{"name":"abcdef","qty":1}]`), "items.0.name: Use 5 characters or fewer.", ""},
		{"nested runes", doc("items", `[{"name":"ééééé","qty":1}]`), "", ""},
		{"nested bound", doc("items", `[{"name":"ab","qty":0}]`), "items.0.qty: Must be at least 1.", ""},
		{"nested missing", doc("items", `[{"name":"ab","qty":1},{"qty":1}]`), "items.1.name: This field is required.", ""},
		{"nested not object", doc("items", `[5]`), "items.0: Must be an object.", ""},
		{"nested unknown", doc("items", `[{"name":"ab","qty":1,"zz":1}]`), "items.0: Has 1 field that is not in the schema.", doc("items", `[{"name":"ab","qty":1}]`)},
		{"int64 max", doc("big", `9223372036854775807`), "", ""},
		{"int64 over", doc("big", `9223372036854775808`), "big: Must be at most 9223372036854775807.", ""},
		{"int64 min", doc("big", `-9223372036854775808`), "", ""},
		{"int64 under", doc("big", `-9223372036854775809`), "big: Must be at least -9223372036854775808.", ""},
		{"uint64 max", doc("ubig", `18446744073709551615`), "", ""},
		{"uint64 over", doc("ubig", `18446744073709551616`), "ubig: Must be at most 18446744073709551615.", ""},
		{"uint64 negative", doc("ubig", `-1`), "ubig: Must be at least 0.", ""},
		{"int8 over", doc("small", `128`), "small: Must be at most 127.", ""},
		{"int8 under", doc("small", `-129`), "small: Must be at least -128.", ""},
		{"missing", doc("ok", "-"), "ok: This field is required.", ""},
		{"several", doc("id", `"x"`, "ok", "-", "small", `999`), "id: Must match the pattern ^o-[0-9]+$.; small: Must be at most 127.; ok: This field is required.", ""},
		{"root not object", `[]`, ": Must be an object.", ""},
		{"root null", `null`, ": This field is required.", ""},
		{"spaces compacted", strings.Replace(doc(), `{"id":`, `{ "id" : `, 1), "", doc()},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var errs validate.Errors
			out := s.Check([]byte(tt.in), &errs)
			if got := fields(&errs); got != tt.errs {
				t.Errorf("errors: got  %q\n        want %q", got, tt.errs)
			}

			want := tt.out
			if want == "" {
				want = tt.in
			}

			if string(out) != want {
				t.Errorf("out: got  %s\n     want %s", out, want)
			}
		})
	}
}

func TestCheckInvalid(t *testing.T) {
	s := mustFrom[order](t)
	tests := []struct{ name, in string }{
		{"empty", ``},
		{"truncated", `{"id":`},
		{"not json", `hello`},
		{"trailing text", doc() + ` x`},
		{"second value", doc() + `{}`},
		{"duplicate names", `{"id":"o-1","id":"o-2"}`},
		{"bad utf8", "{\"id\":\"\xff\"}"},
		{"trailing after bad fields", doc("id", `"x"`, "ok", "-") + ` x`},
		{"nested past the decoder limit", doc("zz", strings.Repeat("[", 10001)+strings.Repeat("]", 10001))},
		{"bad value deep", doc("items", `[{"name":"a","qty":1},{"name":tru}]`)},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var errs validate.Errors
			out := s.Check([]byte(tt.in), &errs)
			// One detail, at the root, and no field checked.
			if got := fields(&errs); got != ": The reply is not valid JSON." {
				t.Errorf("got %q", got)
			}

			if string(out) != tt.in {
				t.Errorf("out: got %s, want the input", out)
			}
		})
	}
}

func TestCheckUnknown(t *testing.T) {
	s := mustFrom[order](t)
	tests := []struct {
		name string
		in   string
		errs string
	}{
		{"one", doc("secretKeyA", `"secretValue"`), ": Has 1 field that is not in the schema."},
		{"several", doc("secretKeyA", `1`, "secretKeyB", `{"secretKeyC":[1,2]}`, "secretKeyD", `null`), ": Has 3 fields that are not in the schema."},
		{"first", `{"secretKeyA":1,` + doc()[1:], ": Has 1 field that is not in the schema."},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var errs validate.Errors
			out := s.Check([]byte(tt.in), &errs)
			got := fields(&errs)
			if got != tt.errs {
				t.Errorf("got %q, want %q", got, tt.errs)
			}

			// No key text in the errors, their message or the output.
			if strings.Contains(got, "secret") || strings.Contains(errs.Err().Error(), "secret") || strings.Contains(string(out), "secret") {
				t.Errorf("key text leaked: %q / %s", got, out)
			}

			if string(out) != doc() {
				t.Errorf("out: got %s, want %s", out, doc())
			}
		})
	}
}

// one has a single text field.
type one struct {
	S string `json:"s"`
}

func TestCheckMaxReply(t *testing.T) {
	s := mustFrom[one](t)

	// fill returns {"s":"xx..."} of n bytes.
	fill := func(n int) []byte {
		return []byte(`{"s":"` + strings.Repeat("x", n-len(`{"s":""}`)) + `"}`)
	}

	// MaxReply bytes are read.
	var errs validate.Errors
	in := fill(maxReply)
	if out := s.Check(in, &errs); errs.Err() != nil || len(out) != maxReply {
		t.Errorf("at the cap: got %v, %d bytes", errs.Err(), len(out))
	}

	// One more is refused before reading.
	errs = validate.Errors{}
	in = fill(maxReply + 1)
	out := s.Check(in, &errs)
	if got := fields(&errs); got != ": The reply is too long." {
		t.Errorf("over the cap: got %q", got)
	}

	if &out[0] != &in[0] {
		t.Error("over the cap: want raw returned")
	}
}

// ticket has a nested enum.
type ticket struct {
	Lines []struct {
		Kind string  `json:"kind" schema:"oneof=bug|feature"`
		Tag  *string `json:"tag" schema:"oneof=Low|High"`
	} `json:"lines"`
}

func TestCheckNormalized(t *testing.T) {
	// The returned bytes are the value with each enum in the schema's case,
	// unknown members dropped and space removed, at any depth.
	s := mustFrom[ticket](t)
	in := `{ "lines" : [ {"kind":"Bug","tag":null,"zz":1}, {"kind":"FEATURE","tag":"high"} ] }`
	want := `{"lines":[{"kind":"bug","tag":null},{"kind":"feature","tag":"High"}]}`

	var errs validate.Errors
	out := s.Check([]byte(in), &errs)
	if string(out) != want {
		t.Errorf("got  %s\nwant %s", out, want)
	}

	if got := fields(&errs); got != "lines.0: Has 1 field that is not in the schema." {
		t.Errorf("errors: got %q", got)
	}

	// The same holds for a parsed schema.
	p, err := Parse([]byte(`{"type":"object","properties":{"lines":{"type":"array","items":{"type":"object","properties":{"kind":{"type":"string","enum":["bug","feature"]}},"required":["kind"]}}},"required":["lines"]}`))
	if err != nil {
		t.Fatal(err)
	}

	errs = validate.Errors{}
	if out := p.Check([]byte(`{"lines":[{"kind":"Bug"}]}`), &errs); string(out) != `{"lines":[{"kind":"bug"}]}` || errs.Err() != nil {
		t.Errorf("parsed: got %s, %v", out, errs.Err())
	}
}

func TestCheckWorkBound(t *testing.T) {
	// A list of empty objects, each missing every one of 60 required fields.
	props := make([]reflect.StructField, 60)
	for i := range props {
		props[i] = reflect.StructField{Name: fmt.Sprint("F", i), Type: reflect.TypeFor[string]()}
	}

	row := reflect.StructOf(props)
	root := reflect.StructOf([]reflect.StructField{{Name: "L", Type: reflect.SliceOf(row), Tag: `json:"l"`}})
	s, err := From(root)
	if err != nil {
		t.Fatal(err)
	}

	head, tail := `{"l":[{}`, `]}`
	raw := []byte(head + strings.Repeat(",{}", (maxReply-len(head)-len(tail))/3) + tail)
	if len(raw) > maxReply || len(raw) < maxReply-3 {
		t.Fatalf("reply is %d bytes", len(raw))
	}

	// The walk stops once errs is full: two rows, not 349,000.
	var errs validate.Errors
	c := newChecker(raw, &errs)
	out := c.check(s, raw)
	if c.steps > 2*len(props)+10 {
		t.Errorf("walked %d steps", c.steps)
	}

	f, ok := errors.AsType[*problem.Fields](errs.Err())
	if !ok || len(f.List) != problem.MaxFields || !f.Truncated {
		t.Fatalf("got %v", errs.Err())
	}

	if f.List[0].Key() != "l.0.F0" || f.List[99].Key() != "l.1.F39" {
		t.Errorf("first %s, last %s", f.List[0].Key(), f.List[99].Key())
	}

	// The reply is refused, so it comes back as it was.
	if &out[0] != &raw[0] {
		t.Error("want raw returned")
	}
}

func TestCheckFullBefore(t *testing.T) {
	s := mustFrom[order](t)

	// fill returns errs holding n fields.
	fill := func(n int) *validate.Errors {
		var errs validate.Errors
		for i := range n {
			errs.Add(fmt.Sprint("x", i), "Bad.")
		}

		return &errs
	}

	// A list with room left gets the next field, then stops.
	errs := fill(problem.MaxFields - 1)
	in := doc("id", `"x"`, "ok", "-", "small", `999`)
	s.Check([]byte(in), errs)
	f, _ := errors.AsType[*problem.Fields](errs.Err())
	if len(f.List) != problem.MaxFields || f.List[problem.MaxFields-1].Key() != "id" || !f.Truncated {
		t.Errorf("got %d fields, truncated %v", len(f.List), f.Truncated)
	}

	// A truncated list stops the walk at once.
	c := newChecker([]byte(in), errs)
	if out := c.check(s, []byte(in)); string(out) != in || c.steps != 1 {
		t.Errorf("got %s after %d steps", out, c.steps)
	}

	// A full list that is not yet truncated is marked by the next field.
	errs = fill(problem.MaxFields)
	c = newChecker([]byte(`[]`), errs)
	c.check(s, []byte(`[]`))
	if f, _ := errors.AsType[*problem.Fields](errs.Err()); !f.Truncated {
		t.Error("want truncated")
	}
}

// num has a single number field.
type num struct {
	N float64 `json:"n"`
}

// TestCheckBigNumber checks that a number of more than 1000 characters is
// refused before it is read, and one of 1000 is read.
func TestCheckBigNumber(t *testing.T) {
	s := mustFrom[num](t)
	for in, want := range map[string]string{
		`{"n":1` + strings.Repeat("0", 999) + `}`:    "",
		`{"n":1` + strings.Repeat("0", 1000) + `}`:   "n: Must be a number of at most 1000 characters.",
		`{"n":1` + strings.Repeat("0", 900000) + `}`: "n: Must be a number of at most 1000 characters.",
	} {
		var errs validate.Errors
		s.Check([]byte(in), &errs)
		if got := fields(&errs); got != want {
			t.Errorf("%d bytes: got %q, want %q", len(in), got, want)
		}
	}
}

// TestCheckUnknownCap checks that an object with more unknown fields than
// problem.MaxFields stops the walk, refusing the reply.
func TestCheckUnknownCap(t *testing.T) {
	s := mustFrom[one](t)
	object := func(n int) []byte {
		var b strings.Builder
		b.WriteString(`{"s":"x"`)
		for i := range n {
			fmt.Fprintf(&b, `,"k%d":1`, i)
		}

		return []byte(b.String() + `}`)
	}

	var errs validate.Errors
	s.Check(object(problem.MaxFields), &errs)
	if got := fields(&errs); got != ": Has 100 fields that are not in the schema." {
		t.Errorf("100 unknown: got %q", got)
	}

	// One more is past the cap.
	errs = validate.Errors{}
	s.Check(object(problem.MaxFields+1), &errs)
	if got := fields(&errs); got != ": Has more than 100 fields that are not in the schema." {
		t.Errorf("101 unknown: got %q", got)
	}

	errs = validate.Errors{}
	raw := object(50000)
	c := newChecker(raw, &errs)
	out := c.check(s, raw)
	if got := fields(&errs); got != ": Has more than 100 fields that are not in the schema." || &out[0] != &raw[0] || c.steps > 10 {
		t.Errorf("50000 unknown: got %q after %d steps, want the reply refused", got, c.steps)
	}
}

// TestPropIndex checks that From and Parse index properties by name, and
// that a schema built by hand is searched in order.
func TestPropIndex(t *testing.T) {
	from := mustFrom[one](t)
	parsed, err := Parse([]byte(`{"type":"object","properties":{"a":{"type":"string"},"b":{"type":"string"}}}`))
	if err != nil {
		t.Fatal(err)
	}

	hand := &Schema{kind: objectKind, props: []prop{{name: "a"}, {name: "b"}}}
	if from.index == nil || parsed.index == nil || from.prop("s") != 0 || parsed.prop("b") != 1 || parsed.prop("c") != -1 || hand.prop("b") != 1 || hand.prop("c") != -1 {
		t.Errorf("index: from %v, parsed %v; prop lookups wrong", from.index, parsed.index)
	}
}
