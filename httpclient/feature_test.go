package httpclient_test

import (
	"bytes"
	"context"
	"crypto/x509"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	stdlog "log"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.vel.build/velocity/httpclient"
	"go.vel.build/velocity/log"
)

// These tests dial real TCP on 127.0.0.1 and ::1 only. Every other address
// they name is refused by the guard before the connect, so no packet leaves
// the machine.

// loopback allows the test servers on 127.0.0.1.
var loopback = []netip.Prefix{netip.MustParsePrefix("127.0.0.1/32")}

// server is a test server on 127.0.0.1 that counts its requests.
type server struct {
	*httptest.Server
	hits atomic.Int64
}

// newServer starts h on 127.0.0.1 and stops it when the test ends.
func newServer(t *testing.T, h http.Handler) *server {
	t.Helper()
	s := &server{}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.hits.Add(1)
		h.ServeHTTP(w, r)
	}))
	t.Cleanup(s.Close)

	return s
}

// port returns the server's port.
func (s *server) port() string {
	_, port, _ := net.SplitHostPort(s.Listener.Addr().String())

	return port
}

// ok answers 200 "ok".
var ok = http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, "ok") })

// fakeDNS answers A and AAAA queries in memory with the addresses answer
// returns for a name and the count of earlier queries of that type for it.
type fakeDNS struct {
	answer func(name string, n int) []netip.Addr
	mu     sync.Mutex
	seen   map[string]int
}

// resolver returns a Go resolver that asks d over an in-memory pipe.
func (d *fakeDNS) resolver() *net.Resolver {
	return &net.Resolver{PreferGo: true, Dial: func(context.Context, string, string) (net.Conn, error) {
		client, srv := net.Pipe()
		go d.serve(srv)

		return client, nil
	}}
}

// serve answers DNS over TCP framing on conn until it closes.
func (d *fakeDNS) serve(conn net.Conn) {
	defer conn.Close()
	for {
		var n [2]byte
		if _, err := io.ReadFull(conn, n[:]); err != nil {
			return
		}

		q := make([]byte, binary.BigEndian.Uint16(n[:]))
		if _, err := io.ReadFull(conn, q); err != nil {
			return
		}

		resp := d.reply(q)
		conn.Write(append(binary.BigEndian.AppendUint16(nil, uint16(len(resp))), resp...))
	}
}

// reply builds the answer to the query q.
func (d *fakeDNS) reply(q []byte) []byte {
	// Read the question: the name's labels, then type and class.
	i := 12
	var labels []string
	for q[i] != 0 {
		labels = append(labels, string(q[i+1:i+1+int(q[i])]))
		i += 1 + int(q[i])
	}

	qtype := binary.BigEndian.Uint16(q[i+1:])
	question := q[12 : i+5]
	name := strings.Join(labels, ".")

	// Count the query, then pick the addresses of its type.
	d.mu.Lock()
	if d.seen == nil {
		d.seen = map[string]int{}
	}

	key := fmt.Sprint(name, qtype)
	n := d.seen[key]
	d.seen[key]++
	d.mu.Unlock()

	var rrs [][]byte
	for _, a := range d.answer(name, n) {
		rr := []byte{0xc0, 12}
		switch {
		case qtype == 1 && a.Is4():
			b := a.As4()
			rr = append(rr, 0, 1, 0, 1, 0, 0, 0, 0, 0, 4)
			rrs = append(rrs, append(rr, b[:]...))
		case qtype == 28 && a.Is6():
			b := a.As16()
			rr = append(rr, 0, 28, 0, 1, 0, 0, 0, 0, 0, 16)
			rrs = append(rrs, append(rr, b[:]...))
		}
	}

	// Header: the query's id, a response with recursion, one question.
	resp := append([]byte{q[0], q[1], 0x81, 0x80, 0, 1, 0, byte(len(rrs)), 0, 0, 0, 0}, question...)

	return append(resp, bytes.Join(rrs, nil)...)
}

// always returns an answer func that gives addrs every time.
func always(addrs ...string) func(string, int) []netip.Addr {
	return func(string, int) []netip.Addr {
		var as []netip.Addr
		for _, s := range addrs {
			as = append(as, netip.MustParseAddr(s))
		}

		return as
	}
}

// netClient returns a New client that logs to logger and resolves names
// with dns.
func netClient(t *testing.T, cfg httpclient.Config, logger *log.Logger, dns *fakeDNS) *httpclient.Client {
	t.Helper()
	var r *net.Resolver
	if dns != nil {
		r = dns.resolver()
	}

	c, err := httpclient.NewResolver(cfg, logger, r)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	return c
}

