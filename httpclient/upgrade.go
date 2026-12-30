package httpclient

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"sync"
	"time"

	"go.vel.build/velocity/internal/probe"
	"go.vel.build/velocity/internal/upgradehook"
)

// init gives package websocket its way in.
func init() {
	upgradehook.Upgrade = func(client any, req *http.Request, check func(*http.Response) error) (net.Conn, net.Conn, error) {
		return client.(*Client).upgrade(req, check)
	}
}

// upgrade sends req once and returns the connection of a 101 answer check
// takes, as upgradehook.Upgrade says. Any other status is a *StatusError.
// The span, the log line and Called cover the start, up to the answer.
func (c *Client) upgrade(req *http.Request, check func(*http.Response) error) (conn, raw net.Conn, err error) {
	// Let the Call listeners stop it.
	if err := checkCall(req); err != nil {
		return nil, nil, err
	}

	// Send it inside its span.
	start := time.Now()
	op := probe.Start(req.Context(), probe.HTTP, req.Method, req.URL.Host, nil)
	d := &dialing{}
	resp, err := c.open(req, d, check, op)
	c.report(req, resp, 1, time.Since(start), op, err)

	// Close what did not become a connection, and read nothing of it.
	refused := resp != nil && resp.StatusCode != http.StatusSwitchingProtocols
	if err != nil || refused {
		d.close()
		if resp != nil {
			resp.Body.Close()
		}
	}

	switch {
	case err != nil:
		return nil, nil, err
	case refused:
		return nil, nil, &StatusError{Status: resp.StatusCode, Method: req.Method, URL: clean(req.URL)}
	}

	return &switched{Conn: d.conn, r: resp.Body}, d.raw, nil
}

// open sends req within Timeout, on a connection of its own that d keeps,
// and returns the answer; the error of a 101 that check refuses comes with
// it. It calls the transport itself, so it follows no redirect, and the
// transport resends nothing on a connection it did not use before.
func (c *Client) open(req *http.Request, d *dialing, check func(*http.Response) error, op probe.Op) (*http.Response, error) {
	// Bound the start; once the answer is here, the end of ctx does nothing.
	ctx, cancel := context.WithTimeout(req.Context(), c.cfg.Timeout)
	defer cancel()

	// Copy the client's transport: HTTP/1.1 alone, dialing through d.
	t := c.hc.Transport.(transport).t.Clone()
	t.Protocols = &http.Protocols{}
	t.Protocols.SetHTTP1(true)
	t.DisableKeepAlives, t.DisableCompression = true, true
	t.DialContext = d.via(ctx, t.DialContext)
	if t.DialTLSContext != nil {
		t.DialTLSContext = d.via(ctx, t.DialTLSContext)
	}

	// Add the headers any call gets, and the URL's user as basic auth.
	r := req.Clone(httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		GotConn: func(i httptrace.GotConnInfo) { d.conn = i.Conn },
	}))
	c.headers(req, op).set(r)
	if u := r.URL.User; u != nil && !hasHeader(r.Header, "Authorization") {
		pass, _ := u.Password()
		r.SetBasicAuth(u.Username(), pass)
	}

	// Send the request in one write. A server can answer before it read all
	// of it, and the connection's own lock then keeps the first frame behind
	// that write.
	var size counter
	_ = r.WithContext(context.Background()).Write(&size)
	t.WriteBufferSize = int(size) + 1<<10

	// Send it, and check a 101.
	resp, err := t.RoundTrip(r)
	switch {
	case err != nil:
		return nil, redact(ctx, &url.Error{Op: opName(req.Method), URL: clean(req.URL), Err: err}, nil)
	case resp.StatusCode == http.StatusSwitchingProtocols:
		err = check(resp)
	}

	if err != nil {
		err = &url.Error{Op: opName(req.Method), URL: clean(req.URL), Err: err}
	}

	return resp, err
}

// counter counts the bytes written to it.
type counter int

// Write counts p.
func (c *counter) Write(p []byte) (int, error) {
	*c += counter(len(p))
	return len(p), nil
}

// dialing is the connection of one upgrade.
type dialing struct {
	// conn is the connection the request went out on, a *tls.Conn for
	// https, set before the transport returns.
	conn net.Conn
	// mu guards raw, the connection dialed, and closed, which says close ran.
	mu     sync.Mutex
	raw    net.Conn
	closed bool
}

// via returns dial run with ctx, since the transport's own context outlives
// a request that ended, and keeps the connection it makes.
func (d *dialing) via(ctx context.Context, dial func(context.Context, string, string) (net.Conn, error)) func(context.Context, string, string) (net.Conn, error) {
	return func(_ context.Context, network, addr string) (net.Conn, error) {
		nc, err := dial(ctx, network, addr)
		if err != nil {
			return nil, err
		}

		d.mu.Lock()
		defer d.mu.Unlock()

		// The upgrade failed as the connection opened: nobody wants it.
		if d.closed {
			nc.Close()
			return nil, net.ErrClosed
		}

		d.raw = nc

		return nc, nil
	}
}

// close closes the connection dialed, a TLS handshake on it too, and any
// that still opens.
func (d *dialing) close() {
	d.mu.Lock()
	defer d.mu.Unlock()

	d.closed = true
	if d.raw != nil {
		d.raw.Close()
	}
}

// switched is a connection after its 101 answer.
type switched struct {
	net.Conn
	// r reads first what came right behind the answer, then Conn.
	r io.Reader
}

// Read reads the bytes after the answer.
func (s *switched) Read(p []byte) (int, error) { return s.r.Read(p) }
