package page

import (
	"context"
	"errors"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"go.vel.build/velocity/internal/jsonwire"
)

// The types below each test one encoding/json rule for naming and picking
// struct fields.

// leaf is embedded deep in the ambiguity cases.
type leaf struct{ X int }

// leafB and leafC both embed leaf.
type (
	leafB struct{ leaf }
	leafC struct{ leaf }
)

// repeated embeds leaf twice at depth two: X is ambiguous.
type repeated struct {
	leafB
	leafC
}

// sameDepthA and sameDepthB both have Name.
type (
	sameDepthA struct{ Name string }
	sameDepthB struct{ Name string }
)

// sameDepth has Name twice at depth one: neither wins.
type sameDepth struct {
	sameDepthA
	sameDepthB
	Other int
}

// shallower has Name at depth zero, beating the embedded one.
type shallower struct {
	sameDepthA
	Name string
}

// taggedA names its field by tag; sameDepthB does not.
type taggedA struct {
	N string `json:"Name"`
}

// taggedWins has Name twice at depth one, one tagged: the tagged wins.
type taggedWins struct {
	taggedA
	sameDepthB
}

// taggedB names its field by tag, like taggedA.
type taggedB struct {
	M string `json:"Name"`
}

// pointerEmbed embeds a struct by pointer.
type pointerEmbed struct {
	*sameDepthA
	Y int
}

// hiddenInner is unexported with exported fields.
type hiddenInner struct {
	Exported int
	inner    int
}

// unexportedEmbed embeds an unexported struct type.
type unexportedEmbed struct {
	hiddenInner
	Z int
}

// dashes leaves fields out, or names one "-".
type dashes struct {
	Gone  int `json:"-"`
	Named int `json:"-,"`
	Kept  int
}

// selfRef embeds itself by pointer.
type selfRef struct {
	*selfRef
	V int
}

// options keeps omitempty and omitzero.
type options struct {
	Empty string `json:"empty,omitempty"`
	Zero  int    `json:"zero,omitzero"`
	Set   string `json:"set,omitempty"`
	Count int    `json:"count,omitzero"`
}

// brokenTag has tag names broken by a backslash or quote: one keeps its
// leading identifier, one starting with the break keeps the field's name.
type brokenTag struct {
	Ident  int `json:"a\\b"`
	Quote  int `json:"'q'"`
	Option int `json:"o\\p,omitempty"`
	Bytes  int `json:"\xff"`
}

// myInt is a named non-struct type.
type myInt int

// embedNonStruct embeds a non-struct type, exported and unexported.
type embedNonStruct struct {
	myInt
	MyAlias
	W int
}

// MyAlias is an exported non-struct type to embed.
type MyAlias int

// Inner is an exported struct to embed under a tag.
type Inner struct{ Name string }

// taggedEmbed names an embedded struct by tag, so it is not flattened.
type taggedEmbed struct {
	Inner `json:"a"`
	Name  string
}

// taggedHidden names an unexported embedded struct by tag: json sends it
// under that name.
type taggedHidden struct {
	sameDepthA `json:"a"`
	deepA
	Name string
}

// deepA has a field named a one level down, hidden by taggedHidden's a.
type deepA struct {
	V int `json:"a"`
}

// deepVsTagged has an untagged field at depth one and a tagged one at depth two.
type deepVsTagged struct {
	sameDepthA
	leafT
}

// leafT embeds taggedA one level deeper.
type leafT struct{ taggedA }

// taggedBoth returns a struct with Name tagged twice at depth one, so
// neither wins. It is built at run time, as vet refuses the repeated tag.
func taggedBoth() any {
	t := reflect.StructOf([]reflect.StructField{
		{Name: "TaggedA", Type: reflect.TypeFor[taggedA](), Anonymous: true},
		{Name: "TaggedB", Type: reflect.TypeFor[taggedB](), Anonymous: true},
	})

	v := reflect.New(t).Elem()
	v.Field(0).Set(reflect.ValueOf(taggedA{"a"}))
	v.Field(1).Set(reflect.ValueOf(taggedB{"b"}))

	return v.Interface()
}

// marshalX and marshalY encode themselves; embedded together, neither
// method is promoted, so their fields are flattened.
type (
	marshalX struct{ X int }
	marshalY struct{ Y int }
)

// MarshalJSON is hidden by the ambiguity in ambiguousMarshal.
func (marshalX) MarshalJSON() ([]byte, error) { return []byte(`"x"`), nil }

