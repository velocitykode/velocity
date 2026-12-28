package mcp

import (
	"bufio"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"iter"
	"os"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"time"

	"go.vel.build/velocity/httpclient"
	"go.vel.build/velocity/log"
)

// maxStderrLine bounds one line of a spawned server's stderr the log
// takes.
const maxStderrLine = 4 << 10

// noticeWait bounds a best-effort write: a cancel notice, or the answer
// to a server's ping.
const noticeWait = time.Second

// errCallBehind ends a stdio call that fell callBuffer messages behind.
var errCallBehind = errors.New("mcp: the call fell too far behind the server")

// Stdio returns a transport to the server process name starts with args,
// started at the first Send. The process gets PATH, HOME and env, each
// KEY=value, never the app's environment; its stderr lines go to the
// app's log. It runs in a process group of its own; Close closes its
// input, then ends the group with SIGTERM and SIGKILL, each after
// MCPClientGrace.
func Stdio(name string, args []string, env ...string) Transport {
	return &process{name: name, args: append([]string(nil), args...), env: append([]string(nil), env...), cfg: DefaultClientConfig(), calls: map[string]*procCall{}, writes: make(chan pipeWrite)}
}

// process is a spawned server on stdin and stdout.
type process struct {
	name string
	args []string
	env  []string
	// cfg and log are what Connect bound; log nil writes nowhere.
	cfg ClientConfig
	log *log.Logger

	// mu guards the fields below; writes hands lines to the one writer
	// of in.
	mu      sync.Mutex
	started bool
	closed  bool
	// shut is set once Close ran: the server may have exited before.
	shut   bool
	err    error
	cmd    *exec.Cmd
	in     io.WriteCloser
	calls  map[string]*procCall
	exited chan struct{}
	writes chan pipeWrite
	wg     sync.WaitGroup
	ids    ids
}

// pipeWrite is one line for the server's input and where its error goes.
type pipeWrite struct {
	// ctx is the writer's: a line whose ctx ended is not sent.
	ctx  context.Context
	b    []byte
	done chan error
}

// procCall is one request waiting for its messages.
type procCall struct {
	ch  chan Incoming
	err error
	// over closes when the call fails: it fell behind, or the server
	// exited.
	over chan struct{}
	once sync.Once
}

// fail ends c with err, once.
func (c *procCall) fail(err error) {
	c.once.Do(func() {
		c.err = err
		close(c.over)
	})
}

// bind takes the client's settings and log.
func (p *process) bind(b binding) {
	p.mu.Lock()
	defer p.mu.Unlock()

	p.cfg, p.log = b.cfg, b.log
}

