package websocket

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"net/http"
	"strings"
	"testing"
)

// The conformance cases follow the server cases of the Autobahn
// testsuite, by section: 1 framing, 2 pings and pongs, 3 reserved bits, 4
// opcodes, 5 fragmentation, 6 UTF-8, 7 close, and 9 sizes scaled to
// WSMaxMessage. A message that Autobahn has echoed is a send envelope
// here, whose ack shows it arrived whole. Binary messages are refused with
// 1003, by design.

// wire returns one client frame: fin, the reserved bits rsv (0 to 7),
// opcode op and payload p, masked when m.
func wire(fin bool, rsv, op byte, p []byte, m bool) []byte {
	b := client(op, p, m)
	if !fin {
		b[0] &^= 0x80
	}

	b[0] |= rsv << 4

	return b
}

// sized returns a send envelope of exactly n bytes, ref 1, on channel a.
func sized(n int) []byte {
	const head, tail = `{"type":"send","channel":"a","event":"e","ref":"1","data":"`, `"}`
	return []byte(head + strings.Repeat("x", n-len(head)-len(tail)) + tail)
}

// msg is a send envelope of ref 1 with data, as text.
func msg(data string) []byte {
	return []byte(`{"type":"send","channel":"a","event":"e","ref":"1","data":"` + data + `"}`)
}

// closing returns a masked close frame of payload p.
func closing(p []byte) []byte { return wire(true, 0, opClose, p, true) }

// code returns a close payload of code and reason.
func code(c int, reason string) []byte {
	return append(binary.BigEndian.AppendUint16(nil, uint16(c)), reason...)
}