// MarshalJSON is hidden by the ambiguity in ambiguousMarshal.
func (marshalY) MarshalJSON() ([]byte, error) { return []byte(`"y"`), nil }

// ambiguousMarshal embeds two types with MarshalJSON at one depth.
type ambiguousMarshal struct {
	marshalX
	marshalY
	Z int
}

// TestStructPropsMatchJSON checks struct props name and pick fields exactly as
// encoding/json does, using its options through jsonwire as the oracle.
func TestStructPropsMatchJSON(t *testing.T) {
	e := newEngine(t, Config{})

	self := &selfRef{V: 1}
	self.selfRef = self

	cases := map[string]any{
		"repeated embed":      repeated{leafB{leaf{1}}, leafC{leaf{2}}},
		"same depth":          sameDepth{sameDepthA{"a"}, sameDepthB{"b"}, 3},
		"shallower wins":      shallower{sameDepthA{"deep"}, "top"},
		"tagged wins":         taggedWins{taggedA{"t"}, sameDepthB{"u"}},
		"tagged both":         taggedBoth(),
		"pointer embed":       pointerEmbed{&sameDepthA{"p"}, 1},
		"nil pointer embed":   pointerEmbed{nil, 1},
		"unexported embed":    unexportedEmbed{hiddenInner{1, 2}, 3},
		"dashes":              dashes{1, 2, 3},
		"self embed":          selfRef{V: 1},
		"self cycle":          self,
		"options zero":        options{},
		"options set":         options{Set: "s", Count: 2},
		"broken tag":          brokenTag{1, 2, 0, 4},
		"embedded non-struct": embedNonStruct{1, 2, 3},
		"tagged embed":        taggedEmbed{Inner{"in"}, "out"},
		"unexported ptr embed": struct {
			*hiddenInner
			Z int
		}{&hiddenInner{1, 2}, 3},
		"ambiguous marshalers": ambiguousMarshal{marshalX{1}, marshalY{2}, 3},
		"deeper tagged loses":  deepVsTagged{sameDepthA{"shallow"}, leafT{taggedA{"deep"}}},
		"struct props fixture": structProps{base: base{Title: "t"}, Name: "n", Untagged: 3},
		"tagged hidden embed":  taggedHidden{sameDepthA{"in"}, deepA{2}, "out"},
		"omitzero IsZero": struct {
			T time.Time `json:",omitzero"`
		}{time.Time{}.In(time.FixedZone("x", 3600))},
		"string option": struct {
			N int `json:",string"`
		}{5},
	}

	for name, v := range cases {
		t.Run(name, func(t *testing.T) {
			// Encode the value with encoding/json, the oracle.
			b, err := jsonwire.Marshal(v)
			if err != nil {
				t.Fatal(err)
			}

			var want map[string]any
			if err := jsonwire.Unmarshal(b, &want); err != nil {
				t.Fatal(err)
			}

			// Render the same value as page props.
			w := httptest.NewRecorder()
			if err := e.Render(w, inertia(e, "/"), "C", v); err != nil {
				t.Fatal(err)
			}

			got := decode(t, w.Body.String()).Props
			if got == nil {
				got = map[string]any{}
			}

			if !reflect.DeepEqual(got, want) {
				t.Errorf("props = %v, json = %s", got, b)
			}
		})
	}
}

// TestStructPropsRepeatedEmbed checks a type embedded twice at one depth
// gives no props, as encoding/json gives {}.
func TestStructPropsRepeatedEmbed(t *testing.T) {
	type D struct{ X int }
	type B struct{ D }
	type C struct{ D }
	type A struct {
		B
		C
	}

	e := newEngine(t, Config{})

	// Render the props.
	w := httptest.NewRecorder()
	if err := e.Render(w, inertia(e, "/"), "C", A{B{D{1}}, C{D{1}}}); err != nil {
		t.Fatal(err)
	}

	// Compare with encoding/json.
	b, err := jsonwire.Marshal(A{B{D{1}}, C{D{1}}})
	if err != nil {
		t.Fatal(err)
	}

	if string(b) != "{}" {
		t.Fatalf("json = %s, want {}", b)
	}

	if got := decode(t, w.Body.String()).Props; len(got) != 0 {
		t.Errorf("props = %v, want none", got)
	}
}

// propHolder is embedded in propFields and holds a Prop.
type propHolder struct {
	Deep Prop `json:"deep"`
}

// propNest holds a Prop below the top level.
type propNest struct {
	P Prop
}

