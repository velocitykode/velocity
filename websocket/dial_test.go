package websocket

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"go.vel.build/velocity/config"
	"go.vel.build/velocity/event"
	"go.vel.build/velocity/httpclient"
	"go.vel.build/velocity/internal/testkit"
	"go.vel.build/velocity/log"
	"go.vel.build/velocity/trace"
)

// far is a server on 127.0.0.1 that switches each request to a WebSocket
// connection and hands it to a func.
type far struct {
	*httptest.Server
	// hits counts the requests, and conns waits for the funcs.
	hits  atomic.Int32
	conns sync.WaitGroup
}

// The ways newFar serves.
const (
	plain = iota
	overTLS
	overHTTP2
)

// newFar starts a server whose connections f speaks on; pick chooses the
// answer's extra headers, or is nil for none.
func newFar(t *testing.T, how int, pick func(*http.Request) http.Header, f func(*peer, *http.Request)) *far {
	t.Helper()

	s := &far{}
	s.Server = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.hits.Add(1)
		s.conns.Add(1)
		defer s.conns.Done()

		nc, brw, err := http.NewResponseController(w).Hijack()
		if err != nil {
			t.Errorf("hijack a %s request: %v", r.Proto, err)
			return
		}

		defer nc.Close()

		// Answer, and speak.
		h := http.Header{"Upgrade": {"websocket"}, "Connection": {"Upgrade"}, "Sec-Websocket-Accept": {accept(r.Header.Get("Sec-WebSocket-Key"))}}
		if pick != nil {
			maps.Copy(h, pick(r))
		}

		fmt.Fprint(nc, "HTTP/1.1 101 Switching Protocols\r\n")
		h.Write(nc)
		fmt.Fprint(nc, "\r\n")
		_ = nc.SetDeadline(time.Now().Add(20 * time.Second))
		f(&peer{t: t, nc: nc, br: brw.Reader}, r)
	}))
	s.Config.ErrorLog = nil

	switch how {
	case plain:
		s.Start()
	case overHTTP2:
		s.EnableHTTP2 = true
		s.StartTLS()
	default:
		s.StartTLS()
	}

	t.Cleanup(func() {
		s.Close()
		s.conns.Wait()
	})

	return s
}

// echo sends each message back until the client closes, and answers pings.
func echo(p *peer, _ *http.Request) {
	for {
		f, err := p.next()
		if err != nil {
			return
		}

		switch f.op {
		case opText, opBinary:
			p.nc.Write(frame(nil, f.op, f.p))
		case opPing:
			p.nc.Write(frame(nil, opPong, f.p))
		case opClose:
			p.nc.Write(frame(nil, opClose, f.p))
			return
		}
	}
}

// caller returns a client that may reach 127.0.0.1 and trusts s, with edit
// applied to its settings.
func caller(t *testing.T, s *far, edit func(*httpclient.Config), logger *log.Logger, id func(context.Context) string) *httpclient.Client {
	t.Helper()

	cfg := httpclient.DefaultConfig()
	cfg.Allow = []netip.Prefix{netip.MustParsePrefix("127.0.0.0/8")}
	if s != nil && s.Certificate() != nil {
		cfg.RootCAs = x509.NewCertPool()
		cfg.RootCAs.AddCert(s.Certificate())
	}

	if edit != nil {
		edit(&cfg)
	}

	c, err := httpclient.New(cfg, logger, id)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { c.Close() })

	return c
}

// noneLeft checks, once the test's own cleanups ran, that no goroutine of a
// connection or a dial is left.
func noneLeft(t *testing.T) {
	t.Helper()

	t.Cleanup(func() {
		var left string
		for range 300 {
			buf := make([]byte, 1<<20)
			left = ""
			for g := range strings.SplitSeq(string(buf[:runtime.Stack(buf, true)]), "\n\n") {
				if strings.Contains(g, "websocket.(*Conn)") || strings.Contains(g, "http.(*persistConn)") || strings.Contains(g, "http.(*Transport)") {
					left += g + "\n\n"
				}
			}

			if left == "" {
				return
			}

			time.Sleep(10 * time.Millisecond)
		}

		t.Errorf("left behind after 3s:\n%s", left)
	})
}

// mustDial dials url and fails the test if it cannot.
func mustDial(t *testing.T, c *httpclient.Client, url string, cfg DialConfig) *Conn {
	t.Helper()

	conn, err := Dial(t.Context(), c, url, cfg)
	if err != nil {
		t.Fatalf("Dial = %v", err)
	}

	return conn
}

// roundTrip sends text s and reads it back.
func roundTrip(t *testing.T, c *Conn, s string) {
	t.Helper()

	if err := c.Write(t.Context(), Text, []byte(s)); err != nil {
		t.Errorf("Write = %v", err)
	}

	wantRead(t, c, Text, s)
}

// closeWell closes c and checks that the other side answered.
func closeWell(t *testing.T, c *Conn) {
	t.Helper()

	if err := c.Close(CloseNormal, ""); err != nil {
		t.Errorf("Close = %v", err)
	}
}

// TestDial checks each scheme against a plain server, one over TLS and one
// that offers HTTP/2, the request the server gets, and an echo.
func TestDial(t *testing.T) {
	noneLeft(t)
	for _, tt := range []struct {
		scheme string
		how    int
	}{{"ws", plain}, {"http", plain}, {"wss", overTLS}, {"https", overTLS}, {"wss", overHTTP2}} {
		t.Run(fmt.Sprint(tt.scheme, tt.how), func(t *testing.T) {
			var got *http.Request
			s := newFar(t, tt.how, nil, func(p *peer, r *http.Request) {
				got = r
				echo(p, r)
			})
			_, addr, _ := strings.Cut(s.URL, "://")
			c := mustDial(t, caller(t, s, nil, nil, nil), tt.scheme+"://ada:pw@"+addr+"/a%2Fb?q=1", DialConfig{Header: http.Header{"X-Team": {"a", "b"}}})
			if c.Protocol() != "" {
				t.Errorf("Protocol = %q", c.Protocol())
			}

			roundTrip(t, c, "hello")
			closeWell(t, c)

			// Check the request.
			h := got.Header
			if got.Method != "GET" || got.ProtoMajor != 1 || got.RequestURI != "/a%2Fb?q=1" || got.Host != addr || !slices.Equal(h["X-Team"], []string{"a", "b"}) {
				t.Errorf("request = %s %s %s, host %s, %v", got.Method, got.RequestURI, got.Proto, got.Host, h)
			}

			if u, p, _ := got.BasicAuth(); u != "ada" || p != "pw" {
				t.Errorf("user = %s:%s", u, p)
			}

			if h.Get("Sec-WebSocket-Version") != "13" || h.Get("Upgrade") != "websocket" || h.Get("Connection") != "Upgrade" || h.Get("Accept-Encoding") != "" || h.Values("Sec-WebSocket-Protocol") != nil || h.Values("Sec-WebSocket-Extensions") != nil {
				t.Errorf("headers = %v", h)
			}
		})
	}
}

