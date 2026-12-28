package protowire_test

import (
	"bytes"
	"math"
	"strings"
	"testing"

	"go.vel.build/velocity/internal/prototest"
	"go.vel.build/velocity/internal/protowire"
)

// TestFields checks each kind of field, read back by a decoder.
func TestFields(t *testing.T) {
	var w protowire.Buffer
	w.Uint64(1, 300)
	w.Int64(2, -3)
	w.Bool(3, true)
	w.Bool(4, false)
	w.Fixed64(6, 1<<60+5)
	w.Double(7, 1.5)
	w.Bytes(8, []byte{1, 2})
	w.String(9, "ok")
	w.String(10, "a\xffb")
	w.Uint64(1000, 7)

	m := prototest.Decode(t, w.Body())
	if len(m) != 10 {
		t.Fatalf("%d fields, want 10", len(m))
	}

	for num, want := range map[int]uint64{1: 300, 2: math.MaxUint64 - 2, 3: 1, 4: 0, 1000: 7} {
		if f := m.One(t, num); f.Type != 0 || f.N != want {
			t.Errorf("field %d = %+v, want varint %d", num, f, want)
		}
	}

	if f := m.One(t, 6); f.Type != 1 || f.N != 1<<60+5 {
		t.Errorf("fixed64 = %+v", f)
	}

	if f := m.One(t, 7); f.Type != 1 || math.Float64frombits(f.N) != 1.5 {
		t.Errorf("double = %+v", f)
	}

	if f := m.One(t, 8); f.Type != 2 || !bytes.Equal(f.B, []byte{1, 2}) {
		t.Errorf("bytes = %+v", f)
	}

	if string(m.One(t, 9).B) != "ok" || string(m.One(t, 10).B) != "a\uFFFDb" {
		t.Errorf("strings = %q %q", m.One(t, 9).B, m.One(t, 10).B)
	}

	// The tags take the bytes protobuf gives them.
	if !bytes.HasPrefix(w.Body(), []byte{0x08, 0xac, 0x02}) {
		t.Errorf("body starts % x", w.Body()[:3])
	}
}

// TestNested checks nested messages: empty, short, ones whose length needs
// two and three bytes, and one inside another.
func TestNested(t *testing.T) {
	for _, n := range []int{0, 1, 127, 128, 300, 20000} {
		var w protowire.Buffer
		w.Uint64(1, 9)
		outer := w.Begin(2)
		inner := w.Begin(3)
		w.String(4, strings.Repeat("x", n))
		w.End(inner)
		w.Bool(5, true)
		w.End(outer)
		w.Uint64(6, 1)

		m := prototest.Decode(t, w.Body())
		if m.One(t, 1).N != 9 || m.One(t, 6).N != 1 {
			t.Fatalf("n=%d: outer fields lost", n)
		}

		o := prototest.Decode(t, m.One(t, 2).B)
		if !o.Has(5) || o.One(t, 5).N != 1 {
			t.Fatalf("n=%d: field after the inner message lost", n)
		}

		in := prototest.Decode(t, o.One(t, 3).B)
		if got := string(in.One(t, 4).B); len(got) != n {
			t.Fatalf("n=%d: inner string is %d bytes", n, len(got))
		}
	}
}

// TestReset checks that Reset empties the buffer.
func TestReset(t *testing.T) {
	var w protowire.Buffer
	w.Uint64(1, 1)
	w.Reset()
	if len(w.Body()) != 0 {
		t.Fatalf("body after Reset = % x", w.Body())
	}
}
