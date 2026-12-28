package hostclient

import (
	"context"
	"errors"
	"net/netip"
	"strings"
	"testing"

	"go.vel.build/velocity/internal/apptest"
)

// TestNew checks which client a URL gets.
func TestNew(t *testing.T) {
	app := apptest.New(t, nil)

	// No URL and a public host use the app's client.
	if c, done, err := New(t.Context(), app, ""); err != nil || c != app.HTTPClient || done() != nil {
		t.Fatalf("own = %v, %v", c, err)
	}

	old := lookup
	t.Cleanup(func() { lookup = old })
	lookup = func(context.Context, string, string) ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr("93.184.215.14")}, nil
	}

	c, done, err := New(t.Context(), app, "https://api.example.com/v1")
	if err != nil || c != app.HTTPClient || done() != nil {
		t.Fatalf("public = %v, %v", c, err)
	}

	// A private one, by name or address, gets its own client.
	lookup = func(context.Context, string, string) ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr("::ffff:10.0.0.5")}, nil
	}

	for _, u := range []string{"http://models.internal:11434/v1", "http://127.0.0.1:11434/v1"} {
		c, done, err := New(t.Context(), app, u)
		if err != nil || c == app.HTTPClient || done() != nil {
			t.Fatalf("private %s = %v, %v", u, c, err)
		}
	}

	// Every address the dial guard refuses gets a client of its own, as
	// the guard judges it: shared, benchmark and IETF ranges, and NAT64 or
	// 6to4 of a private address.
	for _, a := range []string{"100.64.1.1", "198.18.0.1", "192.0.0.9", "64:ff9b::a00:5", "2002:a00:5::1"} {
		lookup = func(context.Context, string, string) ([]netip.Addr, error) {
			return []netip.Addr{netip.MustParseAddr(a)}, nil
		}

		c, done, err := New(t.Context(), app, "http://svc.internal/v1")
		if err != nil || c == app.HTTPClient || done() != nil {
			t.Fatalf("%s = %v, %v, want its own client", a, c, err)
		}
	}

	// A bad URL and a name that will not resolve fail. The URL's error does
	// not quote the URL, whose query or user info may hold a key.
	if _, _, err := New(t.Context(), app, "://"); err == nil {
		t.Fatal("took a bad URL")
	}

	if _, _, err := New(t.Context(), app, "http://user:s3cr3t@[::1/v1?key=s3cr3t"); err == nil || strings.Contains(err.Error(), "s3cr3t") || err.Error() != "bad URL: missing ']' in host" {
		t.Fatalf("bad URL = %v", err)
	}

	lookup = func(context.Context, string, string) ([]netip.Addr, error) { return nil, errors.New("no such host") }
	if _, _, err := New(t.Context(), app, "https://nope.test"); err == nil {
		t.Fatal("took a name that does not resolve")
	}
}
