package resp

import (
	"bufio"
	"cmp"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"math/big"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.vel.build/velocity/config"
)

// server is a fake server on 127.0.0.1 that runs handle on each connection.
type server struct {
	// ln is the listener.
	ln net.Listener
	// accepts counts the connections taken.
	accepts atomic.Int64
	// open counts the connections open now, and peak the most at once.
	open, peak atomic.Int64
}

// serve starts a server and stops it when the test ends.
func serve(t *testing.T, handle func(c net.Conn)) *server {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	return start(t, ln, handle)
}

// start runs the accept loop on ln until the test ends, and waits for every
// handler.
func start(t *testing.T, ln net.Listener, handle func(c net.Conn)) *server {
	s := &server{ln: ln}
	var wg sync.WaitGroup
	var mu sync.Mutex
	var conns []net.Conn
	wg.Go(func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}

			mu.Lock()
			conns = append(conns, c)
			mu.Unlock()
			s.accepts.Add(1)
			n := s.open.Add(1)
			for p := s.peak.Load(); n > p && !s.peak.CompareAndSwap(p, n); p = s.peak.Load() {
			}

			wg.Go(func() {
				defer s.open.Add(-1)
				defer c.Close()
				handle(c)
			})
		}
	})

	t.Cleanup(func() {
		_ = ln.Close()
		mu.Lock()
		for _, c := range conns {
			_ = c.Close()
		}

		mu.Unlock()
		wg.Wait()
	})

	return s
}

// addr returns the server's address.
func (s *server) addr() string { return s.ln.Addr().String() }

// commands answers each command on c with reply(args) until c ends.
func commands(reply func(args []string) string) func(c net.Conn) {
	return func(c net.Conn) {
		r := NewReader(bufio.NewReader(c), 1<<20)
		for {
			cmd, err := r.Read()
			if err != nil {
				return
			}

			args := make([]string, len(cmd.Array))
			for i, a := range cmd.Array {
				args[i] = string(a.Str)
			}

			if _, err := io.WriteString(c, reply(args)); err != nil {
				return
			}
		}
	}
}

// pong answers PING with +PONG and anything else with +OK.
func pong(args []string) string {
	if args[0] == "PING" {
		return "+PONG\r\n"
	}

	return "+OK\r\n"
}

// pool returns a pool for addr, closed when the test ends.
func pool(t *testing.T, opts Options) *Pool {
	t.Helper()
	opts.MaxConns = cmp.Or(opts.MaxConns, 4)
	opts.Timeout = cmp.Or(opts.Timeout, 2*time.Second)
	opts.MaxBulk = cmp.Or(opts.MaxBulk, 1<<20)
	p := NewPool(opts)
	t.Cleanup(func() { _ = p.Close() })

	return p
}

// ping runs PING and fails the test unless the reply is PONG.
func ping(t *testing.T, p *Pool) {
	t.Helper()
	rep, err := p.Do(t.Context(), AppendCommand(nil, "PING"), 1)
	if err != nil || string(rep[0].Str) != "PONG" {
		t.Fatalf("PING = %+v, %v", rep, err)
	}
}

// TestDo checks one command and a pipeline of two, on one connection.
func TestDo(t *testing.T) {
	s := serve(t, commands(pong))
	p := pool(t, Options{Addr: s.addr()})
	ping(t, p)

	rep, err := p.Do(t.Context(), AppendCommand(AppendCommand(nil, "PING"), "SET", "k", "v"), 2)
	if err != nil || string(rep[0].Str) != "PONG" || string(rep[1].Str) != "OK" {
		t.Fatalf("pipeline = %+v, %v", rep, err)
	}

	if n := s.accepts.Load(); n != 1 {
		t.Errorf("connections = %d, want 1", n)
	}
}

