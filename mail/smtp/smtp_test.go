package smtp

import (
	"bytes"
	"context"
	"errors"
	"net"
	"net/smtp"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"go.vel.build/velocity/config"
	"go.vel.build/velocity/internal/apptest"
	"go.vel.build/velocity/internal/mailtest"
	"go.vel.build/velocity/internal/testkit"
	"go.vel.build/velocity/log"
	"go.vel.build/velocity/mail"
)

// open returns the driver's store for url, dialing f whatever the host.
func open(t testing.TB, f *fake, url string) *store {
	t.Helper()
	cfg := mail.DefaultConfig()
	cfg.URL, cfg.CAFile, cfg.Hello = config.NewSecret(url), f.caFile, "client.example"
	s, err := driver{}.Open(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}

	s.(*store).dial = f.dialer()

	return s.(*store)
}

// message is a small message.
var message = []byte("Subject: hi\r\n\r\nbody\r\n")

// send sends message to to through s within d.
func send(t testing.TB, s mail.Store, d time.Duration, to ...string) error {
	ctx, cancel := context.WithTimeout(t.Context(), d)
	defer cancel()

	return s.Send(ctx, mail.Envelope{From: "hello@shop.example", To: to}, message)
}

// replyErr returns err as a *mail.ReplyError, failing t when it is not one.
func replyErr(t *testing.T, err error) *mail.ReplyError {
	t.Helper()
	e, ok := errors.AsType[*mail.ReplyError](err)
	if !ok {
		t.Fatalf("err = %v, want a *mail.ReplyError", err)
	}

	return e
}

// TestConformance runs the driver suite against the fake, over STARTTLS
// with AUTH PLAIN.
func TestConformance(t *testing.T) {
	mailtest.Run(t, func(t *testing.T) mailtest.Harness {
		f := startFake(t)
		f.set(func(o *opts) { o.startTLS, o.auth = true, "PLAIN" })
		s := open(t, f, "smtp://user:pass@example.com")

		return mailtest.Harness{Store: s, Sent: func(*testing.T) []mailtest.Got {
			var got []mailtest.Got
			for _, m := range f.took() {
				got = append(got, mailtest.Got{Envelope: &mail.Envelope{From: m.from, To: m.to}, Data: m.data})
			}

			return got
		}}
	})
}

// TestStartTLS checks a send over STARTTLS with AUTH PLAIN: TLS runs before
// AUTH, and the message arrives whole.
func TestStartTLS(t *testing.T) {
	f := startFake(t)
	f.set(func(o *opts) { o.startTLS, o.auth = true, "LOGIN PLAIN" })
	s := open(t, f, "smtp://user:pa%3Ass@example.com")
	if err := send(t, s, 5*time.Second, "ada@example.com"); err != nil {
		t.Fatal(err)
	}

	got := f.took()
	if len(got) != 1 || !got[0].tls || got[0].mech != "PLAIN" || got[0].user != "user" || got[0].password != "pa:ss" || got[0].from != "hello@shop.example" || !bytes.Equal(got[0].data, []byte("Subject: hi\n\nbody\n")) {
		t.Fatalf("took %+v", got)
	}

	if cmds := f.saw(); !slices.Equal(cmds, []string{"EHLO", "STARTTLS", "EHLO", "AUTH", "MAIL", "RCPT", "DATA", "QUIT"}) {
		t.Fatalf("commands = %v", cmds)
	}
}

// TestImplicit checks smtps: TLS from the first byte, and AUTH LOGIN when
// the server offers only LOGIN.
func TestImplicit(t *testing.T) {
	f := startFake(t)
	f.set(func(o *opts) { o.implicit, o.auth = true, "LOGIN" })
	s := open(t, f, "smtps://user:secret@example.com")
	if err := send(t, s, 5*time.Second, "ada@example.com"); err != nil {
		t.Fatal(err)
	}

	if got := f.took(); len(got) != 1 || !got[0].tls || got[0].mech != "LOGIN" || got[0].user != "user" || got[0].password != "secret" {
		t.Fatalf("took %+v", got)
	}
}

