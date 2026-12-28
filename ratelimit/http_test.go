package ratelimit

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"go.vel.build/velocity/internal/clientaddr"
)

// ok is the handler behind the middleware.
var ok = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "ok") })

// newLimited returns ok behind a limiter keyed by key, on a store read at
// t0 plus a clock the test moves on, for the tests that run a real server
// and cannot use synctest.
func newLimited(t *testing.T, l Limit, key func(*http.Request) string) (http.Handler, *atomic.Int64) {
	t.Helper()
	m, clock := newStepStore(), new(atomic.Int64)
	lim, err := New(Config{Name: "test", Limit: l}, storeFunc(func(ctx context.Context, k string, _ time.Time, l Limit) (time.Duration, error) {
		return m.Take(ctx, k, t0.Add(time.Duration(clock.Load())), l)
	}))
	if err != nil {
		t.Fatal(err)
	}

	return lim.HTTPMiddleware(key)(ok), clock
}

// Retry-After is the wait in whole seconds, rounded up.
func TestRetryAfter(t *testing.T) {
	cases := map[time.Duration]string{
		1:                            "1",
		time.Second:                  "1",
		time.Second + 1:              "2",
		1500 * time.Millisecond:      "2",
		59 * time.Second:             "59",
		time.Hour:                    "3600",
		time.Duration(1<<63 - 1):     "9223372037",
		10*time.Second - 1:           "10",
		10*time.Second + 999_999_999: "11",
	}
	for d, want := range cases {
		if got := retryAfter(d); got != want {
			t.Errorf("retryAfter(%d) = %s, want %s", d, got, want)
		}
	}
}

// The middleware passes requests in the limit, refuses the rest with 429
// and Retry-After, and answers 503 when the store fails.
func TestHTTPMiddleware(t *testing.T) {
	h, clock := newLimited(t, Limit{Rate: 1, Per: 2 * time.Second, Burst: 2}, ClientIP)
	send := func() *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("GET", "/", nil))
		return w
	}

	for range 2 {
		if w := send(); w.Code != 200 || w.Body.String() != "ok" {
			t.Fatalf("in limit: %d %q", w.Code, w.Body)
		}
	}

	w := send()
	if w.Code != 429 || w.Header().Get("Retry-After") != "2" {
		t.Fatalf("over limit: %d Retry-After=%q", w.Code, w.Header().Get("Retry-After"))
	}

	// 1.5s later the wait is 0.5s, sent as 1.
	clock.Add(int64(1500 * time.Millisecond))
	if w := send(); w.Code != 429 || w.Header().Get("Retry-After") != "1" {
		t.Fatalf("0.5s left: %d Retry-After=%q", w.Code, w.Header().Get("Retry-After"))
	}

	clock.Add(int64(500 * time.Millisecond))
	if w := send(); w.Code != 200 {
		t.Fatalf("on time: %d", w.Code)
	}

	// A failed store answers 503 and never runs the handler.
	lim, _ := New(Config{Name: "test", Rate: 1, Per: time.Second, Burst: 1}, failStore)
	w = httptest.NewRecorder()
	lim.HTTPMiddleware(ClientIP)(ok).ServeHTTP(w, httptest.NewRequest("GET", "/", nil))
	if w.Code != 503 || w.Body.String() == "ok" {
		t.Fatalf("failed store: %d %q", w.Code, w.Body)
	}
}

// requestFrom returns a request from remote with the X-Forwarded-For lines.
func requestFrom(remote string, xff ...string) *http.Request {
	r := httptest.NewRequest("GET", "/", nil)
	r.RemoteAddr = remote
	for _, v := range xff {
		r.Header.Add("X-Forwarded-For", v)
	}

	return r
}

// ClientIP keys by the peer, ignores X-Forwarded-For, and counts IPv6 by /64.
func TestClientIP(t *testing.T) {
	cases := []struct{ remote, xff, want string }{
		{"203.0.113.7:5000", "", "203.0.113.7"},
		{"203.0.113.7:5000", "198.51.100.1", "203.0.113.7"},
		{"[2001:db8:1:2:3:4:5:6]:443", "", "2001:db8:1:2::/64"},
		{"[2001:db8:1:2:ffff::1]:443", "", "2001:db8:1:2::/64"},
		{"[::ffff:203.0.113.7]:80", "", "203.0.113.7"},
		{"[fe80::1%en0]:80", "", "fe80::/64"},
		{"203.0.113.7", "", "203.0.113.7"},
		{"2001:db8:1:2::1", "", "2001:db8:1:2::/64"},
		{"::ffff:203.0.113.7", "", "203.0.113.7"},
		{"@", "", "@"},
		{"", "", ""},
	}
	for _, c := range cases {
		if got := ClientIP(requestFrom(c.remote, c.xff)); got != c.want {
			t.Errorf("ClientIP(%q, xff %q) = %q, want %q", c.remote, c.xff, got, c.want)
		}
	}
}

