package websocket

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"os"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"
)

// Kind is what a message holds, by its opcode (RFC 6455, 5.2).
type Kind byte

// The kinds of message.
const (
	// Text is a message of UTF-8 text.
	Text Kind = 1
	// Binary is a message of any bytes.
	Binary Kind = 2
)

// CloseNormal is the close code of a connection that did its work.
const CloseNormal = 1000

// CloseError is the other side's close. Read and Write return it once the
// other side closed the connection:
//
//	if ce, ok := errors.AsType[*websocket.CloseError](err); ok { ... }
type CloseError struct {
	// Code is the close code it sent, such as CloseNormal, or 1005 for a
	// close without one.
	Code int
	// Reason is the text it sent. It is the other side's own, so Error
	// leaves it out.
	Reason string
}

// Error returns the close with its code.
func (e *CloseError) Error() string {
	return fmt.Sprintf("websocket: the other side closed with %d", e.Code)
}

// The errors of a connection that ended on this side.
var (
	errClosed = fmt.Errorf("websocket: the connection is closed: %w", net.ErrClosed)
	errCut    = fmt.Errorf("websocket: the connection ended, as a Write was cut short: %w", net.ErrClosed)
)

// errReading is the error of a Read beside another.
var errReading = errors.New("websocket: another Read is waiting; one runs at a time")

// Conn is one open WebSocket connection. Make one with Dial.
//
// Several Writes at once and one Read beside them are safe, and so is a
// Close at any time: messages never mix. Only Read is for one goroutine at a
// time.
//
// A Conn reads ahead, so it answers pings while the app is busy: it holds
// up to MaxMessage bytes of messages the app did not read yet, each counted
// with 64 bytes more, and the one that is arriving. Past that it stops
// reading until the app reads, and the other side has to wait. A connection
// held up this way is not taken for dead; one whose other side went away
// meanwhile is, within twice Ping of the Read that empties it, whatever the
// app writes.
//
// Reading ahead, a Conn also answers the other side's close before the app
// read what came before it. Read still returns those messages, but a Write
// that answers one of them fails with the *CloseError.
type Conn struct {
	// link is all there is to it, behind a pointer: printing a Conn shows an
	// address, and neither messages nor fields that change meanwhile.
	*link
}

// link is a Conn's state.
type link struct {
	// nc is the connection, and raw the one under TLS, whose Close ends nc
	// at once.
	nc, raw net.Conn
	rd      *reader
	// client is true on the client's side, which masks its frames (5.1).
	client   bool
	protocol string
	// max is MaxMessage; write and ping are Write and Ping, and silence is
	// twice Ping, the longest wait for bytes.
	max                  int
	write, ping, silence time.Duration
	// ctx is Dial's, and unwatch stops the watch of it.
	ctx     context.Context
	unwatch func() bool
	// turn holds a token while a message or a control frame is written, so
	// no two mix. broken is set where a write fails, and nothing is written
	// after it: half a frame may be out. The turn guards it.
	turn   chan struct{}
	broken error
	// pongs are the answers to pings not sent yet, and pinged wakes keep for
	// them.
	pongs  chan []byte
	pinged chan struct{}
	// reading is true while a Read runs. ready wakes it for a message, and
	// room wakes the reader once the app took one.
	reading     atomic.Bool
	ready, room chan struct{}
	// quiet runs while the reader waits for bytes, and ends the connection
	// when none come. It stands beside the reader, which can be stuck behind
	// a write inside crypto/tls, where no deadline reaches it.
	quiet *time.Timer
	// mu guards what follows.
	mu sync.Mutex
	// waits is true while the reader waits for bytes, and dead is when the
	// connection is given up unless some come. asked is true once a ping
	// began to go out since the last ones; until then moved puts dead off.
	waits, asked bool
	dead         time.Time
	// msgs are the messages not read yet, and held their cost.
	msgs []message
	held int
	// how is how the connection ended, zero while it is open, closeBy the
	// time by which everything is over, and last the timer that closes raw
	// then, whatever the goroutines wait for. They stay as they are once done
	// is closed.
	how     ending
	closeBy time.Time
	last    *time.Timer
	// done is closed with how set. kept is closed when the goroutine that
	// writes control frames ended, and gone when TCP is closed too.
	done, kept, gone chan struct{}
	// answered is true when the other side's close came; read it after gone.
	answered bool
}

