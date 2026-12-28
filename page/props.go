package page

import (
	"context"
	"encoding"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"sync"

	"go.vel.build/velocity/internal/jsonwire"
)

// Prop is a prop whose value is decided at render time.
type Prop interface{ isProp() }

// prop is the Prop that Lazy, Optional and Always return.
type prop struct {
	// kind says when the prop is included.
	kind propKind
	// fn computes a lazy or optional prop.
	fn func(ctx context.Context) (any, error)
	// v is the value of an always prop.
	v any
}

// propKind says when a prop is included.
type propKind uint8

// The kinds of prop.
const (
	propLazy propKind = iota
	propOptional
	propAlways
)

// isProp makes prop a Prop.
func (*prop) isProp() {}

// Lazy is a prop computed only when the page includes it.
func Lazy(fn func(ctx context.Context) (any, error)) Prop {
	return &prop{kind: propLazy, fn: fn}
}

// Optional is a prop computed only when a partial reload selects it.
func Optional(fn func(ctx context.Context) (any, error)) Prop {
	return &prop{kind: propOptional, fn: fn}
}

// Always is a prop in every response, even a partial reload that leaves it
// out.
func Always(v any) Prop {
	return &prop{kind: propAlways, v: v}
}

// The ranks of props: a lower one wins a name.
const (
	rankPage uint8 = iota
	rankPerRequest
	rankShared
)

// entry is one prop to write.
type entry struct {
	// name is the prop's name.
	name string
	// key is the encoded name and colon, or nil to encode name.
	key []byte
	// raw is the encoded value, or nil to encode val.
	raw []byte
	// val is the value, a Prop or a plain value.
	val any
	// rank says which entry wins a name.
	rank uint8
}

// encodeShared encodes the plain values of shared once, sorted by name.
func encodeShared(shared Props) ([]entry, error) {
	out := make([]entry, 0, len(shared))
	for _, name := range slices.Sorted(maps.Keys(shared)) {
		// Keep a Prop to resolve per request.
		en := entry{name: name, key: append(appendString(nil, name), ':'), val: shared[name], rank: rankShared}
		if _, ok := en.val.(*prop); ok {
			out = append(out, en)
			continue
		}

		// Encode a plain value now.
		raw, err := jsonwire.Marshal(en.val)
		if err != nil {
			return nil, fmt.Errorf("page: Shared %q: %w", name, err)
		}

		en.raw = raw
		en.val = nil
		out = append(out, en)
	}

	return out, nil
}

// collect appends the props in props to rb.entries: a Props or a struct,
// or a pointer to one.
func collect(rb *renderBuf, props any, rank uint8) error {
	// A Props is a map like any other.
	if p, ok := props.(Props); ok {
		props = map[string]any(p)
	}

	switch p := props.(type) {
	case nil:
		return nil
	case map[string]any:
		for name, v := range p {
			rb.entries = append(rb.entries, entry{name: name, val: v, rank: rank})
		}

		return nil
	}

	// Take a struct, or a pointer to one.
	v := reflect.ValueOf(props)
	if v.Kind() == reflect.Pointer {
		if v.IsNil() {
			return nil
		}

		v = v.Elem()
	}

	if v.Kind() != reflect.Struct {
		return fmt.Errorf("page: props of type %s, want page.Props or a struct", v.Type())
	}

	// Refuse a struct with its own encoding: its fields may not be what it
	// means to send.
	if encodesItself(v.Type()) {
		return fmt.Errorf("page: props of type %s encode themselves; pass page.Props or a plain struct", v.Type())
	}

	// Let encoding/json encode the struct, marking each top-level Prop.
	rb.marks = rb.marks[:0]
	if err := json.MarshalWrite(&rb.props, props, rb.opts); err != nil {
		return fmt.Errorf("page: props of type %s: %w", v.Type(), err)
	}

	splitProps(rb, rank)

	return nil
}

// mark is a Prop that encoding/json met as a top-level member.
type mark struct {
	// member is the member's place in the object.
	member int
	// p is the Prop.
	p *prop
}

// markProp encodes p for encoding/json. A top-level member is written as
// null and marked, so splitProps keeps the Prop to resolve per request; a
// deeper one encodes as encoding/json would.
func (rb *renderBuf) markProp(enc *jsontext.Encoder, p *prop) error {
	if enc.StackDepth() != 1 {
		return errors.ErrUnsupported
	}

	// The member's name is written, so the object's length is odd.
	_, n := enc.StackIndex(1)
	rb.marks = append(rb.marks, mark{member: int(n / 2), p: p})

	return enc.WriteToken(jsontext.Null)
}

// splitProps appends each top-level member of rb.props to rb.entries, a
// marked one as its Prop and any other as its encoded value.
func splitProps(rb *renderBuf, rank uint8) {
	b := rb.props.Bytes()
	rb.rd.Reset(b)
	rb.dec.Reset(&rb.rd)

	// The reads cannot fail: b is the object encoding/json wrote from a
	// struct, so skip the '{' and read each name and value.
	marks := rb.marks
	_, _ = rb.dec.ReadToken()
	for i := 0; rb.dec.PeekKind() == '"'; i++ {
		tok, _ := rb.dec.ReadToken()
		en := entry{name: tok.String(), rank: rank}
		val, _ := rb.dec.ReadValue()

		// Keep a marked member's Prop.
		if len(marks) > 0 && marks[0].member == i {
			en.val = marks[0].p
			marks = marks[1:]
			rb.entries = append(rb.entries, en)
			continue
		}

		// Keep any other member's encoding, which b holds.
		end := int(rb.dec.InputOffset())
		en.raw = b[end-len(val) : end]
		rb.entries = append(rb.entries, en)
	}
}

// selfEncoding holds whether each struct type encodes itself.
var selfEncoding sync.Map

// The marshaler interfaces a struct may encode itself with.
var (
	jsonMarshaler = reflect.TypeFor[json.Marshaler]()
	textMarshaler = reflect.TypeFor[encoding.TextMarshaler]()
)

// encodesItself reports whether struct type t encodes itself, as a
// json.Marshaler or an encoding.TextMarshaler, by value or by pointer.
func encodesItself(t reflect.Type) bool {
	if v, ok := selfEncoding.Load(t); ok {
		return v.(bool)
	}

	pt := reflect.PointerTo(t)
	self := t.Implements(jsonMarshaler) || pt.Implements(jsonMarshaler) || t.Implements(textMarshaler) || pt.Implements(textMarshaler)
	selfEncoding.Store(t, self)

	return self
}
