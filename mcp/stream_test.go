package mcp

import (
	"bufio"
	"context"
	"encoding/json/jsontext"
	"errors"
	"io"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

// streamRun is one serveStream running on a pipe.
type streamRun struct {
	t    *testing.T
	in   *io.PipeWriter
	out  *lines
	done chan error
}

// runStream serves d on a pipe until the test closes it or ctx ends.
func runStream(t *testing.T, ctx context.Context, d *dispatcher, wrap func(context.Context, message, func(context.Context) (message, bool)) (message, bool)) *streamRun {
	t.Helper()
	pr, pw := io.Pipe()
	s := &streamRun{t: t, in: pw, out: &lines{}, done: make(chan error, 1)}
	go func() { s.done <- d.serveStream(ctx, stream{in: pr, out: s.out, wrap: wrap}) }()

	return s
}

// send writes lines to the stream and waits for what they start to settle.
func (s *streamRun) send(ls ...string) {
	s.t.Helper()
	for _, l := range ls {
		if _, err := io.WriteString(s.in, l+"\n"); err != nil {
			s.t.Fatal(err)
		}
	}

	synctest.Wait()
}

// end closes the input and returns serveStream's error.
func (s *streamRun) end() error {
	s.in.Close()

	return <-s.done
}

// call is a modern request line.
func callLine(id, method, extra string) string {
	p := `{` + modernMeta(`{}`)
	if extra != "" {
		p += "," + extra
	}

	return `{"jsonrpc":"2.0","id":` + id + `,"method":"` + method + `","params":` + p + `}}`
}

// cancelLine is a notifications/cancelled line for id.
func cancelLine(id string) string {
	return `{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":` + id + `}}`
}

// gates are handlers that block until released or cancelled, and report
// how their ctx ended.
type gates struct {
	release chan struct{}
	causes  chan error
}

func newGates() *gates { return &gates{release: make(chan struct{}), causes: make(chan error, 16)} }

// block waits for release, or for ctx and reports its cause.
func (g *gates) block(ctx context.Context, _ jsontext.Value) (any, error) {
	select {
	case <-g.release:
		return map[string]string{"released": "yes"}, nil
	case <-ctx.Done():
		g.causes <- context.Cause(ctx)

		return nil, ctx.Err()
	}
}

func TestStreamOrder(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := newGates()
		d, _ := newTest(t, map[string]route{"slow": {run: g.block}, "fast": {run: fixed(struct{}{})}})
		s := runStream(t, t.Context(), d, nil)

		// The fast reply goes first; the slow one when released.
		s.send(callLine("1", "slow", ""), callLine("2", "fast", ""))
		if got := s.out.list(); len(got) != 1 || !strings.Contains(got[0], `"id":2`) {
			t.Fatalf("lines = %v", got)
		}

		close(g.release)
		synctest.Wait()
		if got := s.out.list(); len(got) != 2 || !strings.Contains(got[1], `"id":1,"result":{"resultType":"complete"`) {
			t.Fatalf("lines = %v", got)
		}

		if err := s.end(); err != nil {
			t.Fatal(err)
		}
	})
}

