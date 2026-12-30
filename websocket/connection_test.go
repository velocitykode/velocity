package websocket

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"os"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// peer is the server's end of a connection, spoken frame by frame.
type peer struct {
	t  *testing.T
	nc net.Conn
	br *bufio.Reader
}

// sent is one frame a client sent, unmasked.
type sent struct {
	fin, masked bool
	op          byte
	key         [4]byte
	p           []byte
}

// send writes the frames as they are.
func (p *peer) send(frames ...[]byte) {
	p.t.Helper()

	for _, b := range frames {
		if _, err := p.nc.Write(b); err != nil {
			p.t.Errorf("the server's write: %v", err)
		}
	}
}

// next reads the next frame with code of its own, so a fault in the
// package's reader and writer cannot hide itself.
func (p *peer) next() (sent, error) {
	var h [8]byte
	if _, err := io.ReadFull(p.br, h[:2]); err != nil {
		return sent{}, err
	}

	f := sent{fin: h[0]&0x80 != 0, op: h[0] & 0x0F, masked: h[1]&0x80 != 0}
	n := uint64(h[1] & 0x7F)
	switch n {
	case 126:
		if _, err := io.ReadFull(p.br, h[:2]); err != nil {
			return f, err
		}

		n = uint64(binary.BigEndian.Uint16(h[:2]))
	case 127:
		if _, err := io.ReadFull(p.br, h[:]); err != nil {
			return f, err
		}

		n = binary.BigEndian.Uint64(h[:])
	}

	if f.masked {
		if _, err := io.ReadFull(p.br, f.key[:]); err != nil {
			return f, err
		}
	}

	f.p = make([]byte, n)
	_, err := io.ReadFull(p.br, f.p)
	for i := range f.p {
		f.p[i] ^= f.key[i%4]
	}

	return f, err
}

// want reads the next frame and checks its opcode and payload.
func (p *peer) want(op byte, payload string) {
	p.t.Helper()

	f, err := p.next()
	if err != nil || f.op != op || string(f.p) != payload || !f.fin || !f.masked {
		p.t.Errorf("the client sent %+v, %v; want op %x %q, masked", f, err, op, payload)
	}
}

// closed checks that the client closed the connection.
func (p *peer) closed() {
	p.t.Helper()

	for {
		if _, err := p.next(); err != nil {
			if errors.Is(err, os.ErrDeadlineExceeded) {
				p.t.Errorf("the client left the connection open")
			}

			return
		}
	}
}

// answer reads frames until the client's close, and sends it back.
func (p *peer) answer() {
	for {
		f, err := p.next()
		if err != nil {
			return
		}

		if f.op == opClose {
			p.nc.Write(frame(nil, opClose, f.p))
			return
		}
	}
}

// pair returns a client's connection on ctx and its server's end, over a
// pipe: a write waits until the other end reads.
func pair(t *testing.T, ctx context.Context, cfg DialConfig) (*Conn, *peer) {
	t.Helper()

	cfg, err := cfg.filled()
	if err != nil {
		t.Fatal(err)
	}

	mine, theirs := net.Pipe()
	t.Cleanup(func() { theirs.Close() })

	return open(ctx, mine, mine, "", cfg), &peer{t: t, nc: theirs, br: bufio.NewReader(theirs)}
}

// wantRead reads a message and checks it.
func wantRead(t *testing.T, c *Conn, kind Kind, p string) {
	t.Helper()

	k, b, err := c.Read(t.Context())
	if err != nil || k != kind || string(b) != p {
		t.Errorf("Read = %d %.60q, %v; want %d %.60q", k, b, err, kind, p)
	}
}

// readErr returns the error of a Read.
func readErr(t *testing.T, c *Conn) error {
	t.Helper()

	_, b, err := c.Read(t.Context())
	if err == nil {
		t.Errorf("Read = %.60q, want an error", b)
	}

	return err
}

// TestConnClose checks a close from this side: its frame, the wait for the
// answer, the TCP close, and what every call says afterwards.
func TestConnClose(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, p := pair(t, t.Context(), DialConfig{})
		go func() {
			p.want(opClose, string(code(4000, "done")))
			time.Sleep(time.Second)

			// What comes before the answer is dropped.
			p.send(frame(nil, opText, []byte("late")), closeFrame(4000, ""))
			p.closed()
		}()

		// Many at once wait for the first.
		start := time.Now()
		var wg sync.WaitGroup
		for range 3 {
			wg.Go(func() {
				if err := c.Close(4000, "done"); err != nil || time.Since(start) != time.Second {
					t.Errorf("Close = %v after %v, want nil after the answer", err, time.Since(start))
				}
			})
		}

		wg.Wait()
		if err := c.Close(CloseNormal, ""); err != nil {
			t.Errorf("a later Close = %v", err)
		}

		if err := readErr(t, c); !errors.Is(err, net.ErrClosed) {
			t.Errorf("Read after Close = %v", err)
		}

		if err := c.Write(t.Context(), Text, nil); !errors.Is(err, net.ErrClosed) {
			t.Errorf("Write after Close = %v", err)
		}
	})
}

// TestConnCloseUnanswered checks that Close waits two seconds and no more
// for a server that reads its close and says nothing, and for one that does
// not read at all, and then says so.
func TestConnCloseUnanswered(t *testing.T) {
	for _, reads := range []bool{true, false} {
		synctest.Test(t, func(t *testing.T) {
			c, p := pair(t, t.Context(), DialConfig{})
			if reads {
				go p.closed()
			}

			start := time.Now()
			err := c.Close(CloseNormal, "")
			if d := time.Since(start); err == nil || d != closeWait {
				t.Errorf("reads %v: Close = %v after %v", reads, err, d)
			}

			if again := c.Close(CloseNormal, ""); again == nil || again.Error() != err.Error() {
				t.Errorf("reads %v: a second Close = %v, want %v", reads, again, err)
			}
		})
	}
}

// TestConnCloseBad checks that a code nobody may send and a bad reason are
// refused, and that the connection goes on.
func TestConnCloseBad(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, p := pair(t, t.Context(), DialConfig{})
		for _, n := range []int{-1, 0, 999, 1004, 1005, 1006, 1015, 2000, 2999, 5000, 1000 + 1<<16} {
			if c.Close(n, "") == nil {
				t.Errorf("Close(%d) = nil", n)
			}
		}

		for _, reason := range []string{strings.Repeat("r", 124), "\xff"} {
			if c.Close(CloseNormal, reason) == nil {
				t.Errorf("Close with reason %.10q = nil", reason)
			}
		}

		go p.send(frame(nil, opText, []byte("still here")))
		wantRead(t, c, Text, "still here")

		// The longest reason fits.
		go p.answer()
		if err := c.Close(CloseNormal, strings.Repeat("r", 123)); err != nil {
			t.Errorf("Close = %v", err)
		}
	})
}

// TestConnCloseUnblocks checks that Close ends a Read, a Write waiting for
// its turn, and a Write nobody reads.
func TestConnCloseUnblocks(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, _ := pair(t, t.Context(), DialConfig{Write: time.Hour, Ping: time.Hour})
		var wg sync.WaitGroup
		start := time.Now()
		wg.Go(func() {
			if _, _, err := c.Read(t.Context()); !errors.Is(err, net.ErrClosed) || time.Since(start) != time.Minute {
				t.Errorf("Read = %v after %v", err, time.Since(start))
			}
		})
		for range 2 {
			wg.Go(func() {
				if err := c.Write(t.Context(), Text, []byte("x")); !errors.Is(err, net.ErrClosed) || time.Since(start) > time.Minute+closeWait {
					t.Errorf("Write = %v after %v", err, time.Since(start))
				}
			})
		}

		time.Sleep(time.Minute)
		if err := c.Close(CloseNormal, ""); err == nil {
			t.Error("Close = nil with no answer")
		}

		wg.Wait()
	})
}

