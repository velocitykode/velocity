package auth

import (
	"cmp"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"go.vel.build/velocity/internal/localpath"
	"go.vel.build/velocity/internal/userkey"
	"go.vel.build/velocity/session"
	"go.vel.build/velocity/web"
)

// UserKey is the session key Login puts the user ID under, which the session
// driver reads; prefixed so app keys do not collide.
const UserKey = userkey.Key

// intendedCookie is the cookie that holds the URL RequireLogin turned away.
// The __Host- prefix makes the browser take it only from this site.
const intendedCookie = "__Host-intended"

// intendedAge is how long, in seconds, the browser keeps the intended URL.
const intendedAge = 600

// maxIntended is the longest URL, in bytes, RequireLogin keeps for Intended.
const maxIntended = 1024

// ErrNoSession is the error when the session middleware did not run before
// auth needed the session.
var ErrNoSession = errors.New("auth: no session; run the session middleware first")

// Login renews the session ID and puts userID in it; another user's session
// starts empty. Call it before writing the response; after, it returns
// session.ErrSent.
func Login(w http.ResponseWriter, r *http.Request, userID string) error {
	// Refuse a login for nobody.
	if userID == "" {
		return errors.New("auth: Login with an empty user ID")
	}

	// Take the session.
	s := session.From(r)
	if s == nil {
		return fmt.Errorf("auth: Login: %w", ErrNoSession)
	}

	// Another user's session keeps none of its data: start it over.
	if prev, ok := s.Get(UserKey); ok && prev != userID {
		if err := s.Destroy(); err != nil {
			return fmt.Errorf("auth: Login: %w", err)
		}
	}

	// A new ID first, so an ID set before login never holds the user.
	if err := s.Renew(); err != nil {
		return fmt.Errorf("auth: Login: %w", err)
	}

	// Then the user.
	s.Put(UserKey, userID)

	// Delete the intended URL; Intended still reads it from this request.
	if _, err := r.Cookie(intendedCookie); err == nil {
		http.SetCookie(w, newIntended("", -1))
	}

	// User and CallerOf see the login for the rest of this request; the
	// log lines already named their caller when the request began. The
	// session holds no scope until its next request names its driver.
	if st := stateOf(r); st != nil {
		st.become(userID, Caller{Kind: KindUser, ID: userID, Via: "session"})
	}

	// Tell the LoggedIn listeners.
	if loggedIn.On() {
		loggedIn.Emit(r.Context(), LoggedIn{UserID: userID})
	}

	return nil
}

// Logout destroys the session; call it before writing the response. User
// reports no user afterwards, even when Logout fails.
func Logout(w http.ResponseWriter, r *http.Request) error {
	// User sees the logout for the rest of this request, fail closed.
	if st := stateOf(r); st != nil {
		st.become("", Caller{})
	}

	// Take the session.
	s := session.From(r)
	if s == nil {
		return fmt.Errorf("auth: Logout: %w", ErrNoSession)
	}

	// Destroy it. After the first write this returns session.ErrSent: a
	// Store still deletes the record, but the cookie driver cannot, so its
	// user stays logged in on later requests.
	user, _ := s.Get(UserKey)
	if err := s.Destroy(); err != nil {
		return fmt.Errorf("auth: Logout: %w", err)
	}

	// Tell the LoggedOut listeners.
	if loggedOut.On() {
		loggedOut.Emit(r.Context(), LoggedOut{UserID: user})
	}

	return nil
}