// message is one message, or a control frame, whose opcode is its kind.
type message struct {
	kind Kind
	p    []byte
}

// perMessage is what a message costs besides its bytes, so empty ones do
// not pile up free of charge.
const perMessage = 64

// cost returns what m counts against MaxMessage while it waits.
func (m message) cost() int { return cap(m.p) + perMessage }

// maxPongs is the most answers to pings that wait; past it the oldest go
// unsent, as the RFC allows (5.5.3).
const maxPongs = 16

// open returns the client's side of the connection nc, on raw, that lives
// until ctx is done.
func open(ctx context.Context, nc, raw net.Conn, protocol string, cfg DialConfig) *Conn {
	c := &Conn{&link{
		nc: nc, raw: raw, client: true, protocol: protocol,
		max: cfg.MaxMessage, write: cfg.Write, ping: cfg.Ping, silence: twice(cfg.Ping),
		ctx: ctx, turn: make(chan struct{}, 1), pongs: make(chan []byte, maxPongs), pinged: make(chan struct{}, 1),
		ready: make(chan struct{}, 1), room: make(chan struct{}, 1),
		done: make(chan struct{}), kept: make(chan struct{}), gone: make(chan struct{}),
	}}
	c.rd = &reader{br: bufio.NewReader(source{c}), server: true, max: c.max, frame: func() error { return nil }, control: c.control}

	// Watch ctx and the silence, then read, and write control frames, until
	// the end.
	c.quiet = time.AfterFunc(c.silence, c.listen)
	c.unwatch = context.AfterFunc(ctx, c.abandon)
	go c.keep()
	go c.run()

	return c
}

// twice returns 2*d, or the longest duration when that is longer.
func twice(d time.Duration) time.Duration {
	if d > math.MaxInt64/2 {
		return math.MaxInt64
	}

	return 2 * d
}

// Protocol returns the subprotocol the server picked, "" for none.
func (c *Conn) Protocol() string { return c.protocol }

// Read returns the next message, waiting for one until ctx is done. The
// bytes are the caller's to keep.
//
// The end of ctx ends this Read alone: the error says the connection is
// open, and the next Read goes on, with the message that came meanwhile.
// When the other side closes the connection or is lost, Read first returns
// the messages that came before. Any later Read fails with why it ended: a
// *CloseError for the other side's close, net.ErrClosed after Close. A Read
// beside another fails at once and disturbs nothing.
func (c *Conn) Read(ctx context.Context) (Kind, []byte, error) {
	if !c.reading.CompareAndSwap(false, true) {
		return 0, nil, errReading
	}

	defer c.reading.Store(false)

	for {
		// Look at ctx, then at the end, so a ctx made from Dial's never
		// passes for a Read's own. No message comes after the end.
		stop := ctx.Err() != nil
		end := c.ended()
		if stop && end == nil {
			return 0, nil, fmt.Errorf("websocket: Read stopped, the connection is still open: %w", context.Cause(ctx))
		}

		if m, ok := c.pop(); ok {
			return m.kind, m.p, nil
		}

		if end != nil {
			return 0, nil, end
		}

		// Wait for a message, the end, or ctx.
		select {
		case <-c.ready:
		case <-c.done:
		case <-ctx.Done():
		}
	}
}