// TestConnPeerClose checks the other side's close: the messages before it
// are read first, then its code and reason come back from every call, and
// it gets its code back.
func TestConnPeerClose(t *testing.T) {
	for _, tt := range []struct {
		payload, back []byte
		want          CloseError
	}{
		{code(1000, "bye"), code(1000, ""), CloseError{1000, "bye"}},
		{code(4999, ""), code(4999, ""), CloseError{4999, ""}},
		{nil, nil, CloseError{1005, ""}},
	} {
		synctest.Test(t, func(t *testing.T) {
			c, p := pair(t, t.Context(), DialConfig{})
			go func() {
				p.send(frame(nil, opText, []byte("one")), frame(nil, opBinary, []byte("two")), frame(nil, opClose, tt.payload))
				p.want(opClose, string(tt.back))
				p.closed()
			}()

			synctest.Wait()
			err := c.Write(t.Context(), Text, nil)
			if ce, ok := errors.AsType[*CloseError](err); !ok || *ce != tt.want {
				t.Errorf("Write = %v", err)
			}

			wantRead(t, c, Text, "one")
			wantRead(t, c, Binary, "two")
			for range 2 {
				err := readErr(t, c)
				if ce, ok := errors.AsType[*CloseError](err); !ok || *ce != tt.want {
					t.Errorf("Read = %v, want %+v", err, tt.want)
				}

				if tt.want.Reason != "" && strings.Contains(err.Error(), tt.want.Reason) {
					t.Errorf("the error quotes the other side: %v", err)
				}
			}

			if err := c.Close(CloseNormal, ""); err != nil {
				t.Errorf("Close = %v", err)
			}
		})
	}
}

// TestConnLost checks a connection that ends with no close, between frames
// and inside one.
func TestConnLost(t *testing.T) {
	for _, b := range [][]byte{nil, {0x81}, {0x81, 5, 'a'}} {
		synctest.Test(t, func(t *testing.T) {
			c, p := pair(t, t.Context(), DialConfig{})
			go func() {
				p.send(frame(nil, opText, []byte("last")), b)
				p.nc.Close()
			}()

			wantRead(t, c, Text, "last")
			if err := readErr(t, c); !errors.Is(err, io.ErrUnexpectedEOF) {
				t.Errorf("after %x, Read = %v", b, err)
			}

			if err := c.Close(CloseNormal, ""); err != nil {
				t.Errorf("Close = %v", err)
			}
		})
	}
}

// TestConnContext checks that the end of Dial's context ends the
// connection at once, for a Read and a Write under way too, with its cause.
func TestConnContext(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		why := errors.New("nobody listens any more")
		ctx, cancel := context.WithCancelCause(t.Context())
		c, p := pair(t, ctx, DialConfig{Ping: time.Hour, Write: time.Hour})
		var wg sync.WaitGroup
		start := time.Now()

		// The Read's own context ends with Dial's: the connection's end wins.
		child, stop := context.WithCancel(ctx)
		defer stop()
		wg.Go(func() {
			if _, _, err := c.Read(child); !errors.Is(err, why) || strings.Contains(err.Error(), "still open") {
				t.Errorf("Read = %v", err)
			}
		})
		wg.Go(func() {
			if err := c.Write(child, Text, []byte("x")); !errors.Is(err, why) || strings.Contains(err.Error(), "still open") {
				t.Errorf("Write = %v", err)
			}
		})

		time.Sleep(time.Minute)
		cancel(why)
		wg.Wait()
		p.closed()
		if d := time.Since(start); d != time.Minute {
			t.Errorf("ended after %v", d)
		}

		if err := readErr(t, c); !errors.Is(err, why) {
			t.Errorf("a later Read = %v", err)
		}

		if err := c.Close(CloseNormal, ""); err != nil {
			t.Errorf("Close = %v", err)
		}
	})
}

// TestConnContextRace checks that a Read and a Write whose context comes
// from Dial's never say that the connection is open when Dial's is done.
func TestConnContextRace(t *testing.T) {
	for range 500 {
		ctx, cancel := context.WithCancel(t.Context())
		child, stop := context.WithCancel(ctx)
		c, p := pair(t, ctx, DialConfig{})
		var wg sync.WaitGroup
		wg.Go(func() {
			if _, _, err := c.Read(child); err == nil || strings.Contains(err.Error(), "still open") {
				t.Errorf("Read = %v", err)
			}
		})
		wg.Go(func() {
			if err := c.Write(child, Text, nil); err == nil || strings.Contains(err.Error(), "still open") {
				t.Errorf("Write = %v", err)
			}
		})
		wg.Go(cancel)
		wg.Wait()
		c.Close(CloseNormal, "")
		p.nc.Close()
		stop()
	}
}

// TestConnReadContext checks that the end of a Read's context leaves the
// connection and the next message as they are, and says so.
func TestConnReadContext(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, p := pair(t, t.Context(), DialConfig{})
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()

		_, _, err := c.Read(ctx)
		if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "still open") {
			t.Errorf("Read = %v", err)
		}

		// A message that waits is not lost to a done context.
		p.send(frame(nil, opText, []byte("kept")))
		synctest.Wait()
		if _, _, err := c.Read(ctx); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("a second Read = %v", err)
		}

		wantRead(t, c, Text, "kept")
		go p.answer()
		c.Close(CloseNormal, "")
	})
}

// TestConnReadContextRace checks that no message is lost or comes twice
// when the context of a Read ends just as one arrives.
func TestConnReadContextRace(t *testing.T) {
	c, p := pair(t, t.Context(), DialConfig{})
	const n = 3000
	go func() {
		for i := range n {
			p.nc.Write(frame(nil, opText, fmt.Append(nil, i)))
		}

		p.nc.Write(closeFrame(1000, ""))
		p.answer()
	}()

	stopped := 0
	for want := 0; want < n; {
		ctx, cancel := context.WithCancel(t.Context())
		go cancel()
		_, b, err := c.Read(ctx)
		switch {
		case errors.Is(err, context.Canceled):
			stopped++
		case err != nil || string(b) != fmt.Sprint(want):
			t.Fatalf("Read = %s, %v; want %d", b, err, want)
		default:
			want++
		}
	}

	if _, ok := errors.AsType[*CloseError](readErr(t, c)); !ok {
		t.Error("the close was lost")
	}

	t.Logf("%d Reads stopped", stopped)
}