// TestNoStartTLS checks that a server off loopback without STARTTLS fails
// the send before AUTH, so the password never leaves; and that on loopback
// with a user it fails the same way.
func TestNoStartTLS(t *testing.T) {
	for _, url := range []string{"smtp://user:pass@example.com", "smtp://user:pass@127.0.0.1"} {
		f := startFake(t)
		f.set(func(o *opts) { o.auth = "PLAIN" })
		err := send(t, open(t, f, url), 5*time.Second, "ada@example.com")
		if e := replyErr(t, err); e.Stage != "tls" || !errors.Is(err, errNoTLS) {
			t.Fatalf("%s: Send = %v", url, err)
		}

		if slices.Contains(f.saw(), "AUTH") {
			t.Fatalf("%s: AUTH sent in the clear", url)
		}
	}
}

// TestPlainLoopback checks that a loopback host with no user may send in
// plain text, and uses STARTTLS when offered.
func TestPlainLoopback(t *testing.T) {
	f := startFake(t)
	s := open(t, f, "smtp://127.0.0.1")
	if err := send(t, s, 5*time.Second, "ada@example.com"); err != nil {
		t.Fatal(err)
	}

	if got := f.took(); len(got) != 1 || got[0].tls {
		t.Fatalf("took %+v", got)
	}

	f.set(func(o *opts) { o.startTLS = true })
	s = open(t, f, "smtp://localhost")
	s.tls.ServerName = "example.com"
	if err := send(t, s, 5*time.Second, "ada@example.com"); err != nil {
		t.Fatal(err)
	}

	if got := f.took(); len(got) != 2 || !got[1].tls {
		t.Fatalf("took %+v", got)
	}
}

// TestBadCert checks that a certificate the roots do not trust, or that
// names another host, fails at tls.
func TestBadCert(t *testing.T) {
	f := startFake(t)
	f.set(func(o *opts) { o.startTLS, o.auth = true, "PLAIN" })
	s := open(t, f, "smtp://user:pass@other.example")
	if e := replyErr(t, send(t, s, 5*time.Second, "ada@example.com")); e.Stage != "tls" || e.Err == nil {
		t.Fatalf("other host: %v", e)
	}

	f.set(func(o *opts) { o.implicit, o.startTLS = true, false })
	s = open(t, f, "smtps://user:pass@example.com")
	s.tls.RootCAs = nil
	if e := replyErr(t, send(t, s, 5*time.Second, "ada@example.com")); e.Stage != "tls" {
		t.Fatalf("untrusted: %v", e)
	}
}

// TestAuth checks a refused login, a server with no usable mechanism, and
// AUTH LOGIN's checks.
func TestAuth(t *testing.T) {
	f := startFake(t)
	f.set(func(o *opts) { o.startTLS, o.auth, o.authCode = true, "PLAIN", 535 })
	err := send(t, open(t, f, "smtp://user:wrong@example.com"), 5*time.Second, "ada@example.com")
	if e := replyErr(t, err); e.Stage != "auth" || e.Code != 535 || !errors.Is(err, mail.ErrRejected) || strings.Contains(err.Error(), "wrong") {
		t.Fatalf("Send = %v", err)
	}

	f.set(func(o *opts) { o.auth, o.authCode = "CRAM-MD5", 0 })
	err = send(t, open(t, f, "smtp://user:pass@example.com"), 5*time.Second, "ada@example.com")
	if e := replyErr(t, err); e.Stage != "auth" || !errors.Is(err, errNoAuth) {
		t.Fatalf("Send = %v", err)
	}

	// LOGIN refuses plain text and another host, and an odd challenge.
	a := loginAuth{user: "u", password: config.NewSecret("p"), host: "example.com"}
	if _, _, err := a.Start(&smtp.ServerInfo{Name: "example.com"}); err == nil {
		t.Fatal("LOGIN started without TLS")
	}

	if _, _, err := a.Start(&smtp.ServerInfo{Name: "evil.example", TLS: true}); err == nil {
		t.Fatal("LOGIN started for another host")
	}

	if b, err := a.Next(nil, false); b != nil || err != nil {
		t.Fatalf("Next(done) = %q, %v", b, err)
	}

	if _, err := a.Next([]byte("Token:"), true); err == nil {
		t.Fatal("Next took an odd challenge")
	}
}