// Write sends p as one message of kind, and leaves p as it is. It is
// bounded by ctx and by DialConfig's Write. No error means that the message
// is on its way, and not that the other side has it: Writes to one that went
// away succeed until DialConfig's Ping finds it dead.
//
// A Write that ends while it waits behind another sent nothing, and says
// that the connection is still open. One whose turn had come is cut short,
// which ends the connection, also when the other side read none of it: over
// TLS nobody can tell how much went out, and the other side could not tell
// where the next message starts. Every later call fails.
func (c *Conn) Write(ctx context.Context, kind Kind, p []byte) error {
	switch {
	case kind != Text && kind != Binary:
		return errors.New("websocket: Write of a kind that is not Text or Binary")
	case kind == Text && !utf8.Valid(p):
		return errors.New("websocket: Write of a Text that is not UTF-8")
	}

	// Wait for the turn, then send it.
	by := time.Now().Add(c.write)
	if err := c.take(ctx, by); err != nil {
		return err
	}

	defer c.give()

	err := c.send(ctx, by, message{kind, p})
	if err == nil {
		return nil
	}

	// The connection ended under it, or its time ran out.
	end := c.ended()
	switch {
	case end != nil:
		return end
	case ctx.Err() != nil:
		c.end(ending{err: errCut, drops: true})
		return fmt.Errorf("websocket: Write was cut short, which ended the connection: %w", context.Cause(ctx))
	case errors.Is(err, os.ErrDeadlineExceeded):
		c.end(ending{err: errCut, drops: true})
		return fmt.Errorf("websocket: Write was cut short after %v, which ended the connection: %w", c.write, err)
	}

	// The network failed. Read still returns what came before that.
	return c.broken
}

// Close sends a close with code and reason, waits up to two seconds for
// the other side's, and closes the connection.
//
// A Read that waits, and a Write that waits for its turn, fail as soon as
// Close is called, with net.ErrClosed. No later Write sends anything, and
// Read returns no message any more. A Write in the middle of its message has
// the same two seconds to finish, as the close can only follow a whole one.
// To cut that too, end Dial's ctx.
//
// Close returns nil once both sides closed, or when the connection had
// ended before, and an error when the other side's close did not come. The
// connection is gone either way. It may be called again, and by many at
// once: they all wait for the first.
//
// A code is 1000 to 1003, 1007 to 1014 or 3000 to 4999, and a reason at
// most 123 bytes of UTF-8. With another, Close fails and closes nothing.
func (c *Conn) Close(code int, reason string) error {
	switch {
	case !sendable(code):
		return fmt.Errorf("websocket: Close with %d, a code nobody may send", code)
	case len(reason) > maxControl-2:
		return errors.New("websocket: Close with a reason over 123 bytes")
	case !utf8.ValidString(reason):
		return errors.New("websocket: Close with a reason that is not UTF-8")
	}

	c.end(ending{err: errClosed, code: code, text: reason, drops: true})

	// Wait for the goroutines, which closeBy bounds.
	<-c.gone
	if c.how.err == errClosed && !c.answered {
		return errors.New("websocket: closed without the other side's close")
	}

	return nil
}

// ending is how a connection ends.
type ending struct {
	// err is what every later call returns.
	err error
	// code and text are the close frame to send; code 0 sends none and
	// closes TCP at once.
	code int
	text string
	// drops says the messages not read yet are dropped, as an end from this
	// side does, also when the other side ended it first.
	drops bool
}

// end ends the connection as how says, once, and reports whether this was
// the call that did.
func (c *Conn) end(how ending) bool {
	c.mu.Lock()
	defer c.mu.Unlock()

	if how.drops {
		c.msgs, c.held = nil, 0
	}

	if c.how.err != nil {
		return false
	}

	// Close raw at once, or by closeBy, from outside of the goroutines:
	// whatever they wait for, crypto/tls's locks included, that frees them.
	c.how, c.closeBy = how, time.Now().Add(closeWait)
	wait := closeWait
	if how.code == 0 {
		wait = 0
	}

	c.last = time.AfterFunc(wait, func() { _ = c.raw.Close() })
	close(c.done)

	return true
}

// listen ends the connection when the reader waits and c.dead has come, or
// looks again then.
func (c *Conn) listen() {
	c.mu.Lock()
	left := time.Until(c.dead)
	switch {
	case !c.waits:
		c.mu.Unlock()
		return
	case left > 0:
		c.quiet.Reset(left)
		c.mu.Unlock()

		return
	}

	c.mu.Unlock()
	c.end(ending{err: fmt.Errorf("websocket: the connection ended, as nothing came for %v: %w", c.silence, os.ErrDeadlineExceeded)})
}

