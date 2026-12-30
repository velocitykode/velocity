package httpclient

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// TestRedactUnparsable checks that a *url.Error whose URL does not parse
// loses the URL.
func TestRedactUnparsable(t *testing.T) {
	err := redact(t.Context(), &url.Error{Op: "Get", URL: "http://[::1/?token=s3cr3t", Err: errors.New("boom")}, nil)
	if err.Error() != `Get "": httpclient: bad response` {
		t.Errorf("redact = %q", err)
	}

	// An error that is not a *url.Error has no URL to cut.
	plain := errors.New("plain")
	if redact(t.Context(), plain, &url.URL{}) != plain {
		t.Error("redact changed a plain error")
	}
}

// TestPipeListener checks that the listener hands out its connection once,
// then ends when either end of the pipe closes, and reports its address.
func TestPipeListener(t *testing.T) {
	for _, end := range []string{"server", "client"} {
		client, server := net.Pipe()
		done := make(chan struct{})
		closed := sync.OnceFunc(func() { close(done) })
		ends := map[string]net.Conn{"server": &pipeConn{Conn: server, closed: closed}, "client": &pipeConn{Conn: client, closed: closed}}
		l := &pipeListener{conn: ends["server"], done: done, addr: server.LocalAddr()}
		if l.Addr().String() != "pipe" || l.Close() != nil {
			t.Errorf("Addr = %v", l.Addr())
		}

		if c, err := l.Accept(); err != nil || c != ends["server"] {
			t.Fatalf("Accept = %v, %v", c, err)
		}

		ends[end].Close()
		ends[end].Close()
		if _, err := l.Accept(); !errors.Is(err, net.ErrClosed) {
			t.Errorf("%s closed: second Accept = %v", end, err)
		}
	}
}

// TestOpName checks the Op net/http would write for a method.
func TestOpName(t *testing.T) {
	for method, want := range map[string]string{"": "Get", "GET": "Get", "PUT": "Put", "DELETE": "Delete"} {
		if got := opName(method); got != want {
			t.Errorf("opName(%q) = %q, want %q", method, got, want)
		}
	}
}

// TestNoProxy checks that neither client has a proxy, which TestNoEnvProxy
// alone cannot show because net/http reads the proxy environment once per
// process, that both cap response headers, and that only the stream
// transport drops the header timeout.
func TestNoProxy(t *testing.T) {
	c, err := New(DefaultConfig(), nil, nil)
	if err != nil {
		t.Fatal(err)
	}

	m, err := NewTest(DefaultConfig(), nil, nil, http.NotFoundHandler())
	if err != nil {
		t.Fatal(err)
	}

	for _, client := range []*Client{c, m} {
		tr, st := client.hc.Transport.(transport).t, client.streams.Transport.(transport).t
		for _, t2 := range []*http.Transport{tr, st} {
			if t2.Proxy != nil || t2.MaxResponseHeaderBytes != maxHeaderBytes {
				t.Errorf("transport proxy set %v, header cap %d", t2.Proxy != nil, t2.MaxResponseHeaderBytes)
			}
		}

		if tr.ResponseHeaderTimeout != DefaultConfig().HeaderTimeout || st.ResponseHeaderTimeout != 0 {
			t.Errorf("header timeouts %v and %v; want %v and 0", tr.ResponseHeaderTimeout, st.ResponseHeaderTimeout, DefaultConfig().HeaderTimeout)
		}
	}
}

// TestReached checks that a call with no response and no URL error names
// the host it asked for.
func TestReached(t *testing.T) {
	req, _ := http.NewRequest(http.MethodGet, "https://api.test/services/T/B/SECRET", nil)
	for _, err := range []error{nil, errors.New("plain"), &url.Error{Op: "Get", URL: "", Err: errors.New("x")}} {
		if got := reached(req, nil, err); got != req.URL {
			t.Errorf("reached(%v) = %q", err, got)
		}
	}
}

// TestHeaderClockRace checks that headers which come just as a Stream
// attempt's header clock runs out fail the attempt with ErrIdle at the hop
// that answered, and their body is closed.
func TestHeaderClockRace(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, err := NewTest(DefaultConfig(), nil, nil, http.NotFoundHandler())
		if err != nil {
			t.Fatal(err)
		}

		// The transport answers only once the clock has cancelled the attempt.
		body := &closeCount{}
		c.streams.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
			httptrace.ContextClientTrace(req.Context()).WroteRequest(httptrace.WroteRequestInfo{})
			<-req.Context().Done()
			return &http.Response{StatusCode: 200, Body: body, Request: req}, nil
		})

		req, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, "https://api.test/v1/x", nil)
		_, err = c.Do(req, Stream(time.Second, time.Minute))
		if ue, ok := errors.AsType[*url.Error](err); !ok || ue.URL != "https://api.test" || !errors.Is(err, ErrIdle) || body.n != 1 {
			t.Errorf("Do = %v, body closed %d times; want ErrIdle at https://api.test, closed once", err, body.n)
		}
	})
}

// TestHeaderClockLateWrite checks that a request written after its attempt
// is over, as when the server answers before the body is sent, does not
// start the clock again and cancel the response.
func TestHeaderClockLateWrite(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, h := withClock(t.Context(), time.Second)
		h.end()
		httptrace.ContextClientTrace(ctx).WroteRequest(httptrace.WroteRequestInfo{})
		time.Sleep(2 * time.Second)
		if ctx.Err() != nil {
			t.Errorf("the attempt ended: %v", ctx.Err())
		}
	})
}

// roundTrip is a RoundTripper from a func.
type roundTrip func(*http.Request) (*http.Response, error)

// RoundTrip calls f.
func (f roundTrip) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

// closeCount is a body that counts its Close calls.
type closeCount struct{ n int }

// Read reports the end of the body.
func (b *closeCount) Read([]byte) (int, error) { return 0, io.EOF }

// Close counts the call.
func (b *closeCount) Close() error {
	b.n++
	return nil
}

// TestTransportLimits checks the connection limits New sets: 256 KiB of
// response headers, 64 connections and 16 idle ones per host, and TLS 1.2 at
// least, on the stream transport too.
func TestTransportLimits(t *testing.T) {
	c, err := New(DefaultConfig(), nil, nil)
	if err != nil {
		t.Fatal(err)
	}

	for _, hc := range []*http.Client{c.hc, c.streams} {
		tr := hc.Transport.(transport).t
		if tr.MaxResponseHeaderBytes != 256<<10 || tr.MaxConnsPerHost != 64 || tr.MaxIdleConnsPerHost != 16 || tr.TLSClientConfig.MinVersion != tls.VersionTLS12 {
			t.Errorf("transport = %d header bytes, %d conns, %d idle, TLS %x", tr.MaxResponseHeaderBytes, tr.MaxConnsPerHost, tr.MaxIdleConnsPerHost, tr.TLSClientConfig.MinVersion)
		}
	}
}

// TestDialingLate checks that a connection that opens after its upgrade
// failed is closed at once.
func TestDialingLate(t *testing.T) {
	client, server := net.Pipe()
	defer server.Close()

	d := &dialing{}
	dial := d.via(t.Context(), func(context.Context, string, string) (net.Conn, error) { return client, nil })
	d.close()
	if nc, err := dial(t.Context(), "tcp", ""); nc != nil || !errors.Is(err, net.ErrClosed) {
		t.Errorf("dial = %v, %v", nc, err)
	}

	if _, err := server.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
		t.Errorf("the other end reads %v", err)
	}
}