// TestRcptRefused checks that one refused recipient stops the send for all
// with RSET, naming its index, and that a temporary refusal is not
// ErrRejected.
func TestRcptRefused(t *testing.T) {
	f := startFake(t)
	f.set(func(o *opts) { o.rcpt["gone@example.com"] = 550 })
	f.set(func(o *opts) { o.rcpt["busy@example.com"] = 452 })
	s := open(t, f, "smtp://127.0.0.1")
	err := send(t, s, 5*time.Second, "ada@example.com", "gone@example.com", "grace@example.com")
	e := replyErr(t, err)
	if e.Stage != "rcpt" || e.Code != 550 || e.Rcpt != 1 || !errors.Is(err, mail.ErrRejected) || strings.Contains(err.Error(), "gone@") {
		t.Fatalf("Send = %v", err)
	}

	if cmds := f.saw(); !slices.Contains(cmds, "RSET") || slices.Contains(cmds, "DATA") || len(f.took()) != 0 {
		t.Fatalf("commands = %v", cmds)
	}

	err = send(t, s, 5*time.Second, "busy@example.com")
	if e := replyErr(t, err); e.Code != 452 || e.Rcpt != 0 || errors.Is(err, mail.ErrRejected) {
		t.Fatalf("Send = %v", err)
	}
}

// TestRefusals checks a refusal at each other stage: the greeting, EHLO and
// HELO, STARTTLS, MAIL, DATA and the final dot.
func TestRefusals(t *testing.T) {
	for _, c := range []struct {
		name  string
		set   func(o *opts)
		stage string
		code  int
	}{
		{"greeting", func(o *opts) { o.greet = 554 }, "connect", 554},
		{"ehlo", func(o *opts) { o.ehlo = 550 }, "connect", 550},
		{"starttls", func(o *opts) { o.startTLS, o.tlsCode = true, 454 }, "tls", 454},
		{"mail", func(o *opts) { o.mailCode = 553 }, "mail", 553},
		{"data", func(o *opts) { o.dataCode = 451 }, "data", 451},
		{"dot", func(o *opts) { o.dotCode = 554 }, "data", 554},
	} {
		f := startFake(t)
		f.set(c.set)
		err := send(t, open(t, f, "smtp://127.0.0.1"), 5*time.Second, "ada@example.com")
		if e := replyErr(t, err); e.Stage != c.stage || e.Code != c.code || e.Rcpt != -1 {
			t.Errorf("%s: Send = %v", c.name, err)
		}
	}
}

// TestSize checks that a message over the server's SIZE fails before MAIL
// FROM, and one within it goes.
func TestSize(t *testing.T) {
	f := startFake(t)
	f.set(func(o *opts) { o.size = 10 })
	s := open(t, f, "smtp://127.0.0.1")
	err := send(t, s, 5*time.Second, "ada@example.com")
	if e := replyErr(t, err); e.Stage != "mail" || !errors.Is(err, mail.ErrTooLarge) || slices.Contains(f.saw(), "MAIL") {
		t.Fatalf("Send = %v", err)
	}

	f.set(func(o *opts) { o.size = 1 << 20 })
	if err := send(t, s, 5*time.Second, "ada@example.com"); err != nil {
		t.Fatal(err)
	}
}

// TestReplyCap checks that a reply line without end fails the send once
// 1 MiB is read.
func TestReplyCap(t *testing.T) {
	f := startFake(t)
	f.set(func(o *opts) { o.flood = true })
	err := send(t, open(t, f, "smtp://127.0.0.1"), 5*time.Second, "ada@example.com")
	if e := replyErr(t, err); e.Stage != "connect" || !errors.Is(err, errReplies) {
		t.Fatalf("Send = %v", err)
	}
}

// TestTimeout checks that a server that never greets fails the send at its
// deadline, as a timeout.
func TestTimeout(t *testing.T) {
	f := startFake(t)
	f.set(func(o *opts) { o.stall = "greet" })
	start := time.Now()
	err := send(t, open(t, f, "smtp://127.0.0.1"), 100*time.Millisecond, "ada@example.com")
	if e := replyErr(t, err); e.Stage != "connect" || !errors.Is(err, context.DeadlineExceeded) || time.Since(start) > 2*time.Second {
		t.Fatalf("Send = %v after %v", err, time.Since(start))
	}
}

// TestCancel checks that a cancel stops a send blocked on the reply to its
// final dot at once, as canceled.
func TestCancel(t *testing.T) {
	f := startFake(t)
	f.set(func(o *opts) { o.stall = "dot" })
	ctx, cancel := context.WithCancel(t.Context())
	time.AfterFunc(100*time.Millisecond, cancel)
	start := time.Now()
	err := open(t, f, "smtp://127.0.0.1").Send(ctx, mail.Envelope{From: "a@b.example", To: []string{"c@d.example"}}, message)
	if e := replyErr(t, err); e.Stage != "data" || !errors.Is(err, context.Canceled) || time.Since(start) > 2*time.Second {
		t.Fatalf("Send = %v after %v", err, time.Since(start))
	}
}