func TestStreamCancel(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := newGates()
		d, _ := newTest(t, map[string]route{"block": {run: g.block}, "subscriptions/listen": {run: g.block, listen: true}})
		d.cfg.MaxInFlight, d.cfg.MaxListens = 1, 1
		s := runStream(t, t.Context(), d, nil)

		// A cancel ends the request, which gets no reply; bad or unknown
		// cancels are ignored.
		s.send(callLine(`"a"`, "block", ""), `{"jsonrpc":"2.0","method":"notifications/cancelled"}`, cancelLine(`"zz"`), cancelLine(`"\u0061"`))
		if cause := <-g.causes; !errors.Is(cause, errCancelled) {
			t.Fatalf("cause = %v", cause)
		}

		synctest.Wait()
		if got := s.out.list(); len(got) != 0 {
			t.Fatalf("a cancelled request replied: %v", got)
		}

		// Past MaxInFlight a request is refused at once, a duplicate id
		// too, and a cancel still lands.
		s.send(callLine("2", "block", ""), callLine("3", "block", ""), callLine("2", "subscriptions/listen", ""))
		got := s.out.list()
		if len(got) != 2 || !strings.Contains(got[0], `"id":3,"error":{"code":-32603,"message":"too many requests in flight"}`) || !strings.Contains(got[1], `"id":2,"error":{"code":-32600,"message":"duplicate request id"}`) {
			t.Fatalf("lines = %v", got)
		}

		// Listens have their own bound.
		s.send(callLine("4", "subscriptions/listen", ""), callLine("5", "subscriptions/listen", ""))
		if got := s.out.list(); len(got) != 3 || !strings.Contains(got[2], `"id":5,"error":{"code":-32603,"message":"too many listens"}`) {
			t.Fatalf("lines = %v", got)
		}

		s.send(cancelLine("2"), cancelLine("4"))
		for range 2 {
			if cause := <-g.causes; !errors.Is(cause, errCancelled) {
				t.Fatalf("cause = %v", cause)
			}
		}

		// The slot is free again.
		s.send(callLine("6", "block", ""))
		close(g.release)
		synctest.Wait()
		if got := s.out.list(); len(got) != 4 || !strings.Contains(got[3], `"id":6,"result"`) {
			t.Fatalf("lines = %v", got)
		}

		if err := s.end(); err != nil {
			t.Fatal(err)
		}
	})
}

func TestStreamEnd(t *testing.T) {
	// Requests finishing within Grace after the end of the input reply.
	synctest.Test(t, func(t *testing.T) {
		g := newGates()
		d, _ := newTest(t, map[string]route{"block": {run: g.block}})
		s := runStream(t, t.Context(), d, nil)
		s.send(callLine("1", "block", ""))
		s.in.Close()
		synctest.Wait()
		select {
		case <-s.done:
			t.Fatal("serveStream ended before its request")
		default:
		}

		time.Sleep(d.cfg.Grace / 2)
		close(g.release)
		if err := <-s.done; err != nil || len(s.out.list()) != 1 {
			t.Fatalf("serveStream = %v, lines %v", err, s.out.list())
		}
	})

	// Past Grace they are cancelled, and still reply.
	synctest.Test(t, func(t *testing.T) {
		g := newGates()
		d, _ := newTest(t, map[string]route{"block": {run: g.block}})
		s := runStream(t, t.Context(), d, nil)
		s.send(callLine("1", "block", ""))
		start := time.Now()
		if err := s.end(); err != nil || time.Since(start) != d.cfg.Grace {
			t.Fatalf("serveStream = %v after %v", err, time.Since(start))
		}

		if cause := <-g.causes; !errors.Is(cause, errShutdown) {
			t.Fatalf("cause = %v", cause)
		}

		if got := s.out.list(); len(got) != 1 || !strings.Contains(got[0], "request canceled") {
			t.Fatalf("lines = %v", got)
		}
	})

	// On shutdown a listen gets notifications/cancelled, and no reply.
	synctest.Test(t, func(t *testing.T) {
		listen := func(ctx context.Context, _ jsontext.Value) (any, error) {
			<-ctx.Done()

			return nil, endRequest(ctx, context.Cause(ctx).Error())
		}

		d, _ := newTest(t, map[string]route{"subscriptions/listen": {run: listen, listen: true}})
		s := runStream(t, t.Context(), d, nil)
		s.send(callLine("1", "subscriptions/listen", ""))
		if err := s.end(); err != nil {
			t.Fatal(err)
		}

		if got := s.out.list(); len(got) != 1 || got[0] != `{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":1,"reason":"mcp: server shutting down"}}` {
			t.Fatalf("lines = %v", got)
		}
	})

	// On shutdown they are cancelled at once.
	synctest.Test(t, func(t *testing.T) {
		g := newGates()
		d, _ := newTest(t, map[string]route{"block": {run: g.block}})
		ctx, cancel := context.WithCancel(t.Context())
		s := runStream(t, ctx, d, nil)
		s.send(callLine("1", "block", ""))
		cancel()
		if err := <-s.done; err != nil {
			t.Fatal(err)
		}

		if cause := <-g.causes; !errors.Is(cause, context.Canceled) {
			t.Fatalf("cause = %v", cause)
		}
	})
}

