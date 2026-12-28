// Package smtp is the mail driver that sends through an SMTP server, such
// as a provider's relay, with TLS required.
//
//	import _ "go.vel.build/velocity/mail/smtp"
//
//	MAIL_DRIVER=smtp
//	MAIL_URL=smtps://user:password@smtp.example.com
//
// The URL's scheme picks the TLS:
//
//   - smtps, port 465 by default: TLS from the first byte (RFC 8314).
//   - smtp, port 587 by default: STARTTLS (RFC 3207), required. A server
//     that does not offer it fails the send before AUTH, so the password
//     never leaves in the clear and nobody on the path can strip the offer.
//   - smtp to a loopback host with no user, such as smtp://127.0.0.1:1025
//     for a local catcher: STARTTLS when offered, else plain text.
//
// TLS is 1.2 or later, and the certificate must name the URL's host;
// Config.CAFile, a PEM file, serves a private CA. A URL with a user logs in with AUTH
// PLAIN, or LOGIN when the server offers only that.
//
// Each Send opens one connection, sends the message and quits. Config.Timeout
// and the context bound all of it; a cancel stops a blocked read at once.
// A send reads at most 1 MiB of replies, so a broken server cannot grow
// memory without end. A message over the size the server offers (RFC 1870)
// fails before MAIL FROM.
//
// When the server refuses any recipient, the send stops with RSET and nobody
// gets it: the error is a *mail.ReplyError naming the recipient's index, so
// a queue retry never mails the others twice. A 5xx reply wraps
// mail.ErrRejected.
package smtp

import (
	"cmp"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"net/smtp"
	"net/textproto"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.vel.build/velocity/config"
	"go.vel.build/velocity/mail"
)

// init registers the driver.
func init() { mail.Register(driver{}) }

// maxReplies is the most bytes one send reads from the server.
const maxReplies = 1 << 20

// The ways a send fails before the server says no.
var (
	// errNoTLS is the error for a server that does not offer STARTTLS.
	errNoTLS = errors.New("the server does not offer STARTTLS")
	// errNoAuth is the error for a server that offers neither PLAIN nor
	// LOGIN.
	errNoAuth = errors.New("the server offers neither AUTH PLAIN nor LOGIN")
	// errReplies is the error for a server whose replies pass maxReplies.
	errReplies = fmt.Errorf("the server's replies passed %d bytes", maxReplies)
)

// hostname returns the host's name; a test replaces it.
var hostname = os.Hostname

// driver opens a store for Config.URL.
type driver struct{}

// Name returns smtp.
func (driver) Name() string { return "smtp" }

// Open checks Config.URL and returns a store for it. It makes no
// connection.
func (driver) Open(_ context.Context, cfg mail.Config) (mail.Store, error) {
	// Read the URL.
	u, err := url.Parse(cfg.URL.Reveal())
	if err != nil {
		return nil, errors.New("URL does not parse")
	}

	s := &store{host: u.Hostname(), hello: cfg.Hello, dial: (&net.Dialer{Timeout: cfg.DialTimeout}).DialContext}
	port := u.Port()
	switch u.Scheme {
	case "smtps":
		s.implicit, port = true, cmp.Or(port, "465")
	case "smtp":
		port = cmp.Or(port, "587")
	default:
		return nil, errors.New("URL must start with smtp:// or smtps://")
	}

	if s.host == "" || u.Path != "" && u.Path != "/" || u.RawQuery != "" || u.Fragment != "" {
		return nil, errors.New("URL must be a scheme, user info, host and port only")
	}

	s.addr = net.JoinHostPort(s.host, port)
	if u.User != nil {
		s.user = u.User.Username()
		password, _ := u.User.Password()
		s.password = config.NewSecret(password)
	}

	// Plain text is allowed only to a loopback host, with no password.
	s.plainOK = !s.implicit && u.User == nil && loopback(s.host)

	// Name this host in EHLO (RFC 5321 section 4.1.1.1).
	if s.hello == "" {
		if s.hello, err = hostname(); err != nil {
			return nil, err
		}
	}

	roots, err := cfg.Roots()
	if err != nil {
		return nil, err
	}

	s.tls = &tls.Config{ServerName: s.host, MinVersion: tls.VersionTLS12, RootCAs: roots}

	return s, nil
}

// loopback reports whether host is localhost or a loopback address.
func loopback(host string) bool {
	if host == "localhost" {
		return true
	}

	a, err := netip.ParseAddr(host)

	return err == nil && a.IsLoopback()
}

// store sends each message on its own connection to addr.
type store struct {
	// addr is the server's host and port, and host its host.
	addr, host string
	// implicit is TLS from the first byte; else STARTTLS.
	implicit bool
	// plainOK allows a server with no STARTTLS: loopback, no user.
	plainOK bool
	// user and password log in when user is set.
	user     string
	password config.Secret
	// hello is the EHLO name.
	hello string
	// tls is the TLS settings.
	tls *tls.Config
	// dial opens the connection.
	dial func(ctx context.Context, network, addr string) (net.Conn, error)
}

// Close does nothing: no connection outlives a Send.
func (s *store) Close() error { return nil }

