package webtest

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"encoding/json/v2"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"testing"
	"time"
)

// Socket is a WebSocket connection to the app, spoken as a page speaks to
// package websocket: a JSON envelope in each text frame. It answers pings
// and reads until the server closes.
type Socket struct {
	// t is the test the checks fail; req names the request.
	t   testing.TB
	req string
	// nc is the client's end of the connection; out holds the frames its
	// writer sends in order, until stop.
	nc   net.Conn
	out  chan []byte
	stop chan struct{}
	once sync.Once
	// mu guards what the reader queued: events, replies to joins and
	// sends, and the server's close code, once closed; ended is true once
	// the connection ended. more gets a signal on each change.
	mu      sync.Mutex
	events  []Event
	replies []envelope
	code    int
	closed  bool
	ended   bool
	more    chan struct{}
	// ref numbers the sends; sentClose is true once the client closed.
	ref       int
	sentClose bool
	// done is closed when the handler returns, read when the reader ends,
	// wrote when the writer ends.
	done  chan struct{}
	read  chan struct{}
	wrote chan struct{}
}

// envelope is one message of package websocket, either way.
type envelope struct {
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

// SocketError is the server's error for a join or a send.
type SocketError struct {
	// Status, Title and Class are the error's HTTP status, its text and
	// its problem class, such as 403, Forbidden and forbidden.
	Status       int
	Title, Class string
}

// Error returns the status and the class.
func (e *SocketError) Error() string { return strconv.Itoa(e.Status) + " " + e.Class }

// Socket opens a WebSocket on path and returns it once the app switched
// protocols. It ends the test on any answer but 101. The connection ends
// when the test does, or at Close.
//
//	s := c.Socket("/ws")
//	s.Join("chat")
//	s.Send("chat", "say", `{"text":"hi"}`)
//	s.Next().Is("said").JSON(&said)
func (c *Client) Socket(path string) *Socket {
	c.t.Helper()

	// Send the upgrade on its own goroutine, over an in-memory connection.
	key := make([]byte, 16)
	_, _ = rand.Read(key)
	req := c.prepare(httptest.NewRequest(http.MethodGet, origin+path, nil))
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", "websocket")
	req.Header.Set("Sec-WebSocket-Version", "13")
	req.Header.Set("Sec-WebSocket-Key", base64.StdEncoding.EncodeToString(key))
	server, client := net.Pipe()
	w := &socketWriter{header: http.Header{}, nc: server, started: make(chan struct{})}
	s := &Socket{t: c.t, req: "GET " + path, nc: client, out: make(chan []byte, 64), stop: make(chan struct{}), more: make(chan struct{}, 1), done: make(chan struct{}), read: make(chan struct{}), wrote: make(chan struct{})}
	go func() {
		defer close(s.done)
		c.h.ServeHTTP(w, req)
		w.start(http.StatusOK)
		if !w.hijacked {
			_ = server.Close()
		}
	}()

	// Wait for the answer, and check it switched protocols.
	select {
	case <-w.started:
	case <-time.After(wait):
		c.t.Fatalf("webtest: %s: no answer in %v", s.req, wait)
	}

	if w.status != http.StatusSwitchingProtocols {
		<-s.done
		c.t.Fatalf("webtest: %s: got %d, want 101: %s", s.req, w.status, snippet(w.body.String()))
	}

	c.jar.SetCookies(req.URL, (&http.Response{Header: w.header}).Cookies())
	go s.parse()
	go s.write()
	c.t.Cleanup(s.Close)

	return s
}

// Join joins channel and waits for joined. It returns the server's error
// for the join as a *SocketError.
func (s *Socket) Join(channel string) error {
	s.t.Helper()

	return s.JoinSince(channel, "")
}

// JoinSince joins channel asking for what it missed since the event id
// last, and waits for joined; the events replayed, or a reset event, come
// before it through Next.
func (s *Socket) JoinSince(channel, last string) error {
	s.t.Helper()

	s.send(envelope{Type: "join", Channel: channel, Last: last})
	r := s.reply("join "+channel, func(e envelope) bool {
		return e.Channel == channel && e.Ref == "" && (e.Type == "joined" || e.Type == "error")
	})

	return r
}

// Leave leaves channel. The server does not answer.
func (s *Socket) Leave(channel string) {
	s.t.Helper()

	s.send(envelope{Type: "leave", Channel: channel})
}

// Send sends an event named event with data on channel and waits for its
// ack. It returns the server's error for it as a *SocketError.
func (s *Socket) Send(channel, event, data string) error {
	s.t.Helper()

	s.ref++
	ref := strconv.Itoa(s.ref)
	s.send(envelope{Type: "send", Channel: channel, Event: event, Data: data, Ref: ref})

	return s.reply("send "+event, func(e envelope) bool { return e.Ref == ref })
}

// Next returns the next event or reset, waiting up to 5s for it. It ends
// the test when none comes or the connection ends.
func (s *Socket) Next() Event {
	s.t.Helper()

	var e Event
	s.until("an event", func() bool {
		if len(s.events) == 0 {
			return false
		}

		e, s.events = s.events[0], s.events[1:]

		return true
	})

	return e
}

// Closed waits up to 5s for the server to close and returns its close
// code, or 0 when the connection ended with no close frame.
func (s *Socket) Closed() int {
	s.t.Helper()

	code := 0
	s.wait("the close", func() bool {
		code = s.code
		return s.closed || s.ended
	})

	return code
}

// Close closes the connection, as a page that leaves, and waits for the
// handler to return. Data still queued is dropped.
func (s *Socket) Close() {
	s.mu.Lock()
	send := !s.closed && !s.ended && !s.sentClose
	s.sentClose = true
	s.mu.Unlock()
	if send {
		s.frame(0x8, binary.BigEndian.AppendUint16(nil, 1000))
	}

	select {
	case <-s.done:
	case <-time.After(wait):
	}

	s.once.Do(func() { close(s.stop) })
	_ = s.nc.Close()
	<-s.done
	<-s.read
	<-s.wrote
}

// reply waits for the reply match takes, and returns its error.
func (s *Socket) reply(what string, match func(envelope) bool) error {
	s.t.Helper()

	var got envelope
	s.until(what, func() bool {
		for i, e := range s.replies {
			if match(e) {
				got = e
				s.replies = append(s.replies[:i], s.replies[i+1:]...)
				return true
			}
		}

		return false
	})

	if got.Type == "error" {
		return &SocketError{Status: got.Status, Title: got.Title, Class: got.Class}
	}

	return nil
}

// until waits up to 5s for take, which runs under mu, to report true, and
// ends the test when the connection ends first.
func (s *Socket) until(what string, take func() bool) {
	s.t.Helper()

	ended := false
	s.wait(what, func() bool {
		if take() {
			return true
		}

		ended = s.ended

		return ended
	})

	if ended {
		s.t.Fatalf("webtest: %s: the connection ended before %s", s.req, what)
	}
}

// wait waits up to 5s for ok, which runs under mu, to report true.
func (s *Socket) wait(what string, ok func() bool) {
	s.t.Helper()

	late := time.After(wait)
	for {
		s.mu.Lock()
		done := ok()
		s.mu.Unlock()
		if done {
			return
		}

		select {
		case <-s.more:
		case <-late:
			s.t.Fatalf("webtest: %s: no %s in %v", s.req, what, wait)
		}
	}
}

// send sends e in a text frame.
func (s *Socket) send(e envelope) {
	b, _ := json.Marshal(e)
	s.frame(0x1, b)
}

// write sends the queued frames in order until Close or a write fails.
func (s *Socket) write() {
	defer close(s.wrote)

	for {
		select {
		case b := <-s.out:
			if _, err := s.nc.Write(b); err != nil {
				return
			}
		case <-s.stop:
			return
		}
	}
}

// frame queues a masked frame of op with payload p, as a client must (RFC
// 6455, 5.3). After Close it is dropped.
func (s *Socket) frame(op byte, p []byte) {
	var key [4]byte
	_, _ = rand.Read(key[:])
	b := []byte{0x80 | op}
	switch n := len(p); {
	case n < 126:
		b = append(b, 0x80|byte(n))
	case n <= 0xFFFF:
		b = binary.BigEndian.AppendUint16(append(b, 0x80|126), uint16(n))
	default:
		b = binary.BigEndian.AppendUint64(append(b, 0x80|127), uint64(n))
	}

	b = append(b, key[:]...)
	for i, c := range p {
		b = append(b, c^key[i&3])
	}

	select {
	case s.out <- b:
	case <-s.stop:
	}
}

// parse reads the server's frames until the connection ends: it queues
// events and replies, answers pings, and answers the server's close.
func (s *Socket) parse() {
	defer close(s.read)
	defer s.update(func() { s.ended = true })

	br := bufio.NewReader(s.nc)
	for {
		op, p, err := readFrame(br)
		if err != nil {
			return
		}

		switch op {
		case 0x9:
			s.frame(0xA, p)
		case 0x8:
			code := 1005
			if len(p) >= 2 {
				code = int(binary.BigEndian.Uint16(p))
			}

			s.mu.Lock()
			echo := !s.sentClose
			s.sentClose = true
			s.mu.Unlock()
			if echo {
				s.frame(0x8, p[:min(len(p), 2)])
			}

			s.update(func() { s.code, s.closed = code, true })
		case 0x1:
			var e envelope
			if json.Unmarshal(p, &e) != nil {
				continue
			}

			s.update(func() {
				switch e.Type {
				case "event":
					s.events = append(s.events, Event{ID: e.ID, Channel: e.Channel, Name: e.Event, Data: e.Data, t: s.t})
				case "reset":
					s.events = append(s.events, Event{Channel: e.Channel, Name: "reset", t: s.t})
				default:
					s.replies = append(s.replies, e)
				}
			})
		}
	}
}

// update runs f under mu and signals the waits.
func (s *Socket) update(f func()) {
	s.mu.Lock()
	f()
	s.mu.Unlock()

	select {
	case s.more <- struct{}{}:
	default:
	}
}

// readFrame reads one server frame, unmasked, of up to 16 MiB.
func readFrame(br *bufio.Reader) (byte, []byte, error) {
	var h [8]byte
	if _, err := io.ReadFull(br, h[:2]); err != nil {
		return 0, nil, err
	}

	op, n := h[0]&0x0F, uint64(h[1]&0x7F)
	switch n {
	case 126:
		if _, err := io.ReadFull(br, h[:2]); err != nil {
			return 0, nil, err
		}

		n = uint64(binary.BigEndian.Uint16(h[:2]))
	case 127:
		if _, err := io.ReadFull(br, h[:]); err != nil {
			return 0, nil, err
		}

		n = binary.BigEndian.Uint64(h[:])
	}

	if n > 16<<20 {
		return 0, nil, fmt.Errorf("webtest: a frame of %d bytes", n)
	}

	p := make([]byte, n)
	_, err := io.ReadFull(br, p)

	return op, p, err
}

// socketWriter is the ResponseWriter of a Socket's upgrade: it keeps the
// status and any body, and hands over the server's end on Hijack.
type socketWriter struct {
	header http.Header
	nc     net.Conn
	body   bytes.Buffer
	// status is the status written; started is closed once it is.
	status   int
	once     sync.Once
	started  chan struct{}
	hijacked bool
}

// Header returns the response header.
func (w *socketWriter) Header() http.Header { return w.header }

// WriteHeader starts the answer with status.
func (w *socketWriter) WriteHeader(status int) { w.start(status) }

// Write starts the answer with 200 when it has not started, and keeps b.
func (w *socketWriter) Write(b []byte) (int, error) {
	w.start(http.StatusOK)

	return w.body.Write(b)
}

// Hijack hands over the server's end of the connection.
func (w *socketWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	w.hijacked = true

	return w.nc, bufio.NewReadWriter(bufio.NewReader(w.nc), bufio.NewWriter(w.nc)), nil
}

// start sets the status, the first time, and says the answer started.
func (w *socketWriter) start(status int) {
	w.once.Do(func() {
		w.status = status
		close(w.started)
	})
}
