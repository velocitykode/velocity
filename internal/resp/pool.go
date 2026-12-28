package resp

import (
	"bufio"
	"context"
	"crypto/tls"
	"errors"
	"net"
	"strconv"
	"sync"
	"time"

	"go.vel.build/velocity/config"
)

// ErrClosed is the error for a call on a closed Pool.
var ErrClosed = errors.New("resp: pool closed")

// Options are a Pool's server and limits.
type Options struct {
	// Addr is the server's host:port.
	Addr string
	// TLS, when set, wraps each connection in TLS.
	TLS *tls.Config
	// User and Password, when Password is set, are sent with AUTH.
	User     string
	Password config.Secret
	// DB, when not 0, is chosen with SELECT.
	DB int
	// MaxConns bounds the open connections.
	MaxConns int
	// Timeout bounds a dial and a call when ctx has no earlier deadline.
	Timeout time.Duration
	// MaxBulk is the longest bulk string a reply may hold.
	MaxBulk int
	// MaxArray, when set, is the most elements an array reply may hold, in
	// place of 16.
	MaxArray int
	// MaxDepth, when set, is how deep array replies may nest, in place of 2.
	MaxDepth int
}

// Pool keeps connections to one server. Many goroutines can use one at once.
type Pool struct {
	// opts are the server and limits.
	opts Options
	// idle holds connections ready for a call.
	idle chan *conn
	// slots holds one token per open connection, up to MaxConns.
	slots chan struct{}
	// done is closed by Close.
	done chan struct{}
	// mu guards closed against returning a connection after Close.
	mu sync.Mutex
	// closed is set by Close.
	closed bool
}

// conn is one connection.
type conn struct {
	// nc is the network connection.
	nc net.Conn
	// r reads its replies.
	r *Reader
}

// pastTime is a deadline in the past: setting it wakes a blocked read.
var pastTime = time.Unix(1, 0)

// NewPool returns a pool that dials on first use.
func NewPool(opts Options) *Pool {
	return &Pool{
		opts:  opts,
		idle:  make(chan *conn, opts.MaxConns),
		slots: make(chan struct{}, opts.MaxConns),
		done:  make(chan struct{}),
	}
}

// Do writes cmds, one or more commands, and reads n replies. A connection
// that fails is closed, never reused, and cmds is never sent twice. Error
// replies come back as replies.
func (p *Pool) Do(ctx context.Context, cmds []byte, n int) ([]Reply, error) {
	// A call whose ctx already ended would spoil the connection it takes.
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	c, err := p.get(ctx)
	if err != nil {
		return nil, err
	}

	// Run the call, then keep the connection or drop it.
	replies, err := c.do(ctx, cmds, n, p.opts.Timeout)
	if err != nil {
		p.discard(c)

		return nil, err
	}

	p.put(c)

	return replies, nil
}

// do writes cmds and reads n replies before ctx ends or timeout passes.
func (c *conn) do(ctx context.Context, cmds []byte, n int, timeout time.Duration) ([]Reply, error) {
	// Bound the call, and cut it short when ctx ends.
	dl, ctxDeadline := deadline(ctx, timeout)
	if err := c.nc.SetDeadline(dl); err != nil {
		return nil, err
	}

	stop := context.AfterFunc(ctx, func() { _ = c.nc.SetDeadline(pastTime) })

	// Write the commands and read their replies.
	replies, err := c.exchange(cmds, n)

	// If ctx ended, its deadline may still land on the connection: give up
	// on it, and say why.
	if !stop() {
		return nil, ctx.Err()
	}

	// A timeout at ctx's own deadline can beat ctx's timer: it is still
	// ctx's.
	if ne, ok := errors.AsType[net.Error](err); ok && ne.Timeout() && ctxDeadline {
		return nil, context.DeadlineExceeded
	}

	return replies, err
}

// exchange writes cmds and reads n replies.
func (c *conn) exchange(cmds []byte, n int) ([]Reply, error) {
	if _, err := c.nc.Write(cmds); err != nil {
		return nil, err
	}

	replies := make([]Reply, n)
	for i := range replies {
		r, err := c.r.Read()
		if err != nil {
			return nil, unexpected(err)
		}

		replies[i] = r
	}

	return replies, nil
}