// TestHandshake checks that AUTH, with and without a user, and SELECT go
// first on each new connection.
func TestHandshake(t *testing.T) {
	for _, tc := range []struct {
		name string
		opts Options
		want []string
	}{
		{"user", Options{User: "app", Password: config.NewSecret("pw"), DB: 3}, []string{"AUTH app pw", "SELECT 3", "PING"}},
		{"password", Options{Password: config.NewSecret("pw")}, []string{"AUTH pw", "PING"}},
		{"db", Options{DB: 1}, []string{"SELECT 1", "PING"}},
		{"none", Options{User: "ignored"}, []string{"PING"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			var got []string
			s := serve(t, commands(func(args []string) string {
				mu.Lock()
				got = append(got, strings.Join(args, " "))
				mu.Unlock()

				return pong(args)
			}))

			tc.opts.Addr = s.addr()
			ping(t, pool(t, tc.opts))
			mu.Lock()
			defer mu.Unlock()
			if strings.Join(got, "|") != strings.Join(tc.want, "|") {
				t.Errorf("commands = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestHandshakeRefused checks that a refused AUTH fails with its first word
// only, never the password the reply quotes, and frees the slot.
func TestHandshakeRefused(t *testing.T) {
	s := serve(t, commands(func(args []string) string {
		return "-WRONGPASS bad password " + args[len(args)-1] + "\r\n"
	}))

	p := pool(t, Options{Addr: s.addr(), Password: config.NewSecret("hunter2"), MaxConns: 1})
	for range 3 {
		_, err := p.Do(t.Context(), AppendCommand(nil, "PING"), 1)
		if err != Error("WRONGPASS") || strings.Contains(err.Error(), "hunter2") {
			t.Fatalf("Do error = %v, want WRONGPASS only", err)
		}
	}
}

// TestHandshakeCut checks that a server that closes during the handshake
// fails the call with an unexpected end.
func TestHandshakeCut(t *testing.T) {
	s := serve(t, func(c net.Conn) { _, _ = c.Read(make([]byte, 512)) })
	p := pool(t, Options{Addr: s.addr(), Password: config.NewSecret("pw")})
	if _, err := p.Do(t.Context(), AppendCommand(nil, "PING"), 1); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Errorf("Do error = %v, want unexpected EOF", err)
	}
}

// TestDialError checks that a failed dial frees its slot.
func TestDialError(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	addr := ln.Addr().String()
	_ = ln.Close()
	p := pool(t, Options{Addr: addr, MaxConns: 1})
	for range 3 {
		if _, err := p.Do(t.Context(), AppendCommand(nil, "PING"), 1); err == nil {
			t.Fatal("Do to a closed port succeeded")
		}
	}
}

// silent reads everything and never answers.
func silent(c net.Conn) { _, _ = io.Copy(io.Discard, c) }

// TestTimeout checks that a server that never answers fails the call after
// Timeout, and the connection is dropped.
func TestTimeout(t *testing.T) {
	s := serve(t, silent)
	p := pool(t, Options{Addr: s.addr(), Timeout: 50 * time.Millisecond, MaxConns: 1})
	start := time.Now()
	_, err := p.Do(t.Context(), AppendCommand(nil, "PING"), 1)
	if ne, ok := errors.AsType[net.Error](err); !ok || !ne.Timeout() {
		t.Fatalf("Do error = %v, want a timeout", err)
	}

	if d := time.Since(start); d > time.Second {
		t.Errorf("Do took %s, want about 50ms", d)
	}

	// The slot is free again: the next call dials a new connection.
	_, _ = p.Do(t.Context(), AppendCommand(nil, "PING"), 1)
	if n := s.accepts.Load(); n != 2 {
		t.Errorf("connections = %d, want 2", n)
	}
}

// TestCancel checks that cancelling ctx wakes a blocked read and returns the
// context's error.
func TestCancel(t *testing.T) {
	s := serve(t, silent)
	p := pool(t, Options{Addr: s.addr()})
	ctx, cancel := context.WithCancel(t.Context())
	time.AfterFunc(20*time.Millisecond, cancel)
	if _, err := p.Do(ctx, AppendCommand(nil, "PING"), 1); !errors.Is(err, context.Canceled) {
		t.Errorf("Do error = %v, want context.Canceled", err)
	}
}

// TestCutMidReply checks that a server that closes inside a reply fails the
// call with an unexpected end, and is not tried again.
func TestCutMidReply(t *testing.T) {
	for _, tc := range []struct{ name, reply string }{
		{"in a bulk", "$10\r\nabc"},
		{"in a line", "+OK"},
		{"between replies", "+OK\r\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := serve(t, func(c net.Conn) {
				_, _ = c.Read(make([]byte, 512))
				_, _ = io.WriteString(c, tc.reply)
			})

			p := pool(t, Options{Addr: s.addr()})
			cmds := AppendCommand(AppendCommand(nil, "GET", "k"), "GET", "k")
			if _, err := p.Do(t.Context(), cmds, 2); !errors.Is(err, io.ErrUnexpectedEOF) {
				t.Errorf("Do error = %v, want unexpected EOF", err)
			}

			if n := s.accepts.Load(); n != 1 {
				t.Errorf("connections = %d, want 1", n)
			}
		})
	}
}

// once answers one command per connection, then closes it, as a server's
// idle timeout does.
func once(c net.Conn) {
	r := NewReader(bufio.NewReader(c), 1<<20)
	if _, err := r.Read(); err == nil {
		_, _ = io.WriteString(c, "+PONG\r\n")
	}
}

// closed waits until the server has closed every connection.
func (s *server) closed() {
	for s.open.Load() != 0 {
		time.Sleep(time.Millisecond)
	}
}

// TestIdleClosed checks that an idle connection the server closed is
// replaced before a call, without an error.
func TestIdleClosed(t *testing.T) {
	s := serve(t, once)
	p := pool(t, Options{Addr: s.addr(), MaxConns: 1})
	for range 3 {
		ping(t, p)
		s.closed()
	}

	if n := s.accepts.Load(); n != 3 {
		t.Errorf("connections = %d, want 3", n)
	}
}

// TestIdleClosedRedialFails checks that a failed redial frees the slot.
func TestIdleClosedRedialFails(t *testing.T) {
	s := serve(t, once)
	p := pool(t, Options{Addr: s.addr(), MaxConns: 1})
	ping(t, p)
	s.closed()
	_ = s.ln.Close()
	for range 2 {
		if _, err := p.Do(t.Context(), AppendCommand(nil, "PING"), 1); err == nil {
			t.Fatal("Do succeeded with the server gone")
		}
	}
}

// TestNeverResends checks that a server that runs a command and drops the
// connection before answering fails the call, and sees the command once.
func TestNeverResends(t *testing.T) {
	var runs atomic.Int64
	s := serve(t, func(c net.Conn) {
		r := NewReader(bufio.NewReader(c), 1<<20)
		if _, err := r.Read(); err != nil {
			return
		}

		_, _ = io.WriteString(c, "+PONG\r\n")
		if _, err := r.Read(); err == nil {
			runs.Add(1)
		}
	})

	p := pool(t, Options{Addr: s.addr(), MaxConns: 1})
	ping(t, p)
	if _, err := p.Do(t.Context(), AppendCommand(nil, "INCR", "k"), 1); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Errorf("Do error = %v, want unexpected EOF", err)
	}

	s.closed()
	if runs.Load() != 1 || s.accepts.Load() != 1 {
		t.Errorf("runs = %d, connections = %d, want 1, 1", runs.Load(), s.accepts.Load())
	}
}

// TestUnaskedBytes checks that an idle connection the server wrote to is
// replaced before a call.
func TestUnaskedBytes(t *testing.T) {
	sent := make(chan struct{})
	s := serve(t, commands(func(args []string) string {
		if args[0] == "PUSH" {
			defer close(sent)

			return "+OK\r\n+JUNK\r\n"
		}

		return pong(args)
	}))

	// The second reply arrives after the call that asked for one: wait
	// until it is in.
	p := pool(t, Options{Addr: s.addr(), MaxConns: 1})
	c, err := p.get(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	if _, err := c.do(t.Context(), AppendCommand(nil, "PUSH"), 1, time.Second); err != nil {
		t.Fatal(err)
	}

	<-sent
	for !idleClosed(c.nc) {
		time.Sleep(time.Millisecond)
	}

	p.idle <- c
	ping(t, p)
	if n := s.accepts.Load(); n != 2 {
		t.Errorf("connections = %d, want 2", n)
	}
}

// TestDoneCtx checks that a call whose ctx already ended fails at once and
// leaves the idle connection in the pool.
func TestDoneCtx(t *testing.T) {
	s := serve(t, commands(pong))
	p := pool(t, Options{Addr: s.addr()})
	ping(t, p)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := p.Do(ctx, AppendCommand(nil, "PING"), 1); !errors.Is(err, context.Canceled) {
		t.Errorf("Do error = %v, want Canceled", err)
	}

	ping(t, p)
	if n := s.accepts.Load(); n != 1 {
		t.Errorf("connections = %d, want 1", n)
	}
}

// TestMaxConns checks that many goroutines never open more than MaxConns
// connections, and every call succeeds.
func TestMaxConns(t *testing.T) {
	s := serve(t, commands(func(args []string) string {
		time.Sleep(time.Millisecond)

		return pong(args)
	}))

	p := pool(t, Options{Addr: s.addr(), MaxConns: 3})
	var wg sync.WaitGroup
	var fails atomic.Int64
	for range 50 {
		wg.Go(func() {
			for range 20 {
				rep, err := p.Do(t.Context(), AppendCommand(nil, "PING"), 1)
				if err != nil || string(rep[0].Str) != "PONG" {
					fails.Add(1)
				}
			}
		})
	}

	wg.Wait()
	if fails.Load() != 0 || s.peak.Load() > 3 || s.accepts.Load() > 3 {
		t.Errorf("fails = %d, peak = %d, accepts = %d, want 0, <= 3, <= 3", fails.Load(), s.peak.Load(), s.accepts.Load())
	}
}

// TestWaitForSlot checks that a call waiting for a busy pool gives up when
// its ctx ends, and that Close wakes a waiting call.
func TestWaitForSlot(t *testing.T) {
	release := make(chan struct{})
	s := serve(t, commands(func(args []string) string {
		<-release

		return pong(args)
	}))

	p := pool(t, Options{Addr: s.addr(), MaxConns: 1})
	var wg sync.WaitGroup
	defer wg.Wait()
	defer close(release)
	wg.Go(func() { _, _ = p.Do(t.Context(), AppendCommand(nil, "PING"), 1) })
	for s.accepts.Load() == 0 {
		time.Sleep(time.Millisecond)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	if _, err := p.Do(ctx, AppendCommand(nil, "PING"), 1); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("Do error = %v, want DeadlineExceeded", err)
	}

	// Close wakes a call waiting for the slot.
	time.AfterFunc(20*time.Millisecond, func() { _ = p.Close() })
	if _, err := p.Do(t.Context(), AppendCommand(nil, "PING"), 1); !errors.Is(err, ErrClosed) {
		t.Errorf("Do error = %v, want ErrClosed", err)
	}
}

// TestClose checks that Close closes idle connections, that a call after it
// fails, and that a call in flight closes its connection when it ends.
func TestClose(t *testing.T) {
	release := make(chan struct{})
	waiting := make(chan struct{})
	s := serve(t, commands(func(args []string) string {
		if args[0] == "WAIT" {
			close(waiting)
			<-release
		}

		return pong(args)
	}))

	p := pool(t, Options{Addr: s.addr()})
	ping(t, p)

	// Start a call that waits, then close.
	done := make(chan error)
	go func() {
		_, err := p.Do(t.Context(), AppendCommand(nil, "WAIT"), 1)
		done <- err
	}()

	<-waiting
	if err := p.Close(); err != nil {
		t.Fatal(err)
	}

	close(release)
	if err := <-done; err != nil {
		t.Errorf("call in flight = %v, want nil", err)
	}

	// The connection closes.
	s.closed()

	if _, err := p.Do(t.Context(), AppendCommand(nil, "PING"), 1); !errors.Is(err, ErrClosed) {
		t.Errorf("Do after Close = %v, want ErrClosed", err)
	}

	if err := p.Close(); err != nil {
		t.Errorf("second Close = %v", err)
	}
}

// TestExtraBytes checks that a connection whose server sent more than asked
// is not reused.
func TestExtraBytes(t *testing.T) {
	s := serve(t, commands(func([]string) string { return "+PONG\r\n+EXTRA\r\n" }))
	p := pool(t, Options{Addr: s.addr(), MaxConns: 1})
	ping(t, p)
	ping(t, p)
	if n := s.accepts.Load(); n != 2 {
		t.Errorf("connections = %d, want 2", n)
	}
}

// broken is a connection whose deadline or write fails, and whose Close
// does nothing.
type broken struct {
	net.Conn
	deadline, write bool
}

func (b broken) SetDeadline(time.Time) error {
	if b.deadline {
		return errors.New("deadline failed")
	}

	return nil
}

func (b broken) Write([]byte) (int, error) {
	if b.write {
		return 0, errors.New("write failed")
	}

	return 0, nil
}

func (broken) Close() error { return nil }

// TestConnErrors checks that a failed deadline or write fails the call.
func TestConnErrors(t *testing.T) {
	for _, b := range []broken{{deadline: true}, {write: true}} {
		c := &conn{nc: b}
		if _, err := c.do(t.Context(), nil, 1, time.Second); err == nil {
			t.Errorf("do on %+v succeeded", b)
		}
	}
}

// TestTLS checks a call over TLS, with the server's certificate trusted.
func TestTLS(t *testing.T) {
	cert, roots := selfSigned(t)
	ln, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12})
	if err != nil {
		t.Fatal(err)
	}

	s := start(t, ln, commands(pong))
	tp := pool(t, Options{Addr: s.addr(), TLS: &tls.Config{RootCAs: roots, ServerName: "127.0.0.1", MinVersion: tls.VersionTLS12}})
	for range 3 {
		ping(t, tp)
	}

	if n := s.accepts.Load(); n != 1 {
		t.Errorf("TLS connections = %d, want 1: the idle check spoiled the connection", n)
	}

	// A client that does not trust the certificate fails.
	p := pool(t, Options{Addr: s.addr(), TLS: &tls.Config{ServerName: "127.0.0.1", MinVersion: tls.VersionTLS12}})
	if _, err := p.Do(t.Context(), AppendCommand(nil, "PING"), 1); err == nil {
		t.Error("Do with an untrusted certificate succeeded")
	}
}