// RequireLogin sends a request with no user to loginPath with a 303, keeping
// the URL of a page visit for Intended in a cookie. It panics if loginPath is
// not a path on this site, such as /login.
func RequireLogin(loginPath string) web.Middleware {
	// Refuse a login page on another site.
	if !samePath(loginPath) {
		panic(fmt.Sprintf("auth: RequireLogin path %q must be a path such as /login", loginPath))
	}

	return func(next web.Handler) web.Handler {
		return func(w http.ResponseWriter, r *http.Request) error {
			// Let a known user through; Middleware must run first.
			if _, ok := User(r); ok {
				return next(w, r)
			}

			// Refuse a route without the session, which Login needs.
			if session.From(r) == nil {
				return fmt.Errorf("auth: RequireLogin: %w", ErrNoSession)
			}

			// Keep where the user was going, never in a URL parameter: a
			// visit to a page only, on this site, and short.
			if isVisit(r) {
				if u := r.URL.RequestURI(); len(u) <= maxIntended && samePath(u) {
					http.SetCookie(w, newIntended(base64.RawURLEncoding.EncodeToString([]byte(u)), intendedAge))
				}
			}

			// Send the browser to the login page, an answer no cache keeps.
			w.Header().Set("Cache-Control", "no-store")
			w.Header().Set("Location", loginPath)
			w.WriteHeader(http.StatusSeeOther)

			return nil
		}
	}
}

// isVisit reports whether r is a person going to a page, not something a page
// loads by itself, such as a stream, a fetch, an image or a frame.
func isVisit(r *http.Request) bool {
	// Only a safe read can be repeated after the login.
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		return false
	}

	// Skip a page loaded in case the person goes there. One the browser
	// renders ahead counts: showing it sends no second request.
	h := r.Header
	purpose := cmp.Or(h.Get("Sec-Purpose"), h.Get("Purpose"))
	if strings.Contains(purpose, "prefetch") && !strings.Contains(purpose, "prerender") {
		return false
	}

	// A visit by the page package's client is a fetch to the browser. Its
	// partial reloads count too: they send the person to the login page.
	if h.Get("X-Inertia") != "" {
		return true
	}

	// Most browsers say what the request is for. A page passed on by a
	// service worker has the destination empty, and in Firefox the mode
	// same-origin. A frame passed on by one looks the same, so it counts too.
	accept := h.Get("Accept")
	html := strings.Contains(accept, "text/html")
	if mode := h.Get("Sec-Fetch-Mode"); mode != "" {
		switch h.Get("Sec-Fetch-Dest") {
		case "document":
			return mode == "navigate"
		case "", "empty":
			return mode == "navigate" || mode == "same-origin" && html
		}

		return false
	}

	// Of the rest, skip a WebSocket: Chrome sends no Sec-Fetch headers with
	// one.
	for _, v := range h.Values("Upgrade") {
		for p := range strings.SplitSeq(v, ",") {
			if strings.EqualFold(strings.TrimSpace(p), "websocket") {
				return false
			}
		}
	}

	// Then go by what the client accepts: a page, or anything.
	return accept == "" || accept == "*/*" || html
}

// Intended returns the URL RequireLogin kept, until Login deletes it. It
// returns fallback when there is none or it is not a path on this site.
func Intended(r *http.Request, fallback string) string {
	// Read the cookie.
	c, err := r.Cookie(intendedCookie)
	if err != nil {
		return fallback
	}

	// Check it again: the client sent it, so only a short path on this site
	// leaves.
	b, err := base64.RawURLEncoding.DecodeString(c.Value)
	if u := string(b); err == nil && len(u) <= maxIntended && samePath(u) {
		return u
	}

	return fallback
}

// newIntended returns the intended cookie holding value for maxAge seconds;
// a negative maxAge deletes it.
func newIntended(value string, maxAge int) *http.Cookie {
	return &http.Cookie{
		Name:     intendedCookie,
		Value:    value,
		Path:     "/",
		MaxAge:   maxAge,
		HttpOnly: true,
		Secure:   true,
		SameSite: http.SameSiteLaxMode,
	}
}

// samePath reports whether u is a path on this site, safe as a Location; a
// request URI has no "#".
func samePath(u string) bool {
	return localpath.OK(u) && !strings.Contains(u, "#")
}
