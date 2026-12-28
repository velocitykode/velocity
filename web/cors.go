package web

import (
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.vel.build/velocity/internal/httphead"
	"go.vel.build/velocity/internal/originhook"
)

// The places of the CORS header values in response.cors.
const (
	corsVary = iota
	corsOrigin
	corsCredentials
	corsMethods
	corsHeaders
	corsMaxAge
	corsExpose
	corsCount
)

// Origins are the origins the router trusts, and what their pages may send.
type Origins struct {
	// Trusted are serialized origins, such as https://app.example.com. Their
	// pages may write past the cross-origin check and read answers.
	Trusted []string
	// Methods are the methods a preflight allows, sent as written in
	// Access-Control-Allow-Methods. A browser allows GET, HEAD and POST
	// whether they are listed or not.
	Methods []string
	// Headers are the request headers a preflight allows, beyond the
	// safelisted ones.
	Headers []string
	// Credentials lets trusted pages read answers to requests with cookies.
	Credentials bool
	// MaxAge is how long a browser may keep a preflight's answer, in whole
	// seconds; zero leaves it to the browser, which keeps it 5 seconds.
	MaxAge time.Duration
	// Expose are the response headers trusted pages may read, beyond the
	// safelisted ones.
	Expose []string
}

// cors is the CORS part of Origins made ready to send.
type cors struct {
	// origins are the origins whose pages may read answers.
	origins []string
	// credentials is "true", or "" to leave the header out.
	credentials string
	// methods is the Access-Control-Allow-Methods value, or "".
	methods string
	// headers is the Access-Control-Allow-Headers value, or "".
	headers string
	// maxAge is the Access-Control-Max-Age value, or "".
	maxAge string
	// expose is the Access-Control-Expose-Headers value, or "".
	expose string
}

// init lets packages above web, such as mcp, read a router's trusted
// origins.
func init() {
	originhook.Trusted = func(router any) []string {
		r, _ := router.(*Router)
		if r == nil || r.cors == nil {
			return nil
		}

		return slices.Clone(r.cors.origins)
	}
}

// Origins replaces the trusted origins and the CORS answers with o, as
// written; an empty Trusted turns CORS off. Call it on the root router before
// serving; it panics on a group or a value New would refuse.
func (r *Router) Origins(o Origins) {
	// Keep the origins on the root router.
	if r.group {
		panic("web: Origins on a group; call it on the root router")
	}

	// Refuse what an app must not send.
	if err := checkOrigins(o); err != nil {
		panic("web: Origins: " + err.Error())
	}

	r.setOrigins(o)
}

// setOrigins trusts o, already checked, and builds its CORS answers.
func (r *Router) setOrigins(o Origins) {
	// Trust each origin in a new check, so a write the CORS answers let a
	// page send is not refused as cross-origin.
	check := http.NewCrossOriginProtection()
	for _, t := range o.Trusted {
		check.AddTrustedOrigin(t)
	}

	// Build the CORS answers, or turn CORS off.
	r.origins = check
	r.cors = nil
	if len(o.Trusted) == 0 {
		return
	}

	c := &cors{origins: slices.Clone(o.Trusted), methods: strings.Join(o.Methods, ", "), headers: strings.Join(o.Headers, ", "), expose: strings.Join(o.Expose, ", ")}
	if o.Credentials {
		c.credentials = "true"
	}

	if o.MaxAge > 0 {
		c.maxAge = strconv.FormatInt(int64(o.MaxAge/time.Second), 10)
	}

	r.cors = c
}

// originRule is one list in Origins, the Config field that fills it, and
// the check each value must pass.
type originRule struct {
	field string
	list  []string
	check func(string) error
}

// originRules returns the lists of o with their checks: each origin in the
// form a browser sends, each method and header name a token other than *.
func originRules(o Origins) []originRule {
	return []originRule{
		{"TrustedOrigins", o.Trusted, checkOrigin},
		{"CORSMethods", o.Methods, checkName},
		{"CORSHeaders", o.Headers, checkName},
		{"CORSExpose", o.Expose, checkName},
	}
}

// checkOrigins returns the first bad origin, name or max age in o.
func checkOrigins(o Origins) error {
	for _, rule := range originRules(o) {
		for _, v := range rule.list {
			if err := rule.check(v); err != nil {
				return err
			}
		}
	}

	return checkMaxAge(o.MaxAge)
}

// apply sets the CORS headers of the answer to r on h, their values held in
// rs, and reports whether r is a preflight, which the router answers itself.
func (c *cors) apply(h http.Header, r *http.Request, rs *response) (preflight bool) {
	// The answer depends on Origin, so caches must key on it, for requests
	// without Origin too ("CORS protocol and HTTP caches"). The response
	// adds it again if Vary loses it before the status is written.
	rs.vary = true
	rs.cors[corsVary] = "Origin"
	if len(h["Vary"]) == 0 {
		h["Vary"] = rs.cors[corsVary : corsVary+1 : corsVary+1]
	} else {
		h.Add("Vary", "Origin")
	}

	// A preflight is an OPTIONS with Origin and
	// Access-Control-Request-Method (Fetch, 3.3.2).
	origin := r.Header.Get("Origin")
	preflight = r.Method == http.MethodOptions && origin != "" && r.Header.Get("Access-Control-Request-Method") != ""

	// An origin not listed gets no CORS headers, so the browser keeps the
	// answer from its page (Fetch, 3.3.3 and 4.10).
	if !slices.Contains(c.origins, origin) {
		return preflight
	}

	// Echo the origin, never *, so credentials stay allowed (Fetch, 3.3.5).
	// "true" is case-sensitive (Fetch, 3.3.4).
	put(h, rs, corsOrigin, "Access-Control-Allow-Origin", origin)
	put(h, rs, corsCredentials, "Access-Control-Allow-Credentials", c.credentials)

	// Any other answer, errors too, names the headers its page may read
	// (Fetch, 3.3.3).
	if !preflight {
		put(h, rs, corsExpose, "Access-Control-Expose-Headers", c.expose)
		return false
	}

	// A preflight gets the methods and headers the app named, the same for
	// every request, and how long to keep them (Fetch, 3.3.3). Without them
	// the browser allows only GET, HEAD and POST and the safelisted headers
	// (Fetch, 2.2.1 and 4.8), and keeps the answer 5 seconds (Fetch, 4.8).
	put(h, rs, corsMethods, "Access-Control-Allow-Methods", c.methods)
	put(h, rs, corsHeaders, "Access-Control-Allow-Headers", c.headers)
	put(h, rs, corsMaxAge, "Access-Control-Max-Age", c.maxAge)

	return true
}

// keepVary adds Origin to Vary if CORS put it there and it is gone, as when a
// handler sets Vary, so a cache never serves one origin's answer to another.
// A Vary of * already covers it.
func (rs *response) keepVary() {
	if !rs.vary {
		return
	}

	httphead.AddVary(rs.Header(), "Origin")
}

// put puts v in rs.cors at i and sets header k to it; "" leaves k out.
func put(h http.Header, rs *response, i int, k, v string) {
	if v == "" {
		return
	}

	rs.cors[i] = v
	h[k] = rs.cors[i : i+1 : i+1]
}
