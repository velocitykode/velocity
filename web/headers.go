package web

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"net/http"
	"strings"
)

// nonceMark is the place in ContentSecurityPolicy that gets the request's
// nonce.
const nonceMark = "{nonce}"

// nonceLen is the length of a nonce: 16 random bytes in standard base64.
const nonceLen = 24

// headerCount is the number of fields in Headers.
const headerCount = 8

// Headers are the security headers every response gets; an empty value
// leaves that header out.
type Headers struct {
	// ContentSecurityPolicy may hold {nonce}, replaced by a fresh nonce per
	// request.
	ContentSecurityPolicy     string
	ContentTypeOptions        string
	FrameOptions              string
	ReferrerPolicy            string
	PermissionsPolicy         string
	CrossOriginOpenerPolicy   string
	CrossOriginResourcePolicy string
	StrictTransportSecurity   string
}

// DefaultHeaders returns the strict defaults.
func DefaultHeaders() Headers {
	return Headers{
		ContentSecurityPolicy:     "script-src 'nonce-{nonce}' 'strict-dynamic'; object-src 'none'; base-uri 'none'; frame-ancestors 'none'",
		ContentTypeOptions:        "nosniff",
		FrameOptions:              "DENY",
		ReferrerPolicy:            "strict-origin-when-cross-origin",
		PermissionsPolicy:         defaultPermissionsPolicy,
		CrossOriginOpenerPolicy:   "same-origin",
		CrossOriginResourcePolicy: "same-origin",
		StrictTransportSecurity:   "max-age=63072000",
	}
}

// defaultPermissionsPolicy denies each powerful feature on MDN's
// Permissions-Policy page that browsers ship: device, sensor, capture,
// credential, location and local network access. magnetometer and sync-xhr
// are in too; MDN marks the first behind a flag and does not list the second.
// https://developer.mozilla.org/en-US/docs/Web/HTTP/Reference/Headers/Permissions-Policy
const defaultPermissionsPolicy = "accelerometer=(), autoplay=(), bluetooth=(), camera=(), captured-surface-control=(), " +
	"compute-pressure=(), display-capture=(), encrypted-media=(), fullscreen=(), gamepad=(), geolocation=(), " +
	"gyroscope=(), hid=(), identity-credentials-get=(), idle-detection=(), local-fonts=(), local-network=(), " +
	"loopback-network=(), magnetometer=(), microphone=(), midi=(), otp-credentials=(), payment=(), " +
	"picture-in-picture=(), publickey-credentials-create=(), publickey-credentials-get=(), screen-wake-lock=(), " +
	"serial=(), sync-xhr=(), usb=(), window-management=(), xr-spatial-tracking=()"

// SetHeaders replaces the security headers. Call it on the root router
// before serving; it panics on a group or a value with a control byte.
func (r *Router) SetHeaders(h Headers) {
	// Keep the headers on the root router.
	if r.group {
		panic("web: SetHeaders on a group; call it on the root router")
	}

	r.headers = compileHeaders(h)
}

// Nonce returns the request's CSP nonce, or "" when the policy has no {nonce}.
func Nonce(ctx context.Context) string {
	if rs := stateOf(ctx); rs != nil {
		return rs.nonce
	}

	return ""
}

// headerSet is Headers made ready to send: the values without {nonce} built
// once, and the policy with {nonce} split around it.
type headerSet struct {
	// keys are the names of the headers sent, in Headers order.
	keys []string
	// vals are their values; the nonce policy's is filled per request.
	vals []string
	// policy is the index of the policy with {nonce} in keys, or -1.
	policy int
	// parts is that policy split at each {nonce}.
	parts []string
	// size is the policy's length once the nonces are in.
	size int
}

// compileHeaders checks h and builds its header set. It panics on a value
// with a control byte, naming the field.
func compileHeaders(h Headers) *headerSet {
	// Pair each field with its header name.
	fields := [headerCount]struct{ field, key, val string }{
		{"ContentSecurityPolicy", "Content-Security-Policy", h.ContentSecurityPolicy},
		{"ContentTypeOptions", "X-Content-Type-Options", h.ContentTypeOptions},
		{"FrameOptions", "X-Frame-Options", h.FrameOptions},
		{"ReferrerPolicy", "Referrer-Policy", h.ReferrerPolicy},
		{"PermissionsPolicy", "Permissions-Policy", h.PermissionsPolicy},
		{"CrossOriginOpenerPolicy", "Cross-Origin-Opener-Policy", h.CrossOriginOpenerPolicy},
		{"CrossOriginResourcePolicy", "Cross-Origin-Resource-Policy", h.CrossOriginResourcePolicy},
		{"StrictTransportSecurity", "Strict-Transport-Security", h.StrictTransportSecurity},
	}

	// Refuse a value that could split or end the header.
	for _, f := range fields {
		if i := strings.IndexFunc(f.val, isControl); i >= 0 {
			panic(fmt.Sprintf("web: SetHeaders %s has control byte %q at %d", f.field, f.val[i], i))
		}
	}

	// Keep the headers that have a value.
	hs := &headerSet{policy: -1}
	for _, f := range fields {
		if f.val == "" {
			continue
		}

		hs.keys = append(hs.keys, f.key)
		hs.vals = append(hs.vals, f.val)
	}

	// Split a policy with {nonce} once, so a request only joins the parts.
	if strings.Contains(h.ContentSecurityPolicy, nonceMark) {
		hs.policy = 0
		hs.vals[0] = ""
		hs.parts = strings.Split(h.ContentSecurityPolicy, nonceMark)
		hs.size = len(h.ContentSecurityPolicy) + (len(hs.parts)-1)*(nonceLen-len(nonceMark))
	}

	return hs
}

// isControl reports whether c is an ASCII control character, tab included.
func isControl(c rune) bool {
	return c < 0x20 || c == 0x7f
}

// apply sets the headers on h. Their values live in rs, so each response
// owns its own; with a nonce policy it also makes rs.nonce.
func (hs *headerSet) apply(h http.Header, rs *response) {
	// Copy the fixed values, then fill in the nonce policy.
	copy(rs.vals[:], hs.vals)
	if hs.policy >= 0 {
		rs.vals[hs.policy], rs.nonce = hs.noncePolicy()
	}

	// Give each header a one-value slice that append cannot grow in place.
	for i, k := range hs.keys {
		h[k] = rs.vals[i : i+1 : i+1]
	}
}

// noncePolicy returns the policy with a fresh nonce at each {nonce}, and the
// nonce.
func (hs *headerSet) noncePolicy() (policy, nonce string) {
	// Make 16 random bytes and encode them in standard base64.
	var raw [16]byte
	rand.Read(raw[:])

	var enc [nonceLen]byte
	base64.StdEncoding.Encode(enc[:], raw[:])

	// Join the parts around the nonce in one allocation.
	var b strings.Builder
	b.Grow(hs.size)
	b.WriteString(hs.parts[0])
	for _, p := range hs.parts[1:] {
		b.Write(enc[:])
		b.WriteString(p)
	}

	// The nonce is a slice of the policy, so it costs nothing more.
	policy = b.String()
	start := len(hs.parts[0])

	return policy, policy[start : start+nonceLen]
}