func TestStreamLines(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d, _ := newTest(t, map[string]route{"echo": {run: fixed(struct{}{})}})
		d.cfg.MaxMessage = 5000
		s := runStream(t, t.Context(), d, nil)

		// A blank line, a notification and a bad notification get nothing;
		// bad JSON gets a parse error; a line longer than bufio's buffer
		// but within MaxMessage is served; a longer one is refused whole.
		long := callLine("2", "echo", `"pad":"`+strings.Repeat("a", 4500)+`"`)
		tooLong := callLine("3", "echo", `"pad":"`+strings.Repeat("a", 10000)+`"`)
		s.send("", "  ", `{"jsonrpc":"2.0","method":"notifications/initialized"}`, `{"jsonrpc":"2.0","method":"x","params":[]}`, `{"jsonrpc":"2.0","method":"`+strings.Repeat("m", 200)+`"}`, `{bad`, long, tooLong, callLine("4", "echo", ""))
		got := s.out.list()
		want := []string{`{"jsonrpc":"2.0","id":null,"error":{"code":-32700,"message":"parse error"}}`, `"id":2,"result"`, `{"jsonrpc":"2.0","id":null,"error":{"code":-32600,"message":"message too long"}}`, `"id":4,"result"`}
		if len(got) != len(want) {
			t.Fatalf("lines = %v", got)
		}

		// Replies come as requests end, so look for each in any order.
		all := strings.Join(got, "\n")
		for _, w := range want {
			if !strings.Contains(all, w) {
				t.Fatalf("lines = %s, want %s", all, w)
			}
		}

		if err := s.end(); err != nil {
			t.Fatal(err)
		}
	})
}

// failWriter fails every write.
type failWriter struct{}

func (failWriter) Write([]byte) (int, error) { return 0, errors.New("stdout closed") }

// failReader returns its error.
type failReader struct{ err error }

func (r failReader) Read([]byte) (int, error) { return 0, r.err }

func TestStreamIO(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d, _ := newTest(t, map[string]route{"echo": {run: fixed(struct{}{})}})

		// An input that cannot close, whose last line has no line end.
		out := &lines{}
		in := strings.NewReader(callLine("1", "echo", "") + "\n" + callLine("2", "echo", ""))
		if err := d.serveStream(t.Context(), stream{in: in, out: out}); err != nil || len(out.list()) != 2 {
			t.Fatalf("serveStream = %v, lines %v", err, out.list())
		}

		// A failed write ends the stream with its error; later writes fail
		// the same way.
		in = strings.NewReader(callLine("1", "echo", "") + "\n" + callLine("2", "echo", "") + "\n")
		if err := d.serveStream(t.Context(), stream{in: in, out: failWriter{}}); err == nil || err.Error() != "stdout closed" {
			t.Fatalf("serveStream = %v", err)
		}

		// A read that fails on its own is the error.
		disk := errors.New("disk")
		r := io.MultiReader(strings.NewReader("partial"), failReader{disk})
		if err := d.serveStream(t.Context(), stream{in: r, out: &lines{}}); !errors.Is(err, disk) {
			t.Fatalf("serveStream = %v", err)
		}
	})
}