// logged returns cfg and a logger that writes JSON lines to the returned
// buffer.
func logged(t *testing.T, cfg httpclient.Config) (httpclient.Config, *log.Logger, *bytes.Buffer) {
	t.Helper()
	var out bytes.Buffer
	logger, err := log.NewWriter(log.Config{Format: "json", Level: "debug"}, &out)
	if err != nil {
		t.Fatal(err)
	}

	return cfg, logger, &out
}

// TestGuardBlocks checks, at connect time, an address in every block the
// IANA special purpose registries mark Globally Reachable False, multicast,
// IPv4-mapped, NAT64, 6to4 and the AWS metadata addresses: each fails with
// ErrBlocked on the first attempt and the server on loopback sees nothing.
func TestGuardBlocks(t *testing.T) {
	s := newServer(t, ok)
	cfg, lg, out := logged(t, httpclient.DefaultConfig())
	c := netClient(t, cfg, lg, nil)
	for _, addr := range []string{
		// IPv4.
		"0.0.0.0", "0.1.2.3", "10.0.0.5", "10.255.255.255", "100.64.0.1", "100.127.255.254",
		"127.0.0.1", "127.1.2.3", "169.254.0.1", "169.254.169.254", "172.16.0.1", "172.31.255.255",
		"192.0.0.1", "192.0.0.7", "192.0.0.8", "192.0.0.170", "192.0.0.171", "192.0.2.1", "192.88.99.2",
		"192.168.1.1", "198.18.0.1", "198.19.255.255", "198.51.100.7", "203.0.113.9",
		"224.0.0.1", "239.255.255.250", "240.0.0.1", "255.255.255.255",
		// IPv6.
		"::", "::1", "::ffff:127.0.0.1", "::ffff:169.254.169.254", "::ffff:10.0.0.5",
		"::127.0.0.1", "64:ff9b::a9fe:a9fe", "64:ff9b::7f00:1", "64:ff9b::a00:5",
		"64:ff9b:1::1", "100::1", "100:0:0:1::1", "2001::1", "2001:2::1", "2001:10::1",
		"2001:db8::1", "2002:a9fe:a9fe::1", "2002:7f00:1::1", "3fff::1", "5f00::1",
		"fc00::1", "fd00:ec2::254", "fe80::1", "fec0::1", "ff02::1", "ff05::2",
	} {
		host := addr
		if strings.Contains(addr, ":") {
			host = "[" + addr + "]"
		}

		out.Reset()
		_, err := c.Get(t.Context(), "http://"+host+":"+s.port()+"/latest/meta-data/")
		if !errors.Is(err, httpclient.ErrBlocked) {
			t.Errorf("%s: err = %v, want ErrBlocked", addr, err)
		}

		if !strings.Contains(out.String(), `"attempts":1,`) {
			t.Errorf("%s: retried: %s", addr, out.String())
		}
	}

	if s.hits.Load() != 0 {
		t.Errorf("server saw %d requests", s.hits.Load())
	}
}

// TestGuardDNS checks that a name answering a blocked address fails, by A or
// AAAA record, and that a blocked answer beside an allowed one is skipped.
func TestGuardDNS(t *testing.T) {
	s := newServer(t, ok)
	for _, addrs := range [][]string{
		{"127.0.0.1"}, {"::1"}, {"::ffff:127.0.0.1"}, {"169.254.169.254"}, {"fd00:ec2::254"},
		{"64:ff9b::a9fe:a9fe"}, {"10.0.0.1", "127.0.0.1"}, {"::ffff:169.254.169.254", "::1"},
	} {
		c := netClient(t, httpclient.DefaultConfig(), nil, &fakeDNS{answer: always(addrs...)})
		if _, err := c.Get(t.Context(), "http://evil.test:"+s.port()+"/"); !errors.Is(err, httpclient.ErrBlocked) {
			t.Errorf("%v: err = %v, want ErrBlocked", addrs, err)
		}
	}

	if s.hits.Load() != 0 {
		t.Errorf("server saw %d requests", s.hits.Load())
	}

	// With loopback allowed, the metadata answer is refused and the next
	// answer, 127.0.0.1, is used.
	cfg := httpclient.DefaultConfig()
	cfg.Allow = loopback
	c := netClient(t, cfg, nil, &fakeDNS{answer: always("169.254.169.254", "127.0.0.1")})
	if status, body, err := get(t, c, "http://mixed.test:"+s.port()+"/"); err != nil || status != 200 || body != "ok" {
		t.Errorf("mixed answers = %d %q %v", status, body, err)
	}
}