// abandon ends the connection at once, as Dial's context is done, whatever
// else ends it: closing raw frees every read and write under way.
func (c *Conn) abandon() {
	c.end(ending{err: fmt.Errorf("websocket: the connection ended with the context of its Dial: %w", context.Cause(c.ctx)), drops: true})
	_ = c.raw.Close()
}

// ended returns why the connection ended, nil while it is open. It looks at
// Dial's context itself, whose watch may not have run yet.
func (c *Conn) ended() error {
	if c.ctx.Err() != nil {
		c.abandon()
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	return c.how.err
}

// take waits for the turn to write until ctx is done or the time by, zero
// for none, and returns why it did not get it; the caller gives it back.
func (c *Conn) take(ctx context.Context, by time.Time) error {
	cause := c.wait(ctx, by)
	mine := cause == nil

	// Look at ctx, then at the end, as Read does. A turn that came just as
	// ctx ended is given back: nothing went out yet.
	if mine && ctx.Err() != nil {
		cause = context.Cause(ctx)
	}

	end := c.ended()
	if mine && (cause != nil || end != nil) {
		c.give()
	}

	switch {
	case end != nil:
		return end
	case cause != nil:
		return fmt.Errorf("websocket: Write sent nothing, the connection is still open: %w", cause)
	}

	return nil
}

// wait waits for the turn, and returns why it did not get it.
func (c *Conn) wait(ctx context.Context, by time.Time) error {
	if ctx.Err() != nil {
		return context.Cause(ctx)
	}

	// Most of the time nobody has it.
	select {
	case c.turn <- struct{}{}:
		return nil
	default:
	}

	var limit <-chan time.Time
	if !by.IsZero() {
		t := time.NewTimer(time.Until(by))
		defer t.Stop()

		limit = t.C
	}

	select {
	case c.turn <- struct{}{}:
		return nil
	case <-c.done:
		return net.ErrClosed
	case <-ctx.Done():
		return context.Cause(ctx)
	case <-limit:
		return os.ErrDeadlineExceeded
	}
}

// give gives the turn back.
func (c *Conn) give() { <-c.turn }

// send writes the pongs that wait, then ms, by the time by and until ctx is
// done; the caller has the turn.
func (c *Conn) send(ctx context.Context, by time.Time, ms ...message) error {
	_ = c.nc.SetWriteDeadline(by)
	release := c.cutOn(ctx)
	err := c.writeAll(ms)
	release()

	// Leave no deadline behind: crypto/tls writes by itself while it reads,
	// such as the answer to a new key, and a past one would fail that.
	if err == nil {
		_ = c.nc.SetWriteDeadline(time.Time{})
	}

	return err
}

// cutOn makes the end of ctx stop a write under way, until release.
func (c *Conn) cutOn(ctx context.Context) (release func()) {
	if ctx.Done() == nil {
		return func() {}
	}

	fired := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		defer close(fired)

		_ = c.nc.SetWriteDeadline(time.Unix(1, 0))
	})

	// Wait for a watch that began, so it never cuts the next write.
	return func() {
		if !stop() {
			<-fired
		}
	}
}

// part is the most payload bytes written at once, a multiple of the masking
// key's 4 bytes, and parts are the buffers for it and a frame's header.
const part = 32 << 10

var parts = sync.Pool{New: func() any { return new(make([]byte, 0, part+14)) }}

// writeAll writes the pongs that wait, then ms, so the answer to a ping goes
// before the answer to a message that came after it.
func (c *Conn) writeAll(ms []message) error {
	for range len(c.pongs) {
		select {
		case p := <-c.pongs:
			if err := c.writeFrame(opPong, p); err != nil {
				return err
			}
		default:
			// The reader left it out for a later one.
		}
	}

	for _, m := range ms {
		if err := c.writeFrame(byte(m.kind), m.p); err != nil {
			return err
		}
	}

	return nil
}