// TestDialBad checks what Dial refuses before it sends anything, with no
// byte of the caller's in the error.
func TestDialBad(t *testing.T) {
	s := newFar(t, plain, nil, echo)
	c := caller(t, s, nil, nil, nil)
	ok := s.URL + "/s3cr3t"
	for name, tt := range map[string]struct {
		url string
		cfg DialConfig
	}{
		"unreadable URL":      {"ws://a/%s3cr3t", DialConfig{}},
		"another scheme":      {"s3cr3t://a/", DialConfig{}},
		"no scheme":           {"s3cr3t/a", DialConfig{}},
		"no host":             {"ws:///s3cr3t", DialConfig{}},
		"a port alone":        {"ws://:80/s3cr3t", DialConfig{}},
		"opaque":              {"ws:s3cr3t", DialConfig{}},
		"fragment":            {ok + "#s3cr3t", DialConfig{}},
		"empty fragment":      {ok + "#", DialConfig{}},
		"Host header":         {ok, DialConfig{Header: http.Header{"host": {"s3cr3t"}}}},
		"key header":          {ok, DialConfig{Header: http.Header{"Sec-WebSocket-Key": {"s3cr3t"}}}},
		"extensions header":   {ok, DialConfig{Header: http.Header{"sec-websocket-extensions": {"s3cr3t"}}}},
		"header name":         {ok, DialConfig{Header: http.Header{"s3cr3t x": {"a"}}}},
		"header value":        {ok, DialConfig{Header: http.Header{"Authorization": {"Bearer s3cr3t\r\nX: y"}}}},
		"protocol with space": {ok, DialConfig{Protocols: []string{"s3cr3t x"}}},
		"empty protocol":      {ok, DialConfig{Protocols: []string{""}}},
		"protocol twice":      {ok, DialConfig{Protocols: []string{"s3cr3t", "a", "s3cr3t"}}},
	} {
		conn, err := Dial(t.Context(), c, tt.url, tt.cfg)
		if err == nil || conn != nil || strings.Contains(err.Error(), "s3cr3t") {
			t.Errorf("%s: Dial = %v, %v", name, conn, err)
		}
	}

	// MaxMessage has the ceiling of httpclient's MaxBody.
	for _, n := range []int{-1, 256<<20 + 1, math.MaxInt} {
		_, err := Dial(t.Context(), c, ok, DialConfig{MaxMessage: n})
		if se, ok := errors.AsType[*config.SettingError](err); !ok || se.Field != "MaxMessage" {
			t.Errorf("MaxMessage %d = %v", n, err)
		}
	}

	// The settings name their fields.
	_, err := Dial(t.Context(), c, ok, DialConfig{MaxMessage: -1, Write: -1, Ping: -1})
	for _, f := range []string{"MaxMessage", "Write", "Ping"} {
		if err == nil || !strings.Contains(err.Error(), f) {
			t.Errorf("bad settings = %v, want %s", err, f)
		}
	}

	if se, ok := errors.AsType[*config.SettingError](err); !ok || se.Package != "websocket" {
		t.Errorf("bad settings = %#v", err)
	}

	if _, err := Dial(t.Context(), nil, ok, DialConfig{}); err == nil {
		t.Error("a nil client dialed")
	}

	if n := s.hits.Load(); n != 0 {
		t.Errorf("%d requests went out", n)
	}
}

// TestDialAnswer checks the 101 answers Dial refuses, and the ones it
// takes.
func TestDialAnswer(t *testing.T) {
	noneLeft(t)
	offered := []string{"v5.chat", "v4.chat"}
	for name, tt := range map[string]struct {
		offer []string
		head  http.Header
		want  string
	}{
		"no protocol":               {nil, nil, ""},
		"the second protocol":       {offered, http.Header{"Sec-Websocket-Protocol": {"v4.chat"}}, ""},
		"other cases":               {nil, http.Header{"Upgrade": {"WebSocket"}, "Connection": {"keep-alive, upgrade"}}, ""},
		"no upgrade":                {nil, http.Header{"Upgrade": nil}, "does not upgrade"},
		"another upgrade":           {nil, http.Header{"Upgrade": {"s3cr3t"}}, "does not upgrade"},
		"two upgrades":              {nil, http.Header{"Upgrade": {"websocket", "s3cr3t"}}, "does not upgrade"},
		"no connection":             {nil, http.Header{"Connection": nil}, "Connection"},
		"no accept":                 {nil, http.Header{"Sec-Websocket-Accept": nil}, "Accept"},
		"a wrong accept":            {nil, http.Header{"Sec-Websocket-Accept": {accept("s3cr3t")}}, "Accept"},
		"an extension":              {nil, http.Header{"Sec-Websocket-Extensions": {"permessage-deflate"}}, "extension"},
		"none of the protocols":     {offered, nil, "none of the protocols"},
		"a protocol not offered":    {offered, http.Header{"Sec-Websocket-Protocol": {"s3cr3t"}}, "not offered"},
		"two protocols":             {offered, http.Header{"Sec-Websocket-Protocol": offered}, "not offered"},
		"a list of protocols":       {offered, http.Header{"Sec-Websocket-Protocol": {"v5.chat, v4.chat"}}, "not offered"},
		"a protocol in other case":  {offered, http.Header{"Sec-Websocket-Protocol": {"V5.chat"}}, "not offered"},
		"a protocol nobody offered": {nil, http.Header{"Sec-Websocket-Protocol": {"v5.chat"}}, "not offered"},
	} {
		t.Run(name, func(t *testing.T) {
			s := newFar(t, plain, func(*http.Request) http.Header { return tt.head }, echo)
			conn, err := Dial(t.Context(), caller(t, s, nil, nil, nil), s.URL, DialConfig{Protocols: tt.offer})
			if tt.want != "" {
				if err == nil || !strings.Contains(err.Error(), tt.want) || strings.Contains(err.Error(), "s3cr3t") {
					t.Errorf("Dial = %v, want %s", err, tt.want)
				}

				return
			}

			if err != nil {
				t.Fatalf("Dial = %v", err)
			}

			if p := http.Header(tt.head).Get("Sec-WebSocket-Protocol"); conn.Protocol() != p {
				t.Errorf("Protocol = %q, want %q", conn.Protocol(), p)
			}

			roundTrip(t, conn, "hello")
			closeWell(t, conn)
		})
	}
}