// TestGuardRebinding checks DNS rebinding: a name that answers a public
// address to the app's own check, then 127.0.0.1 to the connect, is refused
// at the connect.
func TestGuardRebinding(t *testing.T) {
	s := newServer(t, ok)
	dns := &fakeDNS{answer: func(_ string, n int) []netip.Addr {
		if n == 0 {
			return []netip.Addr{netip.MustParseAddr("93.184.215.14")}
		}

		return []netip.Addr{netip.MustParseAddr("127.0.0.1")}
	}}

	// The app's own check sees a public address.
	ips, err := dns.resolver().LookupNetIP(t.Context(), "ip4", "rebind.test")
	if err != nil || len(ips) != 1 || ips[0].String() != "93.184.215.14" {
		t.Fatalf("first answer = %v, %v", ips, err)
	}

	// The connect sees the new answer and refuses it.
	c := netClient(t, httpclient.DefaultConfig(), nil, dns)
	if _, err := c.Get(t.Context(), "http://rebind.test:"+s.port()+"/"); !errors.Is(err, httpclient.ErrBlocked) {
		t.Errorf("err = %v, want ErrBlocked", err)
	}

	if s.hits.Load() != 0 {
		t.Errorf("server saw %d requests", s.hits.Load())
	}
}

// TestGuardRebindingBetweenCalls checks that a name allowed on one call and
// rebound to a blocked address before the next is refused on the next
// connect.
func TestGuardRebindingBetweenCalls(t *testing.T) {
	// The server closes each connection, so every call dials again.
	s := newServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Connection", "close")
		io.WriteString(w, "ok")
	}))
	dns := &fakeDNS{answer: func(_ string, n int) []netip.Addr {
		if n == 0 {
			return []netip.Addr{netip.MustParseAddr("127.0.0.1")}
		}

		return []netip.Addr{netip.MustParseAddr("169.254.169.254")}
	}}

	cfg := httpclient.DefaultConfig()
	cfg.Allow = loopback
	c := netClient(t, cfg, nil, dns)
	target := "http://flip.test:" + s.port() + "/"
	if status, _, err := get(t, c, target); err != nil || status != 200 {
		t.Fatalf("first call = %d, %v", status, err)
	}

	if _, err := c.Get(t.Context(), target); !errors.Is(err, httpclient.ErrBlocked) {
		t.Errorf("second call = %v, want ErrBlocked", err)
	}
}

// TestGuardRedirect checks that every redirect hop meets the guard: to the
// metadata address, to a name that answers a private address, and to a live
// listener on ::1 that Allow does not name.
func TestGuardRedirect(t *testing.T) {
	// A live listener on ::1, which must never be reached.
	ln, err := net.Listen("tcp6", "[::1]:0")
	if err != nil {
		t.Skipf("no ::1: %v", err)
	}

	var v6hits atomic.Int64
	v6 := &httptest.Server{Listener: ln, Config: &http.Server{Handler: http.HandlerFunc(func(http.ResponseWriter, *http.Request) { v6hits.Add(1) })}}
	v6.Start()
	t.Cleanup(v6.Close)

	for _, target := range []string{
		"http://169.254.169.254/latest/meta-data/iam/security-credentials/",
		"http://[fd00:ec2::254]/latest/meta-data/",
		"http://internal.test/admin",
		v6.URL + "/admin",
	} {
		s := newServer(t, http.RedirectHandler(target, http.StatusFound))
		cfg := httpclient.DefaultConfig()
		cfg.Allow = loopback
		c := netClient(t, cfg, nil, &fakeDNS{answer: always("10.1.2.3")})
		if _, err := c.Get(t.Context(), s.URL+"/hook"); !errors.Is(err, httpclient.ErrBlocked) {
			t.Errorf("redirect to %s: err = %v, want ErrBlocked", target, err)
		}

		if s.hits.Load() != 1 {
			t.Errorf("redirect to %s: first hop saw %d requests", target, s.hits.Load())
		}
	}

	if v6hits.Load() != 0 {
		t.Errorf("::1 listener saw %d requests", v6hits.Load())
	}
}

