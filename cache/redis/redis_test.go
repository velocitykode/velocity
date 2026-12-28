package redis

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"syscall"
	"testing"
	"time"

	"go.vel.build/velocity/cache"
	"go.vel.build/velocity/config"
	"go.vel.build/velocity/internal/resp"
)

// TestRedisOptions checks the URLs the redis driver takes.
func TestRedisOptions(t *testing.T) {
	for _, tc := range []struct {
		url, addr, user, pass, sni string
		db                         int
	}{
		{url: "redis://cache", addr: "cache:6379"},
		{url: "redis://cache:7000/", addr: "cache:7000"},
		{url: "redis://cache/2", addr: "cache:6379", db: 2},
		{url: "redis://:pw@cache", addr: "cache:6379", pass: "pw"},
		{url: "rediss://app:p%40ss@cache.example:6380/0", addr: "cache.example:6380", user: "app", pass: "p@ss", sni: "cache.example"},
		{url: "redis://[::1]:6390", addr: "[::1]:6390"},
	} {
		opts, err := redisOptions(tc.url)
		if err != nil {
			t.Errorf("%s: %v", tc.url, err)

			continue
		}

		sni := ""
		if opts.TLS != nil {
			sni = opts.TLS.ServerName
			if opts.TLS.InsecureSkipVerify || opts.TLS.MinVersion < 0x0303 {
				t.Errorf("%s: weak TLS settings", tc.url)
			}
		}

		if opts.Addr != tc.addr || opts.User != tc.user || opts.Password.Reveal() != tc.pass || opts.DB != tc.db || sni != tc.sni {
			t.Errorf("%s = %+v, want %+v", tc.url, opts, tc)
		}

		if opts.MaxConns != redisConns || opts.Timeout != redisTimeout || opts.MaxBulk != cache.MaxValue {
			t.Errorf("%s limits = %+v", tc.url, opts)
		}
	}
}

// TestRedisBadURL checks that each bad URL is refused without quoting it.
func TestRedisBadURL(t *testing.T) {
	for _, url := range []string{
		"",
		"myhost:6379",
		"http://u:hunter2@myhost",
		"redis:hunter2",
		"redis://u:hunter2@",
		"redis://u:hunter2@myhost:port",
		"redis://u:hunter2@myhost/db",
		"redis://u:hunter2@myhost/-1",
		"redis://u:hunter2@myhost?tls=false",
		"redis://u:hunter2@myhost#x",
		"redis://u:hunter2@myhost/0/1",
		"redis://u:hunter2@my host",
		"redis://hunter2@myhost",
		"redis://u:hunter2@myhost/+3",
	} {
		_, err := cache.New(t.Context(), redisConfig(url))
		if !errors.Is(err, errURL) || strings.Contains(err.Error(), "hunter2") || strings.Contains(err.Error(), "myhost") {
			t.Errorf("New(%q) = %v, want errURL without the URL", url, err)
		}
	}
}

// TestRedisBadReplies checks that a reply of the wrong type is an error, not
// a value.
func TestRedisBadReplies(t *testing.T) {
	ctx := t.Context()
	for _, tc := range []struct {
		name string
		ans  func(args []string) string
		call func(r *store) error
	}{
		{"get int", fixed(":1\r\n"), func(r *store) error { _, _, err := r.Get(ctx, "k"); return err }},
		{"get error", fixed("-WRONGTYPE Operation against k\r\n"), func(r *store) error { _, _, err := r.Get(ctx, "k"); return err }},
		{"set not ok", fixed("+QUEUED\r\n"), func(r *store) error { return r.Set(ctx, "k", nil, time.Second) }},
		{"set bulk", fixed("$2\r\nOK\r\n"), func(r *store) error { return r.Set(ctx, "k", nil, time.Second) }},
		{"del not int", fixed("+OK\r\n"), func(r *store) error { return r.Delete(ctx, "k") }},
		{"incr error in multi", fixed("-ERR no\r\n"), incr(ctx)},
		{"exec not array", tx("+OK\r\n"), incr(ctx)},
		{"exec null", tx("*-1\r\n"), incr(ctx)},
		{"exec short", tx("*1\r\n:1\r\n"), incr(ctx)},
		{"exec count error", tx("*2\r\n+OK\r\n-ERR value is not an integer\r\n"), incr(ctx)},
		{"exec count not int", tx("*2\r\n+OK\r\n+1\r\n"), incr(ctx)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.call(openRedis(t, "redis://"+listen(t, commands(tc.ans)))); err == nil || strings.Contains(err.Error(), "k\"") {
				t.Errorf("error = %v, want a quiet error", err)
			}
		})
	}
}

