package prototest

import (
	"runtime"
	"testing"
)

// fakeT is a testing.TB that records a Fatal and stops its goroutine.
type fakeT struct {
	testing.TB
	failed bool
}

func (f *fakeT) Helper() {}

func (f *fakeT) Fatalf(string, ...any) { f.failed = true; runtime.Goexit() }

// fails reports whether fn calls Fatalf on the fake.
func fails(t *testing.T, fn func(tb testing.TB)) bool {
	f := &fakeT{TB: t}
	done := make(chan struct{})
	go func() {
		defer close(done)
		fn(f)
	}()
	<-done

	return f.failed
}

// TestDecode checks each wire type read back.
func TestDecode(t *testing.T) {
	// varint 1=150, fixed64 2, bytes 3="hi", fixed32 4.
	b := []byte{0x08, 0x96, 0x01, 0x11, 1, 0, 0, 0, 0, 0, 0, 0, 0x1a, 2, 'h', 'i', 0x25, 2, 0, 0, 0}
	m := Decode(t, b)
	if m.One(t, 1).N != 150 || m.One(t, 2).N != 1 || string(m.One(t, 3).B) != "hi" || m.One(t, 4).N != 2 {
		t.Fatalf("m = %+v", m)
	}

	if !m.Has(3) || m.Has(9) || len(m.All(9)) != 0 {
		t.Fatal("Has or All wrong")
	}
}

// TestDecodeBad checks that broken messages and a missing field fail t.
func TestDecodeBad(t *testing.T) {
	for name, b := range map[string][]byte{
		"key":     {0x80},
		"varint":  {0x08, 0x80},
		"fixed64": {0x11, 1, 2},
		"bytes":   {0x1a, 5, 'h'},
		"length":  {0x1a, 0x80},
		"fixed32": {0x25, 1},
		"type":    {0x0b},
	} {
		if !fails(t, func(tb testing.TB) { Decode(tb, b) }) {
			t.Errorf("%s: Decode passed % x", name, b)
		}
	}

	m := Decode(t, []byte{0x08, 1, 0x08, 2})
	if !fails(t, func(tb testing.TB) { m.One(tb, 1) }) || !fails(t, func(tb testing.TB) { m.One(tb, 2) }) {
		t.Error("One passed a repeated or missing field")
	}
}