// TestDialRefused checks a server that answers with another status: an
// *httpclient.StatusError without its body, after one request, also for a
// status a call retries and for a redirect, which nobody follows.
func TestDialRefused(t *testing.T) {
	noneLeft(t)
	var hits, elsewhere atomic.Int32
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { elsewhere.Add(1) }))
	defer other.Close()

	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		var status int
		fmt.Sscan(strings.TrimPrefix(r.URL.Path, "/"), &status)
		w.Header().Set("Location", other.URL+"/s3cr3t")
		w.Header().Set("Retry-After", "0")
		w.WriteHeader(status)
		io.WriteString(w, strings.Repeat("s3cr3t ", 1000))
	}))
	defer s.Close()

	c := caller(t, nil, nil, nil, nil)
	for i, status := range []int{200, 204, 301, 302, 307, 308, 400, 401, 403, 404, 426, 429, 500, 502, 503, 504} {
		_, err := Dial(t.Context(), c, fmt.Sprint(s.URL, "/", status), DialConfig{Header: http.Header{"Authorization": {"Bearer s3cr3t"}}})
		se, ok := errors.AsType[*httpclient.StatusError](err)
		if !ok || se.Status != status || se.Method != "GET" || se.URL != s.URL || strings.Contains(err.Error(), "s3cr3t") {
			t.Errorf("%d: Dial = %v", status, err)
		}

		if n := int(hits.Load()); n != i+1 {
			t.Errorf("%d: %d requests, want %d", status, n, i+1)
		}
	}

	if elsewhere.Load() != 0 {
		t.Error("a redirect was followed")
	}
}

// TestDialGuard checks that the errors of a dial come back as they are: an
// address not allowed, a certificate nobody trusts, a refused connection,
// and an answer that is not HTTP.
func TestDialGuard(t *testing.T) {
	noneLeft(t)
	s := newFar(t, overTLS, nil, echo)
	c := caller(t, s, func(c *httpclient.Config) { c.Allow = nil }, nil, nil)
	if _, err := Dial(t.Context(), c, s.URL, DialConfig{}); !errors.Is(err, httpclient.ErrBlocked) {
		t.Errorf("a private address = %v", err)
	}

	c = caller(t, s, func(c *httpclient.Config) { c.RootCAs = x509.NewCertPool() }, nil, nil)
	_, err := Dial(t.Context(), c, s.URL, DialConfig{})
	if _, ok := errors.AsType[*tls.CertificateVerificationError](err); !ok {
		t.Errorf("an unknown CA = %v", err)
	}

	// A port nobody listens on.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	addr := ln.Addr().String()
	ln.Close()
	if _, err := Dial(t.Context(), c, "ws://"+addr, DialConfig{}); !errors.Is(err, syscall.ECONNREFUSED) {
		t.Errorf("a closed port = %v", err)
	}

	if s.hits.Load() != 0 {
		t.Error("a request went out")
	}
}

// silent listens on 127.0.0.1, takes connections, reads what comes and
// says nothing. It returns its address, how many connections it took, and
// how many of them the client closed.
func silent(t *testing.T) (addr string, took, closed *atomic.Int32) {
	t.Helper()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	took, closed = &atomic.Int32{}, &atomic.Int32{}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			nc, err := ln.Accept()
			if err != nil {
				return
			}

			took.Add(1)
			go func() {
				defer nc.Close()

				io.Copy(io.Discard, nc)
				closed.Add(1)
			}()
		}
	}()

	return ln.Addr().String(), took, closed
}

// TestDialLimits checks that a server that says nothing is given up on by
// each limit of the client and by ctx, in the TLS handshake and while the
// answer is awaited, once, and that the connection is closed at once.
func TestDialLimits(t *testing.T) {
	noneLeft(t)
	const short = 50 * time.Millisecond
	for name, tt := range map[string]struct {
		scheme string
		edit   func(*httpclient.Config)
		ctx    time.Duration
	}{
		"TLSTimeout":              {"wss", func(c *httpclient.Config) { c.TLSTimeout = short }, 0},
		"Timeout in TLS":          {"wss", func(c *httpclient.Config) { c.Timeout = short }, 0},
		"ctx in TLS":              {"wss", nil, short},
		"HeaderTimeout":           {"ws", func(c *httpclient.Config) { c.HeaderTimeout = short }, 0},
		"Timeout for the answer":  {"ws", func(c *httpclient.Config) { c.Timeout = short }, 0},
		"ctx while it is awaited": {"ws", nil, short},
	} {
		t.Run(name, func(t *testing.T) {
			addr, took, closed := silent(t)
			ctx := t.Context()
			if tt.ctx > 0 {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, tt.ctx)
				defer cancel()
			}

			start := time.Now()
			_, err := Dial(ctx, caller(t, nil, tt.edit, nil, nil), tt.scheme+"://"+addr+"/s3cr3t", DialConfig{})
			ne, ok := errors.AsType[net.Error](err)
			if d := time.Since(start); !ok || !ne.Timeout() || d < short || d > 3*time.Second || strings.Contains(err.Error(), "s3cr3t") {
				t.Errorf("Dial = %v after %v", err, d)
			}

			// The client's own limits are 5s and more: this is sooner.
			waitFor(t, "the connection to be closed", func() bool { return closed.Load() == 1 })
			if took.Load() != 1 {
				t.Errorf("%d connections", took.Load())
			}
		})
	}
}

