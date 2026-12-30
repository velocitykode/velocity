package websocket

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"strings"
	"testing"
	"testing/synctest"
	"time"
	"unicode/utf8"
)

// The client's cases follow the client cases of the Autobahn testsuite, by
// section, as the server's do in conformance_test.go: 1 framing, 2 pings
// and pongs, 3 reserved bits, 4 opcodes, 5 fragmentation, 6 UTF-8, 7 close,
// 9 sizes and 10 fragments written by the sender. The server sends each
// case's frames, unmasked, to a client that echoes every message.

// TestClientConformance checks what the client sends back: "text:<payload>"
// or "binary:<payload>", "pong:<payload>", or "close:<code>", which ends
// the case. A message right before the end may stay unanswered, as the
// client reads ahead of the app: the close wins then.
func TestClientConformance(t *testing.T) {
	m := func(op byte, p string) []byte { return wire(true, 0, op, []byte(p), false) }
	frag := func(fin bool, op byte, p string) []byte { return wire(fin, 0, op, []byte(p), false) }
	bad := func(rsv, op byte, p string) []byte { return wire(true, rsv, op, []byte(p), false) }
	shut := func(p []byte) []byte { return wire(true, 0, opClose, p, false) }
	x := func(n int) string { return strings.Repeat("*", n) }

	// pieces splits s in frames of n bytes.
	pieces := func(op byte, s string, n int) [][]byte {
		var out [][]byte
		for i := 0; i < len(s); i += n {
			o := byte(opCont)
			if i == 0 {
				o = op
			}

			out = append(out, frag(i+n >= len(s), o, s[i:min(i+n, len(s))]))
		}

		return out
	}

	type list = [][]byte
	const greek = "κόσμε"
	cases := []struct {
		name string
		send [][]byte
		want []string
	}{
		// 5: fragmentation.
		{"5.1 fragmented ping", list{frag(false, opPing, "a"), frag(true, opCont, "b")}, []string{"close:1002"}},
		{"5.2 fragmented pong", list{frag(false, opPong, "a"), frag(true, opCont, "b")}, []string{"close:1002"}},
		{"5.3 text in two", list{frag(false, opText, "fragment1"), frag(true, opCont, "fragment2")}, []string{"text:fragment1fragment2"}},
		{"5.5 text in two, byte by byte", pieces(opText, "fragment1fragment2", 1), []string{"text:fragment1fragment2"}},
		{"5.6 a ping between", list{frag(false, opText, "a"), m(opPing, "p"), frag(true, opCont, "b")}, []string{"pong:p", "text:ab"}},
		{"5.9 a continuation of nothing", list{frag(true, opCont, "x"), m(opText, "y")}, []string{"close:1002"}},
		{"5.10 the same, not final", list{frag(false, opCont, "x"), m(opText, "y")}, []string{"close:1002"}},
		{"5.12 a continuation after a whole message", list{m(opText, "x"), frag(false, opCont, "y")}, []string{"text:x", "close:1002"}},
		{"5.15 a continuation after a fragmented one", list{frag(false, opText, "a"), frag(true, opCont, "b"), frag(false, opCont, "c")}, []string{"text:ab", "close:1002"}},
		{"5.16 a continuation first, then text", list{frag(false, opCont, "a"), frag(false, opText, "b"), frag(true, opCont, "c")}, []string{"close:1002"}},
		{"5.18 a text start twice", list{frag(false, opText, "a"), frag(true, opText, "b")}, []string{"close:1002"}},
		{"5.19 fragments with pings between", list{frag(false, opText, "a"), frag(false, opCont, "b"), m(opPing, "1"), frag(false, opCont, "c"), m(opPing, "2"), frag(true, opCont, "d")}, []string{"pong:1", "pong:2", "text:abcd"}},

		// 6: UTF-8 in text; binary takes any byte.
		{"6.1.1 empty text", list{m(opText, "")}, []string{"text:"}},
		{"6.1.2 three empty fragments", list{frag(false, opText, ""), frag(false, opCont, ""), frag(true, opCont, "")}, []string{"text:"}},
		{"6.1.3 a middle fragment alone", list{frag(false, opText, ""), frag(false, opCont, "x"), frag(true, opCont, "")}, []string{"text:x"}},
		{"6.2.3 a code point split", pieces(opText, "Hello-µ@ßöäüàá-UTF-8!!", 1), []string{"text:Hello-µ@ßöäüàá-UTF-8!!"}},
		{"6.3 a surrogate", list{m(opText, greek+"\xed\xa0\x80edited")}, []string{"close:1007"}},
		{"6.4 bad bytes in a later fragment", list{frag(false, opText, greek), frag(false, opCont, "\xf4\x90\x80\x80"), frag(true, opCont, "edited")}, []string{"close:1007"}},
		{"6.5 greek", list{m(opText, greek)}, []string{"text:" + greek}},
		{"6.6 an unfinished sequence", list{m(opText, greek[:len(greek)-1])}, []string{"close:1007"}},
		{"6.7 the first of each length", list{m(opText, "\x00"), m(opText, "\u0080"), m(opText, "\u0800"), m(opText, "\U00010000")}, []string{"text:\x00", "text:\u0080", "text:\u0800", "text:\U00010000"}},
		{"6.8 five bytes", list{m(opText, "\xf8\x88\x80\x80\x80")}, []string{"close:1007"}},
		{"6.9 the last of each length", list{m(opText, "\x7f"), m(opText, "\u07ff"), m(opText, "\uffff"), m(opText, "\U0010ffff")}, []string{"text:\x7f", "text:\u07ff", "text:\uffff", "text:\U0010ffff"}},
		{"6.10 past the last", list{m(opText, "\xf7\xbf\xbf\xbf")}, []string{"close:1007"}},
		{"6.12 a lone continuation byte", list{m(opText, "\x80")}, []string{"close:1007"}},
		{"6.14 a lone start byte", list{m(opText, "\xc0 \xc1 ")}, []string{"close:1007"}},
		{"6.17 an overlong slash", list{m(opText, "\xe0\x80\xaf")}, []string{"close:1007"}},
		{"6 binary that is not UTF-8", list{m(opBinary, "\xff\xfe")}, []string{"binary:\xff\xfe"}},

		// 7: close.
		{"7.1.1 a message, then close", list{m(opText, "x"), shut(code(1000, ""))}, []string{"text:x", "close:1000"}},
		{"7.1.2 close twice", list{shut(code(1000, "")), shut(code(1000, ""))}, []string{"close:1000"}},
		{"7.1.3 a ping after close", list{shut(code(1000, "")), m(opPing, "")}, []string{"close:1000"}},
		{"7.1.4 text after close", list{shut(code(1000, "")), m(opText, "x")}, []string{"close:1000"}},
		{"7.1.5 a fragment, close, the rest", list{frag(false, opText, "a"), shut(code(1000, "")), frag(true, opCont, "b")}, []string{"close:1000"}},
		{"7.3.1 no payload", list{shut(nil)}, []string{"close:1005"}},
		{"7.3.2 one byte", list{shut([]byte("a"))}, []string{"close:1002"}},
		{"7.3.4 a reason", list{shut(code(1000, "Hello World!"))}, []string{"close:1000"}},
		{"7.3.5 a 123-byte reason", list{shut(code(1000, x(123)))}, []string{"close:1000"}},
		{"7.3.6 a 124-byte reason", list{shut(code(1000, x(124)))}, []string{"close:1002"}},
		{"7.5.1 a reason not UTF-8", list{shut(code(1000, greek+"\xed\xa0\x80"))}, []string{"close:1007"}},

		// The frames only a server sends wrong: masked ones (5.1).
		{"masking: a masked text", list{wire(true, 0, opText, []byte("x"), true)}, []string{"close:1002"}},
		{"masking: a masked ping", list{m(opText, "x"), wire(true, 0, opPing, nil, true)}, []string{"text:x", "close:1002"}},
		{"masking: a masked close", list{wire(true, 0, opClose, code(1000, ""), true)}, []string{"close:1002"}},

		// Lengths not in their shortest form, and one with the top bit (5.2).
		{"length: 16 bits for 5", list{{0x81, 126, 0, 5}}, []string{"close:1002"}},
		{"length: 64 bits for 5", list{{0x81, 127, 0, 0, 0, 0, 0, 0, 0, 5}}, []string{"close:1002"}},
		{"length: the top bit", list{{0x81, 127, 0x80, 0, 0, 0, 0, 0, 0, 0}}, []string{"close:1002"}},
	}
	add := func(name string, send [][]byte, want ...string) {
		cases = append(cases, struct {
			name string
			send [][]byte
			want []string
		}{name, send, want})
	}

	// 1: each length, as text and binary, whole and in small writes.
	for i, n := range []int{0, 125, 126, 127, 128, 65535, 65536} {
		add(fmt.Sprintf("1.1.%d text of %d", i+1, n), list{m(opText, x(n))}, "text:"+x(n))
		add(fmt.Sprintf("1.2.%d binary of %d", i+1, n), list{m(opBinary, x(n))}, "binary:"+x(n))
	}

	add("1.1.8 text of 65536 in writes of 997 bytes", chop(m(opText, x(65536)), 997), "text:"+x(65536))

	// 2: pings and pongs.
	var pings [][]byte
	var pongs []string
	for i := range 10 {
		pings = append(pings, m(opPing, fmt.Sprint("payload-", i)))
		pongs = append(pongs, fmt.Sprint("pong:payload-", i))
	}

	add("2.1 ping", list{m(opPing, "")}, "pong:")
	add("2.2 ping with text", list{m(opPing, "Hello, world!")}, "pong:Hello, world!")
	add("2.3 ping with binary", list{m(opPing, "\x00\xff\xfe\xfd")}, "pong:\x00\xff\xfe\xfd")
	add("2.4 ping of 125", list{m(opPing, x(125))}, "pong:"+x(125))
	add("2.5 ping of 126", list{m(opPing, x(126))}, "close:1002")
	add("2.6 ping of 125, byte by byte", chop(m(opPing, x(125)), 1), "pong:"+x(125))
	add("2.7 a pong nobody asked for", list{m(opPong, ""), m(opText, "x")}, "text:x")
	add("2.8 the same with a payload", list{m(opPong, "unsolicited"), m(opText, "x")}, "text:x")
	add("2.9 the same, then a ping", list{m(opPong, "unsolicited"), m(opPing, "p")}, "pong:p")
	add("2.10 ten pings", pings, pongs...)
	add("2.11 ten pings, byte by byte", chop(bytes.Join(pings, nil), 1), pongs...)

	// 3 and 4: every reserved bit on each kind of frame, every reserved
	// opcode, first and after a good message.
	for rsv := byte(1); rsv < 8; rsv++ {
		for _, op := range []byte{opText, opBinary, opPing, opPong, opClose} {
			add(fmt.Sprintf("3.%d reserved bits on %x", rsv, op), list{m(opText, "x"), bad(rsv, op, "")}, "text:x", "close:1002")
		}
	}

	for _, op := range []byte{3, 4, 5, 6, 7, 11, 12, 13, 14, 15} {
		add(fmt.Sprintf("4 opcode %d", op), list{m(op, "")}, "close:1002")
		add(fmt.Sprintf("4 opcode %d after a message", op), list{m(opText, "x"), m(op, "y"), m(opPing, "")}, "text:x", "close:1002")
	}

	// 7.7 and 7.9: the codes a server may and may not send.
	for _, c := range []int{1000, 1001, 1002, 1003, 1007, 1008, 1009, 1010, 1011, 3000, 3999, 4000, 4999} {
		add(fmt.Sprintf("7.7 code %d", c), list{shut(code(c, ""))}, fmt.Sprintf("close:%d", c))
	}

	for _, c := range []int{0, 999, 1004, 1005, 1006, 1015, 1016, 1100, 2000, 2999, 5000, 65535} {
		add(fmt.Sprintf("7.9 code %d", c), list{shut(code(c, ""))}, "close:1002")
	}

	// 9: sizes up to 4 MiB, whole, in fragments and in small writes.
	for _, n := range []int{64 << 10, 256 << 10, 1 << 20, 4 << 20} {
		add(fmt.Sprintf("9.1 text of %d", n), list{m(opText, x(n))}, "text:"+x(n))
		add(fmt.Sprintf("9.2 binary of %d", n), list{m(opBinary, x(n))}, "binary:"+x(n))
	}

	for _, n := range []int{64, 256, 1 << 10, 4 << 10, 16 << 10, 64 << 10, 256 << 10, 1 << 20, 4 << 20} {
		add(fmt.Sprintf("9.3 4 MiB of text in fragments of %d", n), pieces(opText, x(4<<20), n), "text:"+x(4<<20))
	}

	for _, n := range []int{512, 1 << 10, 2 << 10} {
		add(fmt.Sprintf("9.5 1 MiB of text in writes of %d", n), chop(m(opText, x(1<<20)), n), "text:"+x(1<<20))
	}

	add("9 a message one byte over", list{m(opText, x(4<<20+1))}, "close:1009")
	add("9 fragments together over", list{frag(false, opText, x(4<<20)), frag(true, opCont, "x")}, "close:1009")

	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			conform(t, tt.send, tt.want)
		})
	}

	// 9.7: a thousand messages back and forth, of each size.
	for _, n := range []int{0, 16, 64, 256, 1 << 10, 4 << 10, 16 << 10} {
		t.Run(fmt.Sprint("9.7 a thousand messages of ", n), func(t *testing.T) {
			var send [][]byte
			var want []string
			for range 1000 {
				send, want = append(send, m(opText, x(n))), append(want, "text:"+x(n))
			}

			conform(t, send, want)
		})
	}
}