// TestGuardRetry checks that a retry dials again through the guard: the name
// answers 127.0.0.1 for the first attempt, a 503 that closes the connection,
// and 10.0.0.5 for the second, which is refused and not retried again.
func TestGuardRetry(t *testing.T) {
	s := newServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Connection", "close")
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	dns := &fakeDNS{answer: func(_ string, n int) []netip.Addr {
		if n == 0 {
			return []netip.Addr{netip.MustParseAddr("127.0.0.1")}
		}

		return []netip.Addr{netip.MustParseAddr("10.0.0.5")}
	}}

	cfg, lg, out := logged(t, httpclient.DefaultConfig())
	cfg.Allow = loopback
	c := netClient(t, cfg, lg, dns)
	if _, err := c.Get(t.Context(), "http://retry.test:"+s.port()+"/"); !errors.Is(err, httpclient.ErrBlocked) {
		t.Errorf("err = %v, want ErrBlocked", err)
	}

	if s.hits.Load() != 1 || !strings.Contains(out.String(), `"attempts":2,`) {
		t.Errorf("server saw %d requests; log %s", s.hits.Load(), out.String())
	}
}

// TestGuardAllow checks that Allow opens the ranges it names and no more.
func TestGuardAllow(t *testing.T) {
	s := newServer(t, ok)
	for _, tt := range []struct {
		allow string
		ok    bool
	}{{"127.0.0.1/32", true}, {"127.0.0.0/8", true}, {"10.0.0.0/8", false}, {"127.0.0.2/32", false}} {
		cfg := httpclient.DefaultConfig()
		cfg.Allow = []netip.Prefix{netip.MustParsePrefix(tt.allow)}
		c := netClient(t, cfg, nil, nil)
		status, _, err := get(t, c, s.URL)
		if tt.ok != (err == nil && status == 200) || !tt.ok && !errors.Is(err, httpclient.ErrBlocked) {
			t.Errorf("Allow %s: %d, %v", tt.allow, status, err)
		}
	}
}

// TestNoEnvProxy checks that HTTP_PROXY and HTTPS_PROXY are ignored: the
// request goes to the target, which the guard checks, not to the proxy.
func TestNoEnvProxy(t *testing.T) {
	proxy := newServer(t, ok)
	target := newServer(t, ok)
	t.Setenv("HTTP_PROXY", proxy.URL)
	t.Setenv("HTTPS_PROXY", proxy.URL)
	t.Setenv("NO_PROXY", "")

	cfg := httpclient.DefaultConfig()
	cfg.Allow = loopback
	c := netClient(t, cfg, nil, &fakeDNS{answer: always("127.0.0.1")})
	if status, _, err := get(t, c, "http://target.test:"+target.port()+"/"); err != nil || status != 200 {
		t.Fatalf("Get = %d, %v", status, err)
	}

	if proxy.hits.Load() != 0 || target.hits.Load() != 1 {
		t.Errorf("proxy saw %d, target %d", proxy.hits.Load(), target.hits.Load())
	}

	// Without Allow, the proxy cannot carry the call past the guard either.
	c = netClient(t, httpclient.DefaultConfig(), nil, &fakeDNS{answer: always("127.0.0.1")})
	if _, err := c.Get(t.Context(), "http://target.test:"+target.port()+"/"); !errors.Is(err, httpclient.ErrBlocked) || proxy.hits.Load() != 0 {
		t.Errorf("Get = %v, proxy saw %d", err, proxy.hits.Load())
	}
}

// TestTLS checks that a certificate the roots do not sign fails on the first
// attempt, that RootCAs adds a private CA, and that an https to http
// redirect is refused before the http hop.
func TestTLS(t *testing.T) {
	plain := newServer(t, ok)
	var hits atomic.Int64
	tlsSrv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.URL.Path == "/down" {
			http.Redirect(w, r, plain.URL+"/", http.StatusFound)
			return
		}

		io.WriteString(w, "secure")
	}))
	tlsSrv.Config.ErrorLog = stdlog.New(io.Discard, "", 0)
	tlsSrv.StartTLS()
	t.Cleanup(tlsSrv.Close)

	// The system roots do not know the test CA.
	cfg, lg, out := logged(t, httpclient.DefaultConfig())
	cfg.Allow = loopback
	c := netClient(t, cfg, lg, nil)
	_, err := c.Get(t.Context(), tlsSrv.URL)
	if _, ok := errors.AsType[x509.UnknownAuthorityError](err); !ok {
		t.Errorf("system roots: err = %v", err)
	}

	if !strings.Contains(out.String(), `"attempts":1,`) || hits.Load() != 0 {
		t.Errorf("system roots: %d hits; log %s", hits.Load(), out.String())
	}

	// RootCAs trusts it.
	pool := x509.NewCertPool()
	pool.AddCert(tlsSrv.Certificate())
	cfg.RootCAs = pool
	c = netClient(t, cfg, lg, nil)
	if status, body, err := get(t, c, tlsSrv.URL); err != nil || status != 200 || body != "secure" {
		t.Errorf("RootCAs: %d %q %v", status, body, err)
	}

	// A redirect to http is refused.
	if _, _, err := get(t, c, tlsSrv.URL+"/down"); !errors.Is(err, httpclient.ErrRedirects) || plain.hits.Load() != 0 {
		t.Errorf("https to http: %v, http hop saw %d", err, plain.hits.Load())
	}
}