// TestConnCutNow checks that the end of Dial's context frees every call at
// once: a Read, a Write in the middle of its message, one waiting behind it,
// and a Close waiting for the server's.
func TestConnCutNow(t *testing.T) {
	for _, closing := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			c, _ := pair(t, ctx, DialConfig{Write: time.Hour, Ping: time.Hour})
			var wg sync.WaitGroup
			var cut time.Time
			freed := func(what string, err error, want error) {
				if !errors.Is(err, want) || time.Now() != cut {
					t.Errorf("closing %v: %s = %v, %v after the cut", closing, what, err, time.Since(cut))
				}
			}

			// The server reads nothing: the first Write is stuck, the second
			// waits for its turn.
			big := make([]byte, 1000)
			if closing {
				wg.Go(func() { freed("Write", c.Write(context.Background(), Binary, big), net.ErrClosed) })
				synctest.Wait()
				wg.Go(func() {
					if err := c.Close(CloseNormal, ""); err == nil || time.Now() != cut {
						t.Errorf("Close = %v, %v after the cut", err, time.Since(cut))
					}
				})
			} else {
				wg.Go(func() {
					_, _, err := c.Read(context.Background())
					freed("Read", err, context.Canceled)
				})
				for range 2 {
					wg.Go(func() { freed("Write", c.Write(context.Background(), Binary, big), context.Canceled) })
				}
			}

			time.Sleep(time.Second)
			cut = time.Now()
			cancel()
			wg.Wait()
		})
	}
}

// TestConnCutDrops checks that Read returns nothing any more after the end
// of Dial's context or a Close, also when the server closed before.
func TestConnCutDrops(t *testing.T) {
	for _, peerFirst := range []bool{false, true} {
		for _, byClose := range []bool{false, true} {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				c, p := pair(t, ctx, DialConfig{})
				p.send(frame(nil, opText, []byte("too late")))
				if peerFirst {
					p.send(closeFrame(1000, ""))
				}

				go p.answer()
				synctest.Wait()
				if byClose {
					c.Close(CloseNormal, "")
				} else {
					cancel()
				}

				if _, b, err := c.Read(context.Background()); err == nil {
					t.Errorf("server first %v, by Close %v: Read = %q", peerFirst, byClose, b)
				}
			})
		}
	}
}

// TestConnCloseFrees checks when Close frees the other calls: a Read and a
// Write waiting for its turn at once, a Write in the middle of its message
// after the two seconds at most, and that a later Write sends nothing and a
// message that comes meanwhile is not handed out.
func TestConnCloseFrees(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, p := pair(t, t.Context(), DialConfig{Write: time.Hour, Ping: time.Hour})
		var wg sync.WaitGroup
		start := time.Now()
		wg.Go(func() {
			if err := c.Write(t.Context(), Binary, []byte("stuck")); !errors.Is(err, net.ErrClosed) || time.Since(start) != closeWait {
				t.Errorf("the stuck Write = %v after %v", err, time.Since(start))
			}
		})
		synctest.Wait()
		wg.Go(func() {
			if err := c.Write(t.Context(), Text, []byte("next")); !errors.Is(err, net.ErrClosed) || time.Since(start) != 0 {
				t.Errorf("the waiting Write = %v after %v", err, time.Since(start))
			}
		})
		wg.Go(func() {
			if _, _, err := c.Read(t.Context()); !errors.Is(err, net.ErrClosed) || time.Since(start) != 0 {
				t.Errorf("Read = %v after %v", err, time.Since(start))
			}
		})
		synctest.Wait()
		wg.Go(func() {
			if err := c.Close(CloseNormal, ""); err == nil || time.Since(start) != closeWait {
				t.Errorf("Close = %v after %v", err, time.Since(start))
			}
		})
		synctest.Wait()

		// While Close waits, a message comes and a Write is called.
		p.send(frame(nil, opText, []byte("late")))
		if err := readErr(t, c); !errors.Is(err, net.ErrClosed) {
			t.Errorf("a later Read = %v", err)
		}

		if err := c.Write(t.Context(), Text, []byte("late")); !errors.Is(err, net.ErrClosed) || time.Since(start) != 0 {
			t.Errorf("a later Write = %v after %v", err, time.Since(start))
		}

		wg.Wait()
	})
}

// TestConnSecondRead checks that a Read beside another fails at once and
// leaves the first to get its message.
func TestConnSecondRead(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, p := pair(t, t.Context(), DialConfig{})
		go wantRead(t, c, Text, "first")
		synctest.Wait()
		if err := readErr(t, c); err != errReading {
			t.Errorf("a second Read = %v", err)
		}

		p.send(frame(nil, opText, []byte("first")))
		synctest.Wait()
		go p.answer()
		c.Close(CloseNormal, "")
	})
}

// TestConnWriteCut checks a Write cut short by its context and by Write:
// it says that the connection ended, and so does every later call.
func TestConnWriteCut(t *testing.T) {
	for _, byCtx := range []bool{true, false} {
		synctest.Test(t, func(t *testing.T) {
			c, p := pair(t, t.Context(), DialConfig{Write: time.Minute, Ping: time.Hour})
			ctx, want := t.Context(), os.ErrDeadlineExceeded
			if byCtx {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, time.Second)
				defer cancel()
				want = context.DeadlineExceeded
			}

			// The server takes the first bytes and no more.
			go io.ReadFull(p.nc, make([]byte, 100))
			start := time.Now()
			err := c.Write(ctx, Binary, make([]byte, 1000))
			d := time.Since(start)
			if !errors.Is(err, want) || !strings.Contains(err.Error(), "ended the connection") || byCtx != (d == time.Second) || d > time.Minute {
				t.Errorf("Write = %v after %v", err, d)
			}

			if err := c.Write(t.Context(), Text, nil); !errors.Is(err, net.ErrClosed) || !strings.Contains(err.Error(), "cut short") {
				t.Errorf("a later Write = %v", err)
			}

			if err := readErr(t, c); !errors.Is(err, net.ErrClosed) || !strings.Contains(err.Error(), "cut short") {
				t.Errorf("a later Read = %v", err)
			}

			p.closed()
		})
	}
}

// TestConnWriteLateCut checks that a context that ends just as its Write is
// done never cuts the next one.
func TestConnWriteLateCut(t *testing.T) {
	c, p := pair(t, t.Context(), DialConfig{})
	go p.answer()
	for range 3000 {
		ctx, cancel := context.WithCancel(t.Context())
		go cancel()
		err := c.Write(ctx, Text, []byte("first"))
		if err != nil && !strings.Contains(err.Error(), "still open") {
			// Cut for good reason: go on with a new connection.
			c, p = pair(t, t.Context(), DialConfig{})
			go p.answer()

			continue
		}

		if err := c.Write(t.Context(), Text, []byte("second")); err != nil {
			t.Fatalf("the next Write = %v", err)
		}
	}

	c.Close(CloseNormal, "")
}

// watched is a context that counts the watches set on it and stopped.
type watched struct {
	context.Context
	set, stopped atomic.Int32
}

// AfterFunc is what context.AfterFunc calls.
func (w *watched) AfterFunc(func()) func() bool {
	w.set.Add(1)

	return func() bool {
		w.stopped.Add(1)
		return true
	}
}

// Done returns a channel of its own, so package context calls AfterFunc.
func (w *watched) Done() <-chan struct{} { return make(chan struct{}) }

// TestConnUnwatch checks that a connection that ended leaves nothing on
// Dial's context, which may live as long as the app.
func TestConnUnwatch(t *testing.T) {
	w := &watched{Context: t.Context()}
	c, p := pair(t, w, DialConfig{})
	go p.answer()
	c.Close(CloseNormal, "")
	if w.set.Load() != 1 || w.stopped.Load() != 1 {
		t.Errorf("%d watches set, %d stopped", w.set.Load(), w.stopped.Load())
	}
}

