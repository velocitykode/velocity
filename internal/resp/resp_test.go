package resp

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"strings"
	"testing"
)

// reader returns a Reader of s with a 64-byte buffer and bulk strings up to
// 16 bytes.
func reader(s string) *Reader { return NewReader(bufio.NewReaderSize(strings.NewReader(s), 64), 16) }

// TestReadGood checks each reply type that parses.
func TestReadGood(t *testing.T) {
	for _, tc := range []struct {
		name, in string
		want     Reply
	}{
		{"simple", "+OK\r\n", Reply{Kind: '+', Str: []byte("OK")}},
		{"empty simple", "+\r\n", Reply{Kind: '+', Str: []byte{}}},
		{"error", "-ERR no\r\n", Reply{Kind: '-', Str: []byte("ERR no")}},
		{"int", ":42\r\n", Reply{Kind: ':', Int: 42}},
		{"negative int", ":-7\r\n", Reply{Kind: ':', Int: -7}},
		{"max int", ":9223372036854775807\r\n", Reply{Kind: ':', Int: 1<<63 - 1}},
		{"min int", ":-9223372036854775808\r\n", Reply{Kind: ':', Int: -1 << 63}},
		{"bulk", "$5\r\nhe\r\no\r\n", Reply{Kind: '$', Str: []byte("he\r\no")}},
		{"empty bulk", "$0\r\n\r\n", Reply{Kind: '$', Str: []byte{}}},
		{"max bulk", "$16\r\n0123456789abcdef\r\n", Reply{Kind: '$', Str: []byte("0123456789abcdef")}},
		{"null bulk", "$-1\r\n", Reply{Kind: '$', Null: true}},
		{"null array", "*-1\r\n", Reply{Kind: '*', Null: true}},
		{"empty array", "*0\r\n", Reply{Kind: '*', Array: []Reply{}}},
		{"array", "*2\r\n+OK\r\n:3\r\n", Reply{Kind: '*', Array: []Reply{{Kind: '+', Str: []byte("OK")}, {Kind: ':', Int: 3}}}},
		{"nested at max depth", "*1\r\n*1\r\n:1\r\n", Reply{Kind: '*', Array: []Reply{{Kind: '*', Array: []Reply{{Kind: ':', Int: 1}}}}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := reader(tc.in).Read()
			if err != nil || !equal(got, tc.want) {
				t.Errorf("Read(%q) = %+v, %v, want %+v", tc.in, got, err, tc.want)
			}
		})
	}
}

// equal reports whether two replies are the same.
func equal(a, b Reply) bool {
	if a.Kind != b.Kind || !bytes.Equal(a.Str, b.Str) || a.Int != b.Int || a.Null != b.Null || len(a.Array) != len(b.Array) {
		return false
	}

	for i := range a.Array {
		if !equal(a.Array[i], b.Array[i]) {
			return false
		}
	}

	return true
}