// TestTLSTimeout checks that a server that accepts and never answers the
// TLS handshake fails the attempt at TLSTimeout.
func TestTLSTimeout(t *testing.T) {
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	// Accept and hold each connection until the test ends.
	var wg sync.WaitGroup
	done := make(chan struct{})
	wg.Go(func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}

			wg.Go(func() {
				<-done
				conn.Close()
			})
		}
	})
	defer wg.Wait()
	defer ln.Close()
	defer close(done)

	cfg := httpclient.DefaultConfig()
	cfg.Allow = loopback
	cfg.TLSTimeout = 200 * time.Millisecond
	cfg.Retries = 0
	c := netClient(t, cfg, nil, nil)
	start := time.Now()
	_, err = c.Get(t.Context(), "https://"+ln.Addr().String()+"/")
	if err == nil || !strings.Contains(err.Error(), "TLS handshake timeout") || time.Since(start) > 5*time.Second {
		t.Errorf("err = %v after %s", err, time.Since(start))
	}

	// A stream's long waits leave TLSTimeout in force.
	req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://"+ln.Addr().String()+"/", nil)
	start = time.Now()
	_, err = c.Do(req, httpclient.Stream(time.Hour, time.Hour))
	if err == nil || !strings.Contains(err.Error(), "TLS handshake timeout") || time.Since(start) > 5*time.Second {
		t.Errorf("stream: err = %v after %s", err, time.Since(start))
	}
}

// TestDialTimeout checks that DialTimeout bounds opening a connection, name
// lookup included.
func TestDialTimeout(t *testing.T) {
	hang := &net.Resolver{PreferGo: true, Dial: func(ctx context.Context, _, _ string) (net.Conn, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	}}

	cfg := httpclient.DefaultConfig()
	cfg.DialTimeout = 200 * time.Millisecond
	cfg.Retries = 0
	c, err := httpclient.NewResolver(cfg, nil, hang)
	if err != nil {
		t.Fatal(err)
	}

	start := time.Now()
	_, err = c.Get(t.Context(), "http://slow-dns.test/")
	if err == nil || time.Since(start) > 5*time.Second {
		t.Errorf("err = %v after %s", err, time.Since(start))
	}

	// A stream's long waits leave DialTimeout in force.
	req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://slow-dns.test/", nil)
	start = time.Now()
	_, err = c.Do(req, httpclient.Stream(time.Hour, time.Hour))
	if err == nil || time.Since(start) > 5*time.Second {
		t.Errorf("stream: err = %v after %s", err, time.Since(start))
	}
}

// TestRedactNetwork checks that a failed dial's error and log line keep the
// scheme, host and path, and drop the user info and query.
func TestRedactNetwork(t *testing.T) {
	cfg, lg, out := logged(t, httpclient.DefaultConfig())
	c := netClient(t, cfg, lg, nil)
	_, err := c.Get(t.Context(), "http://admin:"+secret+"@169.254.169.254/hook?token="+secret+"#"+secret)
	want := `Get "http://169.254.169.254": httpclient: address not allowed`
	if err == nil || err.Error() != want {
		t.Errorf("err = %v\nwant %s", err, want)
	}

	if _, ok := errors.AsType[*url.Error](err); !ok {
		t.Errorf("err %T is not a *url.Error", err)
	}

	if strings.Contains(out.String(), secret) || strings.Contains(out.String(), "admin") {
		t.Errorf("log = %s", out.String())
	}
}