// TestConnWriteWaits checks that a Write whose time or context ends while
// another writes sent nothing, and that the connection goes on.
func TestConnWriteWaits(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, p := pair(t, t.Context(), DialConfig{Write: time.Minute, Ping: time.Hour})

		// A pong nobody reads takes the turn, without a limit of its own.
		p.send(frame(nil, opPing, []byte("busy")))
		synctest.Wait()
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()

		for _, tt := range []struct {
			ctx  context.Context
			want error
		}{{ctx, context.DeadlineExceeded}, {ctx, context.DeadlineExceeded}, {t.Context(), os.ErrDeadlineExceeded}} {
			err := c.Write(tt.ctx, Text, []byte("lost"))
			if !errors.Is(err, tt.want) || !strings.Contains(err.Error(), "still open") {
				t.Errorf("Write = %v, want %v and still open", err, tt.want)
			}
		}

		// The server reads again: the pong, then the next message, whole.
		go func() {
			p.want(opPong, "busy")
			p.want(opText, "next")
			p.answer()
		}()

		if err := c.Write(t.Context(), Text, []byte("next")); err != nil {
			t.Errorf("Write = %v", err)
		}

		c.Close(CloseNormal, "")
	})
}

// unheard is a context whose end wakes nobody, as one that ends just as
// something else does.
type unheard struct {
	context.Context
	over atomic.Bool
}

// Done never fires.
func (u *unheard) Done() <-chan struct{} { return nil }

// Err returns why it ended.
func (u *unheard) Err() error {
	if u.over.Load() {
		return context.Canceled
	}

	return nil
}

// TestConnReason checks which reason Read and Write give when the connection
// is lost and Dial's context ends at about the same time: the context's when
// that was first, also when the loss is noticed before its end, and otherwise
// the one it had.
func TestConnReason(t *testing.T) {
	isClose := func(err error) bool {
		ce, ok := errors.AsType[*CloseError](err)
		return ok && ce.Code == CloseNormal
	}

	for name, tt := range map[string]struct {
		// before and after run before and after the context ends.
		before, after func(c *Conn, p *peer)
		want          func(error) bool
	}{
		"ctx, then closed on this side": {
			after: func(c *Conn, _ *peer) { c.raw.Close() },
			want:  func(err error) bool { return errors.Is(err, context.Canceled) },
		},
		"ctx, then closed by the server": {
			after: func(_ *Conn, p *peer) { p.nc.Close() },
			want:  func(err error) bool { return errors.Is(err, context.Canceled) },
		},
		"the server's close, then ctx": {
			before: func(_ *Conn, p *peer) { p.send(closeFrame(CloseNormal, "")) },
			want:   isClose,
		},
		"a broken frame, then ctx": {
			before: func(_ *Conn, p *peer) { p.send([]byte{0xF1, 0}) },
			want:   func(err error) bool { return err != nil && strings.Contains(err.Error(), "broke the protocol") },
		},
		"lost, then ctx": {
			before: func(_ *Conn, p *peer) { p.nc.Close() },
			want:   func(err error) bool { return errors.Is(err, io.ErrUnexpectedEOF) },
		},
		"a cut Write, then ctx": {
			before: func(c *Conn, p *peer) {
				ctx, cancel := context.WithTimeout(p.t.Context(), time.Second)
				defer cancel()

				c.Write(ctx, Text, []byte("cut"))
			},
			want: func(err error) bool { return errors.Is(err, errCut) },
		},
	} {
		synctest.Test(t, func(t *testing.T) {
			ctx := &unheard{Context: t.Context()}
			c, p := pair(t, ctx, DialConfig{})
			if tt.before != nil {
				tt.before(c, p)
				synctest.Wait()
			}

			ctx.over.Store(true)
			if tt.after != nil {
				tt.after(c, p)
				synctest.Wait()
			}

			if err := readErr(t, c); !tt.want(err) {
				t.Errorf("%s: Read = %v", name, err)
			}

			if err := c.Write(t.Context(), Text, nil); !tt.want(err) {
				t.Errorf("%s: Write = %v", name, err)
			}

			p.nc.Close()
			<-c.gone
		})
	}
}

// TestConnWriteTurnLate checks that a Write whose context ends just as its
// turn comes sends nothing and leaves the connection open.
func TestConnWriteTurnLate(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, p := pair(t, t.Context(), DialConfig{Ping: time.Hour})
		c.turn <- struct{}{}
		ctx := &unheard{Context: t.Context()}
		done := make(chan error)
		go func() { done <- c.Write(ctx, Text, []byte("late")) }()
		synctest.Wait()
		ctx.over.Store(true)
		c.give()
		if err := <-done; !errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), "still open") {
			t.Errorf("Write = %v", err)
		}

		go func() {
			p.want(opText, "next")
			p.answer()
		}()

		if err := c.Write(t.Context(), Text, []byte("next")); err != nil {
			t.Errorf("the next Write = %v", err)
		}

		c.Close(CloseNormal, "")
	})
}

// TestConnWriteBad checks what Write refuses before it sends anything.
func TestConnWriteBad(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, p := pair(t, t.Context(), DialConfig{})
		if c.Write(t.Context(), Text, []byte("\xff")) == nil || c.Write(t.Context(), 0, nil) == nil || c.Write(t.Context(), Kind(opClose), nil) == nil {
			t.Error("Write took bad text or a bad kind")
		}

		go func() {
			p.want(opBinary, "\xff")
			p.answer()
		}()

		if err := c.Write(t.Context(), Binary, []byte("\xff")); err != nil {
			t.Error(err)
		}

		c.Close(CloseNormal, "")
	})
}

// TestConnMask checks that each frame is masked with a key of its own, that
// the caller's bytes stay as they are, and every length form, at the edges
// of the parts a message is written in.
func TestConnMask(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, p := pair(t, t.Context(), DialConfig{})
		sizes := []int{0, 1, 125, 126, 65535, 65536, part - 1, part, part + 1, 3*part + 5}
		got := make(chan sent, len(sizes))
		go func() {
			for range sizes {
				f, _ := p.next()
				got <- f
			}

			p.answer()
		}()

		keys := map[[4]byte]bool{}
		for _, n := range sizes {
			b := bytes.Repeat([]byte("velocity"), n/8+1)[:n]
			before := bytes.Clone(b)
			if err := c.Write(t.Context(), Binary, b); err != nil {
				t.Fatal(err)
			}

			f := <-got
			if !bytes.Equal(b, before) {
				t.Errorf("%d bytes: Write changed the caller's slice", n)
			}

			if !f.fin || !f.masked || f.op != opBinary || !bytes.Equal(f.p, b) {
				t.Errorf("%d bytes arrived as %d, op %x, fin %v, masked %v", n, len(f.p), f.op, f.fin, f.masked)
			}

			if keys[f.key] || f.key == [4]byte{} {
				t.Errorf("%d bytes: key %x is not a new one", n, f.key)
			}

			keys[f.key] = true
		}

		c.Close(CloseNormal, "")
	})
}