// start spawns the process, once, with its two readers, its writer and
// its waiter.
func (p *process) start() error {
	p.mu.Lock()
	defer p.mu.Unlock()

	switch {
	case p.started:
		return p.err
	case p.closed:
		return ErrClosed
	}

	p.started = true
	cmd := exec.Command(p.name, p.args...)
	cmd.Env = append([]string{"PATH=" + os.Getenv("PATH"), "HOME=" + os.Getenv("HOME")}, p.env...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	in, _ := cmd.StdinPipe()
	out, _ := cmd.StdoutPipe()
	errOut, _ := cmd.StderrPipe()
	if err := cmd.Start(); err != nil {
		p.err = fmt.Errorf("mcp: start %s: %w", quote(p.name), err)

		return p.err
	}

	p.cmd, p.in, p.exited = cmd, in, make(chan struct{})
	p.wg.Go(func() { p.readOut(out) })
	p.wg.Go(func() { p.readErr(errOut) })
	p.wg.Go(p.writeIn)
	p.wg.Go(p.wait)

	return nil
}

// readOut routes each line the server writes. It recovers its own panic.
func (p *process) readOut(out io.Reader) {
	defer p.recover("stdout")

	r := bufio.NewReader(out)
	for {
		line, err := readLine(r, p.cfg.MaxResult)
		switch {
		case errors.Is(err, errTooLong):
			p.logf("mcp: a stdio server line over MaxResult was skipped")

			continue
		case err != nil:
			return
		}

		if w, err := readMessage(line); err != nil {
			p.logf("mcp: a stdio server line that is not JSON-RPC was skipped", "line", quote(string(line)))
		} else {
			p.route(w)
		}
	}
}

// route gives w to its call: a response by its id, a notice by its
// subscription, progress token or request id. A request of the server's
// own gets {} for ping, else -32601.
func (p *process) route(w wire) {
	// A request of the server's own.
	if w.Method != "" && w.ID != nil {
		m := message{ID: w.ID, Err: ErrNoMethod}
		if w.Method == "ping" {
			m = message{ID: w.ID, Result: jsontext.Value("{}")}
		}

		ctx, cancel := context.WithTimeout(context.Background(), noticeWait)
		_ = p.write(ctx, encode(m))
		cancel()

		return
	}

	// The call it is for.
	key, in := idKey(w.ID), Incoming{Result: w.Result, Err: w.Error}
	if w.Method != "" {
		var tag struct {
			Token     jsontext.Value `json:"progressToken"`
			RequestID jsontext.Value `json:"requestId"`
			Meta      struct {
				Sub jsontext.Value `json:"io.modelcontextprotocol/subscriptionId"`
			} `json:"_meta"`
		}
		_ = json.Unmarshal(w.Params, &tag)
		key, in = idKey(cmpValue(tag.Meta.Sub, tag.Token, tag.RequestID)), Incoming{Method: w.Method, Params: w.Params}
	}

	p.mu.Lock()
	c := p.calls[key]
	p.mu.Unlock()
	if c == nil {
		return
	}

	select {
	case c.ch <- in:
	default:
		c.fail(errCallBehind)
	}
}

// cmpValue returns the first of vs that is set.
func cmpValue(vs ...jsontext.Value) jsontext.Value {
	for _, v := range vs {
		if v != nil {
			return v
		}
	}

	return nil
}

// readErr logs each stderr line, cleaned and cut to 4 KiB, as an
// attribute. It recovers its own panic.
func (p *process) readErr(errOut io.Reader) {
	defer p.recover("stderr")

	r := bufio.NewReader(errOut)
	for {
		line, err := readLine(r, maxStderrLine)
		switch {
		case errors.Is(err, errTooLong):
			p.logf("mcp: stdio server stderr", "line", "(a line over 4 KiB was skipped)")

			continue
		case err != nil:
			return
		}

		p.logf("mcp: stdio server stderr", "line", clean(strings.TrimRight(string(line), "\r\n"), maxStderrLine))
	}
}

// wait waits for the process to exit, then fails every call with
// ErrClosed. It recovers its own panic.
func (p *process) wait() {
	defer p.recover("wait")

	err := p.cmd.Wait()
	p.mu.Lock()
	p.closed = true
	calls := p.calls
	p.calls = map[string]*procCall{}
	p.mu.Unlock()
	close(p.exited)

	for _, c := range calls {
		c.fail(fmt.Errorf("%w: the server exited: %v", ErrClosed, err))
	}
}

// recover logs a goroutine's panic.
func (p *process) recover(what string) {
	if r := recover(); r != nil {
		p.logf("mcp: stdio client "+what+" panicked", "panic", fmt.Sprint(r))
	}
}

// logf writes an error line to the bound log.
func (p *process) logf(msg string, args ...any) {
	if p.log != nil {
		p.log.Error(context.Background(), msg, args...)
	}
}

// writeIn writes each line handed to it, one at a time, until the server
// exits. It recovers its own panic.
func (p *process) writeIn() {
	defer p.recover("stdin")

	for {
		select {
		case w := <-p.writes:
			// A line whose request ended before it was taken is not sent.
			if err := w.ctx.Err(); err != nil {
				w.done <- err

				continue
			}

			_, err := p.in.Write(w.b)
			w.done <- err
		case <-p.exited:
			return
		}
	}
}

// write hands b, as one line, to the writer and waits for it to be
// written; it stops waiting when ctx ends, so a pipe the server does not
// read never holds a caller past its ctx.
func (p *process) write(ctx context.Context, b []byte) error {
	w := pipeWrite{ctx: ctx, b: append(b, '\n'), done: make(chan error, 1)}
	select {
	case p.writes <- w:
	case <-p.exited:
		return ErrClosed
	case <-ctx.Done():
		return ctx.Err()
	}

	select {
	case err := <-w.done:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Send writes o and yields its messages until the response; leaving early
// sends notifications/cancelled. Every request but a listen is bounded by
// Timeout, and its wait for each next message by Idle.
func (p *process) Send(ctx context.Context, o Outgoing) iter.Seq2[Incoming, error] {
	return func(yield func(Incoming, error) bool) {
		if err := p.start(); err != nil {
			yield(Incoming{}, err)

			return
		}

		if o.Method != "subscriptions/listen" {
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(ctx, p.cfg.Timeout)
			defer cancel()
		}

		// A notification is written and done.
		var id jsontext.Value
		if !notification(o.Method) {
			id = p.ids.next()
			noteID(ctx, id)
		}

		b, err := encodeOutgoing(o, id)
		if err != nil {
			yield(Incoming{}, err)

			return
		}

		if id == nil {
			if err := p.write(ctx, b); err != nil {
				yield(Incoming{}, err)
			}

			return
		}

		// Register the call, then write it.
		key := idKey(id)
		c := &procCall{ch: make(chan Incoming, callBuffer), over: make(chan struct{})}
		p.mu.Lock()
		if p.closed {
			p.mu.Unlock()
			yield(Incoming{}, ErrClosed)

			return
		}

		p.calls[key] = c
		p.mu.Unlock()
		defer func() {
			p.mu.Lock()
			delete(p.calls, key)
			p.mu.Unlock()
		}()

		if err := p.write(ctx, b); err != nil {
			yield(Incoming{}, err)

			return
		}

		// Wait Idle at most for each next message, but on a listen.
		var idle *time.Timer
		var idled <-chan time.Time
		if p.cfg.Idle > 0 && o.Method != "subscriptions/listen" {
			idle = time.NewTimer(p.cfg.Idle)
			defer idle.Stop()

			idled = idle.C
		}

		// Yield its messages until the response, the end, or the loop left.
		for {
			select {
			case <-idled:
				p.cancel(id)
				yield(Incoming{}, fmt.Errorf("mcp: the server sent nothing for %v: %w", p.cfg.Idle, httpclient.ErrIdle))

				return
			case in := <-c.ch:
				if in.Method == "" {
					yield(in, nil)

					return
				}

				if !yield(in, nil) {
					p.cancel(id)

					return
				}

				// The wait starts again once the message is taken.
				if idle != nil {
					idle.Reset(p.cfg.Idle)
				}
			case <-c.over:
				yield(Incoming{}, c.err)

				return
			case <-ctx.Done():
				p.cancel(id)
				yield(Incoming{}, ctx.Err())

				return
			}
		}
	}
}

// cancel tells the server to stop request id, best effort, waiting at
// most noticeWait.
func (p *process) cancel(id jsontext.Value) {
	ctx, cancel := context.WithTimeout(context.Background(), noticeWait)
	defer cancel()

	_ = p.write(ctx, fmt.Appendf(nil, `{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":%s}}`, id))
}

// Close closes the server's input and waits MCPClientGrace for it to exit.
// Then it sends SIGTERM to its process group, which may hold the server's
// children even after the server exited, and SIGKILL when any is left
// after Grace again. Last it waits for its goroutines.
func (p *process) Close() error {
	p.mu.Lock()
	first := p.cmd != nil && !p.shut
	p.closed, p.shut = true, true
	p.mu.Unlock()

	if first {
		// Let the server end on its own.
		p.in.Close()
		select {
		case <-p.exited:
		case <-time.After(p.cfg.Grace):
		}

		// Signal the whole group, always.
		group := -p.cmd.Process.Pid
		_ = syscall.Kill(group, syscall.SIGTERM)
		if !gone(group, p.cfg.Grace) {
			_ = syscall.Kill(group, syscall.SIGKILL)
		}
	}

	p.wg.Wait()

	return nil
}

// gone reports whether process group group has no process left within
// wait.
func gone(group int, wait time.Duration) bool {
	for end := time.Now().Add(wait); ; time.Sleep(5 * time.Millisecond) {
		if syscall.Kill(group, 0) != nil {
			return true
		}

		if time.Now().After(end) {
			return false
		}
	}
}