// fixed answers every command with reply.
func fixed(reply string) func([]string) string { return func([]string) string { return reply } }

// tx answers MULTI and queued commands as a server does, and EXEC with exec.
func tx(exec string) func([]string) string {
	return func(args []string) string {
		switch args[0] {
		case "MULTI":
			return "+OK\r\n"
		case "EXEC":
			return exec
		}

		return "+QUEUED\r\n"
	}
}

// incr returns a call of Incr.
func incr(ctx context.Context) func(r *store) error {
	return func(r *store) error {
		_, err := r.Incr(ctx, "k", time.Second)

		return err
	}
}

// TestRedisDown checks that a dial error never quotes the password.
func TestRedisDown(t *testing.T) {
	c, err := cache.New(t.Context(), redisConfig("redis://u:hunter2@127.0.0.1:1"))
	if err != nil {
		t.Fatal(err)
	}

	defer c.Close()
	_, _, err = c.Space("s").Get(t.Context(), "jane@example.com")
	if err == nil || err.Error() != "cache: redis: connection refused" {
		t.Errorf("Get error = %v, want connection refused and nothing more", err)
	}
}

// The real servers the tests below use: a plain one for the server-side TTL
// checks, and one that needs a login, on a plain and a TLS port, with the
// test CA. Unset, the tests skip.
var (
	redisAuthAddr = os.Getenv("CACHE_TEST_REDIS_AUTH")
	redisTLSAddr  = os.Getenv("CACHE_TEST_REDIS_TLS")
	redisCA       = os.Getenv("CACHE_TEST_REDIS_CA")
)

// need skips the test unless every value is set.
func need(t *testing.T, vals ...string) {
	for _, v := range vals {
		if v == "" {
			t.Skip("the CACHE_TEST_REDIS servers are not set")
		}
	}
}

// pttl returns the server's time to live for key, in milliseconds.
func pttl(t *testing.T, r *store, key string) int64 {
	t.Helper()
	rep, err := r.pool.Do(t.Context(), resp.AppendCommand(nil, "PTTL", key), 1)
	if err != nil {
		t.Fatal(err)
	}

	return rep[0].Int
}

// TestRedisServerTTL checks on the server that Set and Count give each key
// its expiry, and that later counts keep the window's end.
func TestRedisServerTTL(t *testing.T) {
	need(t, redisAddr)
	r := openRedis(t, "redis://"+redisAddr)
	prefix := "t" + rand.Text()[:10]
	c, err := cache.NewStore(cache.Config{Prefix: prefix, TTL: time.Hour}, r)
	if err != nil {
		t.Fatal(err)
	}

	s := c.Space("ttl")
	ctx := t.Context()
	if err := s.Set(ctx, "default", []byte("v"), 0); err != nil {
		t.Fatal(err)
	}

	if err := s.Set(ctx, "sub-ms", []byte("v"), time.Microsecond); err != nil {
		t.Fatal(err)
	}

	if ms := pttl(t, r, prefix+":ttl:default"); ms < 3599000 || ms > 3600000 {
		t.Errorf("PTTL of a default Set = %d ms, want about 1h", ms)
	}

	// A count's key ends with its window, and a second count keeps that end.
	if _, err := s.Count(ctx, "n", 10*time.Second); err != nil {
		t.Fatal(err)
	}

	first := pttl(t, r, prefix+":ttl:n")
	time.Sleep(20 * time.Millisecond)
	if _, err := s.Count(ctx, "n", 10*time.Second); err != nil {
		t.Fatal(err)
	}

	if second := pttl(t, r, prefix+":ttl:n"); first < 9900 || first > 10000 || second >= first {
		t.Errorf("PTTL after counts = %d then %d ms, want about 10s, then less", first, second)
	}
}