// chop splits b in writes of n bytes.
func chop(b []byte, n int) [][]byte {
	var out [][]byte
	for len(b) > 0 {
		k := min(n, len(b))
		out, b = append(out, b[:k]), b[k:]
	}

	return out
}

// conform sends the writes to a client that echoes, and checks what comes
// back.
func conform(t *testing.T, send [][]byte, want []string) {
	t.Helper()

	synctest.Test(t, func(t *testing.T) {
		c, p := pair(t, t.Context(), DialConfig{MaxMessage: 4 << 20, Ping: time.Hour})
		go func() {
			for {
				k, b, err := c.Read(t.Context())
				if err != nil || c.Write(t.Context(), k, b) != nil {
					return
				}
			}
		}()
		go func() {
			for _, b := range send {
				if _, err := p.nc.Write(b); err != nil {
					return
				}
			}
		}()

		for i := 0; i < len(want); i++ {
			f, err := p.next()
			if err != nil {
				t.Fatalf("frame %d: %v", i, err)
			}

			// Skip the answers the close overtook.
			got := said(f)
			for strings.HasPrefix(got, "close:") && strings.HasPrefix(want[i], "text:") && i+1 < len(want) {
				i++
			}

			if got != want[i] || !f.fin || !f.masked {
				t.Fatalf("frame %d = %.80q, want %.80q, whole and masked", i, got, want[i])
			}
		}

		p.nc.Close()
		<-c.gone
	})
}