// TestTLSIdleClose checks that a TLS connection the server closed while it
// sat idle, close_notify first, is redialled, not reused.
func TestTLSIdleClose(t *testing.T) {
	cert, roots := selfSigned(t)
	ln, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12})
	if err != nil {
		t.Fatal(err)
	}

	// Answer one command, then close once the client has its reply, which
	// sends close_notify to an idle connection.
	idle := make(chan struct{})
	s := start(t, ln, func(c net.Conn) {
		if _, err := NewReader(bufio.NewReader(c), 1<<20).Read(); err == nil {
			_, _ = io.WriteString(c, "+PONG\r\n")
			<-idle
		}
	})

	p := pool(t, Options{Addr: s.addr(), TLS: &tls.Config{RootCAs: roots, ServerName: "127.0.0.1", MinVersion: tls.VersionTLS12}})
	ping(t, p)
	close(idle)

	// Wait for the server's close, then call again on a new connection.
	for s.open.Load() != 0 {
		time.Sleep(time.Millisecond)
	}

	ping(t, p)
	if n := s.accepts.Load(); n != 2 {
		t.Errorf("TLS connections = %d, want 2", n)
	}
}

// TestTLSIdleTicket checks that a TLS connection with a session ticket
// waiting stays live and still answers.
func TestTLSIdleTicket(t *testing.T) {
	cert, roots := selfSigned(t)
	ln, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS13})
	if err != nil {
		t.Fatal(err)
	}

	s := start(t, ln, commands(pong))
	cfg := &tls.Config{RootCAs: roots, ServerName: "127.0.0.1", MinVersion: tls.VersionTLS13, ClientSessionCache: tls.NewLRUClientSessionCache(1)}
	c, err := tls.Dial("tcp", s.addr(), cfg)
	if err != nil {
		t.Fatal(err)
	}

	defer c.Close()

	// The TLS 1.3 server sends its tickets after the handshake to a client
	// that keeps sessions; nobody has read them yet.
	time.Sleep(20 * time.Millisecond)
	if idleClosed(c) {
		t.Fatal("a TLS connection with a ticket waiting looks closed")
	}

	// The connection still answers, with no deadline left on it.
	if _, err := c.Write(AppendCommand(nil, "PING")); err != nil {
		t.Fatal(err)
	}

	rep, err := NewReader(bufio.NewReader(c), 1<<20).Read()
	if err != nil || string(rep.Str) != "PONG" {
		t.Fatalf("PING = %+v, %v", rep, err)
	}
}

