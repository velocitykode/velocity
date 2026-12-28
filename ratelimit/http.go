package ratelimit

import (
	"net/http"
	"net/netip"
	"strconv"
	"time"

	"go.vel.build/velocity/internal/clientaddr"
)

// HTTPMiddleware is net/http middleware for apps that do not use the
// Velocity router; with the router, use web.Limit.
func (l *Limiter) HTTPMiddleware(key func(*http.Request) string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// Count the request.
			ok, wait, err := l.Allow(r.Context(), key(r))
			if err != nil {
				http.Error(w, http.StatusText(http.StatusServiceUnavailable), http.StatusServiceUnavailable)
				return
			}

			// Refuse it when over the limit.
			if !ok {
				w.Header().Set("Retry-After", retryAfter(wait))
				http.Error(w, http.StatusText(http.StatusTooManyRequests), http.StatusTooManyRequests)
				return
			}

			next.ServeHTTP(w, r)
		})
	}
}

// retryAfter returns d as delay-seconds, rounded up to a whole second.
func retryAfter(d time.Duration) string {
	s := d / time.Second
	if d%time.Second != 0 {
		s++
	}

	return strconv.FormatInt(int64(s), 10)
}

// ClientIP returns the key for the client that sent r: the address web
// resolved from X-Forwarded-For when the peer is one of web's Proxies, else
// the peer's own address. With no Proxies it ignores X-Forwarded-For, which
// any client can set. An IPv6 client counts as its /64 network, so one host
// cannot step through its subnet; a peer that is not an address is its own
// key.
func ClientIP(r *http.Request) string {
	// Take the address web resolved behind a trusted proxy.
	if a, ok := clientaddr.From(r.Context()); ok {
		return network(a)
	}

	// Else take the peer's address, with or without a port.
	a, ok := clientaddr.Parse(r.RemoteAddr)
	if !ok {
		return r.RemoteAddr
	}

	return network(a)
}

// TrustProxies returns a key function for a server behind proxies in
// trusted: it walks X-Forwarded-For from the right and returns the first
// address not in trusted, else the last address it reached, as ClientIP
// keys it. An entry that is not an address stops the walk at the proxy
// before it. Any host in trusted chooses its own key, so trust only the
// proxies' own addresses, such as a load balancer's subnets, never a whole
// VPC. Give IPv4 prefixes in IPv4 form.
func TrustProxies(trusted ...netip.Prefix) func(*http.Request) string {
	return func(r *http.Request) string {
		// Take the peer.
		addr, ok := clientaddr.Parse(r.RemoteAddr)
		if !ok {
			return r.RemoteAddr
		}

		// Walk the header from the right while the address is a trusted
		// proxy.
		return network(clientaddr.Walk(addr, r.Header.Values("X-Forwarded-For"), trusted))
	}
}

// network returns a plain address as a key: an IPv4 address as itself, an
// IPv6 address as its /64 network.
func network(a netip.Addr) string {
	if a.Is4() {
		return a.String()
	}

	p, _ := a.Prefix(64)

	return p.String()
}