// TestDeadlineError checks that a connection deadline counts as a timeout
// even before the context says so.
func TestDeadlineError(t *testing.T) {
	err := fail(t.Context(), "data", -1, os.ErrDeadlineExceeded)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("fail = %v", err)
	}
}

// TestConnectFails checks a refused dial, a failed TLS handshake for smtps,
// and a server that hangs up while the message is written.
func TestConnectFails(t *testing.T) {
	// Nothing listens.
	l, _ := net.Listen("tcp", "127.0.0.1:0")
	addr := l.Addr().String()
	l.Close()
	cfg := mail.DefaultConfig()
	cfg.URL = config.NewSecret("smtp://" + addr)
	s, err := driver{}.Open(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}

	if e := replyErr(t, send(t, s, 5*time.Second, "ada@example.com")); e.Stage != "connect" || e.Err == nil {
		t.Fatalf("Send = %v", e)
	}

	// smtps to a server that speaks plain text.
	f := startFake(t)
	if e := replyErr(t, send(t, open(t, f, "smtps://example.com"), 5*time.Second, "ada@example.com")); e.Stage != "tls" {
		t.Fatalf("Send = %v", e)
	}

	// A server that hangs up after DATA, while 4 MiB go out.
	f.set(func(o *opts) { o.hangUp = true })
	big := bytes.Repeat([]byte("0123456789abcdef\r\n"), 4<<20/18)
	err = open(t, f, "smtp://127.0.0.1").Send(t.Context(), mail.Envelope{From: "a@b.example", To: []string{"c@d.example"}}, big)
	if e := replyErr(t, err); e.Stage != "data" {
		t.Fatalf("Send = %v", err)
	}
}

// TestOpen checks the URLs Open refuses, the default ports, the EHLO name
// and that the driver is registered.
func TestOpen(t *testing.T) {
	for _, url := range []string{"smtp://%zz", "http://example.com", "smtp://", "smtp://example.com/path", "smtp://example.com?x=1", "smtp://example.com#f"} {
		cfg := mail.DefaultConfig()
		cfg.URL = config.NewSecret(url)
		if _, err := (driver{}).Open(t.Context(), cfg); err == nil {
			t.Errorf("Open(%q) took it", url)
		}
	}

	for url, want := range map[string]string{
		"smtps://example.com":      "example.com:465",
		"smtp://example.com":       "example.com:587",
		"smtp://example.com:2525/": "example.com:2525",
		"smtp://[::1]:1025":        "[::1]:1025",
	} {
		cfg := mail.DefaultConfig()
		cfg.URL = config.NewSecret(url)
		s, err := driver{}.Open(t.Context(), cfg)
		if err != nil || s.(*store).addr != want || s.Close() != nil {
			t.Errorf("Open(%q) = %v, %v; want %s", url, s, err, want)
		}
	}

	// Plain text is allowed only to loopback with no user.
	for url, want := range map[string]bool{"smtp://127.0.0.1": true, "smtp://[::1]": true, "smtp://localhost": true, "smtp://u:p@127.0.0.1": false, "smtp://example.com": false, "smtps://127.0.0.1": false} {
		cfg := mail.DefaultConfig()
		cfg.URL = config.NewSecret(url)
		s, _ := driver{}.Open(t.Context(), cfg)
		if s.(*store).plainOK != want {
			t.Errorf("plainOK(%q) = %v", url, !want)
		}
	}

	// The EHLO name is the host's name when not set.
	host, _ := os.Hostname()
	cfg := mail.DefaultConfig()
	cfg.URL = config.NewSecret("smtp://example.com")
	if s, _ := (driver{}).Open(t.Context(), cfg); s.(*store).hello != host {
		t.Fatalf("hello = %q, want %q", s.(*store).hello, host)
	}

	// A host whose name cannot be read.
	hostname = func() (string, error) { return "", errors.New("no name") }
	t.Cleanup(func() { hostname = os.Hostname })
	if _, err := (driver{}).Open(t.Context(), cfg); err == nil {
		t.Fatal("Open took a host with no name")
	}

	if !slices.Contains(testkit.Imported("mail"), "smtp") {
		t.Fatalf("Drivers = %v", testkit.Imported("mail"))
	}
}