// selfSigned returns a certificate for 127.0.0.1 and a pool that trusts it.
func selfSigned(t *testing.T) (tls.Certificate, *x509.CertPool) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}

	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
	}

	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}

	parsed, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}

	roots := x509.NewCertPool()
	roots.AddCert(parsed)

	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}, roots
}

// TestIdleClosedSocket checks the socket peek on a live, a closed and a
// broken connection, and on one that is not a socket.
func TestIdleClosedSocket(t *testing.T) {
	s := serve(t, silent)
	nc, err := net.Dial("tcp", s.addr())
	if err != nil {
		t.Fatal(err)
	}

	if idleClosed(nc) {
		t.Error("a live connection looks closed")
	}

	_ = nc.Close()
	for _, c := range []net.Conn{nc, &net.TCPConn{}} {
		if !idleClosed(c) {
			t.Errorf("idleClosed(%T) = false, want true", c)
		}
	}

	if idleClosed(broken{}) {
		t.Error("a connection without a socket looks closed")
	}

	// Bytes waiting spoil a plain connection; under TLS before the
	// handshake they are not judged, so the connection stays.
	talker := serve(t, func(c net.Conn) {
		_, _ = io.WriteString(c, "x")
		_, _ = io.Copy(io.Discard, c)
	})

	for _, wrap := range []bool{false, true} {
		nc, err := net.Dial("tcp", talker.addr())
		if err != nil {
			t.Fatal(err)
		}

		defer nc.Close()
		var c net.Conn = nc
		if wrap {
			c = tls.Client(nc, &tls.Config{ServerName: "127.0.0.1", MinVersion: tls.VersionTLS12})
		}

		got := idleClosed(c)
		for !got && !wrap {
			time.Sleep(time.Millisecond)
			got = idleClosed(c)
		}

		time.Sleep(10 * time.Millisecond)
		if wrap && idleClosed(c) {
			t.Error("a TLS connection with bytes waiting looks closed")
		}
	}
}

