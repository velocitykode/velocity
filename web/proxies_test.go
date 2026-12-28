package web

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"testing"

	"go.vel.build/velocity/config"
	"go.vel.build/velocity/internal/clientaddr"
	"go.vel.build/velocity/log"
	"go.vel.build/velocity/ratelimit"
)

// proxyRouter returns a router that trusts proxies and answers with the
// stored client address and the ratelimit.ClientIP key.
func proxyRouter(t *testing.T, proxies ...string) *Router {
	t.Helper()
	logger, err := log.NewWriter(log.DefaultConfig(), io.Discard)
	if err != nil {
		t.Fatal(err)
	}

	// Trust the proxies.
	cfg := DefaultConfig()
	for _, p := range proxies {
		cfg.Proxies = append(cfg.Proxies, netip.MustParsePrefix(p))
	}

	r, err := New(cfg, logger)
	if err != nil {
		t.Fatal(err)
	}

	// Answer with what the router stored.
	r.Handle("GET /", func(w http.ResponseWriter, req *http.Request) error {
		a, ok := clientaddr.From(req.Context())
		_, err := fmt.Fprintf(w, "%v %v %s", a, ok, ratelimit.ClientIP(req))

		return err
	})

	return r
}

// TestProxies checks the client address the router stores: behind a
// trusted proxy from X-Forwarded-For, from any other peer nothing.
func TestProxies(t *testing.T) {
	trusted := proxyRouter(t, "10.0.0.0/16", "2001:db8:ffff::/48")
	cases := []struct {
		name   string
		r      *Router
		remote string
		xff    []string
		want   string
	}{
		{"one hop", trusted, "10.0.1.5:1", []string{"203.0.113.7"}, "203.0.113.7 true 203.0.113.7"},
		{"several hops", trusted, "10.0.1.5:1", []string{"203.0.113.7, 10.0.2.9", "10.0.3.3"}, "203.0.113.7 true 203.0.113.7"},
		{"spoofed leftmost", trusted, "10.0.1.5:1", []string{"6.6.6.6, 203.0.113.7"}, "203.0.113.7 true 203.0.113.7"},
		{"malformed entry", trusted, "10.0.1.5:1", []string{"203.0.113.7, junk, 10.0.2.9"}, "10.0.2.9 true 10.0.2.9"},
		{"malformed only", trusted, "10.0.1.5:1", []string{"junk"}, "10.0.1.5 true 10.0.1.5"},
		{"IPv6 client", trusted, "10.0.1.5:1", []string{"[2001:db8:5:6::9]:443"}, "2001:db8:5:6::9 true 2001:db8:5:6::/64"},
		{"IPv6 proxy", trusted, "[2001:db8:ffff::1]:1", []string{"203.0.113.7"}, "203.0.113.7 true 203.0.113.7"},
		{"no header", trusted, "10.0.1.5:1", nil, "10.0.1.5 true 10.0.1.5"},
		{"peer not trusted", trusted, "203.0.113.9:1", []string{"198.51.100.1"}, "invalid IP false 203.0.113.9"},
		{"peer not an address", trusted, "@", []string{"198.51.100.1"}, "invalid IP false @"},
		{"no proxies", proxyRouter(t), "10.0.1.5:1", []string{"198.51.100.1"}, "invalid IP false 10.0.1.5"},
	}
	for _, c := range cases {
		req := httptest.NewRequest("GET", "/", nil)
		req.RemoteAddr = c.remote
		for _, v := range c.xff {
			req.Header.Add("X-Forwarded-For", v)
		}

		w := httptest.NewRecorder()
		c.r.ServeHTTP(w, req)
		if got := w.Body.String(); got != c.want {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
}

// TestProxiesCheck checks that New refuses a proxy prefix it cannot use.
func TestProxiesCheck(t *testing.T) {
	logger, err := log.NewWriter(log.DefaultConfig(), io.Discard)
	if err != nil {
		t.Fatal(err)
	}

	cfg := DefaultConfig()
	cfg.Proxies = []netip.Prefix{{}, netip.MustParsePrefix("::ffff:10.0.0.0/104"), netip.MustParsePrefix("10.0.0.0/8")}
	want := "web: Proxies=invalid Prefix is not a range such as 10.20.0.0/16\nweb: Proxies=::ffff:10.0.0.0/104 is IPv4-mapped; write it as IPv4"
	r, err := New(cfg, logger)
	if _, ok := errors.AsType[*config.SettingError](err); !ok || r != nil || err.Error() != want {
		t.Errorf("New = %v, %v", r, err)
	}
}
