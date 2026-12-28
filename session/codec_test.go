package session

import (
	"encoding/binary"
	"maps"
	"testing"
	"time"
)

// raw builds data in the wire format from a header and entries, so a test
// can write what encode never would.
func raw(count uint64, entries ...[]byte) []byte {
	b := []byte{version}
	b = binary.BigEndian.AppendUint64(b, 1_800_000_000)
	b = binary.BigEndian.AppendUint64(b, 1_800_000_100)
	b = binary.AppendUvarint(b, count)
	for _, e := range entries {
		b = append(b, e...)
	}

	return b
}

// entry is one entry in the wire format.
func entry(kind byte, key, value string) []byte {
	return appendEntry(nil, kind, key, value)
}

func TestCodecRoundTrip(t *testing.T) {
	d := &data{
		created: time.Unix(1_800_000_000, 0),
		seen:    time.Unix(1_800_000_100, 0),
		values:  map[string]string{"user": "7", "": "empty key", "theme": ""},
		flash:   map[fkey]string{{kindFlash, "status"}: "Saved.", {kindError, "email"}: "bad", {kindOld, "email"}: "a@b", {kindFlash, "user"}: "same key, other kind"},
	}

	got, err := decode(encode(d))
	if err != nil {
		t.Fatal(err)
	}

	if !got.created.Equal(d.created) || !got.seen.Equal(d.seen) {
		t.Errorf("times = %v, %v; want %v, %v", got.created, got.seen, d.created, d.seen)
	}

	if !maps.Equal(got.values, d.values) || !maps.Equal(got.flash, d.flash) {
		t.Errorf("got %v %v; want %v %v", got.values, got.flash, d.values, d.flash)
	}
}

func TestCodecEmpty(t *testing.T) {
	got, err := decode(encode(&data{created: time.Unix(5, 0), seen: time.Unix(6, 0)}))
	if err != nil {
		t.Fatal(err)
	}

	if got.values != nil || got.flash != nil || got.created.Unix() != 5 || got.seen.Unix() != 6 {
		t.Errorf("got %+v", got)
	}
}

func TestDecodeRefuses(t *testing.T) {
	long := binary.AppendUvarint([]byte{kindValue}, 1<<40)
	tests := []struct {
		name string
		b    []byte
	}{
		{"nil", nil},
		{"short header", raw(0)[:header-1]},
		{"other version", append([]byte{2}, raw(0)[1:]...)},
		{"no count", raw(0)[:header]},
		{"bad count varint", append(raw(0)[:header], 0x80)},
		{"count past input", raw(2, entry(kindValue, "a", "b"))},
		{"huge count", raw(1 << 62)},
		{"kind zero", raw(1, []byte{0, 0, 0})},
		{"kind past old", raw(1, []byte{kindOld + 1, 0, 0})},
		{"key length past input", raw(1, []byte{kindValue, 5, 'a', 0})},
		{"huge key length", raw(1, long, []byte{0, 0})},
		{"bad key varint", raw(1, []byte{kindValue, 0x80, 0x80})},
		{"value length past input", raw(1, []byte{kindValue, 1, 'a', 9})},
		{"no value length", raw(1, []byte{kindValue, 1, 'a'})},
		{"duplicate value", raw(2, entry(kindValue, "a", "1"), entry(kindValue, "a", "2"))},
		{"duplicate flash", raw(2, entry(kindFlash, "a", "1"), entry(kindFlash, "a", "2"))},
		{"overlong count", append(raw(0)[:header], 0x80, 0x00)},
		{"overlong key length", raw(1, []byte{kindValue, 0x81, 0x00, 'a', 0})},
		{"overlong value length", raw(1, []byte{kindValue, 0, 0x80, 0x00})},
		{"trailing byte", append(raw(1, entry(kindValue, "a", "1")), 0)},
		{"trailing entry", raw(1, entry(kindValue, "a", "1"), entry(kindValue, "b", "2"))},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if d, err := decode(tt.b); err != errFormat || d.values != nil || d.flash != nil {
				t.Errorf("decode = %+v, %v; want nothing, errFormat", d, err)
			}
		})
	}
}

func TestDecodeSameKeyOtherKind(t *testing.T) {
	d, err := decode(raw(3, entry(kindValue, "a", "1"), entry(kindFlash, "a", "2"), entry(kindError, "a", "3")))
	if err != nil {
		t.Fatal(err)
	}

	if d.values["a"] != "1" || d.flash[fkey{kindFlash, "a"}] != "2" || d.flash[fkey{kindError, "a"}] != "3" {
		t.Errorf("got %+v", d)
	}
}
