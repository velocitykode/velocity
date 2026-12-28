package page

import (
	"net/http"
	"net/url"
	"strings"

	"go.vel.build/velocity/internal/httphead"
	"go.vel.build/velocity/internal/localpath"
	"go.vel.build/velocity/problem"
	"go.vel.build/velocity/web"
)

// The errors for a refused redirect target.
var (
	// errNotLocal is for a Redirect or Back target that is not a local path.
	errNotLocal = problem.New(problem.Invalid, "page: redirect target is not a local path")
	// errNotAllowed is for a Location target on a host not allowed.
	errNotAllowed = problem.New(problem.Invalid, "page: location target is not on an allowed host")
)

// Middleware checks the asset version, turns 302 into 303 after PUT, PATCH,
// DELETE and QUERY, and sets Vary. An Inertia visit that fails gets
// Cache-Control: no-store. It is a web.Middleware.
func (e *Engine) Middleware(next web.Handler) web.Handler {
	return func(w http.ResponseWriter, r *http.Request) error {
		// Tell caches the HTML and the JSON of a URL differ.
		httphead.AddVary(w.Header(), headerInertia)

		// Send a client with old assets to a full page load.
		if r.Method == http.MethodGet && r.Header.Get(headerInertia) != "" && r.Header.Get(headerVersion) != e.version {
			target := r.URL.RequestURI()
			if !localpath.OK(target) {
				target = "/"
			}

			h := w.Header()
			h.Set(headerLocation, target)
			h.Set(headerVersion, e.version)
			w.WriteHeader(http.StatusConflict)

			return nil
		}

		// Make a 302 after a change a 303, so the client follows with GET.
		if seeOther(r.Method) {
			w = &seeOtherWriter{ResponseWriter: w}
		}

		// Never let a cache keep the error answer to an Inertia visit.
		err := next(w, r)
		if err != nil && r.Header.Get(headerInertia) != "" {
			w.Header().Set("Cache-Control", "no-store")
		}

		return err
	}
}

// seeOther reports whether a redirect after method must be 303, not 302.
func seeOther(method string) bool {
	switch method {
	case http.MethodPut, http.MethodPatch, http.MethodDelete, "QUERY":
		return true
	}

	return false
}

// seeOtherWriter writes 303 in place of 302.
type seeOtherWriter struct {
	http.ResponseWriter
}

// WriteHeader writes status, with 303 in place of 302.
func (sw *seeOtherWriter) WriteHeader(status int) {
	if status == http.StatusFound {
		status = http.StatusSeeOther
	}

	sw.ResponseWriter.WriteHeader(status)
}

// Flush sends what is buffered to the client.
func (sw *seeOtherWriter) Flush() {
	http.NewResponseController(sw.ResponseWriter).Flush()
}

// Unwrap returns the underlying writer, for http.ResponseController.
func (sw *seeOtherWriter) Unwrap() http.ResponseWriter { return sw.ResponseWriter }

// Redirect sends the client to path on this site, 303 after PUT, PATCH,
// DELETE or QUERY, else 302. An Inertia visit, other than a prefetch, to a
// path with a fragment gets 409 with X-Inertia-Redirect instead, so the
// client keeps the fragment. A path that is not on this site is refused.
func (e *Engine) Redirect(w http.ResponseWriter, r *http.Request, path string) error {
	if !localpath.OK(path) {
		return errNotLocal
	}

	redirect(w, r, path)

	return nil
}

// Location sends the client to url with a full page load. A host other than
// the request's own or AllowedHosts is refused.
func (e *Engine) Location(w http.ResponseWriter, r *http.Request, url string) error {
	if !localpath.OK(url) && !e.allowedURL(r, url) {
		return errNotAllowed
	}

	// Ask the Inertia client for a full page load.
	if r.Header.Get(headerInertia) != "" {
		w.Header().Set(headerLocation, url)
		w.WriteHeader(http.StatusConflict)

		return nil
	}

	redirect(w, r, url)

	return nil
}

// Back redirects to the Referer when it is on this site, else to fallback,
// as Redirect does.
func (e *Engine) Back(w http.ResponseWriter, r *http.Request, fallback string) error {
	if path, ok := refererPath(r); ok {
		redirect(w, r, path)
		return nil
	}

	return e.Redirect(w, r, fallback)
}

// redirect answers with a redirect to the checked target. An Inertia
// visit to a target with a fragment gets 409 with X-Inertia-Redirect, since
// a redirect followed by the client's request drops the fragment.
func redirect(w http.ResponseWriter, r *http.Request, target string) {
	h := w.Header()
	if strings.IndexByte(target, '#') >= 0 && r.Header.Get(headerInertia) != "" && r.Header.Get("Purpose") != "prefetch" {
		h.Set(headerRedirect, target)
		w.WriteHeader(http.StatusConflict)

		return
	}

	status := http.StatusFound
	if seeOther(r.Method) {
		status = http.StatusSeeOther
	}

	h.Set("Location", target)
	w.WriteHeader(status)
}

// allowedURL reports whether s is an absolute http or https URL, without
// user info, on the request's host or an allowed one.
func (e *Engine) allowedURL(r *http.Request, s string) bool {
	if !localpath.Printable(s) {
		return false
	}

	u, err := url.Parse(s)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil || u.Opaque != "" {
		return false
	}

	if r.Host != "" && strings.EqualFold(u.Host, r.Host) {
		return true
	}

	for _, h := range e.allowedHosts {
		if strings.EqualFold(u.Host, h) || strings.EqualFold(u.Hostname(), h) {
			return true
		}
	}

	return false
}

// refererPath returns the local path of the request's Referer, when it is
// on the request's host.
func refererPath(r *http.Request) (string, bool) {
	ref := r.Header.Get("Referer")
	if ref == "" || !localpath.Printable(ref) {
		return "", false
	}

	u, err := url.Parse(ref)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil || u.Opaque != "" {
		return "", false
	}

	if u.Host == "" || r.Host == "" || !strings.EqualFold(u.Host, r.Host) {
		return "", false
	}

	path := u.RequestURI()

	return path, localpath.OK(path)
}