// TestMailer checks a whole send through mail.Open: the URL picks the
// server, and the log line holds no address.
func TestMailer(t *testing.T) {
	f := startFake(t)
	out := &bytes.Buffer{}
	l, _ := log.NewWriter(log.DefaultConfig(), out)
	cfg := mail.DefaultConfig()
	cfg.Driver, cfg.URL, cfg.From = "smtp", config.NewSecret("smtp://"+f.addr), "hello@shop.example"
	m, err := mail.Open(t.Context(), apptest.New(t, l, apptest.Fields("Mail", cfg)))
	if err != nil {
		t.Fatal(err)
	}

	defer m.Close()
	err = m.Send(t.Context(), mail.Message{To: []mail.Address{{Addr: "ada@example.com"}}, Subject: "Hi", Text: "Hi."})
	if err != nil || len(f.took()) != 1 || strings.Contains(out.String(), "ada@") {
		t.Fatalf("Send = %v; log %s", err, out)
	}
}

// TestMailerCAFile checks a send through mail.Open to a server on a private
// CA: MailCAFile names the CA's PEM file. Without it the system roots refuse
// the server; a file that is missing or holds no certificate fails Open,
// naming the field.
func TestMailerCAFile(t *testing.T) {
	f := startFake(t)
	f.set(func(o *opts) { o.implicit, o.auth = true, "PLAIN" })
	fields := map[string]any{"MailDriver": "smtp", "MailURL": config.NewSecret("smtps://user:secret@" + f.addr), "MailFrom": "hello@shop.example", "MailCAFile": f.caFile}
	m, err := mail.Open(t.Context(), apptest.New(t, nil, fields))
	if err != nil {
		t.Fatal(err)
	}

	defer m.Close()
	msg := mail.Message{To: []mail.Address{{Addr: "ada@example.com"}}, Subject: "Hi", Text: "Hi."}
	if err := m.Send(t.Context(), msg); err != nil || len(f.took()) != 1 || !f.took()[0].tls {
		t.Fatalf("Send = %v; took %+v", err, f.took())
	}

	// The system roots do not trust the private CA.
	fields["MailCAFile"] = ""
	sys, err := mail.Open(t.Context(), apptest.New(t, nil, fields))
	if err != nil {
		t.Fatal(err)
	}

	if e := replyErr(t, sys.Send(t.Context(), msg)); e.Stage != "tls" {
		t.Fatalf("Send with the system roots = %v", e)
	}

	// A missing file, and a file with no certificate.
	empty := filepath.Join(t.TempDir(), "empty.pem")
	if err := os.WriteFile(empty, []byte("not a certificate\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	for file, want := range map[string]string{filepath.Join(t.TempDir(), "none.pem"): "cannot be read", empty: "holds no PEM certificate"} {
		fields["MailCAFile"] = file
		_, err := mail.Open(t.Context(), apptest.New(t, nil, fields))
		if _, ok := errors.AsType[*config.SettingError](err); !ok || !strings.Contains(err.Error(), "field MailCAFile") || !strings.Contains(err.Error(), want) {
			t.Errorf("Open with %s = %v, want %q", file, err, want)
		}

		cfg := mail.DefaultConfig()
		cfg.URL, cfg.CAFile = config.NewSecret("smtps://example.com"), file
		if _, err := (driver{}).Open(t.Context(), cfg); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("driver Open with %s = %v, want %q", file, err, want)
		}
	}
}

// BenchmarkSend sends a small message over a new STARTTLS connection with
// AUTH PLAIN each time, to the fake on loopback.
func BenchmarkSend(b *testing.B) {
	f := startFake(b)
	f.set(func(o *opts) { o.startTLS, o.auth = true, "PLAIN" })
	s := open(b, f, "smtp://user:pass@example.com")
	for b.Loop() {
		if err := send(b, s, 5*time.Second, "ada@example.com"); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkSendPlain sends a small message over a new plain connection to
// the fake on loopback.
func BenchmarkSendPlain(b *testing.B) {
	f := startFake(b)
	s := open(b, f, "smtp://127.0.0.1")
	for b.Loop() {
		if err := send(b, s, 5*time.Second, "ada@example.com"); err != nil {
			b.Fatal(err)
		}
	}
}