// propShadow loses its Prop to propFields' own shadow field.
type propShadow struct {
	Shadow Prop `json:"shadow"`
}

// propFields has Props at the top level, in an embedded struct, below the
// top level, shadowed, and nil.
type propFields struct {
	propHolder
	propShadow
	Plain    string `json:"plain"`
	Lazy     Prop   `json:"lazy"`
	Optional Prop   `json:"optional"`
	Always   Prop   `json:"always"`
	Nest     propNest
	Shadow   int  `json:"shadow"`
	Gone     Prop `json:"gone,omitempty"`
}

// TestStructPropsPropFields checks a Prop at the top level of struct props
// is resolved per request, and one anywhere else encodes as encoding/json
// does, never computed.
func TestStructPropsPropFields(t *testing.T) {
	e := newEngine(t, Config{})

	var calls atomic.Int32
	count := func(v any) func(context.Context) (any, error) {
		return func(context.Context) (any, error) {
			calls.Add(1)
			return v, nil
		}
	}

	props := propFields{
		Deep:       Lazy(count("d")),
		propShadow: propShadow{Shadow: Lazy(count("hidden"))},
		Plain:      "p",
		Lazy:       Lazy(count("l")),
		Optional:   Optional(count("o")),
		Always:     Always("a"),
		Nest:       propNest{P: Lazy(count("n"))},
		Shadow:     7,
	}

	tests := []struct {
		name  string
		only  string
		want  string
		calls int32
	}{
		{
			name:  "full visit",
			want:  `{"Nest":{"P":{}},"always":"a","deep":"d","lazy":"l","plain":"p","shadow":7}`,
			calls: 2,
		},
		{
			name:  "partial reload",
			only:  "optional,deep",
			want:  `{"always":"a","deep":"d","optional":"o"}`,
			calls: 2,
		},
		{
			name: "partial reload of plain fields",
			only: "plain,shadow",
			want: `{"always":"a","plain":"p","shadow":7}`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			calls.Store(0)
			r := inertia(e, "/")
			if tt.only != "" {
				r.Header.Set(headerPartialComponent, "C")
				r.Header.Set(headerPartialData, tt.only)
			}

			// Render the props.
			w := httptest.NewRecorder()
			if err := e.Render(w, r, "C", &props); err != nil {
				t.Fatal(err)
			}

			want := `{"component":"C","props":` + tt.want + `,"url":"/","version":"1"}` + "\n"
			if got := w.Body.String(); got != want {
				t.Errorf("body = %s, want %s", got, want)
			}

			if got := calls.Load(); got != tt.calls {
				t.Errorf("calls = %d, want %d", got, tt.calls)
			}
		})
	}
}

// TestStructPropsErrors checks a struct that fails to encode, and a Prop in
// one that fails, end the render with an error.
func TestStructPropsErrors(t *testing.T) {
	e := newEngine(t, Config{})

	tests := []struct {
		name  string
		props any
		want  string
	}{
		{
			name:  "field fails to encode",
			props: struct{ F failing }{},
			want:  "page: props of type struct { F page.failing }: ",
		},
		{
			name: "prop fails",
			props: struct {
				L Prop `json:"l"`
			}{Lazy(func(context.Context) (any, error) { return nil, errors.New("down") })},
			want: `page: prop "l": down`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			err := e.Render(w, inertia(e, "/"), "C", tt.props)
			if err == nil || !strings.HasPrefix(err.Error(), tt.want) {
				t.Errorf("err = %v, want prefix %q", err, tt.want)
			}

			if w.Body.Len() != 0 {
				t.Errorf("wrote %q", w.Body.String())
			}
		})
	}
}

// TestStructPropsBigAndMap checks struct props bigger than a pooled buffer
// render whole, and a plain map is props as page.Props is.
func TestStructPropsBigAndMap(t *testing.T) {
	e := newEngine(t, Config{})

	big := strings.Repeat("x", maxPooled+1)
	tests := []struct {
		name  string
		props any
		want  string
	}{
		{name: "big struct", props: struct{ B string }{big}, want: `{"B":"` + big + `"}`},
		{name: "map", props: map[string]any{"a": 1}, want: `{"a":1}`},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			if err := e.Render(w, inertia(e, "/"), "C", tt.props); err != nil {
				t.Fatal(err)
			}

			want := `{"component":"C","props":` + tt.want + `,"url":"/","version":"1"}` + "\n"
			if got := w.Body.String(); got != want {
				t.Errorf("body len = %d, want len %d", len(got), len(want))
			}
		})
	}
}