// TestRedisAuth checks a login with the right password, and that a wrong one
// fails with WRONGPASS and never shows the password.
func TestRedisAuth(t *testing.T) {
	need(t, redisAuthAddr)
	ok := openRedis(t, "redis://app:app-pass-9@"+redisAuthAddr)
	if err := ok.Set(t.Context(), "t:auth", []byte("v"), time.Second); err != nil {
		t.Fatalf("Set with the right password: %v", err)
	}

	for _, url := range []string{"redis://app:wrong-pass-1@" + redisAuthAddr, "redis://" + redisAuthAddr} {
		bad := openRedis(t, url)
		_, _, err := bad.Get(t.Context(), "t:auth")
		if err == nil || strings.Contains(err.Error(), "wrong-pass-1") || strings.Contains(err.Error(), "app-pass-9") {
			t.Errorf("%s: error = %v, want a refusal without the password", strings.Split(url, "@")[0][:8], err)
		}
	}
}

// tlsRedis returns a store for a rediss URL that trusts roots only.
func tlsRedis(t *testing.T, url string, roots *x509.CertPool, serverName string) *store {
	t.Helper()
	opts, err := redisOptions(url)
	if err != nil {
		t.Fatal(err)
	}

	opts.TLS.RootCAs = roots
	if serverName != "" {
		opts.TLS.ServerName = serverName
	}

	r := &store{pool: resp.NewPool(opts)}
	t.Cleanup(func() { _ = r.Close() })

	return r
}

// TestRedisTLS checks rediss against the real server: it works when the
// test CA is trusted, and fails on an untrusted CA or a wrong name.
func TestRedisTLS(t *testing.T) {
	need(t, redisTLSAddr, redisCA)
	pem, err := os.ReadFile(redisCA)
	if err != nil {
		t.Fatal(err)
	}

	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(pem) {
		t.Fatal("no CA in the file")
	}

	// The trusted CA, by IP and by name.
	url := "rediss://app:app-pass-9@" + redisTLSAddr
	host := strings.Replace(url, "127.0.0.1", "localhost", 1)
	for _, u := range []string{url, host} {
		if err := tlsRedis(t, u, roots, "").Set(t.Context(), "t:tls", []byte("v"), time.Second); err != nil {
			t.Errorf("Set over TLS: %v", err)
		}
	}

	// The system roots, which do not hold the test CA, and a wrong name.
	if _, _, err := openRedis(t, url).Get(t.Context(), "t:tls"); err == nil || err.Error() != "cache: redis: TLS handshake failed" {
		t.Errorf("TLS with an untrusted CA = %v, want a handshake failure", err)
	}

	if _, _, err := tlsRedis(t, url, roots, "other.example").Get(t.Context(), "t:tls"); err == nil || err.Error() != "cache: redis: TLS handshake failed" {
		t.Errorf("TLS with a wrong server name = %v, want a handshake failure", err)
	}

	// A plain client on the TLS port fails rather than hangs.
	if _, _, err := openRedis(t, "redis://app:app-pass-9@"+redisTLSAddr).Get(t.Context(), "t:tls"); err == nil {
		t.Error("plain RESP on the TLS port succeeded")
	}
}

// timeoutErr is a net.Error that timed out.
type timeoutErr struct{}

func (timeoutErr) Error() string   { return "i/o timeout on cache.example:6379" }
func (timeoutErr) Timeout() bool   { return true }
func (timeoutErr) Temporary() bool { return true }