// said returns what a client's frame f says, as TestClientConformance
// writes it.
func said(f sent) string {
	switch {
	case f.op == opText:
		return "text:" + string(f.p)
	case f.op == opBinary:
		return "binary:" + string(f.p)
	case f.op == opPong:
		return "pong:" + string(f.p)
	case f.op == opClose && len(f.p) >= 2:
		return fmt.Sprintf("close:%d", binary.BigEndian.Uint16(f.p))
	case f.op == opClose:
		return "close:1005"
	}

	return fmt.Sprintf("op %x: %s", f.op, f.p)
}

// FuzzServerFrames feeds a connection any bytes a server may send, and
// checks that it ends, that no message is over MaxMessage, that text is
// UTF-8, and that everything it sends back is whole, masked frames.
func FuzzServerFrames(f *testing.F) {
	f.Add(frame(nil, opText, []byte("hello")))
	f.Add(append(wire(false, 0, opText, []byte("a"), false), wire(true, 0, opCont, []byte("b"), false)...))
	f.Add(append(frame(nil, opPing, []byte("p")), closeFrame(1000, "bye")...))
	f.Add(wire(true, 0, opText, []byte("masked"), true))
	f.Add([]byte{0x82, 127, 0, 0, 0, 0, 0xff, 0xff, 0xff, 0xff})
	f.Add([]byte{0x81, 126, 0x01, 0x00})
	f.Add(frame(nil, opClose, []byte{3}))
	f.Fuzz(func(t *testing.T, b []byte) {
		const max = 1 << 10
		mine, theirs := net.Pipe()
		c := open(t.Context(), mine, mine, "", DialConfig{MaxMessage: max, Write: 5 * time.Second, Ping: time.Minute})

		// Send b and hang up; check what comes back meanwhile.
		p := &peer{t: t, nc: theirs}
		answers := make(chan []byte, 1)
		go func() {
			all, _ := io.ReadAll(theirs)
			answers <- all
		}()
		go func() {
			theirs.Write(b)
			theirs.Close()
		}()

		for {
			k, msg, err := c.Read(t.Context())
			if err != nil {
				break
			}

			if len(msg) > max || k == Text && !utf8.Valid(msg) || k != Text && k != Binary {
				t.Fatalf("Read = %d, %d bytes", k, len(msg))
			}
		}

		c.Close(CloseNormal, "")
		<-c.gone

		// The pipe may cut the last frame, and no other.
		p.br = newReader(<-answers)
		for {
			f, err := p.next()
			if err != nil {
				return
			}

			if !f.masked || !f.fin || f.op != opPong && f.op != opClose {
				t.Fatalf("the client sent %+v", f)
			}
		}
	})
}

// newReader returns a reader of b.
func newReader(b []byte) *bufio.Reader { return bufio.NewReader(bytes.NewReader(b)) }