// TestBlockedNoAddress checks that a name refused by the guard fails with
// ErrBlocked and neither the error nor the log line names the address it
// resolved to, so the error is no map of internal DNS.
func TestBlockedNoAddress(t *testing.T) {
	cfg, lg, out := logged(t, httpclient.DefaultConfig())
	c := netClient(t, cfg, lg, &fakeDNS{answer: always("10.0.0.5")})
	_, err := c.Get(t.Context(), "http://internal.test/")
	if !errors.Is(err, httpclient.ErrBlocked) || err.Error() != `Get "http://internal.test": httpclient: address not allowed` {
		t.Errorf("err = %v", err)
	}

	if strings.Contains(out.String(), "10.0.0.5") || !strings.Contains(out.String(), "address not allowed") {
		t.Errorf("log = %s", out.String())
	}
}

// TestGuardAllowCopied checks that changing the caller's Allow slice after
// New does not change what the client may reach.
func TestGuardAllowCopied(t *testing.T) {
	s := newServer(t, ok)
	cfg := httpclient.DefaultConfig()
	cfg.Allow = []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8")}
	c := netClient(t, cfg, nil, nil)
	cfg.Allow[0] = netip.MustParsePrefix("127.0.0.0/8")
	if _, err := c.Get(t.Context(), s.URL); !errors.Is(err, httpclient.ErrBlocked) || s.hits.Load() != 0 {
		t.Errorf("Get = %v, server saw %d", err, s.hits.Load())
	}
}

// TestRootCAsCopied checks that a CA added to the caller's pool after New is
// not trusted by the client.
func TestRootCAsCopied(t *testing.T) {
	srv := httptest.NewUnstartedServer(ok)
	srv.Config.ErrorLog = stdlog.New(io.Discard, "", 0)
	srv.StartTLS()
	t.Cleanup(srv.Close)

	pool := x509.NewCertPool()
	cfg := httpclient.DefaultConfig()
	cfg.Allow = loopback
	cfg.RootCAs = pool
	c := netClient(t, cfg, nil, nil)
	pool.AddCert(srv.Certificate())
	if _, err := c.Get(t.Context(), srv.URL); err == nil || !strings.Contains(err.Error(), "certificate") {
		t.Errorf("Get = %v, want a certificate error", err)
	}
}

// TestRedactPathNetwork checks that a refused dial to a Slack-style path
// shows the scheme and host only, in the error and the log line.
func TestRedactPathNetwork(t *testing.T) {
	cfg, lg, out := logged(t, httpclient.DefaultConfig())
	c := netClient(t, cfg, lg, nil)
	_, err := c.Get(t.Context(), "http://10.0.0.5/services/T01/B02/SECRET?token=SECRET")
	if !errors.Is(err, httpclient.ErrBlocked) || strings.Contains(err.Error(), "SECRET") || strings.Contains(out.String(), "SECRET") || strings.Contains(out.String(), "/services") {
		t.Errorf("err = %v, log = %s", err, out.String())
	}
}

// TestIdempotencyKeyResend checks that a POST whose reused connection fails
// before any reply is sent once, and that the transport sends it again when
// it carries Idempotency-Key or X-Idempotency-Key.
func TestIdempotencyKeyResend(t *testing.T) {
	for _, key := range []string{"", "Idempotency-Key", "X-Idempotency-Key"} {
		// The first POST loses its connection before any reply.
		var posts atomic.Int64
		h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodPost && posts.Add(1) == 1 {
				conn, _, _ := w.(http.Hijacker).Hijack()
				conn.Close()
				return
			}

			io.WriteString(w, "ok")
		})
		s := newServer(t, h)

		cfg := httpclient.DefaultConfig()
		cfg.Allow = loopback
		c := netClient(t, cfg, nil, nil)

		// A GET leaves a connection in the pool for the POST to reuse.
		if _, body, err := get(t, c, s.URL); err != nil || body != "ok" {
			t.Fatalf("GET = %q, %v", body, err)
		}

		req, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, s.URL+"/v1/charges", bytes.NewReader([]byte("job")))
		if key != "" {
			req.Header.Set(key, "charge-1")
		}

		resp, err := c.Do(req)
		switch {
		case key == "" && (err == nil || posts.Load() != 1):
			t.Errorf("no key: %v after %d sends; want an error after 1", err, posts.Load())
		case key != "" && (err != nil || posts.Load() != 2 || s.hits.Load() != 3):
			t.Errorf("%s: %v after %d sends; want the transport's resend", key, err, posts.Load())
		}

		if err == nil {
			resp.Body.Close()
		}
	}
}