// ClientIP keys by the address web stored behind a trusted proxy, IPv6 by
// /64, and by the peer when none is stored.
func TestClientIPStored(t *testing.T) {
	for _, c := range []struct{ stored, want string }{
		{"198.51.100.1", "198.51.100.1"},
		{"2001:db8:5:6::9", "2001:db8:5:6::/64"},
		{"", "203.0.113.7"},
	} {
		r := requestFrom("203.0.113.7:5000", "6.6.6.6")
		if c.stored != "" {
			r = r.WithContext(clientaddr.With(r.Context(), netip.MustParseAddr(c.stored)))
		}

		if got := ClientIP(r); got != c.want {
			t.Errorf("ClientIP(stored %q) = %q, want %q", c.stored, got, c.want)
		}
	}
}

// TrustProxies reads X-Forwarded-For only from a trusted peer, from the
// right, to the first untrusted address.
func TestTrustProxies(t *testing.T) {
	key := TrustProxies(netip.MustParsePrefix("10.0.0.0/16"), netip.MustParsePrefix("2001:db8:ffff::/48"))
	cases := []struct {
		remote string
		xff    []string
		want   string
	}{
		// A peer outside the trusted set is the client, header or not.
		{"203.0.113.7:1", []string{"198.51.100.1"}, "203.0.113.7"},
		// The load balancer appended the client; anything left of it is the client's own claim.
		{"10.0.1.5:1", []string{"6.6.6.6, 203.0.113.7"}, "203.0.113.7"},
		// Two trusted hops.
		{"10.0.1.5:1", []string{"203.0.113.7, 10.0.2.9"}, "203.0.113.7"},
		// Several header lines read as one list.
		{"10.0.1.5:1", []string{"6.6.6.6", "203.0.113.7", "10.0.2.9"}, "203.0.113.7"},
		// Spaces and an IPv6 client, counted by /64.
		{"10.0.1.5:1", []string{" 2001:db8:5:6::9 ,  10.0.0.1 "}, "2001:db8:5:6::/64"},
		// A trusted IPv6 peer and a mapped client.
		{"[2001:db8:ffff::1]:1", []string{"::ffff:203.0.113.7"}, "203.0.113.7"},
		// Entries with a port, and bracketed IPv6.
		{"10.0.1.5:1", []string{"203.0.113.7:4711"}, "203.0.113.7"},
		{"10.0.1.5:1", []string{"[2001:db8:5:6::9]:4711, 10.0.0.1:80"}, "2001:db8:5:6::/64"},
		{"10.0.1.5:1", []string{"[2001:db8:5:6::9]"}, "2001:db8:5:6::/64"},
		{"10.0.1.5:1", []string{"[203.0.113.7]"}, "10.0.1.5"},
		{"10.0.1.5:1", []string{"[2001:db8::1"}, "10.0.1.5"},
		{"10.0.1.5:1", []string{"[junk]"}, "10.0.1.5"},
		// A bad entry ends the walk at the last proxy.
		{"10.0.1.5:1", []string{"203.0.113.7, junk, 10.0.2.9"}, "10.0.2.9"},
		{"10.0.1.5:1", []string{"junk"}, "10.0.1.5"},
		{"10.0.1.5:1", []string{""}, "10.0.1.5"},
		// No header, or only trusted hops: the last proxy reached, the leftmost.
		{"10.0.1.5:1", nil, "10.0.1.5"},
		{"10.0.1.5:1", []string{"10.0.3.3, 10.0.2.2"}, "10.0.3.3"},
		// A bare peer address, trusted or not.
		{"10.0.1.5", []string{"203.0.113.7"}, "203.0.113.7"},
		{"203.0.113.9", []string{"198.51.100.1"}, "203.0.113.9"},
		// A peer that is not an address.
		{"@", []string{"203.0.113.7"}, "@"},
	}
	for _, c := range cases {
		if got := key(requestFrom(c.remote, c.xff...)); got != c.want {
			t.Errorf("TrustProxies(%q, %q) = %q, want %q", c.remote, c.xff, got, c.want)
		}
	}
}

