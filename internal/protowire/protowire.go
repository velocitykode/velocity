// Package protowire writes protobuf messages in the binary wire format, by
// field number, with no generated code and no library.
package protowire

import (
	"encoding/binary"
	"math"
	"strings"
	"unicode/utf8"
)

// The wire types of a field's tag.
const (
	typeVarint  = 0
	typeFixed64 = 1
	typeBytes   = 2
)

// Buffer builds one message. The zero value is an empty message ready to
// use. Every field is written, zero values too, as a oneof needs.
type Buffer struct {
	// b is the message so far.
	b []byte
}

// Body returns the message. It is valid until the next write or Reset.
func (w *Buffer) Body() []byte { return w.b }

// Reset empties the buffer and keeps its memory.
func (w *Buffer) Reset() { w.b = w.b[:0] }

// Uint64 writes v as a varint field.
func (w *Buffer) Uint64(field int, v uint64) {
	w.tag(field, typeVarint)
	w.b = binary.AppendUvarint(w.b, v)
}

// Int64 writes v as an int64 field: a negative value takes ten bytes.
func (w *Buffer) Int64(field int, v int64) { w.Uint64(field, uint64(v)) }

// Bool writes v as a bool field.
func (w *Buffer) Bool(field int, v bool) {
	var n uint64
	if v {
		n = 1
	}

	w.Uint64(field, n)
}

// Fixed64 writes v as a fixed64 field.
func (w *Buffer) Fixed64(field int, v uint64) {
	w.tag(field, typeFixed64)
	w.b = binary.LittleEndian.AppendUint64(w.b, v)
}

// Double writes v as a double field.
func (w *Buffer) Double(field int, v float64) { w.Fixed64(field, math.Float64bits(v)) }

// Bytes writes v as a bytes field.
func (w *Buffer) Bytes(field int, v []byte) {
	w.tag(field, typeBytes)
	w.b = binary.AppendUvarint(w.b, uint64(len(v)))
	w.b = append(w.b, v...)
}

// String writes v as a string field. A string must be UTF-8, so bad bytes
// become U+FFFD.
func (w *Buffer) String(field int, v string) {
	if !utf8.ValidString(v) {
		v = strings.ToValidUTF8(v, "\uFFFD")
	}

	w.tag(field, typeBytes)
	w.b = binary.AppendUvarint(w.b, uint64(len(v)))
	w.b = append(w.b, v...)
}

// Begin starts a nested message as field and returns where it starts; End
// with that value closes it. The fields written between are its fields.
func (w *Buffer) Begin(field int) int {
	w.tag(field, typeBytes)

	// Keep one byte for the length; End makes room when it needs more.
	w.b = append(w.b, 0)

	return len(w.b)
}

// End closes the nested message Begin started at start.
func (w *Buffer) End(start int) {
	n := len(w.b) - start
	size := uvarintLen(uint64(n))

	// Move the body right when the length needs more than its one byte.
	if size > 1 {
		w.b = append(w.b, make([]byte, size-1)...)
		copy(w.b[start+size-1:], w.b[start:start+n])
	}

	binary.PutUvarint(w.b[start-1:], uint64(n))
}

// tag writes the key of a field.
func (w *Buffer) tag(field, typ int) {
	w.b = binary.AppendUvarint(w.b, uint64(field)<<3|uint64(typ))
}

// uvarintLen returns the bytes v takes as a varint.
func uvarintLen(v uint64) int {
	n := 1
	for v >= 0x80 {
		v >>= 7
		n++
	}

	return n
}
