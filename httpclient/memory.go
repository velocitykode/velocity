package httpclient

import (
	"context"
	"errors"
	"io"
	stdlog "log"
	"net"
	"net/http"
	"sync"

	"go.vel.build/velocity/log"
)

// NewTest returns a Client like New that hands every request to h in
// memory, with cfg's limits, for tests. Nothing is dialed, so the dial guard,
// Allow, DialTimeout and TLSTimeout do not apply. websocket.Dial reaches h
// through it too.
func NewTest(cfg Config, logger *log.Logger, requestID func(ctx context.Context) string, h http.Handler) (*Client, error) {
	if h == nil {
		return nil, errors.New("httpclient: Handler is nil")
	}

	if err := check(cfg); err != nil {
		return nil, err
	}

	// Serve each connection from an in-memory pipe, plain even for https.
	// Closing either end ends the server's Serve.
	srv := &http.Server{Handler: h, ErrorLog: stdlog.New(io.Discard, "", 0)}
	dial := func(context.Context, string, string) (net.Conn, error) {
		client, server := net.Pipe()
		done := make(chan struct{})
		closed := sync.OnceFunc(func() { close(done) })
		go srv.Serve(&pipeListener{conn: &pipeConn{Conn: server, closed: closed}, done: done, addr: server.LocalAddr()})

		return &pipeConn{Conn: client, closed: closed}, nil
	}

	// One connection per call, so each server goroutine ends with its call.
	t := &http.Transport{
		DialContext:            dial,
		DialTLSContext:         dial,
		DisableKeepAlives:      true,
		ResponseHeaderTimeout:  cfg.HeaderTimeout,
		MaxResponseHeaderBytes: maxHeaderBytes,
	}

	return newClient(cfg, &Client{logger: logger, requestID: requestID}, t), nil
}

// pipeListener hands out one connection, then waits for the pipe to close.
type pipeListener struct {
	// conn is the connection Accept returns first; nil once taken.
	conn net.Conn
	// done is closed when either end of the pipe closes.
	done chan struct{}
	// addr is the pipe's address.
	addr net.Addr
}

// Accept returns the connection, then fails with net.ErrClosed once the
// pipe closes, so Serve returns.
func (l *pipeListener) Accept() (net.Conn, error) {
	if c := l.conn; c != nil {
		l.conn = nil

		return c, nil
	}

	<-l.done

	return nil, net.ErrClosed
}

// Close does nothing: the pipe ends the listener.
func (l *pipeListener) Close() error { return nil }

// Addr returns the pipe's address.
func (l *pipeListener) Addr() net.Addr { return l.addr }

// pipeConn is one end of a pipe; Close tells the listener.
type pipeConn struct {
	net.Conn
	// closed tells the listener, once.
	closed func()
}

// Close closes the connection and tells the listener.
func (c *pipeConn) Close() error {
	c.closed()

	return c.Conn.Close()
}