// TestIdlePastDeadline checks that a connection idle past its last call's
// deadline, from Timeout or from ctx, is reused, not redialled.
func TestIdlePastDeadline(t *testing.T) {
	s := serve(t, commands(pong))
	p := pool(t, Options{Addr: s.addr(), Timeout: 50 * time.Millisecond, MaxConns: 1})
	for range 3 {
		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
		if _, err := p.Do(ctx, AppendCommand(nil, "PING"), 1); err != nil {
			t.Fatal(err)
		}

		cancel()
		time.Sleep(80 * time.Millisecond)
	}

	if n := s.accepts.Load(); n != 1 {
		t.Errorf("connections = %d, want 1", n)
	}
}

// TestCtxTimeoutIs checks that a call cut short by ctx's deadline reports
// context.DeadlineExceeded every time.
func TestCtxTimeoutIs(t *testing.T) {
	s := serve(t, silent)
	p := pool(t, Options{Addr: s.addr(), Timeout: time.Minute})
	for range 10 {
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Millisecond)
		_, err := p.Do(ctx, AppendCommand(nil, "PING"), 1)
		cancel()
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Do error = %v, want DeadlineExceeded", err)
		}
	}
}

// TestPutDeadlineFails checks that a connection whose deadline cannot be
// cleared is dropped, not kept idle.
func TestPutDeadlineFails(t *testing.T) {
	p := pool(t, Options{Addr: "127.0.0.1:1", MaxConns: 1})
	p.slots <- struct{}{}
	p.put(&conn{nc: broken{deadline: true}, r: NewReader(bufio.NewReader(strings.NewReader("")), 1)})
	if len(p.idle) != 0 || len(p.slots) != 0 {
		t.Errorf("idle = %d, slots = %d, want 0, 0", len(p.idle), len(p.slots))
	}
}