// TestQuiet checks that network and TLS errors keep their kind and cause,
// never the host, and that protocol errors pass through.
func TestQuiet(t *testing.T) {
	host := func(err error) error {
		return &net.OpError{Op: "dial", Net: "tcp", Addr: &net.TCPAddr{IP: net.ParseIP("10.1.2.3"), Port: 6379}, Err: err}
	}

	for _, tc := range []struct {
		err  error
		want string
	}{
		{host(&net.DNSError{Err: "no such host", Name: "cache.example", IsNotFound: true}), "cache: redis: host not found"},
		{host(timeoutErr{}), "cache: redis: timeout"},
		{host(syscall.ECONNREFUSED), "cache: redis: connection refused"},
		{host(tls.AlertError(42)), "cache: redis: TLS handshake failed"},
		{tls.RecordHeaderError{Msg: "first record does not look like a TLS handshake"}, "cache: redis: TLS handshake failed"},
		{&tls.CertificateVerificationError{Err: errors.New("x509: certificate is valid for cache.example")}, "cache: redis: TLS handshake failed"},
		{host(errors.New("something on cache.example")), "cache: redis: connection failed"},
		{resp.Error("WRONGPASS"), "cache: redis: resp: server error WRONGPASS"},
		{host(io.ErrUnexpectedEOF), "cache: redis: unexpected EOF"},
		{host(context.Canceled), "cache: redis: context canceled"},
		{host(context.DeadlineExceeded), "cache: redis: context deadline exceeded"},
		{fmt.Errorf("on cache.example: %w", resp.ErrProtocol), "cache: redis: resp: bad reply"},
		{fmt.Errorf("on cache.example: %w", resp.ErrClosed), "cache: redis: resp: pool closed"},
	} {
		got := quiet(tc.err)
		if got.Error() != tc.want || !errors.Is(got, tc.err) {
			t.Errorf("quiet(%v) = %q, want %q wrapping the cause", tc.err, got, tc.want)
		}
	}
}

// TestQuietReal checks real failures end to end: a dial whose ctx has
// expired or is cancelled, and a server that stops mid-reply. Each error
// still matches its cause and names no host, port, user or password.
func TestQuietReal(t *testing.T) {
	// A server that reads a command and closes inside the reply.
	addr := listen(t, func(c net.Conn) {
		_, _ = c.Read(make([]byte, 512))
		_, _ = io.WriteString(c, "$10\r\nabc")
	})

	_, port, _ := net.SplitHostPort(addr)
	url := "redis://app:hunter2@" + addr
	expired, cancel1 := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	defer cancel1()
	cancelled, cancel2 := context.WithCancel(t.Context())
	cancel2()

	// Real dials, as the pool makes them, with each ctx.
	var d net.Dialer
	_, dialExpired := d.DialContext(expired, "tcp", addr)
	_, dialCancelled := d.DialContext(cancelled, "tcp", addr)
	_, _, midReply := openRedis(t, url).Get(t.Context(), "jane@example.com")
	for _, tc := range []struct {
		err   error
		cause error
	}{
		{quiet(dialExpired), context.DeadlineExceeded},
		{quiet(dialCancelled), context.Canceled},
		{midReply, io.ErrUnexpectedEOF},
	} {
		msg := tc.err.Error()
		if !errors.Is(tc.err, tc.cause) || strings.Contains(msg, "127.0.0.1") || strings.Contains(msg, port) ||
			strings.Contains(msg, "app") || strings.Contains(msg, "hunter2") || strings.Contains(msg, "jane") {
			t.Errorf("error %q, want %v without host, port, user or password", msg, tc.cause)
		}
	}
}

// TestDriver checks that cache.New opens a store through the driver without a
// dial, closes its pool on Close, and refuses a bad URL with a SettingError.
func TestDriver(t *testing.T) {
	if (driver{}).Name() != "redis" {
		t.Errorf("Name = %q, want redis", (driver{}).Name())
	}

	c, err := cache.New(t.Context(), redisConfig("redis://127.0.0.1:1"))
	if err != nil {
		t.Fatal(err)
	}

	if err := c.Close(); err != nil {
		t.Errorf("Close = %v", err)
	}

	// An empty URL is refused, and Open returns no store.
	want := `cache: URL="" is not redis:// or rediss://, [user:password@]host[:port][/db], nothing more`
	s, err := (driver{}).Open(t.Context(), redisConfig(""))
	if _, ok := errors.AsType[*config.SettingError](err); !ok || err.Error() != want || s != nil {
		t.Errorf("Open with no URL = %v, %v, want no store and the SettingError %s", s, err, want)
	}
}