// TestDialOnce checks that a server that drops the connection instead of
// answering is not asked again.
func TestDialOnce(t *testing.T) {
	noneLeft(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	defer ln.Close()
	var took atomic.Int32
	go func() {
		for {
			nc, err := ln.Accept()
			if err != nil {
				return
			}

			took.Add(1)
			http.ReadRequest(bufio.NewReader(nc))
			nc.Close()
		}
	}()

	if _, err := Dial(t.Context(), caller(t, nil, nil, nil, nil), "ws://"+ln.Addr().String(), DialConfig{}); err == nil {
		t.Error("Dial = nil")
	}

	time.Sleep(300 * time.Millisecond)
	if n := took.Load(); n != 1 {
		t.Errorf("%d attempts", n)
	}
}

// TestDialOutlives checks that an open connection outlives every limit of
// its client: Timeout, HeaderTimeout, MaxBody, and Close of its idle
// connections.
func TestDialOutlives(t *testing.T) {
	noneLeft(t)
	for _, how := range []int{plain, overTLS} {
		s := newFar(t, how, nil, echo)
		c := caller(t, s, func(c *httpclient.Config) {
			c.Timeout, c.HeaderTimeout, c.TLSTimeout, c.DialTimeout, c.MaxBody = 500*time.Millisecond, 500*time.Millisecond, 500*time.Millisecond, 500*time.Millisecond, 10
		}, nil, nil)
		conn := mustDial(t, c, s.URL, DialConfig{})
		time.Sleep(700 * time.Millisecond)
		c.Close()
		roundTrip(t, conn, strings.Repeat("more than ten bytes ", 1000))
		closeWell(t, conn)
	}
}

// TestDialContext checks that the end of Dial's context ends an open
// connection over TCP and TLS, and that a done context opens none.
func TestDialContext(t *testing.T) {
	noneLeft(t)
	for _, how := range []int{plain, overTLS} {
		gone := make(chan struct{})
		s := newFar(t, how, nil, func(p *peer, r *http.Request) {
			defer close(gone)

			p.closed()
		})
		c := caller(t, s, nil, nil, nil)
		ctx, cancel := context.WithCancel(t.Context())
		conn, err := Dial(ctx, c, s.URL, DialConfig{})
		if err != nil {
			t.Fatal(err)
		}

		time.AfterFunc(20*time.Millisecond, cancel)
		if err := readErr(t, conn); !errors.Is(err, context.Canceled) {
			t.Errorf("Read = %v", err)
		}

		select {
		case <-gone:
		case <-time.After(2 * time.Second):
			t.Error("the server still has the connection")
		}

		if _, err := Dial(ctx, c, s.URL, DialConfig{}); !errors.Is(err, context.Canceled) {
			t.Errorf("Dial with a done context = %v", err)
		}
	}
}

// TestDialCutNow checks over TCP and TLS that the end of Dial's context
// frees a Read, a Write a server does not read, and a Close at once.
func TestDialCutNow(t *testing.T) {
	noneLeft(t)
	for _, how := range []int{plain, overTLS} {
		for _, closing := range []bool{false, true} {
			hold := make(chan struct{})
			s := newFar(t, how, nil, func(*peer, *http.Request) { <-hold })
			ctx, cancel := context.WithCancel(t.Context())
			conn, err := Dial(ctx, caller(t, s, nil, nil, nil), s.URL, DialConfig{Write: time.Minute})
			if err != nil {
				t.Fatal(err)
			}

			var calls atomic.Int32
			var wg sync.WaitGroup
			wg.Go(func() {
				for conn.Write(context.Background(), Binary, make([]byte, 1<<20)) == nil {
					calls.Add(1)
				}
			})
			wg.Go(func() { conn.Read(context.Background()) })

			// Wait until the Write is stuck: no more get done.
			for n := int32(-1); n != calls.Load(); time.Sleep(100 * time.Millisecond) {
				n = calls.Load()
			}

			if closing {
				wg.Go(func() { conn.Close(CloseNormal, "") })
				time.Sleep(50 * time.Millisecond)
			}

			start := time.Now()
			cancel()
			wg.Wait()
			if d := time.Since(start); d > time.Second {
				t.Errorf("server %d, closing %v: freed after %v", how, closing, d)
			}

			close(hold)
		}
	}
}

// TestDialDefaults checks the defaults of DialConfig, as its comments and
// the page state them. The ping stays under the 60s of common proxies.
func TestDialDefaults(t *testing.T) {
	cfg, err := DialConfig{}.filled()
	if err != nil || cfg.MaxMessage != 1<<20 || cfg.Write != 10*time.Second || cfg.Ping != 30*time.Second {
		t.Errorf("defaults = %+v, %v", cfg, err)
	}
}

// TestDialConfigPrint checks that a DialConfig, printed or logged in any way,
// alone or in another value, shows neither a header nor a protocol.
func TestDialConfigPrint(t *testing.T) {
	const mark = "s3cr3t"
	cfg := DialConfig{Header: http.Header{"X-" + mark: {"a"}, "Authorization": {"Bearer " + mark}}, Protocols: []string{mark}, Write: time.Minute}
	type holder struct {
		Name string
		Cfg  DialConfig
	}

	var texts []string
	for _, v := range []any{cfg, &cfg, holder{"a", cfg}, &holder{"a", cfg}, []DialConfig{cfg}, map[string]any{"cfg": cfg}, fmt.Errorf("dial %v", cfg)} {
		for _, f := range []string{"%v", "%+v", "%#v", "%s", "%q", "%x", "%d"} {
			texts = append(texts, fmt.Sprintf(f, v))
		}

		b, err := json.Marshal(v)
		texts = append(texts, fmt.Sprint(string(b), err))
		for _, format := range []string{"text", "json"} {
			var out bytes.Buffer
			logger, err := log.NewWriter(log.Config{Format: format, Level: "debug"}, &out)
			if err != nil {
				t.Fatal(err)
			}

			logger.Info(t.Context(), "dial", "cfg", v)
			texts = append(texts, out.String())
		}
	}

	for _, s := range texts {
		if secretIn(s, mark) {
			t.Errorf("shows: %s", s)
		}
	}

	// The rest still shows.
	if got, want := fmt.Sprint(cfg), "{Header:[2 hidden] Protocols:[1 hidden] MaxMessage:0 Write:1m0s Ping:0s}"; got != want {
		t.Errorf("printed %s, want %s", got, want)
	}
}

// secretIn reports whether s holds mark, as it is, in hex or as bytes.
func secretIn(s, mark string) bool {
	for _, form := range []string{mark, fmt.Sprintf("%x", mark), strings.Trim(fmt.Sprint([]byte(mark)), "[]"), base64.StdEncoding.EncodeToString([]byte(mark))[:6]} {
		if strings.Contains(s, form) {
			return true
		}
	}

	return false
}

// TestDialNothingAfterCut checks over TCP and TLS that a server that reads
// again after a Write was cut, while Close waited, finds a part of that
// message and nothing behind it.
func TestDialNothingAfterCut(t *testing.T) {
	noneLeft(t)
	for _, how := range []int{plain, overTLS} {
		cut := make(chan struct{})
		got := make(chan []byte, 1)
		s := newFar(t, how, nil, func(p *peer, _ *http.Request) {
			<-cut
			b, _ := io.ReadAll(p.br)
			got <- b
		})
		conn := mustDial(t, caller(t, s, nil, nil, nil), s.URL, DialConfig{Write: 500 * time.Millisecond})
		const size = 32 << 20
		wrote := make(chan error, 1)
		go func() { wrote <- conn.Write(t.Context(), Binary, make([]byte, size)) }()
		time.Sleep(200 * time.Millisecond)
		closed := make(chan struct{})
		go func() {
			defer close(closed)

			conn.Close(CloseNormal, "bye")
		}()
		if err := <-wrote; err == nil {
			t.Error("the Write went through")
		}

		close(cut)
		b := <-got
		<-closed

		// The payload is zeros, so each byte is the key's.
		if len(b) < 14 || len(b)-14 >= size {
			t.Fatalf("server %d got %d bytes", how, len(b))
		}

		key := b[10:14]
		for i, c := range b[14:] {
			if c != key[i%4] {
				t.Errorf("server %d: behind %d bytes of the message came % x", how, i, b[14+i:min(len(b), 30+i)])
				break
			}
		}
	}
}

// TestDialMaxMessage checks that the largest MaxMessage is taken.
func TestDialMaxMessage(t *testing.T) {
	noneLeft(t)
	s := newFar(t, plain, nil, echo)
	conn := mustDial(t, caller(t, s, nil, nil, nil), s.URL, DialConfig{MaxMessage: 256 << 20})
	roundTrip(t, conn, "hello")
	closeWell(t, conn)
}

// TestDialStuckTLS checks a server that floods pings, reads nothing, and
// then sends a record that is noise: crypto/tls waits to answer it behind the
// pong that is stuck. The connection still ends by silence, and Close still
// returns in time.
func TestDialStuckTLS(t *testing.T) {
	noneLeft(t)
	for _, closing := range []bool{false, true} {
		noise, hold := make(chan struct{}), make(chan struct{})
		s := newFar(t, overTLS, nil, func(p *peer, _ *http.Request) {
			// Send pings until the client's pongs, and so its reads, are stuck.
			flood := bytes.Repeat(frame(nil, opPing, bytes.Repeat([]byte("p"), 125)), 100)
			for start := time.Now(); time.Since(start) < time.Second; {
				if _, err := p.nc.Write(flood); err != nil {
					t.Errorf("the flood: %v", err)
					break
				}
			}

			p.nc.(*tls.Conn).NetConn().Write(append([]byte{23, 3, 3, 0, 32}, make([]byte, 32)...))
			close(noise)
			<-hold
		})
		ping := 250 * time.Millisecond
		if closing {
			ping = time.Minute
		}

		conn := mustDial(t, caller(t, s, nil, nil, nil), s.URL, DialConfig{Ping: ping})
		<-noise
		time.Sleep(50 * time.Millisecond)
		start := time.Now()
		if closing {
			conn.Close(CloseNormal, "")
			if d := time.Since(start); d > closeWait+time.Second {
				t.Errorf("Close took %v", d)
			}
		} else {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			if _, _, err := conn.Read(ctx); err == nil || errors.Is(err, context.DeadlineExceeded) {
				t.Errorf("Read = %v after %v", err, time.Since(start))
			}

			cancel()
		}

		<-conn.gone
		close(hold)
	}
}

// TestDialEarlyAnswer checks a server that answers before it read the whole
// request: the first message waits until the request is out.
func TestDialEarlyAnswer(t *testing.T) {
	noneLeft(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	defer ln.Close()
	got := make(chan []byte, 1)
	go func() {
		nc, err := ln.Accept()
		if err != nil {
			return
		}

		defer nc.Close()

		// Read up to the key, answer, and read the rest later.
		br := bufio.NewReader(nc)
		var seen []byte
		for !bytes.HasPrefix(seen[bytes.LastIndexByte(bytes.TrimSuffix(seen, []byte("\n")), '\n')+1:], []byte("Sec-WebSocket-Key: ")) {
			line, err := br.ReadBytes('\n')
			if err != nil {
				t.Errorf("the request: %v", err)
				return
			}

			seen = append(seen, line...)
		}

		key := strings.TrimSpace(string(seen[bytes.LastIndex(seen, []byte(": "))+2:]))
		fmt.Fprintf(nc, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: %s\r\n\r\n", accept(key))
		time.Sleep(300 * time.Millisecond)
		nc.SetReadDeadline(time.Now().Add(10 * time.Second))
		rest, _ := io.ReadAll(br)
		got <- append(seen, rest...)
	}()

	const size = 8 << 20
	conn := mustDial(t, caller(t, nil, nil, nil, nil), "ws://"+ln.Addr().String(), DialConfig{Header: http.Header{"X-Big": {strings.Repeat("h", size)}}})
	if err := conn.Write(t.Context(), Text, []byte("typed")); err != nil {
		t.Errorf("Write = %v", err)
	}

	conn.Close(CloseNormal, "")
	head, rest, ok := bytes.Cut(<-got, []byte("\r\n\r\n"))
	if !ok || !bytes.Contains(head, []byte("\r\nX-Big: "+strings.Repeat("h", size))) {
		t.Errorf("the request is not whole: %d bytes", len(head))
	}

	(&peer{t: t, br: bufio.NewReader(bytes.NewReader(rest))}).want(opText, "typed")
}

// TestDialTogether checks that bytes that come right behind the answer, in
// the same packet, are read as frames.
func TestDialTogether(t *testing.T) {
	noneLeft(t)
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		nc, _, err := http.NewResponseController(w).Hijack()
		if err != nil {
			t.Error(err)
			return
		}

		defer nc.Close()
		b := fmt.Appendf(nil, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: %s\r\n\r\n", accept(r.Header.Get("Sec-WebSocket-Key")))
		b = frame(b, opText, []byte("early"))
		nc.Write(append(b, closeFrame(1000, "")...))
		(&peer{t: t, nc: nc, br: bufio.NewReader(nc)}).want(opClose, string(code(1000, "")))
	}))
	defer s.Close()

	conn := mustDial(t, caller(t, nil, nil, nil, nil), s.URL, DialConfig{})
	wantRead(t, conn, Text, "early")
	if _, ok := errors.AsType[*CloseError](readErr(t, conn)); !ok {
		t.Error("no close")
	}

	closeWell(t, conn)
}

// TestDialTooBig checks that a server that sends a message over MaxMessage
// gets the 1009, though the client never read the rest of it.
func TestDialTooBig(t *testing.T) {
	noneLeft(t)
	for range 20 {
		s := newFar(t, plain, nil, func(p *peer, _ *http.Request) {
			p.send(frame(nil, opBinary, make([]byte, 4<<20)))
			p.want(opClose, string(code(codeTooBig, "a message over the limit")))
		})
		conn := mustDial(t, caller(t, s, nil, nil, nil), s.URL, DialConfig{MaxMessage: 1 << 10})
		if err := readErr(t, conn); !strings.Contains(err.Error(), "over MaxMessage") {
			t.Errorf("Read = %v", err)
		}

		conn.Close(CloseNormal, "")
	}
}

// TestDialEvents checks the hooks of an outgoing call: a Call listener can
// stop the start, Called and the span report the start and not the time the
// connection stays open, and the request carries the request id and the
// trace.
func TestDialEvents(t *testing.T) {
	noneLeft(t)
	var id, parent atomic.Value
	s := newFar(t, plain, nil, func(p *peer, r *http.Request) {
		id.Store(r.Header.Get("X-Request-Id"))
		parent.Store(r.Header.Get("Traceparent"))
		echo(p, r)
	})
	c := caller(t, s, nil, nil, func(context.Context) string { return "req-1" })
	stopped := errors.New("not today")
	var calls []httpclient.Call
	var called testkit.Got[httpclient.Called]
	finish := testkit.Events(t, event.Before(func(_ context.Context, c httpclient.Call) error {
		calls = append(calls, c)
		if c.Path == "/no" {
			return stopped
		}

		return nil
	}), called.Listener())

	// Dial inside a traced request, and keep the connection open a while.
	tr, spans := testkit.Tracer(t)
	r := testkit.Router(t)
	r.Trace(tr)
	r.Handle("GET /", func(_ http.ResponseWriter, req *http.Request) error {
		if _, err := Dial(req.Context(), c, s.URL+"/no", DialConfig{}); !errors.Is(err, stopped) {
			t.Errorf("a stopped Dial = %v", err)
		}

		// Call gets the path, without the query and the user.
		conn, err := Dial(req.Context(), c, strings.Replace(s.URL, "://", "://ada:pw@", 1)+"/yes?token=s3cr3t", DialConfig{})
		if err != nil {
			return err
		}

		time.Sleep(300 * time.Millisecond)
		roundTrip(t, conn, "hello")
		closeWell(t, conn)

		_, err = Dial(req.Context(), c, "ws://127.0.0.1:1", DialConfig{})
		if err == nil {
			t.Error("port 1 answered")
		}

		return nil
	})
	r.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/", nil))
	got := spans.Wait(t, tr)
	finish()

	// The events: three calls, of which one was stopped.
	host := strings.TrimPrefix(s.URL, "http://")
	if len(calls) != 3 || calls[1] != (httpclient.Call{Method: "GET", Host: host, Path: "/yes"}) || s.hits.Load() != 1 {
		t.Errorf("calls = %+v, %d requests", calls, s.hits.Load())
	}

	list := called.List()
	if len(list) != 2 || list[0].Status != 101 || list[0].Host != host || list[0].Attempts != 1 || list[0].Error != "" || list[0].Duration <= 0 || list[0].Duration > 250*time.Millisecond || list[1].Status != 0 || list[1].Error != "error" {
		t.Errorf("called = %+v", list)
	}

	// The spans, and the headers the server got.
	if len(got) != 3 || got[1].Failed || got[1].Parent != got[0].SpanID || got[1].End.Sub(got[1].Start) > 250*time.Millisecond || testkit.Attr(got[1], "http.response.status_code").Int64() != 101 || !got[2].Failed {
		t.Fatalf("spans = %+v", got)
	}

	if want := fmt.Sprintf("00-%x-%x-01", got[1].TraceID, got[1].SpanID); parent.Load() != want || id.Load() != "req-1" {
		t.Errorf("traceparent %v, want %s; request id %v", parent.Load(), want, id.Load())
	}
}

// TestDialManyOpen checks that open connections do not count toward the 64
// a client keeps to one host: more than that open, and ordinary calls still
// go through.
func TestDialManyOpen(t *testing.T) {
	noneLeft(t)
	s := newFar(t, plain, nil, echo)
	mux := http.NewServeMux()
	mux.Handle("/ws", s.Config.Handler)
	mux.HandleFunc("/ok", func(http.ResponseWriter, *http.Request) {})
	s.Config.Handler = mux
	c := caller(t, s, nil, nil, nil)
	var conns []*Conn
	for range 70 {
		conns = append(conns, mustDial(t, c, s.URL+"/ws", DialConfig{}))
	}

	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	resp, err := c.Get(ctx, s.URL+"/ok")
	if err != nil {
		t.Fatalf("a call beside 70 connections = %v", err)
	}

	resp.Body.Close()

	// Use them all at once, then close them.
	var wg sync.WaitGroup
	for i, conn := range conns {
		wg.Go(func() {
			roundTrip(t, conn, fmt.Sprint("conn ", i))
			closeWell(t, conn)
		})
	}

	wg.Wait()
}

// TestDialSecrets puts a marker in the token, a header, a protocol, the
// URL's user, path and query, and everything the server says, and checks
// that no error, log line, event or span shows it, at every stage a
// connection can fail. A Call's Path is the one place that holds the path.
func TestDialSecrets(t *testing.T) {
	noneLeft(t)
	const mark = "s3cr3t"
	var out bytes.Buffer
	var mu sync.Mutex
	logger, err := log.NewWriter(log.Config{Format: "json", Level: "debug"}, lockedWriter{&mu, &out})
	if err != nil {
		t.Fatal(err)
	}

	var called testkit.Got[httpclient.Called]
	finish := testkit.Events(t, called.Listener())
	tr, spans := testkit.Tracer(t)
	router := testkit.Router(t)
	router.Trace(tr)
	cfg := DialConfig{Header: http.Header{"Authorization": {"Bearer " + mark}, "X-" + mark: {mark}}, Protocols: []string{mark}}
	target := func(base string) string {
		scheme, addr, _ := strings.Cut(base, "://")
		return scheme + "://" + mark + ":" + mark + "@" + addr + "/" + mark + "?token=" + mark
	}

	// answers writes b to each request, and hangs up.
	answers := func(b string) string {
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			nc, _, err := http.NewResponseController(w).Hijack()
			if err != nil {
				return
			}

			defer nc.Close()
			io.WriteString(nc, strings.ReplaceAll(b, "KEY", accept(r.Header.Get("Sec-WebSocket-Key"))))
		}))
		t.Cleanup(s.Close)

		return s.URL
	}
	const switching = "HTTP/1.1 101 " + mark + "\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nX-Token: " + mark + "\r\nSec-WebSocket-Accept: "
	const picked = switching + "KEY\r\nSec-WebSocket-Protocol: " + mark + "\r\n\r\n"
	quiet, _, _ := silent(t)
	secure := newFar(t, overTLS, nil, echo)
	c := caller(t, nil, func(c *httpclient.Config) { c.HeaderTimeout, c.TLSTimeout = 100*time.Millisecond, 100*time.Millisecond }, logger, nil)
	blocked := caller(t, nil, func(c *httpclient.Config) { c.Allow = nil }, logger, nil)

	// Fail at each stage, and in an open connection.
	var texts []string
	note := func(stage string, err error) {
		if err == nil {
			t.Errorf("%s: no error", stage)
			return
		}

		for e := err; e != nil; e = errors.Unwrap(e) {
			texts = append(texts, stage+": "+fmt.Sprintf("%v %+v", e, e))
		}
	}
	router.Handle("GET /", func(_ http.ResponseWriter, r *http.Request) error {
		ctx := r.Context()
		for stage, tt := range map[string]struct {
			c   *httpclient.Client
			url string
		}{
			"guard":            {blocked, target("ws://" + quiet)},
			"connect":          {c, target("ws://127.0.0.1:1")},
			"TLS timeout":      {c, target("wss://" + quiet)},
			"certificate":      {c, target(secure.URL)},
			"not TLS":          {c, target("wss" + strings.TrimPrefix(answers("HTTP/1.1 400 "+mark+"\r\n\r\n"), "http"))},
			"answer timeout":   {c, target("ws://" + quiet)},
			"hang up":          {c, target(answers(""))},
			"not HTTP":         {c, target(answers(mark + "\r\n\r\n"))},
			"bad header":       {c, target(answers("HTTP/1.1 101 x\r\n" + mark + "\r\n\r\n"))},
			"refused":          {c, target(answers("HTTP/1.1 403 " + mark + "\r\nX-Token: " + mark + "\r\nContent-Length: 6\r\n\r\n" + mark))},
			"redirect":         {c, target(answers("HTTP/1.1 302 " + mark + "\r\nLocation: http://" + mark + "/" + mark + "\r\n\r\n"))},
			"bad redirect":     {c, target(answers("HTTP/1.1 302 " + mark + "\r\nLocation: http://%zz" + mark + "\r\n\r\n"))},
			"wrong accept":     {c, target(answers(switching + mark + "\r\n\r\n"))},
			"no protocol":      {c, target(answers(switching + "KEY\r\n\r\n"))},
			"another protocol": {c, target(answers(switching + "KEY\r\nSec-WebSocket-Protocol: x" + mark + "\r\n\r\n"))},
			"extension":        {c, target(answers(switching + "KEY\r\nSec-WebSocket-Extensions: " + mark + "\r\n\r\n"))},
		} {
			_, err := Dial(ctx, tt.c, tt.url, cfg)
			note(stage, err)
		}

		// An open connection: a close with a reason, a breach, a lost one, and
		// calls it refuses.
		for stage, frames := range map[string][]byte{
			"close":        closeFrame(1008, mark),
			"breach":       wire(true, 0, opText, []byte(mark), true),
			"bad text":     frame(nil, opText, []byte(mark+"\xff")),
			"bad close":    frame(nil, opClose, append([]byte{0, 1}, mark...)),
			"lost in text": frame(nil, opText, []byte(mark))[:4],
		} {
			conn, err := Dial(ctx, c, target(answers(picked+string(frames))), cfg)
			if err != nil {
				t.Errorf("%s: Dial = %v", stage, err)
				continue
			}

			_, _, err = conn.Read(ctx)
			note(stage, err)
			note(stage+", write", conn.Write(ctx, Text, []byte(mark)))
			note(stage+", bad write", conn.Write(ctx, Text, []byte(mark+"\xff")))
			note(stage+", bad close", conn.Close(1, mark))
			conn.Close(CloseNormal, mark)
		}

		return nil
	})
	router.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/", nil))
	list := spans.Wait(t, tr)
	finish()

	// Look for the marker, also in base64, as basic auth would hold it.
	mu.Lock()
	defer mu.Unlock()

	if len(called.List()) != 21 || len(list) != 22 || strings.Count(out.String(), "http call") != 21 {
		t.Errorf("%d events, %d spans, %d log lines", len(called.List()), len(list), strings.Count(out.String(), "http call"))
	}

	texts = append(texts, "log: "+out.String(), fmt.Sprintf("events: %+v", called.List()), "spans: "+spansText(list))
	for _, s := range texts {
		if strings.Contains(s, mark) || strings.Contains(s, "czNjcjN0") {
			t.Errorf("the marker shows in %s", s)
		}
	}
}

