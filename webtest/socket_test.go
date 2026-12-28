package webtest_test

import (
	"bufio"
	"encoding/binary"
	"encoding/json/v2"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"go.vel.build/velocity/webtest"
)

// wsFrame is one frame the fake server reads or writes.
type wsFrame struct {
	op byte
	p  []byte
}

// readClient reads one masked client frame.
func readClient(br *bufio.Reader) (wsFrame, error) {
	var h [8]byte
	if _, err := io.ReadFull(br, h[:2]); err != nil {
		return wsFrame{}, err
	}

	op, n := h[0]&0x0F, uint64(h[1]&0x7F)
	switch n {
	case 126:
		io.ReadFull(br, h[:2])
		n = uint64(binary.BigEndian.Uint16(h[:2]))
	case 127:
		io.ReadFull(br, h[:])
		n = binary.BigEndian.Uint64(h[:])
	}

	var key [4]byte
	io.ReadFull(br, key[:])
	p := make([]byte, n)
	_, err := io.ReadFull(br, p)
	for i := range p {
		p[i] ^= key[i&3]
	}

	return wsFrame{op, p}, err
}

// serverFrame returns an unmasked frame of op with payload p.
func serverFrame(op byte, p []byte) []byte {
	b := []byte{0x80 | op}
	switch n := len(p); {
	case n < 126:
		b = append(b, byte(n))
	case n <= 0xFFFF:
		b = binary.BigEndian.AppendUint16(append(b, 126), uint16(n))
	default:
		b = binary.BigEndian.AppendUint64(append(b, 127), uint64(n))
	}

	return append(b, p...)
}

// wsMsg is the envelope the fake server reads and writes.
type wsMsg struct {
	Type    string `json:"type"`
	Channel string `json:"channel,omitzero"`
	Event   string `json:"event,omitzero"`
	ID      string `json:"id,omitzero"`
	Data    string `json:"data,omitzero"`
	Ref     string `json:"ref,omitzero"`
	Last    string `json:"last,omitzero"`
	Status  int    `json:"status,omitzero"`
	Title   string `json:"title,omitzero"`
	Class   string `json:"class,omitzero"`
}

// fakeSocket is a WebSocket server of the envelope: a join of deny and a
// send of bad get errors; a send of push gets a ping, an event, a reset, a
// frame that is not JSON and a binary frame; a send of bye closes with
// 1001, of quit with no payload, of drop with nothing; a big send is sent
// back as one event; a client's close is answered.
func fakeSocket(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Upgrade") != "websocket" || r.Header.Get("Sec-WebSocket-Key") == "" {
		http.Error(w, "no upgrade", http.StatusUnauthorized)
		return
	}

	w.Header().Set("Set-Cookie", "ws=1; Path=/; Secure")
	w.WriteHeader(http.StatusSwitchingProtocols)
	nc, brw, _ := http.NewResponseController(w).Hijack()
	defer nc.Close()

	send := func(m wsMsg) {
		b, _ := json.Marshal(m)
		nc.Write(serverFrame(0x1, b))
	}

	for {
		f, err := readClient(brw.Reader)
		if err != nil {
			return
		}

		switch f.op {
		case 0xA:
			continue
		case 0x8:
			nc.Write(serverFrame(0x8, f.p))
			return
		}

		var m wsMsg
		json.Unmarshal(f.p, &m)
		switch {
		case m.Type == "join" && m.Channel == "deny":
			send(wsMsg{Type: "error", Channel: m.Channel, Status: 403, Title: "Forbidden", Class: "forbidden"})
		case m.Type == "join":
			send(wsMsg{Type: "joined", Channel: m.Channel})
		case m.Event == "bad":
			send(wsMsg{Type: "error", Ref: m.Ref, Status: 422, Title: "Unprocessable Entity", Class: "invalid"})
		case m.Event == "push":
			nc.Write(serverFrame(0x9, []byte("hi")))
			send(wsMsg{Type: "event", Channel: m.Channel, Event: "said", ID: "7", Data: `{"text":"hi"}`})
			send(wsMsg{Type: "reset", Channel: m.Channel})
			nc.Write(serverFrame(0x1, []byte("not json")))
			nc.Write(serverFrame(0x2, []byte{1}))
			send(wsMsg{Type: "ack", Ref: m.Ref})
		case m.Event == "bye":
			send(wsMsg{Type: "ack", Ref: m.Ref})
			nc.Write(serverFrame(0x8, []byte{0x03, 0xe9}))
		case m.Event == "quit":
			send(wsMsg{Type: "ack", Ref: m.Ref})
			nc.Write(serverFrame(0x8, nil))
		case m.Event == "drop":
			send(wsMsg{Type: "ack", Ref: m.Ref})
			return
		case m.Type == "send":
			send(wsMsg{Type: "ack", Ref: m.Ref})
			send(wsMsg{Type: "event", Channel: m.Channel, Event: "echo", Data: m.Data})
		}
	}
}