// get sends a GET to url with the X-Forwarded-For value, if any, and returns
// the status and Retry-After.
func get(t *testing.T, c *http.Client, url, xff string) (int, string) {
	t.Helper()
	req, err := http.NewRequest("GET", url, nil)
	if err != nil {
		t.Fatal(err)
	}

	if xff != "" {
		req.Header.Set("X-Forwarded-For", xff)
	}

	resp, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}

	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()

	return resp.StatusCode, resp.Header.Get("Retry-After")
}

// serve starts h on 127.0.0.1 and stops it when the test ends.
func serve(t *testing.T, h http.Handler) string {
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)

	return srv.URL
}

// Real requests on 127.0.0.1: a burst, a steady rate, exact Retry-After, a
// spoofed X-Forwarded-For, a trusted proxy and a mix of keys.
func TestHTTPRealRequests(t *testing.T) {
	c := &http.Client{Timeout: 5 * time.Second}
	l := Limit{Rate: 10, Per: time.Second, Burst: 5}

	t.Run("burst then steady rate", func(t *testing.T) {
		h, clock := newLimited(t, l, ClientIP)
		url := serve(t, h)

		// The burst passes, the next is refused for 100ms, sent as 1s.
		for i := range 5 {
			if code, _ := get(t, c, url, ""); code != 200 {
				t.Fatalf("burst %d: %d", i, code)
			}
		}

		if code, ra := get(t, c, url, ""); code != 429 || ra != "1" {
			t.Fatalf("over burst: %d Retry-After=%q", code, ra)
		}

		// At exactly the rate, 10 per second, every request for 5 seconds passes.
		for i := range 50 {
			clock.Add(int64(100 * time.Millisecond))
			if code, _ := get(t, c, url, ""); code != 200 {
				t.Fatalf("steady %d: %d", i, code)
			}
		}

		// At twice the rate, half pass.
		passed := 0
		for range 100 {
			clock.Add(int64(50 * time.Millisecond))
			if code, _ := get(t, c, url, ""); code == 200 {
				passed++
			}
		}

		if passed != 50 {
			t.Fatalf("at twice the rate %d of 100 passed, want 50", passed)
		}
	})

	t.Run("retry after", func(t *testing.T) {
		h, clock := newLimited(t, Limit{Rate: 1, Per: 90 * time.Second, Burst: 1}, ClientIP)
		url := serve(t, h)
		get(t, c, url, "")

		// 90s wait; after 30.5s, 59.5s are left, sent as 60.
		if code, ra := get(t, c, url, ""); code != 429 || ra != "90" {
			t.Fatalf("first refusal: %d Retry-After=%q", code, ra)
		}

		clock.Add(int64(30500 * time.Millisecond))
		code, ra := get(t, c, url, "")
		if code != 429 || ra != "60" {
			t.Fatalf("second refusal: %d Retry-After=%q", code, ra)
		}

		// A client that waits exactly Retry-After passes.
		secs, _ := strconv.Atoi(ra)
		clock.Add(int64(time.Duration(secs) * time.Second))
		if code, _ := get(t, c, url, ""); code != 200 {
			t.Fatalf("after Retry-After: %d", code)
		}
	})

	t.Run("spoofed X-Forwarded-For ignored", func(t *testing.T) {
		h, _ := newLimited(t, l, ClientIP)
		url := serve(t, h)

		// A new fake address each request does not escape the limit.
		passed := 0
		for i := range 20 {
			if code, _ := get(t, c, url, "198.51.100."+strconv.Itoa(i)); code == 200 {
				passed++
			}
		}

		if passed != 5 {
			t.Fatalf("spoofed requests passed %d, want the burst of 5", passed)
		}
	})

	t.Run("trusted proxy and a mix of keys", func(t *testing.T) {
		h, _ := newLimited(t, l, TrustProxies(netip.MustParsePrefix("127.0.0.0/8")))
		url := serve(t, h)

		// Three clients behind the proxy each get their own burst.
		passed := map[string]int{}
		for range 10 {
			for _, ip := range []string{"203.0.113.1", "203.0.113.2", "2001:db8::1"} {
				if code, _ := get(t, c, url, "6.6.6.6, "+ip); code == 200 {
					passed[ip]++
				}
			}
		}

		for ip, n := range passed {
			if n != 5 {
				t.Errorf("client %s passed %d, want 5", ip, n)
			}
		}

		if len(passed) != 3 {
			t.Errorf("clients seen %v", passed)
		}

		// With no header the key is the proxy itself, a fresh burst.
		if code, _ := get(t, c, url, ""); code != 200 {
			t.Fatalf("proxy key: %d", code)
		}
	})
}