// TestReadBad checks that each malformed or oversized reply is refused.
func TestReadBad(t *testing.T) {
	for _, tc := range []struct {
		name, in string
		want     error
	}{
		{"empty stream", "", io.EOF},
		{"unknown type", "?x\r\n", ErrProtocol},
		{"resp3 type", "_\r\n", ErrProtocol},
		{"no type byte", "\r\n", ErrProtocol},
		{"bare LF", "+OK\n", ErrProtocol},
		{"no LF", "+OK", io.ErrUnexpectedEOF},
		{"line over buffer", "+" + strings.Repeat("a", 100) + "\r\n", ErrProtocol},
		{"int not a number", ":4x\r\n", ErrProtocol},
		{"int empty", ":\r\n", ErrProtocol},
		{"int plus sign", ":+4\r\n", ErrProtocol},
		{"int lone minus", ":-\r\n", ErrProtocol},
		{"int too long", ":12345678901234567890\r\n", ErrProtocol},
		{"int overflow", ":9223372036854775808\r\n", ErrProtocol},
		{"int underflow", ":-9223372036854775809\r\n", ErrProtocol},
		{"bulk over max", "$17\r\n0123456789abcdefg\r\n", ErrProtocol},
		{"bulk huge", "$9999999999\r\n", ErrProtocol},
		{"bulk below -1", "$-2\r\n", ErrProtocol},
		{"bulk bad length", "$x\r\n", ErrProtocol},
		{"bulk short", "$5\r\nab", io.ErrUnexpectedEOF},
		{"bulk no CRLF", "$2\r\nabcd", ErrProtocol},
		{"bulk CR only", "$2\r\nab\rx", ErrProtocol},
		{"array over max", "*17\r\n", ErrProtocol},
		{"array below -1", "*-2\r\n", ErrProtocol},
		{"array bad length", "*a\r\n", ErrProtocol},
		{"array short", "*2\r\n:1\r\n", io.ErrUnexpectedEOF},
		{"array bad element", "*1\r\n?\r\n", ErrProtocol},
		{"nested too deep", "*1\r\n*1\r\n*1\r\n:1\r\n", ErrProtocol},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := reader(tc.in).Read(); !errors.Is(err, tc.want) {
				t.Errorf("Read(%q) error = %v, want %v", tc.in, err, tc.want)
			}
		})
	}
}

// failing is a reader that fails with err.
type failing struct{ err error }

func (f failing) Read([]byte) (int, error) { return 0, f.err }

// TestReadIOError checks that a read error other than the end is returned as
// it is.
func TestReadIOError(t *testing.T) {
	boom := errors.New("boom")
	r := NewReader(bufio.NewReader(failing{boom}), 16)
	if _, err := r.Read(); !errors.Is(err, boom) {
		t.Errorf("Read error = %v, want boom", err)
	}
}

// TestAppend checks the command encoding, with binary-safe arguments.
func TestAppend(t *testing.T) {
	got := AppendCommand(nil, "SET", "k", "a\r\nb")
	got = AppendBulk(AppendArray(got, 1), []byte{0, '\n'})
	want := "*3\r\n$3\r\nSET\r\n$1\r\nk\r\n$4\r\na\r\nb\r\n*1\r\n$2\r\n\x00\n\r\n"
	if string(got) != want {
		t.Errorf("got %q, want %q", got, want)
	}

	// A command reads back as an array of the same bulk strings.
	r, err := reader(string(got)).Read()
	if err != nil || string(r.Array[2].Str) != "a\r\nb" {
		t.Errorf("Read back = %+v, %v", r, err)
	}
}

// TestErr checks that an error reply keeps only its first word.
func TestErr(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{"WRONGTYPE Operation against a key", "WRONGTYPE"},
		{"ERR unknown command 'secret@example.com'", "ERR"},
		{"NOAUTH", "NOAUTH"},
		{"lower case", "ERR"},
		{"", "ERR"},
		{"ABC123", "ERR"},
		{strings.Repeat("A", 33), "ERR"},
	} {
		err := Reply{Kind: '-', Str: []byte(tc.in)}.Err()
		if e, ok := errors.AsType[Error](err); !ok || string(e) != tc.want || err.Error() != "resp: server error "+tc.want {
			t.Errorf("Err(%q) = %v, want %s", tc.in, err, tc.want)
		}
	}

	if err := (Reply{Kind: '+'}).Err(); err != nil {
		t.Errorf("Err of +OK = %v", err)
	}
}

// TestCheck checks that Check finds the first error reply.
func TestCheck(t *testing.T) {
	ok := Reply{Kind: '+'}
	if err := Check([]Reply{ok, ok}); err != nil {
		t.Errorf("Check = %v", err)
	}

	if err := Check([]Reply{ok, {Kind: '-', Str: []byte("BUSY x")}, {Kind: '-', Str: []byte("ERR")}}); err != Error("BUSY") {
		t.Errorf("Check = %v, want BUSY", err)
	}
}