// TestConnPing checks that the client pings every Ping and that a server
// that answers stays connected, and one that says nothing for twice Ping is
// dead.
func TestConnPing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, p := pair(t, t.Context(), DialConfig{Ping: time.Second})
		start := time.Now()
		go func() {
			for range 10 {
				p.want(opPing, "")
				p.send(frame(nil, opPong, nil))
			}

			p.closed()
		}()

		err := readErr(t, c)
		if d := time.Since(start); !errors.Is(err, os.ErrDeadlineExceeded) || d != 12*time.Second {
			t.Errorf("Read = %v after %v, want the end 2s after the last pong", err, d)
		}

		if err := c.Close(CloseNormal, ""); err != nil || time.Since(start) != 12*time.Second {
			t.Errorf("Close = %v", err)
		}
	})
}

// TestConnSlowPeer checks that a server that does not read, and so holds up
// a ping, stays connected for as long as Write allows while it sends.
func TestConnSlowPeer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, p := pair(t, t.Context(), DialConfig{Ping: time.Second, Write: time.Minute})
		go func() {
			for range 20 {
				p.send(frame(nil, opText, []byte("out")))
				time.Sleep(time.Second)
			}

			p.answer()
		}()

		for range 20 {
			wantRead(t, c, Text, "out")
		}

		time.Sleep(time.Second)
		if err := c.Close(CloseNormal, ""); err != nil {
			t.Errorf("Close = %v", err)
		}
	})
}

// TestConnDeafPeer checks that a ping nobody reads ends the connection in
// the end, also while the server sends, and that Read returns what came
// before that.
func TestConnDeafPeer(t *testing.T) {
	for _, write := range []time.Duration{time.Second, time.Minute} {
		synctest.Test(t, func(t *testing.T) {
			const ping = 10 * time.Second
			c, p := pair(t, t.Context(), DialConfig{Ping: ping, Write: write})
			start := time.Now()
			go func() {
				for {
					if _, err := p.nc.Write(frame(nil, opText, []byte("out"))); err != nil {
						return
					}

					time.Sleep(time.Second)
				}
			}()

			<-c.done
			if d, want := time.Since(start), ping+max(write, 2*ping); d != want {
				t.Errorf("Write %v: ended after %v, want %v", write, d, want)
			}

			wantRead(t, c, Text, "out")
			var err error
			for err == nil {
				_, _, err = c.Read(t.Context())
			}

			if !errors.Is(err, os.ErrDeadlineExceeded) || !strings.Contains(err.Error(), "read nothing") {
				t.Errorf("Write %v: Read = %v", write, err)
			}

			// Let the server see the end.
			time.Sleep(2 * time.Second)
		})
	}
}

// stuck is a connection whose reads wait until it is closed and mind no
// deadline, as crypto/tls does when it waits for the lock a write holds.
type stuck struct {
	net.Conn
	closed chan struct{}
	once   sync.Once
}

// Read waits for Close.
func (s *stuck) Read([]byte) (int, error) {
	<-s.closed
	return 0, net.ErrClosed
}

// Close frees the read.
func (s *stuck) Close() error {
	s.once.Do(func() { close(s.closed) })
	return s.Conn.Close()
}

// TestConnReaderStuck checks that a reader no deadline reaches holds up
// neither Close nor the end of a silent connection, and that a server that
// reads nothing meanwhile changes nothing about it.
func TestConnReaderStuck(t *testing.T) {
	for _, closing := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			cfg, _ := DialConfig{Ping: time.Minute, Write: time.Hour}.filled()
			mine, theirs := net.Pipe()
			defer theirs.Close()

			nc := &stuck{Conn: mine, closed: make(chan struct{})}
			c := open(t.Context(), nc, nc, "", cfg)
			start := time.Now()
			if closing {
				if err := c.Close(CloseNormal, ""); err == nil || time.Since(start) != closeWait {
					t.Errorf("Close = %v after %v", err, time.Since(start))
				}

				return
			}

			// A Write is stuck too, and ends with the connection.
			go func() {
				if err := c.Write(t.Context(), Binary, []byte("x")); !errors.Is(err, os.ErrDeadlineExceeded) {
					t.Errorf("Write = %v", err)
				}
			}()

			if err := readErr(t, c); !errors.Is(err, os.ErrDeadlineExceeded) || time.Since(start) != 2*time.Minute {
				t.Errorf("Read = %v after %v", err, time.Since(start))
			}

			<-c.gone
			if time.Since(start) != 2*time.Minute {
				t.Errorf("gone after %v", time.Since(start))
			}
		})
	}
}

// TestConnNothingAfterCut checks that nothing follows a message that was cut
// in the middle, however it was cut and whatever else goes on: the server
// would take it for the rest of the message.
func TestConnNothingAfterCut(t *testing.T) {
	const taken = 20
	for _, by := range []string{"Write", "its ctx", "Dial's ctx", "the network"} {
		for _, beside := range []string{"nothing", "Close", "the server's close", "a ping"} {
			t.Run(by+", "+beside, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					cfg, _ := DialConfig{Write: time.Second, Ping: time.Hour}.filled()
					life, cut := context.WithCancel(t.Context())
					defer cut()
					mine, theirs := net.Pipe()
					nc := &halfway{Conn: mine, stop: make(chan struct{})}
					c := open(life, nc, nc, "", cfg)
					ctx, cancel := context.WithCancel(t.Context())
					defer cancel()

					// The server takes the first bytes.
					wrote := make(chan error, 1)
					go func() { wrote <- c.Write(ctx, Binary, make([]byte, 1000)) }()
					if _, err := io.ReadFull(theirs, make([]byte, taken)); err != nil {
						t.Fatal(err)
					}

					// Meanwhile something else has a frame to send.
					switch beside {
					case "Close":
						go c.Close(CloseNormal, "bye")
					case "the server's close":
						theirs.Write(closeFrame(1000, ""))
					case "a ping":
						theirs.Write(frame(nil, opPing, []byte("p")))
					}

					synctest.Wait()

					// Cut the Write, then read what else comes.
					switch by {
					case "its ctx":
						cancel()
					case "Dial's ctx":
						cut()
					case "the network":
						close(nc.stop)
					}

					if err := <-wrote; err == nil {
						t.Error("the Write went through")
					}

					theirs.SetReadDeadline(time.Now().Add(time.Minute))
					if rest, _ := io.ReadAll(theirs); len(rest) != 0 {
						t.Errorf("behind the cut message came % x", rest)
					}

					theirs.Close()
				})
			})
		}
	}
}

// halfway is a connection that loses the write under way when stop closes,
// as one the network fails, and could write again.
type halfway struct {
	net.Conn
	stop chan struct{}
	lost atomic.Bool
}

// Write writes p, or fails once stop closed under it.
func (h *halfway) Write(p []byte) (int, error) {
	done := make(chan struct{})
	watched := make(chan struct{})
	go func() {
		defer close(watched)

		select {
		case <-h.stop:
			if h.lost.CompareAndSwap(false, true) {
				h.Conn.SetWriteDeadline(time.Unix(1, 0))
			}
		case <-done:
		}
	}()

	n, err := h.Conn.Write(p)
	close(done)
	<-watched
	if err != nil && h.lost.Load() {
		h.Conn.SetWriteDeadline(time.Time{})
		return n, errors.New("reset")
	}

	return n, err
}

// TestConnWriteUnread checks a Write whose turn came and of which the server
// read nothing: it ends the connection too, and says so.
func TestConnWriteUnread(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, p := pair(t, t.Context(), DialConfig{Ping: time.Hour})
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()

		if err := c.Write(ctx, Text, []byte("x")); !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "ended the connection") {
			t.Errorf("Write = %v", err)
		}

		if err := c.Write(t.Context(), Text, []byte("x")); !errors.Is(err, net.ErrClosed) {
			t.Errorf("a later Write = %v", err)
		}

		p.closed()
	})
}