// spansText returns the spans as text.
func spansText(list []trace.SpanData) string {
	var b strings.Builder
	for _, s := range list {
		fmt.Fprintf(&b, "%+v\n", s)
	}

	return b.String()
}

// lockedWriter is a writer many goroutines share.
type lockedWriter struct {
	mu *sync.Mutex
	w  io.Writer
}

// Write writes p.
func (l lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()

	return l.w.Write(p)
}

// TestDialTogetherStress writes, reads, pings and closes from many
// goroutines at once, and checks that every message arrives whole, once.
func TestDialTogetherStress(t *testing.T) {
	noneLeft(t)
	for _, how := range []int{plain, overTLS} {
		s := newFar(t, how, nil, func(p *peer, r *http.Request) {
			// Ping between the echoes.
			for {
				f, err := p.next()
				if err != nil {
					return
				}

				switch f.op {
				case opBinary:
					p.nc.Write(append(frame(nil, opPing, []byte("p")), frame(nil, opBinary, f.p)...))
				case opClose:
					p.nc.Write(frame(nil, opClose, f.p))
					return
				}
			}
		})
		conn := mustDial(t, caller(t, s, nil, nil, nil), s.URL, DialConfig{})
		const writers, each = 16, 50
		var wg sync.WaitGroup
		for w := range writers {
			wg.Go(func() {
				for i := range each {
					b := bytes.Repeat([]byte{byte(w), byte(i)}, 1+(w*i*37)%40000)
					if err := conn.Write(t.Context(), Binary, b); err != nil {
						t.Errorf("Write = %v", err)
						return
					}
				}
			})
		}

		seen := map[[2]byte]bool{}
		for range writers * each {
			_, b, err := conn.Read(t.Context())
			if err != nil {
				t.Fatal(err)
			}

			k := [2]byte{b[0], b[1]}
			if seen[k] || !bytes.Equal(b, bytes.Repeat(k[:], 1+(int(k[0])*int(k[1])*37)%40000)) {
				t.Fatalf("message %v came twice or mixed", k)
			}

			seen[k] = true
		}

		wg.Wait()

		// Close while many still call.
		for range 8 {
			wg.Go(func() {
				for conn.Write(t.Context(), Binary, []byte("ab")) == nil {
				}
			})
			wg.Go(func() {
				for {
					if _, _, err := conn.Read(t.Context()); err != nil && err != errReading {
						return
					}
				}
			})
			wg.Go(func() { conn.Close(CloseNormal, "") })
		}

		wg.Wait()
	}
}

