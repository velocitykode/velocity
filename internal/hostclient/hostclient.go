// Package hostclient gives the HTTP client for one named host: the app's
// client for a public host, else a client that reaches that host alone,
// for the ai drivers and the mcp client.
package hostclient

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"net/url"

	velocity "go.vel.build/velocity"
	"go.vel.build/velocity/httpclient"
	"go.vel.build/velocity/internal/netguard"
	"go.vel.build/velocity/web"
)

// lookup resolves a host's addresses; tests replace it.
var lookup = net.DefaultResolver.LookupNetIP

// New returns the HTTP client for base: app.HTTPClient for "" or a public
// host, else a client of its own that may reach that host's addresses only
// and follows no redirect, so app.HTTPClient's reach stays as it is. close
// releases it.
func New(ctx context.Context, app *velocity.App, base string) (c *httpclient.Client, close func() error, err error) {
	// No URL means the caller's own public one.
	nop := func() error { return nil }
	if base == "" {
		return app.HTTPClient, nop, nil
	}

	// Find the host's addresses. A parse error leaves the URL out: its user
	// info or query may hold a key.
	u, err := url.Parse(base)
	if ue, ok := errors.AsType[*url.Error](err); ok {
		return nil, nil, fmt.Errorf("bad URL: %w", ue.Err)
	}

	addrs, err := addrsOf(ctx, u.Hostname())
	if err != nil {
		return nil, nil, err
	}

	// A public host goes through the app's client; an address the dial
	// guard would refuse is allowed on a client of its own.
	var allow []netip.Prefix
	for _, a := range addrs {
		if a = a.WithZone("").Unmap(); !netguard.Allowed(a, nil) {
			allow = append(allow, netip.PrefixFrom(a, a.BitLen()))
		}
	}

	if len(allow) == 0 {
		return app.HTTPClient, nop, nil
	}

	// A private one gets a client that reaches it alone.
	// The defaults with an allow list pass New's check, so it cannot fail.
	cfg := httpclient.DefaultConfig()
	cfg.Allow, cfg.MaxRedirects = allow, 0
	c, _ = httpclient.New(cfg, app.Log, web.RequestID)

	return c, c.Close, nil
}

// addrsOf returns the addresses of host: itself when it is one.
func addrsOf(ctx context.Context, host string) ([]netip.Addr, error) {
	if a, err := netip.ParseAddr(host); err == nil {
		return []netip.Addr{a}, nil
	}

	return lookup(ctx, "ip", host)
}