// writeFrame writes a whole message of op with p, masked by a new key on
// the client's side (5.3). It copies p, a part at a time, to mask it. It is
// the only place that writes to the connection, and writes nothing once a
// write failed.
func (c *Conn) writeFrame(op byte, p []byte) error {
	if c.broken != nil {
		return c.broken
	}

	buf := parts.Get().(*[]byte)
	defer parts.Put(buf)

	// Start with the header and the key.
	var key [4]byte
	b := (*buf)[:0]
	if c.client {
		rand.Read(key[:])
		b = append(head(b, op, len(p), maskBit), key[:]...)
	} else {
		b = head(b, op, len(p), 0)
	}

	first := op == opPing && c.ask()
	for {
		n, start := min(len(p), part), len(b)
		b = append(b, p[:n]...)
		mask(b[start:], key)
		if _, err := c.nc.Write(b); err != nil {
			c.broken = fmt.Errorf("websocket: Write failed: %w", err)
			return err
		}

		c.moved(first)
		if p = p[n:]; len(p) == 0 {
			return nil
		}

		b = b[:0]
	}
}

// ask notes that a ping goes out, and reports whether it is the first since
// the other side's last bytes. Call it before the write: the answer can be
// read before the write returns, and has to come after this.
func (c *Conn) ask() (first bool) {
	c.mu.Lock()
	defer c.mu.Unlock()

	first, c.asked = !c.asked, true

	return first
}

// moved notes that a part of a frame went out, the first ping when first is
// true. The other side has one Ping from then to be heard, until the first
// ping since its last bytes is out: no ping goes out inside a message, so a
// long one may hold it up. Past that ping, a write says nothing about the
// other side: it may only have reached this side's buffer.
func (c *Conn) moved(first bool) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.asked && !first {
		return
	}

	if by := time.Now().Add(c.ping); by.After(c.dead) {
		c.dead = by
	}
}

// keep sends a ping every Ping, the answers to the other side's pings and,
// once the connection ends, its close frame.
func (c *Conn) keep() {
	defer close(c.kept)

	t := time.NewTicker(c.ping)
	defer t.Stop()

	for {
		select {
		case <-c.pinged:
			c.tell()
		case <-t.C:
			c.tell(message{kind: opPing})
		case <-c.done:
			c.goodbye()
			return
		}
	}
}

// tell sends the pongs that wait and ms, unless the connection ended. It has
// as long as a Write, and at least as long as the other side may be silent:
// one that does not read for a while may still send.
func (c *Conn) tell(ms ...message) {
	if c.take(context.Background(), time.Time{}) != nil {
		return
	}

	defer c.give()

	// Another failure shows in the next Write, and in Read once nothing
	// comes.
	limit := max(c.write, c.silence)
	if err := c.send(context.Background(), time.Now().Add(limit), ms...); errors.Is(err, os.ErrDeadlineExceeded) {
		c.end(ending{err: fmt.Errorf("websocket: the connection ended, as the other side read nothing for %v: %w", limit, os.ErrDeadlineExceeded)})
	}
}

// goodbye sends the close frame of the end, when it has one, behind the
// message being written. When it cannot, nobody will answer: it closes raw.
func (c *Conn) goodbye() {
	if c.how.code == 0 {
		return
	}

	// Not take, which gives up once the connection ended.
	t := time.NewTimer(time.Until(c.closeBy))
	defer t.Stop()

	select {
	case c.turn <- struct{}{}:
	case <-t.C:
		return
	}

	defer c.give()

	if c.send(context.Background(), c.closeBy, message{opClose, closePayload(c.how.code, c.how.text)}) != nil {
		_ = c.raw.Close()
	}
}

// run reads until the connection ends, then closes it.
func (c *Conn) run() {
	defer close(c.gone)

	c.finish(c.receive())

	// Close once the close frame is out; c.last bounds both.
	<-c.kept
	_ = c.nc.Close()
	c.last.Stop()
	c.quiet.Stop()
	c.unwatch()
}

