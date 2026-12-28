// Package prototest reads binary protobuf messages back, so tests can check
// what package protowire wrote field by field. Only tests import it.
package prototest

import (
	"encoding/binary"
	"testing"
)

// Field is one field of a binary protobuf message, as Decode reads it.
type Field struct {
	// Num is the field number and Type its wire type.
	Num, Type int
	// N is a varint, fixed32 or fixed64 value.
	N uint64
	// B is a length-delimited value.
	B []byte
}

// Msg is the fields of a message, in wire order.
type Msg []Field

// Decode reads every field of the binary protobuf message b, or fails t.
func Decode(t testing.TB, b []byte) Msg {
	t.Helper()
	var m Msg
	for len(b) > 0 {
		// Read the key.
		key, n := binary.Uvarint(b)
		if n <= 0 {
			t.Fatalf("protobuf: bad key at % x", b)
		}

		f := Field{Num: int(key >> 3), Type: int(key & 7)}
		b = b[n:]

		// Read the value its wire type gives.
		switch f.Type {
		case 0:
			f.N, n = binary.Uvarint(b)
		case 1:
			n = 8
			if len(b) >= n {
				f.N = binary.LittleEndian.Uint64(b)
			} else {
				n = -1
			}
		case 2:
			var size uint64
			size, n = binary.Uvarint(b)
			if n > 0 && uint64(len(b)-n) >= size {
				f.B = b[n : n+int(size)]
				n += int(size)
			} else {
				n = -1
			}
		case 5:
			n = 4
			if len(b) >= n {
				f.N = uint64(binary.LittleEndian.Uint32(b))
			} else {
				n = -1
			}
		default:
			n = -1
		}

		if n <= 0 {
			t.Fatalf("protobuf: bad field %d type %d", f.Num, f.Type)
		}

		m = append(m, f)
		b = b[n:]
	}

	return m
}

// All returns every field numbered num.
func (m Msg) All(num int) []Field {
	var out []Field
	for _, f := range m {
		if f.Num == num {
			out = append(out, f)
		}
	}

	return out
}

// One returns the one field numbered num, or fails t.
func (m Msg) One(t testing.TB, num int) Field {
	t.Helper()
	all := m.All(num)
	if len(all) != 1 {
		t.Fatalf("protobuf: %d fields numbered %d, want 1", len(all), num)
	}

	return all[0]
}

// Has reports whether m holds a field numbered num.
func (m Msg) Has(num int) bool { return len(m.All(num)) > 0 }
