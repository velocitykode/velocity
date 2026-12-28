package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"io"
	"sync"
	"time"
)

// The causes a stream request ends by, other than its own end.
var (
	// errShutdown ends requests when the server stops, or once Grace after
	// the input ended has passed.
	errShutdown = errors.New("mcp: server shutting down")
	// errCancelled ends a request the client cancelled; it gets no reply.
	errCancelled = errors.New("mcp: cancelled by the client")
	// errTooLong is a line over MaxMessage.
	errTooLong = errors.New("mcp: message too long")
)

// stream is a byte stream of one JSON-RPC message per line, such as stdio.
type stream struct {
	// in is read until it ends; when it is an io.Closer it is closed once
	// the stream's ctx ends, so a blocked read returns.
	in io.Reader
	// out takes the lines written.
	out io.Writer
	// wrap runs one request's serve, such as through the app's middleware,
	// and returns the reply to write, and false for none. nil calls serve
	// as it is.
	wrap func(ctx context.Context, m message, serve func(ctx context.Context) (message, bool)) (message, bool)
}

// engine is the state of one stream being served.
type engine struct {
	d *dispatcher
	s stream
	// stop ends the stream's ctx with a cause.
	stop context.CancelCauseFunc
	// wg waits for the requests.
	wg sync.WaitGroup

	// mu guards the fields below.
	mu sync.Mutex
	// running are the requests in flight, by idKey.
	running map[string]*call
	// inFlight counts requests, and listens counts listens, in running.
	inFlight, listens int
	// hint is the version a legacy initialize on the stream agreed.
	hint era

	// wmu guards writes and werr, the first write error.
	wmu  sync.Mutex
	werr error
}

// call is one request in flight on a stream.
type call struct {
	// cancel ends its ctx.
	cancel context.CancelCauseFunc
	// cancelled is true once the client cancelled it; guarded by engine.mu.
	cancelled bool
}

// serveStream serves s until its input ends or ctx is done. The reader
// never waits for a request, so a notifications/cancelled always lands; a
// request past MaxInFlight, or a listen past MaxListens, is refused at once
// with -32603. Once the input ends running requests get Grace, then are
// cancelled; on ctx done they are cancelled at once. It waits for them all
// and returns the first write error, or a read error other than the end.
func (d *dispatcher) serveStream(ctx context.Context, s stream) error {
	// The stream's ctx ends on shutdown, a failed write, or Grace after the
	// end of the input; closing the input unblocks a read.
	parent := ctx
	ctx, stop := context.WithCancelCause(ctx)
	defer stop(nil)

	if c, ok := s.in.(io.Closer); ok {
		defer context.AfterFunc(ctx, func() { c.Close() })()
	}

	// Read lines until the input ends.
	e := &engine{d: d, s: s, stop: stop, running: map[string]*call{}}
	r := bufio.NewReader(s.in)
	var err error
	for {
		var line []byte
		if line, err = readLine(r, d.cfg.MaxMessage); errors.Is(err, errTooLong) {
			e.write(encode(errReply(nil, refused("message too long"))))

			continue
		}

		if err != nil {
			break
		}

		e.handle(ctx, line)
	}

	// After the end of the input, running requests get Grace.
	if errors.Is(err, io.EOF) && ctx.Err() == nil {
		t := time.AfterFunc(d.cfg.Grace, func() { stop(errShutdown) })
		e.wg.Wait()
		t.Stop()
	} else {
		stop(errShutdown)
		e.wg.Wait()
	}

	// Report a failed write, or a read that failed on its own.
	e.wmu.Lock()
	defer e.wmu.Unlock()
	switch {
	case e.werr != nil:
		return e.werr
	case errors.Is(err, io.EOF) || parent.Err() != nil:
		return nil
	}

	return err
}

// readLine returns the next line of r, at most max bytes without its line
// end; a longer one is skipped whole and is errTooLong. The last line may
// lack a line end.
func readLine(r *bufio.Reader, max int) ([]byte, error) {
	var line []byte
	for {
		chunk, err := r.ReadSlice('\n')
		if len(line)+len(bytes.TrimSuffix(chunk, []byte("\n"))) > max {
			// Skip to the line's end.
			for errors.Is(err, bufio.ErrBufferFull) {
				_, err = r.ReadSlice('\n')
			}

			return nil, errTooLong
		}

		line = append(line, chunk...)
		switch {
		case errors.Is(err, bufio.ErrBufferFull):
			continue
		case errors.Is(err, io.EOF) && len(line) > 0:
			return line, nil
		}

		return line, err
	}
}