// buffered returns a client's connection as pair does, with a buffer of n
// writes between the two ends, as the network's own: a write returns once it
// is in there, also when the server is gone.
func buffered(t *testing.T, cfg DialConfig, n int) (*Conn, *peer) {
	t.Helper()

	c, p := pair(t, t.Context(), cfg)
	far, near := net.Pipe()
	from, parts := p.nc, make(chan []byte, n)
	go func() {
		defer close(parts)

		b := make([]byte, part)
		for {
			n, err := from.Read(b)
			if err != nil {
				return
			}

			parts <- bytes.Clone(b[:n])
		}
	}()

	go func() {
		defer near.Close()

		for b := range parts {
			near.Write(b)
		}
	}()

	go io.Copy(from, near)
	t.Cleanup(func() { far.Close() })
	p.nc, p.br = far, bufio.NewReader(far)

	return c, p
}

// TestConnDeadWhileWriting checks that a server that went away is found dead
// twice Ping after its last bytes, whatever the app writes meanwhile and
// however large, though every write gets as far as this side's buffer, or
// sticks once that is full.
func TestConnDeadWhileWriting(t *testing.T) {
	const ping = 8 * time.Second
	for _, size := range []int{0, part, part + 1, 100 << 10} {
		for _, every := range []time.Duration{0, ping / 10, ping / 2, ping, ping + ping/2} {
			for _, writers := range []int{1, 8} {
				synctest.Test(t, func(t *testing.T) {
					c, p := buffered(t, DialConfig{Ping: ping, Write: time.Hour}, 100)
					go func() {
						for range 3 {
							for {
								f, err := p.next()
								if err != nil {
									t.Errorf("the server's read: %v", err)
									return
								}

								if f.op == opPing {
									break
								}
							}

							p.send(frame(nil, opPong, nil))
						}
					}()

					var wg sync.WaitGroup
					for range writers {
						wg.Go(func() {
							// One after the other begins once the server is
							// gone: one that reads them all would keep the
							// fake clock still.
							if every == 0 {
								time.Sleep(3*ping + ping/3)
							}

							for c.Write(t.Context(), Binary, make([]byte, size)) == nil {
								time.Sleep(every)
							}
						})
					}

					start := time.Now()
					<-c.done
					if d := time.Since(start); d != 5*ping {
						t.Errorf("%d writers of %d bytes every %v: dead after %v, want twice Ping after the pong at %v", writers, size, every, d, 3*ping)
					}

					p.nc.Close()
					wg.Wait()
				})
			}
		}
	}
}

// TestConnLongWrite checks that a message that takes longer than twice Ping
// to go out does not end the connection while the server reads it, though
// no ping can go out and nothing comes back meanwhile. The same goes for many
// in a row, and for several writers at once, whose messages all go before
// the ping.
func TestConnLongWrite(t *testing.T) {
	for _, tt := range []struct{ writers, messages, parts int }{{1, 1, 100}, {1, 10, 50}, {8, 5, 20}, {40, 10, 1}} {
		for _, buffer := range []int{0, 3} {
			synctest.Test(t, func(t *testing.T) {
				const ping = time.Second
				c, p := buffered(t, DialConfig{Ping: ping, Write: time.Hour}, buffer)

				// The server takes a tenth of Ping for each part.
				p.br = bufio.NewReaderSize(slow{p.nc, ping / 10}, part)
				var got atomic.Int32
				go func() {
					for {
						f, err := p.next()
						if err != nil {
							return
						}

						switch f.op {
						case opPing:
							p.nc.Write(frame(nil, opPong, nil))
						case opBinary:
							got.Add(1)
						}
					}
				}()

				start := time.Now()
				var wg sync.WaitGroup
				for range tt.writers {
					wg.Go(func() {
						for range tt.messages {
							if err := c.Write(t.Context(), Binary, make([]byte, tt.parts*part-14)); err != nil {
								t.Errorf("%+v, buffer of %d: Write = %v after %v", tt, buffer, err, time.Since(start))
								return
							}
						}
					})
				}

				wg.Wait()
				if d := time.Since(start); d < 7*ping {
					t.Errorf("%+v: all went out in %v, too fast to show anything", tt, d)
				}

				time.Sleep(10 * ping)
				if n := int(got.Load()); c.ended() != nil || n != tt.writers*tt.messages {
					t.Errorf("%+v, buffer of %d: the server got %d messages, the connection ended with %v", tt, buffer, n, c.ended())
				}

				p.nc.Close()
				<-c.gone
			})
		}
	}
}

// slow is a connection each read of which takes a while.
type slow struct {
	net.Conn
	each time.Duration
}

// Read waits, then reads.
func (s slow) Read(p []byte) (int, error) {
	time.Sleep(s.each)
	return s.Conn.Read(p)
}

// late is a connection whose writes return a while after the other side has
// them, and so can have answered.
type late struct{ net.Conn }

// Write writes p, then waits.
func (l late) Write(p []byte) (int, error) {
	n, err := l.Conn.Write(p)
	time.Sleep(time.Millisecond)

	return n, err
}

// TestConnEarlyPong checks that an answer read before the write of its ping
// returned counts as one: a long message behind it, which holds up the next
// ping, does not end the connection.
func TestConnEarlyPong(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const ping = time.Second
		cfg, _ := DialConfig{Ping: ping, Write: time.Hour}.filled()
		mine, theirs := net.Pipe()
		c := open(t.Context(), late{mine}, mine, "", cfg)
		p := &peer{t: t, nc: theirs, br: bufio.NewReaderSize(theirs, part)}
		var server sync.WaitGroup
		server.Go(func() {
			p.want(opPing, "")
			p.send(frame(nil, opPong, nil))

			// The message comes next, a part every half Ping.
			p.br.Reset(slow{theirs, ping / 2})
			p.answer()
		})

		time.Sleep(ping + ping/10)
		start := time.Now()
		if err := c.Write(t.Context(), Binary, make([]byte, 10*part)); err != nil || time.Since(start) < 4*ping {
			t.Errorf("Write = %v after %v", err, time.Since(start))
		}

		theirs.Close()
		<-c.gone
		server.Wait()
	})
}

// TestConnLongWriteStuck checks that a long message does not hide a server
// that stops reading it: it is dead one Ping after the message last moved,
// and not before twice Ping.
func TestConnLongWriteStuck(t *testing.T) {
	for _, tt := range []struct {
		parts int
		want  time.Duration
	}{{1, 2 * time.Second}, {10, 6 * time.Second}} {
		synctest.Test(t, func(t *testing.T) {
			c, p := pair(t, t.Context(), DialConfig{Ping: time.Second, Write: time.Hour})
			go func() {
				io.ReadFull(p.nc, make([]byte, 14))
				for range tt.parts {
					time.Sleep(time.Second / 2)
					io.ReadFull(p.nc, make([]byte, part))
				}
			}()

			start := time.Now()
			if err := c.Write(t.Context(), Binary, make([]byte, 40*part)); !errors.Is(err, os.ErrDeadlineExceeded) || time.Since(start) != tt.want {
				t.Errorf("%d parts: Write = %v after %v", tt.parts, err, time.Since(start))
			}
		})
	}
}

