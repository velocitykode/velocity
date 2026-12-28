package session

import (
	"encoding/binary"
	"errors"
	"time"
)

// The session data format, version 1:
//
//	version (1 byte) | created (8 bytes) | seen (8 bytes) | count (uvarint)
//	count entries of: kind (1 byte) | key length (uvarint) | key | value length (uvarint) | value
//
// created and seen are Unix seconds, big-endian. A key appears once per
// kind. Nothing may follow the last entry.

// version is the first byte of the format this code writes.
const version = 1

// header is the size of version, created and seen.
const header = 1 + 8 + 8

// minEntry is the smallest entry: a kind byte and two empty lengths.
const minEntry = 3

// The kinds of entry.
const (
	// kindValue is a value Put stored.
	kindValue byte = 1 + iota
	// kindFlash is a message Flash stored.
	kindFlash
	// kindError is a field error FlashErrors stored.
	kindError
	// kindOld is an old input value FlashErrors stored.
	kindOld
)

// errFormat is the error for data this code cannot decode.
var errFormat = errors.New("session: bad data")

// fkey is the key of a one-time entry: its kind and its name.
type fkey struct {
	kind byte
	key  string
}

// data is what a session holds between requests.
type data struct {
	// created starts the absolute clock.
	created time.Time
	// seen is when the session was last saved, for the idle clock.
	seen time.Time
	// values are the entries Put stored.
	values map[string]string
	// flash holds the one-time entries for this request or the next.
	flash map[fkey]string
}

// encode returns d in the current format.
func encode(d *data) []byte {
	// Size the buffer for the worst case of each length.
	n := header + binary.MaxVarintLen64
	for k, v := range d.values {
		n += 1 + 2*binary.MaxVarintLen64 + len(k) + len(v)
	}

	for k, v := range d.flash {
		n += 1 + 2*binary.MaxVarintLen64 + len(k.key) + len(v)
	}

	// Write the header and the count.
	b := make([]byte, 0, n)
	b = append(b, version)
	b = binary.BigEndian.AppendUint64(b, uint64(d.created.Unix()))
	b = binary.BigEndian.AppendUint64(b, uint64(d.seen.Unix()))
	b = binary.AppendUvarint(b, uint64(len(d.values)+len(d.flash)))

	// Write each entry.
	for k, v := range d.values {
		b = appendEntry(b, kindValue, k, v)
	}

	for k, v := range d.flash {
		b = appendEntry(b, k.kind, k.key, v)
	}

	return b
}

// entrySize returns the encoded size of an entry with key and value.
func entrySize(key, value string) int {
	// Add the kind, each length's varint and the bytes.
	return 1 + uvarintLen(len(key)) + len(key) + uvarintLen(len(value)) + len(value)
}

// uvarintLen returns the size of n as a uvarint.
func uvarintLen(n int) int {
	// Write it to a scratch buffer and take the length.
	var b [binary.MaxVarintLen64]byte

	return binary.PutUvarint(b[:], uint64(n))
}

// appendEntry appends one entry to b.
func appendEntry(b []byte, kind byte, key, value string) []byte {
	// Append the kind, the key and the value, each string after its length.
	b = append(b, kind)
	b = binary.AppendUvarint(b, uint64(len(key)))
	b = append(b, key...)
	b = binary.AppendUvarint(b, uint64(len(value)))

	return append(b, value...)
}

// decode reads data in the current format. It refuses another version, a
// length past the input, an unknown kind, a key twice and trailing bytes.
func decode(b []byte) (data, error) {
	// Read the header.
	if len(b) < header || b[0] != version {
		return data{}, errFormat
	}

	d := data{
		created: time.Unix(int64(binary.BigEndian.Uint64(b[1:9])), 0),
		seen:    time.Unix(int64(binary.BigEndian.Uint64(b[9:17])), 0),
	}

	// Read the count, and check it against what is left before sizing
	// anything by it.
	count, n := uvarint(b[header:])
	if n <= 0 || count > uint64(len(b)-header-n)/minEntry {
		return data{}, errFormat
	}

	// Read each entry. Keys and values are slices of one copy of b.
	str, off := string(b), header+n
	for range count {
		var kind byte
		var key, value string
		var ok bool
		if off < len(b) && b[off] >= kindValue && b[off] <= kindOld {
			kind = b[off]
			key, off, ok = readString(b, str, off+1)
		}

		if ok {
			value, off, ok = readString(b, str, off)
		}

		if !ok {
			return data{}, errFormat
		}

		// Keep it by kind, refusing a key twice.
		if kind == kindValue {
			if _, dup := d.values[key]; dup {
				return data{}, errFormat
			}

			d.values = setValue(d.values, key, value)
			continue
		}

		k := fkey{kind, key}
		if _, dup := d.flash[k]; dup {
			return data{}, errFormat
		}

		if d.flash == nil {
			d.flash = make(map[fkey]string)
		}

		d.flash[k] = value
	}

	// Refuse anything after the last entry.
	if off != len(b) {
		return data{}, errFormat
	}

	return d, nil
}

// readString reads a length at off in b and that many bytes after it,
// checking the length against b first. It returns them from str, which holds
// b, and the offset past them.
func readString(b []byte, str string, off int) (string, int, bool) {
	// Read the length and check it against what is left.
	l, n := uvarint(b[off:])
	if n <= 0 || l > uint64(len(b)-off-n) {
		return "", 0, false
	}

	// Take the bytes after it.
	off += n
	end := off + int(l)

	return str[off:end], end, true
}

// uvarint reads a uvarint from b as binary.Uvarint does, but refuses an
// overlong one, such as 0x80 0x00 for 0, so each value has one encoding.
func uvarint(b []byte) (uint64, int) {
	// Read it, then refuse a last byte of 0 after the first.
	v, n := binary.Uvarint(b)
	if n > 1 && b[n-1] == 0 {
		return 0, 0
	}

	return v, n
}

// setValue sets key in m, making m if it is nil, and returns m.
func setValue(m map[string]string, key, value string) map[string]string {
	// Make the map, then set the key.
	if m == nil {
		m = make(map[string]string)
	}

	m[key] = value

	return m
}