// TestDialWriteStuck checks over TCP and TLS that a server that stops
// reading fails a Write within Write, which ends the connection.
func TestDialWriteStuck(t *testing.T) {
	noneLeft(t)
	for _, how := range []int{plain, overTLS} {
		hold := make(chan struct{})
		s := newFar(t, how, nil, func(*peer, *http.Request) { <-hold })
		conn := mustDial(t, caller(t, s, nil, nil, nil), s.URL, DialConfig{Write: 200 * time.Millisecond})
		start := time.Now()
		var err error
		for err == nil && time.Since(start) < 10*time.Second {
			err = conn.Write(t.Context(), Binary, make([]byte, 1<<20))
		}

		if !errors.Is(err, os.ErrDeadlineExceeded) || !strings.Contains(err.Error(), "ended the connection") {
			t.Errorf("Write = %v", err)
		}

		if err := readErr(t, conn); !errors.Is(err, net.ErrClosed) {
			t.Errorf("Read = %v", err)
		}

		start = time.Now()
		if err := conn.Close(CloseNormal, ""); err != nil || time.Since(start) > time.Second {
			t.Errorf("Close = %v after %v", err, time.Since(start))
		}

		close(hold)
	}
}

// TestDialChannels puts it all together, as an app with a protocol of its own
// would: a subprotocol whose binary messages start with a channel's number, a
// bearer token, a private address in Allow, a CA of its own, and a
// connection that lives past the client's Timeout and with a context.
func TestDialChannels(t *testing.T) {
	noneLeft(t)
	const ask, answer, result = 1, 2, 3
	s := newFar(t, overTLS, func(r *http.Request) http.Header {
		return http.Header{"Sec-Websocket-Protocol": {r.Header.Get("Sec-WebSocket-Protocol")}}
	}, func(p *peer, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer t0ken" || r.URL.Query().Get("room") != "7" {
			t.Errorf("request = %s, %v", r.URL, r.Header)
		}

		// Answer each question, until bye.
		for {
			f, err := p.next()
			if err != nil || f.op != opBinary || f.p[0] != ask {
				t.Errorf("frame = %+v, %v", f, err)
				return
			}

			if string(f.p[1:]) == "bye" {
				p.send(frame(nil, opBinary, append([]byte{result}, "ok"...)), closeFrame(1000, ""))
				p.want(opClose, string(code(1000, "")))

				return
			}

			p.send(frame(nil, opBinary, append([]byte{answer}, f.p[1:]...)))
		}
	})
	c := caller(t, s, func(c *httpclient.Config) { c.Timeout = 500 * time.Millisecond }, nil, nil)
	life, end := context.WithCancel(t.Context())
	defer end()
	conn, err := Dial(life, c, "wss"+strings.TrimPrefix(s.URL, "https")+"/talk?room=7", DialConfig{Header: http.Header{"Authorization": {"Bearer t0ken"}}, Protocols: []string{"channels.v2"}, MaxMessage: 256 << 10})
	if err != nil {
		t.Fatal(err)
	}

	if conn.Protocol() != "channels.v2" {
		t.Errorf("Protocol = %q", conn.Protocol())
	}

	say := func(s string) {
		t.Helper()
		if err := conn.Write(life, Binary, append([]byte{ask}, s...)); err != nil {
			t.Errorf("Write = %v", err)
		}
	}
	say("one")
	wantRead(t, conn, Binary, "\x02one")
	time.Sleep(700 * time.Millisecond)
	say("two")
	wantRead(t, conn, Binary, "\x02two")
	say("bye")
	wantRead(t, conn, Binary, "\x03ok")
	if ce, ok := errors.AsType[*CloseError](readErr(t, conn)); !ok || ce.Code != CloseNormal {
		t.Errorf("close = %+v", ce)
	}

	closeWell(t, conn)
}