// deadline returns now plus timeout, or ctx's deadline if that is earlier,
// and whether it is ctx's.
func deadline(ctx context.Context, timeout time.Duration) (time.Time, bool) {
	d := time.Now().Add(timeout)
	if ctxd, ok := ctx.Deadline(); ok && ctxd.Before(d) {
		return ctxd, true
	}

	return d, false
}

// get returns an idle connection, or dials one while under MaxConns, or
// waits for one to come back.
func (p *Pool) get(ctx context.Context) (*conn, error) {
	select {
	case <-p.done:
		return nil, ErrClosed
	case c := <-p.idle:
		return p.fresh(ctx, c)
	default:
	}

	// Wait for an idle connection or a free slot.
	select {
	case <-p.done:
		return nil, ErrClosed
	case <-ctx.Done():
		return nil, ctx.Err()
	case c := <-p.idle:
		return p.fresh(ctx, c)
	case p.slots <- struct{}{}:
	}

	return p.dial(ctx)
}

// fresh returns the idle connection c, or a new one in its slot if the
// server closed c while it sat idle.
func (p *Pool) fresh(ctx context.Context, c *conn) (*conn, error) {
	if !idleClosed(c.nc) {
		return c, nil
	}

	_ = c.nc.Close()

	return p.dial(ctx)
}

// dial opens a connection in a slot the caller holds, and sends AUTH and
// SELECT when the options ask for them. It frees the slot if it fails.
func (p *Pool) dial(ctx context.Context) (_ *conn, err error) {
	// Give the slot back on any failure.
	defer func() {
		if err != nil {
			<-p.slots
		}
	}()

	// Connect, with TLS when asked.
	dl, _ := deadline(ctx, p.opts.Timeout)
	d := net.Dialer{Deadline: dl}
	var nc net.Conn
	if p.opts.TLS != nil {
		td := tls.Dialer{NetDialer: &d, Config: p.opts.TLS}
		nc, err = td.DialContext(ctx, "tcp", p.opts.Addr)
	} else {
		nc, err = d.DialContext(ctx, "tcp", p.opts.Addr)
	}

	if err != nil {
		return nil, err
	}

	c := &conn{nc: nc, r: NewReader(bufio.NewReader(nc), p.opts.MaxBulk)}
	if p.opts.MaxArray > 0 {
		c.r.WithMaxArray(p.opts.MaxArray)
	}

	if p.opts.MaxDepth > 0 {
		c.r.withMaxDepth(p.opts.MaxDepth)
	}

	// Log in and pick the database.
	var cmds []byte
	n := 0
	if p.opts.Password != (config.Secret{}) {
		args := []string{"AUTH", p.opts.Password.Reveal()}
		if p.opts.User != "" {
			args = []string{"AUTH", p.opts.User, p.opts.Password.Reveal()}
		}

		cmds = AppendCommand(cmds, args...)
		n++
	}

	if p.opts.DB != 0 {
		cmds = AppendCommand(cmds, "SELECT", strconv.Itoa(p.opts.DB))
		n++
	}

	if n == 0 {
		return c, nil
	}

	replies, err := c.do(ctx, cmds, n, p.opts.Timeout)
	if err == nil {
		err = Check(replies)
	}

	if err != nil {
		_ = nc.Close()

		return nil, err
	}

	return c, nil
}

// Check returns the first error reply among replies, or nil.
func Check(replies []Reply) error {
	for _, r := range replies {
		if err := r.Err(); err != nil {
			return err
		}
	}

	return nil
}

// put returns c to the idle connections with no deadline, or closes it
// after Close or when the server sent more than was asked for.
func (p *Pool) put(c *conn) {
	p.mu.Lock()
	defer p.mu.Unlock()

	// A deadline left on an idle connection would make it look closed.
	if p.closed || c.r.r.Buffered() != 0 || c.nc.SetDeadline(time.Time{}) != nil {
		p.discard(c)

		return
	}

	p.idle <- c
}

// discard closes c and frees its slot.
func (p *Pool) discard(c *conn) {
	_ = c.nc.Close()
	<-p.slots
}

// Close closes the idle connections; a connection in use closes when its
// call ends. Calls after Close fail with ErrClosed.
func (p *Pool) Close() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return nil
	}

	p.closed = true
	close(p.done)
	for {
		select {
		case c := <-p.idle:
			p.discard(c)
		default:
			return nil
		}
	}
}