// TestConformance sends each case's frames on a joined connection and
// checks what comes back: "ack", "pong:<payload>", or "close:<code>",
// which ends the case.
func TestConformance(t *testing.T) {
	m := func(op byte, p []byte) []byte { return wire(true, 0, op, p, true) }
	frag := func(fin bool, op byte, p string) []byte { return wire(fin, 0, op, []byte(p), true) }
	half := len(msg("hello")) / 2
	split := func(b []byte, at ...int) [][]byte {
		var out [][]byte
		prev := 0
		for i, a := range append(at, len(b)) {
			op := byte(opCont)
			if i == 0 {
				op = opText
			}

			out = append(out, wire(a == len(b), 0, op, b[prev:a], true))
			prev = a
		}

		return out
	}

	cases := []struct {
		name string
		send [][]byte
		want []string
	}{
		// 1: text messages at each length encoding, binary refused.
		{"1.1.1 empty text", [][]byte{m(opText, nil)}, []string{"close:1007"}},
		{"1.1.2 125 bytes", [][]byte{m(opText, sized(125))}, []string{"ack"}},
		{"1.1.3 126 bytes", [][]byte{m(opText, sized(126))}, []string{"ack"}},
		{"1.1.4 127 bytes", [][]byte{m(opText, sized(127))}, []string{"ack"}},
		{"1.1.5 128 bytes", [][]byte{m(opText, sized(128))}, []string{"ack"}},
		{"1.1.6 65535 bytes", [][]byte{m(opText, sized(65535))}, []string{"ack"}},
		{"1.1.7 65536 bytes, 64-bit length", [][]byte{m(opText, sized(65536))}, []string{"ack"}},
		{"1.2 binary", [][]byte{m(opBinary, []byte("x"))}, []string{"close:1003"}},

		// 2: pings and pongs.
		{"2.1 ping", [][]byte{m(opPing, nil)}, []string{"pong:"}},
		{"2.2 ping with text", [][]byte{m(opPing, []byte("Hello, world!"))}, []string{"pong:Hello, world!"}},
		{"2.3 ping with binary", [][]byte{m(opPing, []byte{0, 0xff, 0xfe, 0xfd})}, []string{"pong:\x00\xff\xfe\xfd"}},
		{"2.4 ping of 125", [][]byte{m(opPing, bytes.Repeat([]byte("*"), 125))}, []string{"pong:" + strings.Repeat("*", 125)}},
		{"2.5 ping of 126", [][]byte{m(opPing, bytes.Repeat([]byte("*"), 126))}, []string{"close:1002"}},
		{"2.7 unsolicited pong", [][]byte{m(opPong, nil), m(opText, msg("x"))}, []string{"ack"}},
		{"2.8 unsolicited pong with payload", [][]byte{m(opPong, []byte("unsolicited")), m(opText, msg("x"))}, []string{"ack"}},
		{"2.9 pong then ping", [][]byte{m(opPong, []byte("a")), m(opPing, []byte("b"))}, []string{"pong:b"}},
		{"2.10 ten pings", [][]byte{m(opPing, []byte("0")), m(opPing, []byte("1")), m(opPing, []byte("2")), m(opPing, []byte("3")), m(opPing, []byte("4")), m(opPing, []byte("5")), m(opPing, []byte("6")), m(opPing, []byte("7")), m(opPing, []byte("8")), m(opPing, []byte("9"))}, []string{"pong:0", "pong:1", "pong:2", "pong:3", "pong:4", "pong:5", "pong:6", "pong:7", "pong:8", "pong:9"}},

		// 3: reserved bits, with no extension.
		{"3.1 RSV1 text", [][]byte{wire(true, 4, opText, msg("x"), true)}, []string{"close:1002"}},
		{"3.2 RSV2 text after a good one", [][]byte{m(opText, msg("x")), wire(true, 2, opText, msg("x"), true)}, []string{"ack", "close:1002"}},
		{"3.3 RSV3", [][]byte{wire(true, 1, opText, msg("x"), true)}, []string{"close:1002"}},
		{"3.4 RSV1|RSV3 after a ping", [][]byte{m(opPing, nil), wire(true, 5, opText, msg("x"), true)}, []string{"pong:", "close:1002"}},
		{"3.5 RSV2|RSV3 binary", [][]byte{wire(true, 3, opBinary, []byte("x"), true)}, []string{"close:1002"}},
		{"3.6 RSV on a ping", [][]byte{wire(true, 6, opPing, nil, true)}, []string{"close:1002"}},
		{"3.7 all RSV on a close", [][]byte{wire(true, 7, opClose, nil, true)}, []string{"close:1002"}},

		// 4: reserved opcodes.
		{"4.1.1 opcode 3", [][]byte{m(3, nil)}, []string{"close:1002"}},
		{"4.1.2 opcode 4 with payload", [][]byte{m(4, []byte("reserved"))}, []string{"close:1002"}},
		{"4.1.3 opcode 5 after a message", [][]byte{m(opText, msg("x")), m(5, nil)}, []string{"ack", "close:1002"}},
		{"4.1.4 opcode 6", [][]byte{m(6, []byte("x"))}, []string{"close:1002"}},
		{"4.1.5 opcode 7", [][]byte{m(7, nil)}, []string{"close:1002"}},
		{"4.2.1 opcode 11", [][]byte{m(11, nil)}, []string{"close:1002"}},
		{"4.2.2 opcode 12", [][]byte{m(12, []byte("x"))}, []string{"close:1002"}},
		{"4.2.3 opcode 13 after a message", [][]byte{m(opText, msg("x")), m(13, nil)}, []string{"ack", "close:1002"}},
		{"4.2.4 opcode 14", [][]byte{m(14, nil)}, []string{"close:1002"}},
		{"4.2.5 opcode 15", [][]byte{m(15, nil)}, []string{"close:1002"}},

		// 5: fragmentation.
		{"5.1 fragmented ping", [][]byte{frag(false, opPing, "frag"), frag(true, opCont, "ment")}, []string{"close:1002"}},
		{"5.2 fragmented pong", [][]byte{frag(false, opPong, "frag"), frag(true, opCont, "ment")}, []string{"close:1002"}},
		{"5.3 text in two", split(msg("hello"), half), []string{"ack"}},
		{"5.6 text in two, a ping between", [][]byte{split(msg("hello"), half)[0], m(opPing, []byte("p")), split(msg("hello"), half)[1]}, []string{"pong:p", "ack"}},
		{"5.9 continuation with nothing to continue", [][]byte{frag(true, opCont, "x")}, []string{"close:1002"}},
		{"5.10 continuation, not final, with nothing to continue", [][]byte{frag(false, opCont, "x")}, []string{"close:1002"}},
		{"5.12 continuation after a whole message", [][]byte{m(opText, msg("x")), frag(true, opCont, "x")}, []string{"ack", "close:1002"}},
		{"5.15 a new text inside a fragmented one", [][]byte{frag(false, opText, `{"type":`), frag(false, opCont, `"send"`), frag(false, opText, "x")}, []string{"close:1002"}},
		{"5.18 a text start twice", [][]byte{frag(false, opText, "a"), frag(true, opText, "b")}, []string{"close:1002"}},
		{"5.19 many fragments, pings between", [][]byte{split(msg("hello"), 5, 10, 20)[0], m(opPing, []byte("1")), split(msg("hello"), 5, 10, 20)[1], split(msg("hello"), 5, 10, 20)[2], m(opPing, []byte("2")), split(msg("hello"), 5, 10, 20)[3]}, []string{"pong:1", "pong:2", "ack"}},

		// 6: UTF-8.
		{"6.1 empty fragments", [][]byte{frag(false, opText, ""), frag(false, opCont, string(msg("x"))), frag(true, opCont, "")}, []string{"ack"}},
		{"6.2 a code point split across fragments", split(msg("κόσμε"), len(`{"type":"send","channel":"a","event":"e","ref":"1","data":"`)+1), []string{"ack"}},
		{"6.3 κόσμε then a surrogate", [][]byte{m(opText, msg("κόσμε\xed\xa0\x80edited"))}, []string{"close:1007"}},
		{"6.4 invalid in a later fragment", [][]byte{frag(false, opText, `{"type":"send","channel":"a","data":"κόσμε`), frag(true, opCont, "\xf4\x90\x80\x80\"}")}, []string{"close:1007"}},
		{"6.5 overlong slash", [][]byte{m(opText, msg("\xc0\xaf"))}, []string{"close:1007"}},
		{"6.6 truncated sequence", [][]byte{m(opText, msg("\xe0\x80"))}, []string{"close:1007"}},
		{"6.7 five-byte sequence", [][]byte{m(opText, msg("\xf8\x88\x80\x80\xaf"))}, []string{"close:1007"}},
		{"6.8 past U+10FFFF", [][]byte{m(opText, msg("\xf4\x90\x80\x80"))}, []string{"close:1007"}},
		{"6.9 a lone continuation byte", [][]byte{m(opText, msg("\x80"))}, []string{"close:1007"}},
		{"6.10 the largest code point", [][]byte{m(opText, msg("\xf4\x8f\xbf\xbf"))}, []string{"ack"}},

		// 7: close.
		{"7.1.1 close", [][]byte{closing(code(1000, ""))}, []string{"close:1000"}},
		{"7.1.3 a ping after close is ignored", [][]byte{closing(code(1000, "")), m(opPing, nil)}, []string{"close:1000"}},
		{"7.1.5 a fragment then close", [][]byte{frag(false, opText, "frag"), closing(code(1000, ""))}, []string{"close:1000"}},
		{"7.3.1 close with no payload", [][]byte{closing(nil)}, []string{"close:1005"}},
		{"7.3.2 close of 1 byte", [][]byte{closing([]byte{3})}, []string{"close:1002"}},
		{"7.3.3 close with a code", [][]byte{closing(code(1000, ""))}, []string{"close:1000"}},
		{"7.3.4 close with a reason", [][]byte{closing(code(1000, "Hello World!"))}, []string{"close:1000"}},
		{"7.3.5 close with a 123-byte reason", [][]byte{closing(code(1000, strings.Repeat("*", 123)))}, []string{"close:1000"}},
		{"7.3.6 close with a 124-byte reason", [][]byte{closing(code(1000, strings.Repeat("*", 124)))}, []string{"close:1002"}},
		{"7.5.1 close reason not UTF-8", [][]byte{closing(code(1000, "\xce\xba\xe1\xbd\xb9\xcf\x83\xce\xbc\xce\xb5\xed\xa0\x80"))}, []string{"close:1007"}},
		{"7.7.1 code 1000", [][]byte{closing(code(1000, ""))}, []string{"close:1000"}},
		{"7.7.2 code 1001", [][]byte{closing(code(1001, ""))}, []string{"close:1001"}},
		{"7.7.3 code 1002", [][]byte{closing(code(1002, ""))}, []string{"close:1002"}},
		{"7.7.4 code 1003", [][]byte{closing(code(1003, ""))}, []string{"close:1003"}},
		{"7.7.5 code 1007", [][]byte{closing(code(1007, ""))}, []string{"close:1007"}},
		{"7.7.6 code 1008", [][]byte{closing(code(1008, ""))}, []string{"close:1008"}},
		{"7.7.7 code 1009", [][]byte{closing(code(1009, ""))}, []string{"close:1009"}},
		{"7.7.8 code 1010", [][]byte{closing(code(1010, ""))}, []string{"close:1010"}},
		{"7.7.9 code 1011", [][]byte{closing(code(1011, ""))}, []string{"close:1011"}},
		{"7.7.10 code 3000", [][]byte{closing(code(3000, ""))}, []string{"close:3000"}},
		{"7.7.11 code 3999", [][]byte{closing(code(3999, ""))}, []string{"close:3999"}},
		{"7.7.12 code 4000", [][]byte{closing(code(4000, ""))}, []string{"close:4000"}},
		{"7.7.13 code 4999", [][]byte{closing(code(4999, ""))}, []string{"close:4999"}},
		{"7.9.1 code 0", [][]byte{closing(code(0, ""))}, []string{"close:1002"}},
		{"7.9.2 code 999", [][]byte{closing(code(999, ""))}, []string{"close:1002"}},
		{"7.9.3 code 1004", [][]byte{closing(code(1004, ""))}, []string{"close:1002"}},
		{"7.9.4 code 1005", [][]byte{closing(code(1005, ""))}, []string{"close:1002"}},
		{"7.9.5 code 1006", [][]byte{closing(code(1006, ""))}, []string{"close:1002"}},
		{"7.9.6 code 1015", [][]byte{closing(code(1015, ""))}, []string{"close:1002"}},
		{"7.9.7 code 1016", [][]byte{closing(code(1016, ""))}, []string{"close:1002"}},
		{"7.9.8 code 1100", [][]byte{closing(code(1100, ""))}, []string{"close:1002"}},
		{"7.9.9 code 2000", [][]byte{closing(code(2000, ""))}, []string{"close:1002"}},
		{"7.9.10 code 2999", [][]byte{closing(code(2999, ""))}, []string{"close:1002"}},
		{"7.9.11 code 5000", [][]byte{closing(code(5000, ""))}, []string{"close:1002"}},

		// 9: sizes, scaled to WSMaxMessage.
		{"9.1 a message one byte over", [][]byte{m(opText, sized(65537))}, []string{"close:1009"}},
		{"9.2 fragments together over", [][]byte{frag(false, opText, strings.Repeat("x", 40000)), frag(true, opCont, strings.Repeat("x", 30000))}, []string{"close:1009"}},
		{"9.3 the largest message in 8 fragments", split(sized(65536), 1024, 2048, 4096, 8192, 16384, 32768, 65535), []string{"ack"}},
		{"9.4 a 64-bit length with the top bit set", [][]byte{append([]byte{0x81, 0xff, 0x80, 0, 0, 0, 0, 0, 0, 0}, 1, 2, 3, 4)}, []string{"close:1002"}},
		{"9.6 a 16-bit length under 126", [][]byte{append([]byte{0x81, 0xfe, 0, 5}, 1, 2, 3, 4)}, []string{"close:1002"}},
		{"9.7 a 64-bit length under 65536", [][]byte{append([]byte{0x81, 0xff, 0, 0, 0, 0, 0, 0, 0, 5}, 1, 2, 3, 4)}, []string{"close:1002"}},
		{"9.8 over 256 KiB in a second", [][]byte{m(opText, sized(65536)), m(opText, sized(65536)), m(opText, sized(65536)), m(opText, sized(65536)), m(opText, sized(65536))}, []string{"ack", "ack", "ack", "ack", "close:1008"}},
		{"9.5 a huge declared length, no payload", [][]byte{append([]byte{0x81, 0xff, 0, 0, 0, 1, 0, 0, 0, 0}, 1, 2, 3, 4)}, []string{"close:1009"}},

		// Masking (RFC 6455, 5.1).
		{"masking: an unmasked text", [][]byte{wire(true, 0, opText, msg("x"), false)}, []string{"close:1002"}},
		{"masking: an unmasked ping", [][]byte{wire(true, 0, opPing, nil, false)}, []string{"close:1002"}},

		// The envelope.
		{"envelope: not JSON", [][]byte{m(opText, []byte("hello"))}, []string{"close:1007"}},
		{"envelope: unknown type", [][]byte{m(opText, []byte(`{"type":"shout"}`))}, []string{"close:1007"}},
	}

	r := newRig(t, map[string]any{"WSRate": 1000, "WSBurst": 1000}, &Socket{
		Join:    func(*http.Request, string) error { return nil },
		Receive: func(context.Context, *http.Request, Message) error { return nil },
	})

	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			c := r.dial(t)
			c.send(text(`{"type":"join","channel":"a"}`))
			if _, p := c.read(); !strings.Contains(string(p), "joined") {
				t.Fatalf("join = %s", p)
			}

			go func() {
				for _, b := range tt.send {
					if _, err := c.nc.Write(b); err != nil {
						return
					}
				}
			}()

			for _, w := range tt.want {
				got := describe(c)
				if got != w {
					t.Fatalf("got %q, want %q", got, w)
				}
			}
		})
	}
}

// describe reads the next frame, skipping the hub's pings, as "ack",
// "pong:<payload>", "close:<code>", or the frame itself.
func describe(c *raw) string {
	c.t.Helper()

	for {
		op, p := c.read()
		switch {
		case op == opText && bytes.Contains(p, []byte(`"type":"ack"`)):
			return "ack"
		case op == opPong:
			return "pong:" + string(p)
		case op == opClose && len(p) >= 2:
			return fmt.Sprintf("close:%d", binary.BigEndian.Uint16(p))
		case op == opClose:
			return "close:1005"
		case op == opPing:
			continue
		}

		return fmt.Sprintf("op %x: %s", op, p)
	}
}