// TestMaxArray checks that a pool takes an array reply over 16 elements
// only when its options allow it.
func TestMaxArray(t *testing.T) {
	big := "*20\r\n" + strings.Repeat(":1\r\n", 20)
	s := serve(t, commands(func([]string) string { return big }))
	if _, err := pool(t, Options{Addr: s.addr()}).Do(t.Context(), AppendCommand(nil, "X"), 1); !errors.Is(err, ErrProtocol) {
		t.Fatalf("default pool = %v, want ErrProtocol", err)
	}

	rep, err := pool(t, Options{Addr: s.addr(), MaxArray: 32}).Do(t.Context(), AppendCommand(nil, "X"), 1)
	if err != nil || len(rep[0].Array) != 20 {
		t.Fatalf("MaxArray 32 = %+v, %v", rep, err)
	}
}

// TestMaxDepth checks that a pool takes arrays nested past 2 only when its
// options allow it.
func TestMaxDepth(t *testing.T) {
	deep := "*1\r\n*1\r\n*1\r\n:1\r\n"
	s := serve(t, commands(func([]string) string { return deep }))
	if _, err := pool(t, Options{Addr: s.addr()}).Do(t.Context(), AppendCommand(nil, "X"), 1); !errors.Is(err, ErrProtocol) {
		t.Fatalf("default pool = %v, want ErrProtocol", err)
	}

	rep, err := pool(t, Options{Addr: s.addr(), MaxDepth: 3}).Do(t.Context(), AppendCommand(nil, "X"), 1)
	if err != nil || rep[0].Array[0].Array[0].Array[0].Int != 1 {
		t.Fatalf("MaxDepth 3 = %+v, %v", rep, err)
	}
}