// receive hands the messages on until a read fails, and returns why.
func (c *Conn) receive() error {
	for {
		op, p, err := c.rd.next()
		c.rd.buf = nil
		if err != nil {
			return err
		}

		c.push(message{Kind(op), p})
	}
}

// finish ends the connection for err, the reader's last.
func (c *Conn) finish(err error) {
	closed, isClose := errors.AsType[*CloseError](err)
	bad, isBreach := errors.AsType[*closeError](err)

	// A read can fail because Dial's context ended: in the last moment of
	// Dial, net/http closes the connection for it. Then that is the reason,
	// unless the connection had ended before.
	if !isClose && !isBreach {
		_ = c.ended()
	}

	switch {
	case isClose:
		// Answer the close with its code, unless this answers ours.
		c.answered = true
		c.end(ending{err: closed, code: closed.Code})
	case isBreach:
		why := fmt.Errorf("websocket: the connection ended, as the other side broke the protocol: %s", bad.why)
		if bad.code == codeTooBig {
			why = fmt.Errorf("websocket: the connection ended, as a message over MaxMessage came, %d bytes", c.max)
		}

		// Read on for a while: closing with bytes unread would take the
		// close frame back.
		if c.end(ending{err: why, code: bad.code, text: bad.why}) {
			_, _ = io.Copy(io.Discard, c.nc)
		}
	case errors.Is(err, io.EOF):
		c.end(ending{err: fmt.Errorf("websocket: the connection ended without a close: %w", io.ErrUnexpectedEOF)})
	default:
		c.end(ending{err: fmt.Errorf("websocket: the connection ended without a close: %w", err)})
	}
}

// source reads c's connection, with c.quiet running meanwhile. It sets no
// deadline: the end closes raw, which stops a read wherever it is.
type source struct{ c *Conn }

// Read reads what comes next.
func (s source) Read(p []byte) (int, error) {
	c := s.c
	c.mu.Lock()
	c.waits, c.asked, c.dead = true, false, time.Now().Add(c.silence)
	c.quiet.Reset(c.silence)
	c.mu.Unlock()

	n, err := c.nc.Read(p)

	c.mu.Lock()
	c.waits = false
	c.quiet.Stop()
	c.mu.Unlock()

	return n, err
}

// control takes a control frame of op with p: it queues the answer to a
// ping, and returns a close as a *CloseError.
func (c *Conn) control(op byte, p []byte) error {
	switch op {
	case opPing:
		// Make room by leaving out the oldest answer.
		if len(c.pongs) == cap(c.pongs) {
			select {
			case <-c.pongs:
			default:
			}
		}

		c.pongs <- bytes.Clone(p)
		wake(c.pinged)
	case opClose:
		if len(p) >= 2 && !sendable(int(binary.BigEndian.Uint16(p))) {
			return breach(codeProtocol, "a close code nobody may send")
		}

		code, err := parseClose(p)
		if err != nil {
			return err
		}

		return &CloseError{Code: code, Reason: string(p[min(2, len(p)):])}
	}

	return nil
}

// push queues m, waiting while the messages not read yet leave no room for
// it; once the connection ended it drops m.
func (c *Conn) push(m message) {
	for {
		c.mu.Lock()
		switch {
		case c.how.err != nil:
			c.mu.Unlock()
			return
		case len(c.msgs) == 0 || c.held+m.cost() <= c.max:
			c.msgs = append(c.msgs, m)
			c.held += m.cost()
			c.mu.Unlock()
			wake(c.ready)

			return
		}

		c.mu.Unlock()
		select {
		case <-c.room:
		case <-c.done:
		}
	}
}

// pop takes the oldest message not read yet, if there is one.
func (c *Conn) pop() (message, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if len(c.msgs) == 0 {
		return message{}, false
	}

	m := c.msgs[0]
	c.msgs[0] = message{}
	c.msgs = c.msgs[1:]
	c.held -= m.cost()
	wake(c.room)

	return m, true
}

// wake leaves a token in ch, unless one is there.
func wake(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}