// Send opens a connection, sends data to env's recipients and quits.
func (s *store) Send(ctx context.Context, env mail.Envelope, data []byte) error {
	// Connect, and bound every read and write by ctx.
	raw, err := s.dial(ctx, "tcp", s.addr)
	if err != nil {
		return fail(ctx, "connect", -1, err)
	}

	defer raw.Close()
	if d, ok := ctx.Deadline(); ok {
		raw.SetDeadline(d)
	}

	stop := context.AfterFunc(ctx, func() { raw.SetDeadline(time.Unix(1, 0)) })
	defer stop()

	// Cap the replies, under the TLS layer too, then start TLS at once
	// for smtps.
	var conn net.Conn = &capped{Conn: raw, left: maxReplies}
	if s.implicit {
		tc := tls.Client(conn, s.tls)
		if err := tc.HandshakeContext(ctx); err != nil {
			return fail(ctx, "tls", -1, err)
		}

		conn = tc
	}

	// Read the greeting and say EHLO.
	c, err := smtp.NewClient(conn, s.host)
	if err != nil {
		return fail(ctx, "connect", -1, err)
	}

	if err := c.Hello(s.hello); err != nil {
		return fail(ctx, "connect", -1, err)
	}

	// Start TLS, unless it runs already or plain text is allowed.
	if err := s.startTLS(c); err != nil {
		return fail(ctx, "tls", -1, err)
	}

	// Refuse a message over the server's size before any of it goes.
	if ok, v := c.Extension("SIZE"); ok {
		if n, err := strconv.Atoi(v); err == nil && n > 0 && len(data) > n {
			return fail(ctx, "mail", -1, fmt.Errorf("%w: %d bytes, over the server's %d", mail.ErrTooLarge, len(data), n))
		}
	}

	// Log in.
	if err := s.auth(c); err != nil {
		return fail(ctx, "auth", -1, err)
	}

	// Name the sender and every recipient; one refused stops it for all.
	if err := c.Mail(env.From); err != nil {
		return fail(ctx, "mail", -1, err)
	}

	for i, to := range env.To {
		if err := c.Rcpt(to); err != nil {
			c.Reset()
			return fail(ctx, "rcpt", i, err)
		}
	}

	// Send the message. The reply to its final dot is the server taking it.
	w, err := c.Data()
	if err != nil {
		return fail(ctx, "data", -1, err)
	}

	if _, err := w.Write(data); err != nil {
		return fail(ctx, "data", -1, err)
	}

	if err := w.Close(); err != nil {
		return fail(ctx, "data", -1, err)
	}

	// The mail is sent: a failed QUIT changes nothing.
	c.Quit()

	return nil
}

// startTLS starts TLS on c when it is not on yet: always when the server
// offers it, and never skipped unless plain text is allowed.
func (s *store) startTLS(c *smtp.Client) error {
	if s.implicit {
		return nil
	}

	if ok, _ := c.Extension("STARTTLS"); ok {
		return c.StartTLS(s.tls)
	}

	if s.plainOK {
		return nil
	}

	return errNoTLS
}

// auth logs in on c when the URL has a user: PLAIN when offered, else
// LOGIN.
func (s *store) auth(c *smtp.Client) error {
	if s.user == "" {
		return nil
	}

	_, offered := c.Extension("AUTH")
	mechs := strings.Fields(strings.ToUpper(offered))
	switch {
	case slices.Contains(mechs, "PLAIN"):
		return c.Auth(smtp.PlainAuth("", s.user, s.password.Reveal(), s.host))
	case slices.Contains(mechs, "LOGIN"):
		return c.Auth(loginAuth{user: s.user, password: s.password, host: s.host})
	}

	return errNoAuth
}

// fail returns the error of a send that failed at stage: the server's
// reply code, without its text, or the cause, as a *mail.ReplyError. A send
// cut by its context fails with the context's error.
func fail(ctx context.Context, stage string, rcpt int, err error) error {
	e := &mail.ReplyError{Stage: stage, Rcpt: rcpt}
	tp, isReply := errors.AsType[*textproto.Error](err)
	switch {
	case ctx.Err() != nil:
		e.Err = ctx.Err()
	case errors.Is(err, os.ErrDeadlineExceeded):
		e.Err = context.DeadlineExceeded
	case isReply:
		e.Code = tp.Code
	default:
		e.Err = err
	}

	return e
}

// capped is a connection that fails a read once left bytes are read.
type capped struct {
	net.Conn
	// left is the bytes still to read.
	left int
}

// Read reads at most left bytes, then fails.
func (c *capped) Read(p []byte) (int, error) {
	if c.left <= 0 {
		return 0, errReplies
	}

	n, err := c.Conn.Read(p[:min(len(p), c.left)])
	c.left -= n

	return n, err
}

// loginAuth is AUTH LOGIN, which net/smtp lacks. Like its PLAIN, it refuses
// a connection without TLS.
type loginAuth struct {
	// user and password log in; host must be the server's name.
	user, host string
	password   config.Secret
}

// Start begins LOGIN on a TLS connection to host.
func (a loginAuth) Start(server *smtp.ServerInfo) (string, []byte, error) {
	if !server.TLS {
		return "", nil, errors.New("unencrypted connection")
	}

	if server.Name != a.host {
		return "", nil, errors.New("wrong host name")
	}

	return "LOGIN", nil, nil
}

// Next answers the server's Username: and Password: challenges.
func (a loginAuth) Next(from []byte, more bool) ([]byte, error) {
	if !more {
		return nil, nil
	}

	switch strings.ToLower(strings.TrimSpace(string(from))) {
	case "username:":
		return []byte(a.user), nil
	case "password:":
		return []byte(a.password.Reveal()), nil
	}

	return nil, errors.New("unexpected LOGIN challenge")
}
