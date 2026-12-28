package auth

import (
	"net/http"
	"strings"

	"go.vel.build/velocity/internal/probe"
)

// LoggedIn is the after event of a Login.
type LoggedIn struct {
	// UserID is the user logged in.
	UserID string
}

// TokenRejected is the after event of a token a driver refused: a request
// that sent the driver's scheme, such as a Bearer token or JWT, that named no
// user. A failed password form is the app's to report: the app checks the
// password itself, so it is no event.
type TokenRejected struct {
	// Scheme is the scheme sent, such as Bearer; never the credentials.
	Scheme string
}

// LoggedOut is the after event of a Logout.
type LoggedOut struct {
	// UserID is the user the session had, or "" for none.
	UserID string
}

// The auth event points.
var (
	loggedIn      = probe.NewAfter[LoggedIn](nil)
	tokenRejected = probe.NewAfter[TokenRejected](nil)
	loggedOut     = probe.NewAfter[LoggedOut](nil)
)

// refused emits TokenRejected when r sent credentials of the driver's scheme
// that named no user.
func refused(r *http.Request, challenge string) {
	if !tokenRejected.On() || challenge == "" {
		return
	}

	// Compare schemes only: a challenge may carry params, such as
	// Bearer resource_metadata="...".
	want := schemeOf(challenge)
	scheme, _, _ := strings.Cut(r.Header.Get("Authorization"), " ")
	if strings.EqualFold(scheme, want) {
		tokenRejected.Emit(r.Context(), TokenRejected{Scheme: want})
	}
}