// TestConnMute checks a server that reads all there is and says nothing: it
// is dead one Ping after the first ping got out behind the message under
// way, though the app goes on with the next.
func TestConnMute(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const ping = time.Second
		c, p := pair(t, t.Context(), DialConfig{Ping: ping, Write: time.Hour})
		p.br = bufio.NewReaderSize(slow{p.nc, ping / 5}, part)
		var asked time.Time
		var wg sync.WaitGroup
		wg.Go(func() {
			for {
				f, err := p.next()
				if err != nil {
					return
				}

				if f.op == opPing && asked.IsZero() {
					asked = time.Now()
				}
			}
		})

		var err error
		for err == nil {
			err = c.Write(t.Context(), Binary, make([]byte, 20*part))
		}

		end := time.Now()
		wg.Wait()
		if d := end.Sub(asked); !errors.Is(err, os.ErrDeadlineExceeded) || d != ping {
			t.Errorf("Write = %v, %v after the first ping", err, d)
		}
	})
}

// deadlines is a connection that keeps the last write deadline.
type deadlines struct {
	net.Conn
	mu   sync.Mutex
	last time.Time
	set  int
}

// SetWriteDeadline keeps t.
func (d *deadlines) SetWriteDeadline(t time.Time) error {
	d.mu.Lock()
	d.last = t
	d.set++
	d.mu.Unlock()

	return d.Conn.SetWriteDeadline(t)
}

// TestConnNoDeadlineLeft checks that a message and a ping leave no write
// deadline behind: crypto/tls answers a server's new key while it reads, and
// a past deadline would fail that and every later Write.
func TestConnNoDeadlineLeft(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg, _ := DialConfig{Ping: time.Second}.filled()
		mine, theirs := net.Pipe()
		nc := &deadlines{Conn: mine}
		c := open(t.Context(), nc, mine, "", cfg)
		go io.Copy(io.Discard, theirs)
		if err := c.Write(t.Context(), Text, []byte("x")); err != nil {
			t.Error(err)
		}

		// The Write, then a ping.
		for i := range 2 {
			synctest.Wait()
			nc.mu.Lock()
			if nc.set < 2*(i+1) || !nc.last.IsZero() {
				t.Errorf("after write %d: %d deadlines set, the last %v", i+1, nc.set, nc.last)
			}

			nc.mu.Unlock()
			time.Sleep(time.Second)
		}

		theirs.Close()
	})
}

// TestConnHugePing checks that the longest Ping does not end a connection at
// once.
func TestConnHugePing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, p := pair(t, t.Context(), DialConfig{Ping: math.MaxInt64, Write: math.MaxInt64})
		time.Sleep(24 * time.Hour)
		go p.send(frame(nil, opText, []byte("still here")))
		wantRead(t, c, Text, "still here")
		go func() {
			p.want(opText, "me too")
			p.answer()
		}()

		if err := c.Write(t.Context(), Text, []byte("me too")); err != nil {
			t.Error(err)
		}

		c.Close(CloseNormal, "")
	})
}

// TestConnMemoryAsItComes checks that a frame's header alone makes a client
// take 1 MiB at most, however long it says the frame is.
func TestConnMemoryAsItComes(t *testing.T) {
	c, p := pair(t, t.Context(), DialConfig{MaxMessage: maxMaxMessage})
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	p.send(binary.BigEndian.AppendUint64([]byte{0x82, 127}, maxMaxMessage), make([]byte, 100))
	runtime.ReadMemStats(&after)
	if n := after.TotalAlloc - before.TotalAlloc; n > 4<<20 {
		t.Errorf("100 bytes of a message took %d KiB", n>>10)
	}

	p.nc.Close()
	<-c.gone
}

// TestConnBigMessage checks that big messages come whole, in one frame and
// in uneven ones, and that one in a single frame takes no more memory than
// it needs once it is there.
func TestConnBigMessage(t *testing.T) {
	const size = 5<<20 + 3
	want := bytes.Repeat([]byte("velocity"), size/8+1)[:size]
	for _, cuts := range [][]int{{size}, {1, size}, {eager + 1, 2*eager + 5, 4*eager + 7, size}} {
		c, p := pair(t, t.Context(), DialConfig{MaxMessage: size + perMessage})
		go func() {
			at := 0
			for i, to := range cuts {
				op := byte(opCont)
				if i == 0 {
					op = opBinary
				}

				p.nc.Write(wire(to == size, 0, op, want[at:to], false))
				at = to
			}
		}()

		_, b, err := c.Read(t.Context())
		if err != nil || !bytes.Equal(b, want) {
			t.Errorf("cuts %v: %d bytes, %v", cuts, len(b), err)
		}

		if len(cuts) == 1 && cap(b) > size+size/100 {
			t.Errorf("a message of %d bytes holds %d", size, cap(b))
		}

		p.nc.Close()
		<-c.gone
	}
}

// TestConnPrint checks that printing a Conn shows no message, and reads
// nothing that changes meanwhile.
func TestConnPrint(t *testing.T) {
	c, p := pair(t, t.Context(), DialConfig{})
	var wg sync.WaitGroup
	wg.Go(func() {
		for range 200 {
			p.nc.Write(frame(nil, opText, []byte("hunter2")))
		}
	})
	mark := strings.Trim(fmt.Sprint([]byte("hunter2")), "[]")
	for range 200 {
		for _, f := range []string{"%v", "%+v", "%#v", "%x"} {
			if s := fmt.Sprintf(f, c); strings.Contains(s, "hunter2") || strings.Contains(s, mark) || len(s) > 100 {
				t.Fatalf("%s of a Conn = %s", f, s)
			}
		}
	}

	wg.Wait()
	p.nc.Close()
	<-c.gone
}

// TestConnPongs checks that pings are answered in order while the app
// neither reads nor writes, and that a flood nobody reads the answers of is
// bounded, with the last ones answered.
func TestConnPongs(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, p := pair(t, t.Context(), DialConfig{Ping: time.Hour})
		go func() {
			for i := range 10 {
				p.send(frame(nil, opPing, []byte{byte(i)}))
			}
		}()

		for i := range 10 {
			p.want(opPong, string([]byte{byte(i)}))
		}

		// The first answer is being written; of the rest the last stay.
		for i := range 100 {
			p.send(frame(nil, opPing, []byte{byte(i)}))
			synctest.Wait()
		}

		p.want(opPong, "\x00")
		for i := 100 - maxPongs; i < 100; i++ {
			p.want(opPong, string([]byte{byte(i)}))
		}

		go p.answer()
		c.Close(CloseNormal, "")
	})
}

// TestConnSlowApp checks an app that does not read for a long time: pings
// are answered as long as the messages fit in MaxMessage, no more than that
// is read, and the connection is not taken for dead. A server that went
// away meanwhile is noticed after the messages are read.
func TestConnSlowApp(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const max = 1 << 10
		c, p := pair(t, t.Context(), DialConfig{Ping: time.Second, MaxMessage: max})
		go func() {
			for {
				if _, err := p.next(); err != nil {
					return
				}
			}
		}()

		// Send 100-byte messages, more than the client holds.
		var n atomic.Int32
		go func() {
			for {
				if _, err := p.nc.Write(frame(nil, opBinary, make([]byte, 100))); err != nil {
					return
				}

				n.Add(1)
			}
		}()

		time.Sleep(time.Hour)
		if err := c.ended(); err != nil {
			t.Fatalf("the connection ended while the app was busy: %v", err)
		}

		// The queue, one in hand, and what the read buffer took.
		c.mu.Lock()
		held := c.held
		c.mu.Unlock()
		if held > max || int(n.Load()) > max/(100+perMessage)+1+4096/102+1 {
			t.Errorf("holds %d bytes of %d messages, want at most %d", held, n.Load(), max)
		}

		// Read a few; the rest of the stream comes.
		for range 200 {
			wantRead(t, c, Binary, string(make([]byte, 100)))
		}

		// End it from the server: the flood would keep the fake clock still.
		p.nc.Close()
	})
}

