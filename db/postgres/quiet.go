package postgres

import (
	"context"
	sqldriver "database/sql/driver"
	"errors"
	"net"
	"net/url"
	"regexp"
	"strings"
	"syscall"

	"github.com/jackc/pgx/v5/pgconn"
)

// connector opens each connection of a pool whose URL is not clear, with quiet
// errors.
type connector struct{ sqldriver.Connector }

// Connect opens a connection.
func (c connector) Connect(ctx context.Context) (sqldriver.Conn, error) {
	conn, err := c.Connector.Connect(ctx)
	if err != nil {
		return nil, quiet(err)
	}

	return conn, nil
}

// quietError is an error whose message names its kind only, while errors.Is
// and errors.As still see the cause.
type quietError struct {
	msg string
	err error
}

// Error returns the kind.
func (e *quietError) Error() string { return e.msg }

// Unwrap returns the cause.
func (e *quietError) Unwrap() error { return e.err }

// advice says how to write a URL that is read in one way only.
const advice = "check the URL: a port is a number, and / ? # @ : & = and a space in a user, password or database are written percent-encoded, such as %2F for /"

// clearText is a URL that is read in one way only: each part ends where its
// delimiter is, and no part holds the delimiter of another. It finds the
// user, the password and the database.
var clearText = func() *regexp.Regexp {
	const (
		word = `[^:@/?#\s"'<>]*`
		user = `(?:(` + word + `)(?::([^@/?#\s"'<>]*))?@)?`
		pair = `[^@#\s&=]+=[^@#\s&=]*`
		host = `(?:\[[0-9A-Fa-f:.]+\]|[A-Za-z0-9._-]*)(?::[0-9]{0,5})?`
	)

	return regexp.MustCompile(`^postgres(?:ql)?://` + user + host + `(?:,` + host + `)*(?:/(` + word + `))?(?:\?` + pair + `(?:&` + pair + `)*)?$`)
}()

// isClear reports whether raw is read in one way only, so that its password
// is in no other part.
func isClear(raw string) bool {
	m := clearText.FindStringSubmatch(raw)
	if m == nil {
		return false
	}

	// Look at the parts once decoded. A user can be an email address.
	user, userErr := url.PathUnescape(m[1])
	_, passErr := url.PathUnescape(m[2])
	name, nameErr := url.PathUnescape(m[3])

	return errors.Join(userErr, passErr, nameErr) == nil && !strings.ContainsAny(user, ":/?#") && !strings.ContainsAny(name, ":/?#@")
}

// quiet returns err, the error of a connection that failed, with a short
// text in place of pgx's, which quotes parts of the URL.
func quiet(err error) error {
	_, isURL := errors.AsType[*pgconn.ParseConfigError](err)
	pe, isServer := errors.AsType[*pgconn.PgError](err)
	ne, isNet := errors.AsType[net.Error](err)
	_, isDNS := errors.AsType[*net.DNSError](err)
	errno, isErrno := errors.AsType[syscall.Errno](err)
	kind := "connection failed"
	switch {
	case isURL:
		kind = "bad URL"
	case isServer:
		kind = "refused by the server (SQLSTATE " + pe.Code + ")"
	case errors.Is(err, context.Canceled):
		kind = context.Canceled.Error()
	case isNet && ne.Timeout(), errors.Is(err, context.DeadlineExceeded):
		kind = "timeout"
	case isDNS:
		kind = "host not found"
	case isErrno:
		kind = errno.Error()
	}

	return &quietError{msg: kind + "; " + advice, err: err}
}