// handle serves one line: a cancel at once, a request on its own
// goroutine.
func (e *engine) handle(ctx context.Context, line []byte) {
	// Skip blank lines; answer what does not decode, unless a notification.
	line = bytes.TrimSpace(line)
	if len(line) == 0 {
		return
	}

	m, bad := decode(line)
	if bad != nil {
		if m.ID != nil || m.Method == "" {
			e.write(encode(errReply(m.ID, bad)))
		}

		return
	}

	// A notification: only a cancel does anything.
	if m.ID == nil {
		if m.Method == "notifications/cancelled" {
			e.cancel(m.Params)
		}

		return
	}

	// Refuse a duplicate id, and a request past the bounds.
	key, listen := idKey(m.ID), e.d.routes[m.Method].listen
	e.mu.Lock()
	var refuse *Error
	switch {
	case e.running[key] != nil:
		refuse = refused("duplicate request id")
	case listen && e.listens >= e.d.cfg.MaxListens:
		refuse = &Error{Code: ErrInternal.Code, Message: "too many listens"}
	case !listen && e.inFlight >= e.d.cfg.MaxInFlight:
		refuse = &Error{Code: ErrInternal.Code, Message: "too many requests in flight"}
	}

	if refuse != nil {
		e.mu.Unlock()
		e.write(encode(errReply(m.ID, refuse)))

		return
	}

	// Run it.
	rctx, cancel := context.WithCancelCause(ctx)
	c := &call{cancel: cancel}
	e.running[key] = c
	e.count(listen, 1)
	e.mu.Unlock()
	e.wg.Go(func() { e.run(rctx, key, c, m, listen) })
}

// count adds n to the requests or the listens in flight; e.mu is held.
func (e *engine) count(listen bool, n int) {
	if listen {
		e.listens += n
	} else {
		e.inFlight += n
	}
}

// run serves one request and writes its reply, unless the client
// cancelled it. It recovers its own panic as -32603.
func (e *engine) run(ctx context.Context, key string, c *call, m message, listen bool) {
	reply, ok := message{}, false
	defer func() {
		if p := recover(); p != nil {
			e.d.log.Error(ctx, "mcp: request panicked", "method", m.Method, "panic", p)
			reply, ok = errReply(m.ID, ErrInternal), true
		}

		e.finish(key, c, listen, reply, ok)
	}()

	// Serve it, through wrap when set; a legacy initialize sets the hint.
	serve := func(ctx context.Context) (message, bool) {
		e.mu.Lock()
		hint := e.hint
		e.mu.Unlock()

		reply, _, ok := e.d.serve(ctx, m, hint, e)
		if m.Method == "initialize" && reply.Err == nil {
			var r struct {
				Version string `json:"protocolVersion"`
			}
			_ = json.Unmarshal(reply.Result, &r)
			e.mu.Lock()
			e.hint = era(r.Version)
			e.mu.Unlock()
		}

		return reply, ok
	}

	if e.s.wrap == nil {
		reply, ok = serve(ctx)

		return
	}

	reply, ok = e.s.wrap(ctx, m, serve)
}

// finish writes the reply of a request, unless the client cancelled it,
// then frees its slot.
func (e *engine) finish(key string, c *call, listen bool, reply message, ok bool) {
	e.mu.Lock()
	cancelled := c.cancelled
	e.mu.Unlock()

	if ok && !cancelled {
		e.write(encode(reply))
	}

	e.mu.Lock()
	delete(e.running, key)
	e.count(listen, -1)
	e.mu.Unlock()
	c.cancel(nil)
}

// cancel ends the request params name; an unknown or finished one, or bad
// params, is ignored.
func (e *engine) cancel(params jsontext.Value) {
	var p struct {
		RequestID jsontext.Value `json:"requestId"`
	}
	if json.Unmarshal(params, &p) != nil || p.RequestID == nil {
		return
	}

	e.mu.Lock()
	c := e.running[idKey(p.RequestID)]
	if c != nil {
		c.cancelled = true
	}
	e.mu.Unlock()

	if c != nil {
		c.cancel(errCancelled)
	}
}

// write writes b as one line. After a failed write it writes nothing more,
// and ends the stream.
func (e *engine) write(b []byte) error {
	e.wmu.Lock()
	defer e.wmu.Unlock()
	if e.werr != nil {
		return e.werr
	}

	if _, err := e.s.out.Write(append(b, '\n')); err != nil {
		e.werr = err
		e.stop(err)
	}

	return e.werr
}

// start lets the response go: a stream has nothing to commit.
func (e *engine) start() {}

// send writes a notice of a request as one line.
func (e *engine) send(_ context.Context, b []byte) error { return e.write(b) }