func TestReadLine(t *testing.T) {
	r := bufio.NewReaderSize(strings.NewReader(strings.Repeat("a", 40)+"\n"+strings.Repeat("b", 10)+"\nc"), 16)
	for _, want := range []string{strings.Repeat("a", 40) + "\n", strings.Repeat("b", 10) + "\n", "c"} {
		if got, err := readLine(r, 40); err != nil || string(got) != want {
			t.Fatalf("readLine = %q %v, want %q", got, err, want)
		}
	}

	if _, err := readLine(r, 40); !errors.Is(err, io.EOF) {
		t.Fatalf("readLine at the end = %v", err)
	}

	// A line over max is skipped whole.
	r = bufio.NewReaderSize(strings.NewReader(strings.Repeat("a", 50)+"\nok\n"), 16)
	if _, err := readLine(r, 40); !errors.Is(err, errTooLong) {
		t.Fatalf("readLine = %v", err)
	}

	if got, _ := readLine(r, 40); string(got) != "ok\n" {
		t.Fatalf("next line = %q", got)
	}
}

func TestStreamWrap(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d, logs := newTest(t, map[string]route{"who": {run: func(ctx context.Context, _ jsontext.Value) (any, error) {
			return map[string]any{"who": ctx.Value(ctxKey{})}, nil
		}}})

		// wrap runs serve in its own ctx, answers for it, or panics.
		wrap := func(ctx context.Context, m message, serve func(context.Context) (message, bool)) (message, bool) {
			switch string(m.ID) {
			case "1":
				return serve(context.WithValue(ctx, ctxKey{}, "u1"))
			case "2":
				return errReply(m.ID, &Error{Code: -32603, Message: "unauthenticated"}), true
			}

			panic("wrap broke")
		}

		s := runStream(t, t.Context(), d, wrap)
		s.send(callLine("1", "who", ""), callLine("2", "who", ""), callLine("3", "who", ""))
		got := strings.Join(s.out.list(), "\n")
		for _, w := range []string{`"who":"u1"`, `"id":2,"error":{"code":-32603,"message":"unauthenticated"}`, `"id":3,"error":{"code":-32603,"message":"internal error"}`} {
			if !strings.Contains(got, w) {
				t.Fatalf("lines = %s, want %s", got, w)
			}
		}

		if !strings.Contains(logs.String(), "wrap broke") {
			t.Fatalf("log = %s", logs.String())
		}

		if err := s.end(); err != nil {
			t.Fatal(err)
		}
	})
}

func TestStreamLegacy(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d, _ := newTest(t, map[string]route{"tools/list": {run: func(ctx context.Context, _ jsontext.Value) (any, error) {
			req, _ := RequestOf(ctx)

			return map[string]any{"legacy": req.Legacy, "version": req.Version}, nil
		}}})
		s := runStream(t, t.Context(), d, nil)
		list := `{"jsonrpc":"2.0","id":9,"method":"tools/list"}`

		// Before initialize a request without _meta is refused; after it,
		// it is served in the agreed legacy version.
		s.send(list)
		s.send(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{}}}`)
		s.send(`{"jsonrpc":"2.0","method":"notifications/initialized"}`, list)
		got := s.out.list()
		if len(got) != 3 || !strings.Contains(got[0], "-32602") || !strings.Contains(got[2], `"legacy":true,"version":"2025-06-18"`) {
			t.Fatalf("lines = %v", got)
		}

		if err := s.end(); err != nil {
			t.Fatal(err)
		}
	})
}

func TestStreamProgress(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d, _ := newTest(t, map[string]route{"tools/call": {run: func(ctx context.Context, _ jsontext.Value) (any, error) {
			return struct{}{}, Progress(ctx, 1, 0, "")
		}}})
		s := runStream(t, t.Context(), d, nil)
		s.send(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientCapabilities":{},"progressToken":"t"}}}`)
		got := s.out.list()
		if len(got) != 2 || !strings.Contains(got[0], `"method":"notifications/progress"`) || !strings.Contains(got[1], `"id":1,"result"`) {
			t.Fatalf("lines = %v", got)
		}

		if err := s.end(); err != nil {
			t.Fatal(err)
		}

		if (&inputNeeded{}).Error() != "mcp: input required" {
			t.Fatal("inputNeeded text")
		}
	})
}