// TestSocket speaks the envelope with a server: joins, a refused join, a
// leave, sends and their errors, events and a reset, pings, the cookies
// it sets, sizes at each length encoding, and the server's close.
func TestSocket(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /ws", fakeSocket)
	mux.HandleFunc("GET /seen", func(w http.ResponseWriter, r *http.Request) {
		if _, err := r.Cookie("ws"); err != nil {
			w.WriteHeader(http.StatusBadRequest)
		}
	})

	c := webtest.New(t, mux)
	s := c.Socket("/ws")
	if err := s.Join("chat"); err != nil {
		t.Fatal(err)
	}

	err := s.Join("deny")
	if se, ok := errors.AsType[*webtest.SocketError](err); !ok || se.Status != 403 || se.Class != "forbidden" || err.Error() != "403 forbidden" {
		t.Errorf("refused join = %v", err)
	}

	s.Leave("chat")
	if err := s.JoinSince("chat", "6"); err != nil {
		t.Fatal(err)
	}

	if err := s.Send("chat", "bad", ""); err == nil || err.Error() != "422 invalid" {
		t.Errorf("refused send = %v", err)
	}

	// An event, a reset; the ping, the frame that is not JSON and the
	// binary frame are passed over.
	if err := s.Send("chat", "push", ""); err != nil {
		t.Fatal(err)
	}

	var said struct {
		Text string `json:"text"`
	}
	if e := s.Next().Is("said").JSON(&said); e.Channel != "chat" || e.ID != "7" || said.Text != "hi" {
		t.Errorf("event = %+v, %+v", e, said)
	}

	if e := s.Next(); e.Name != "reset" || e.Channel != "chat" {
		t.Errorf("reset = %+v", e)
	}

	// Each length encoding, both ways.
	for _, n := range []int{125, 126, 70000} {
		data := strings.Repeat("x", n)
		if err := s.Send("chat", "say", data); err != nil {
			t.Fatal(err)
		}

		if e := s.Next(); len(e.Data) != n {
			t.Errorf("echo of %d bytes = %d bytes", n, len(e.Data))
		}
	}

	c.Get("/seen").Status(http.StatusOK)

	// The server's close: its code, and Close after it sends nothing.
	s.Send("chat", "bye", "")
	if code := s.Closed(); code != 1001 {
		t.Errorf("close code = %d", code)
	}

	s.Close()
	q := c.Socket("/ws")
	q.Send("chat", "quit", "")
	if code := q.Closed(); code != 1005 {
		t.Errorf("close with no payload = %d", code)
	}

	d := c.Socket("/ws")
	d.Send("chat", "drop", "")
	if code := d.Closed(); code != 0 {
		t.Errorf("a connection that ends with no close = %d", code)
	}
}

// TestSocketFails checks each failure: an answer that is not 101, no
// answer, no reply, no event, a connection that ends first, and a server
// that never closes.
func TestSocketFails(t *testing.T) {
	defer webtest.SetWait(50 * time.Millisecond)()

	mute := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/never" {
			<-r.Context().Done()
			return
		}

		w.WriteHeader(http.StatusSwitchingProtocols)
		nc, brw, _ := http.NewResponseController(w).Hijack()
		defer nc.Close()
		if r.URL.Path == "/end" {
			return
		}

		for {
			if _, err := readClient(brw.Reader); err != nil {
				return
			}
		}
	})
	gone := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusSwitchingProtocols) })
	big := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusSwitchingProtocols)
		nc, _, _ := http.NewResponseController(w).Hijack()
		nc.Write([]byte{0x81, 127, 0, 0, 0, 0, 2, 0, 0, 0})
		nc.Close()
	})

	for _, tc := range []struct {
		name, want string
		fn         func(tb testing.TB)
	}{
		{"not 101", "got 401, want 101: no upgrade", func(tb testing.TB) {
			webtest.New(tb, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "no upgrade", 401) })).Socket("/")
		}},
		{"no answer", "GET /never: no answer in 50ms", func(tb testing.TB) { webtest.New(tb, mute).Socket("/never") }},
		{"no reply", "no join a in 50ms", func(tb testing.TB) { webtest.New(tb, mute).Socket("/").Join("a") }},
		{"no event", "no an event in 50ms", func(tb testing.TB) { webtest.New(tb, mute).Socket("/").Next() }},
		{"no close", "no the close in 50ms", func(tb testing.TB) { webtest.New(tb, mute).Socket("/").Closed() }},
		{"ended", "the connection ended before send say", func(tb testing.TB) {
			s := webtest.New(tb, mute).Socket("/end")
			s.Closed()
			s.Send("a", "say", "")
		}},
		{"not hijacked", "the connection ended before an event", func(tb testing.TB) { webtest.New(tb, gone).Socket("/").Next() }},
		{"too big", "the connection ended before an event", func(tb testing.TB) { webtest.New(tb, big).Socket("/").Next() }},
	} {
		if msg := fails(t, tc.fn); !strings.Contains(msg, tc.want) {
			t.Errorf("%s: failed with %q, want %q", tc.name, msg, tc.want)
		}
	}
}

// TestSocketTruncated checks frames cut short at each point.
func TestSocketTruncated(t *testing.T) {
	for _, b := range [][]byte{{0x81}, {0x81, 126, 0}, {0x81, 127, 0}, {0x81, 5, 'a'}} {
		h := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusSwitchingProtocols)
			nc, _, _ := http.NewResponseController(w).Hijack()
			nc.Write(b)
			nc.Close()
		})

		if code := webtest.New(t, h).Socket("/").Closed(); code != 0 {
			t.Errorf("% x: close code = %d", b, code)
		}
	}
}