// TestConnDeadBehindMessages checks that a server that went silent while
// the messages it sent wait is noticed twice Ping after the queue is read.
func TestConnDeadBehindMessages(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, p := pair(t, t.Context(), DialConfig{Ping: time.Second, MaxMessage: 1000})
		go p.closed()
		p.send(frame(nil, opBinary, make([]byte, 900)), frame(nil, opBinary, make([]byte, 900)))
		time.Sleep(time.Hour)
		for range 2 {
			wantRead(t, c, Binary, string(make([]byte, 900)))
		}

		start := time.Now()
		if err := readErr(t, c); !errors.Is(err, os.ErrDeadlineExceeded) || time.Since(start) != 2*time.Second {
			t.Errorf("Read = %v after %v", err, time.Since(start))
		}
	})
}

// TestConnTinyFlood checks that empty and 1-byte messages count against the
// memory a connection holds.
func TestConnTinyFlood(t *testing.T) {
	for _, msg := range []string{"", "x"} {
		synctest.Test(t, func(t *testing.T) {
			c, p := pair(t, t.Context(), DialConfig{Ping: time.Hour, MaxMessage: 1 << 10})
			go func() {
				for {
					if _, err := p.nc.Write(frame(nil, opText, []byte(msg))); err != nil {
						return
					}
				}
			}()

			synctest.Wait()
			c.mu.Lock()
			n := len(c.msgs)
			c.mu.Unlock()
			if n == 0 || n > 1<<10/perMessage {
				t.Errorf("%d messages of %q wait, want at most %d", n, msg, 1<<10/perMessage)
			}

			wantRead(t, c, Text, msg)
			p.nc.Close()
		})
	}
}

// TestConnMaxMessage checks that MaxMessage holds for a whole message, its
// fragments together, and that a big one is refused by its header, before
// its bytes are there or memory is taken.
func TestConnMaxMessage(t *testing.T) {
	part := func(fin bool, op byte, n int) []byte { return wire(fin, 0, op, make([]byte, n), false) }
	for name, tt := range map[string]struct {
		send [][]byte
		ok   bool
	}{
		"exact":              {[][]byte{part(true, opBinary, 1000)}, true},
		"exact in fragments": {[][]byte{part(false, opBinary, 999), part(false, opCont, 0), part(true, opCont, 1)}, true},
		"one over":           {[][]byte{part(true, opBinary, 1001)}, false},
		"fragments over":     {[][]byte{part(false, opBinary, 999), part(false, opCont, 1), part(true, opCont, 1)}, false},
		"a huge header":      {[][]byte{{0x82, 127, 0x7f, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff}}, false},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c, p := pair(t, t.Context(), DialConfig{MaxMessage: 1000})
				go func() {
					// The client may stop reading: the rest of a refused message is lost.
					for _, b := range tt.send {
						p.nc.Write(b)
					}
				}()

				if tt.ok {
					wantRead(t, c, Binary, string(make([]byte, 1000)))
					go p.answer()
					c.Close(CloseNormal, "")

					return
				}

				if err := readErr(t, c); !strings.Contains(err.Error(), "over MaxMessage") {
					t.Errorf("Read = %v", err)
				}

				p.want(opClose, string(code(codeTooBig, "a message over the limit")))
				p.nc.Close()
			})
		})
	}
}

// deaf is a connection whose writes fail once told to, as after a reset,
// while what came before can still be read.
type deaf struct {
	net.Conn
	fails atomic.Bool
}

// Write fails or writes p.
func (d *deaf) Write(p []byte) (int, error) {
	if d.fails.Load() {
		return 0, errors.New("reset")
	}

	return d.Conn.Write(p)
}

// TestConnWriteFails checks a Write the network fails: it and the next say
// so, and Read still returns what the other side sent, its close included.
func TestConnWriteFails(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg, _ := DialConfig{}.filled()
		mine, theirs := net.Pipe()
		nc := &deaf{Conn: mine}
		c := open(t.Context(), nc, mine, "", cfg)
		p := &peer{t: t, nc: theirs, br: bufio.NewReader(theirs)}
		nc.fails.Store(true)
		for range 2 {
			if err := c.Write(t.Context(), Text, nil); err == nil || !strings.Contains(err.Error(), "Write failed: reset") {
				t.Errorf("Write = %v", err)
			}
		}

		p.send(frame(nil, opText, []byte("status")), closeFrame(1000, ""))
		wantRead(t, c, Text, "status")
		if _, ok := errors.AsType[*CloseError](readErr(t, c)); !ok {
			t.Error("the close was lost")
		}

		c.Close(CloseNormal, "")
	})
}

// TestConnCloseBroken checks that Close does not wait for an answer to a
// close it cannot send.
func TestConnCloseBroken(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg, _ := DialConfig{}.filled()
		mine, theirs := net.Pipe()
		defer theirs.Close()

		nc := &deaf{Conn: mine}
		nc.fails.Store(true)
		c := open(t.Context(), nc, mine, "", cfg)
		start := time.Now()
		if err := c.Close(CloseNormal, ""); err == nil || time.Since(start) != 0 {
			t.Errorf("Close = %v after %v", err, time.Since(start))
		}
	})
}

// TestConnReads checks that what a Read returned stays as it is when the
// next messages come.
func TestConnReads(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, p := pair(t, t.Context(), DialConfig{})
		go func() {
			for i := range 50 {
				p.send(frame(nil, opText, fmt.Append(nil, "message ", i)))
			}

			p.answer()
		}()

		var got [][]byte
		for range 50 {
			_, b, err := c.Read(t.Context())
			if err != nil {
				t.Fatal(err)
			}

			got = append(got, b)
		}

		for i, b := range got {
			if string(b) != fmt.Sprint("message ", i) {
				t.Errorf("message %d is now %q", i, b)
			}
		}

		c.Close(CloseNormal, "")
	})
}

// TestConnCrossingCloses checks two closes sent at the same time: each side
// still gets the other's.
func TestConnCrossingCloses(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, p := pair(t, t.Context(), DialConfig{Ping: time.Hour})

		// This side's close waits to be read when the server's comes.
		done := make(chan error)
		go func() { done <- c.Close(CloseNormal, "") }()
		synctest.Wait()
		p.send(closeFrame(1001, ""))
		time.Sleep(time.Second)
		p.want(opClose, string(code(1000, "")))
		if err := <-done; err != nil {
			t.Errorf("Close = %v", err)
		}
	})
}

// TestConnTexts checks the error texts, which name no address or byte of
// the other side.
func TestConnTexts(t *testing.T) {
	if got := (&CloseError{Code: 1011, Reason: "s3cr3t"}).Error(); got != "websocket: the other side closed with 1011" {
		t.Errorf("CloseError = %q", got)
	}
}
