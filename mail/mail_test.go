package mail_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"mime"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	velocity "go.vel.build/velocity"
	"go.vel.build/velocity/config"
	"go.vel.build/velocity/event"
	"go.vel.build/velocity/internal/apptest"
	"go.vel.build/velocity/internal/span"
	"go.vel.build/velocity/internal/testkit"
	"go.vel.build/velocity/log"
	"go.vel.build/velocity/mail"
	"go.vel.build/velocity/mail/memory"
	"go.vel.build/velocity/problem"
)

// logs is a log destination many goroutines write to.
type logs struct {
	mu sync.Mutex
	b  bytes.Buffer
}

// Write adds p.
func (l *logs) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()

	return l.b.Write(p)
}

// String returns what was written.
func (l *logs) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()

	return l.b.String()
}

// newApp returns an app that logs to the returned logs.
func newApp(t testing.TB) (*velocity.App, *logs) {
	t.Helper()
	out := &logs{}
	l, err := log.NewWriter(log.DefaultConfig(), out)
	if err != nil {
		t.Fatal(err)
	}

	app := &velocity.App{Log: l}
	t.Cleanup(func() { app.Close() })

	return app, out
}

// with returns an app whose Mail fields hold cfg, logging as app does.
func with(t testing.TB, app *velocity.App, cfg mail.Config) *velocity.App {
	t.Helper()

	return apptest.New(t, app.Log, apptest.Fields("Mail", cfg))
}

// testConfig returns settings with a From.
func testConfig() mail.Config {
	cfg := mail.DefaultConfig()
	cfg.Driver, cfg.From = "memory", "Shop <hello@shop.example>"

	return cfg
}

// newMailer returns a mailer over a memory box, its box and its logs.
func newMailer(t testing.TB) (*mail.Mailer, *memory.Box, *logs) {
	t.Helper()
	app, out := newApp(t)
	box := memory.New()
	m, err := mail.NewStore(with(t, app, testConfig()), box)
	if err != nil {
		t.Fatal(err)
	}

	return m, box, out
}

// welcome is a message to one recipient.
func welcome() mail.Message {
	return mail.Message{
		To:      []mail.Address{{Name: "Ada Lovelace", Addr: "ada@example.com"}},
		Subject: "Welcome",
		Text:    "Hi Ada,\nwelcome.\n",
	}
}

// only returns the one message box kept, or fails t.
func only(t *testing.T, box *memory.Box) memory.Sent {
	t.Helper()
	sent := box.Sent()
	if len(sent) != 1 {
		t.Fatalf("%d messages sent, want 1", len(sent))
	}

	return sent[0]
}

// has fails t unless s holds each of want.
func has(t *testing.T, s string, want ...string) {
	t.Helper()
	for _, w := range want {
		if !strings.Contains(s, w) {
			t.Fatalf("%q lacks %q", s, w)
		}
	}
}

// TestSend checks a full message: its envelope, headers, both bodies and
// attachments, and that Bcc is in the envelope only.
func TestSend(t *testing.T) {
	m, box, out := newMailer(t)
	pdf := bytes.Repeat([]byte{0, 1, 2, 0xff}, 300)
	msg := mail.Message{
		ReplyTo:     []mail.Address{{Addr: "help@shop.example"}},
		To:          []mail.Address{{Name: "Ada Lovelace", Addr: "ada@example.com"}, {Name: "Dr. Grace \"Amazing\" Hopper", Addr: "grace@navy.example"}},
		Cc:          []mail.Address{{Name: "Zoë Ünal", Addr: "zoe@example.org"}},
		Bcc:         []mail.Address{{Name: "Secret", Addr: "audit@shop.example"}},
		Subject:     "Your receipt",
		Text:        "Thanks.\nTotal: 10 €\n",
		HTML:        "<p>Thanks. Total: <b>10 €</b></p>",
		Attachments: []mail.Attachment{{Name: "receipt.pdf", Type: "application/pdf", Data: pdf}, {Name: "notes €.txt", Data: []byte("plain notes")}},
		Headers:     map[string]string{"List-Unsubscribe": "<https://shop.example/u/1>", "X-Entity-Ref-ID": "r-1"},
		ID:          "receipt-1@shop.example",
	}

	if err := m.Send(t.Context(), msg); err != nil {
		t.Fatal(err)
	}

	s := only(t, box)

	// The envelope has every recipient, Bcc last; no header names Bcc.
	want := []string{"ada@example.com", "grace@navy.example", "zoe@example.org", "audit@shop.example"}
	if s.Envelope.From != "hello@shop.example" || !slices.Equal(s.Envelope.To, want) {
		t.Fatalf("envelope = %+v", s.Envelope)
	}

	if bytes.Contains(s.Data, []byte("audit@shop.example")) || bytes.Contains(bytes.ToLower(s.Data), []byte("\nbcc:")) {
		t.Fatal("the Bcc address is in the message")
	}

	// The headers.
	h := s.Header
	if h.Get("Message-ID") != "<receipt-1@shop.example>" || h.Get("MIME-Version") != "1.0" || h.Get("List-Unsubscribe") != "<https://shop.example/u/1>" || s.Subject != "Your receipt" {
		t.Fatalf("header = %v", h)
	}

	if d, err := h.Date(); err != nil || time.Since(d) > time.Minute {
		t.Fatalf("Date = %v, %v", d, err)
	}

	to, err := h.AddressList("To")
	if err != nil || len(to) != 2 || to[0].Name != "Ada Lovelace" || to[1].Name != `Dr. Grace "Amazing" Hopper` || to[1].Address != "grace@navy.example" {
		t.Fatalf("To = %v, %v", to, err)
	}

	cc, err := h.AddressList("Cc")
	if err != nil || len(cc) != 1 || cc[0].Name != "Zoë Ünal" {
		t.Fatalf("Cc = %v, %v", cc, err)
	}

	from, err := h.AddressList("From")
	if err != nil || from[0].Name != "Shop" || h.Get("Reply-To") != "<help@shop.example>" {
		t.Fatalf("From = %v, %v; Reply-To %q", from, err, h.Get("Reply-To"))
	}

	// The bodies and the files.
	if s.Text != msg.Text || s.HTML != msg.HTML {
		t.Fatalf("bodies = %q, %q", s.Text, s.HTML)
	}

	if len(s.Attachments) != 2 || !bytes.Equal(s.Attachments[0].Data, pdf) || s.Attachments[0].Type != "application/pdf" || s.Attachments[0].Name != "receipt.pdf" {
		t.Fatalf("attachments = %+v", s.Attachments)
	}

	if a := s.Attachments[1]; a.Name != "notes €.txt" || a.Type != "text/plain" || string(a.Data) != "plain notes" {
		t.Fatalf("detected attachment = %+v", a)
	}

	// The lines keep to the limits, and the log line names no one.
	for line := range strings.SplitSeq(string(s.Data), "\r\n") {
		if len(line) > 998 {
			t.Fatalf("a line of %d bytes", len(line))
		}
	}

	has(t, out.String(), "level=INFO", `msg="mail sent"`, "driver=memory", "recipients=4")
	if strings.Contains(out.String(), "@") || strings.Contains(out.String(), "receipt") {
		t.Fatalf("the log names someone: %s", out)
	}
}

// TestShapes checks each body shape: text only, HTML only and with a file,
// and a random Message-ID on From's domain.
func TestShapes(t *testing.T) {
	m, box, _ := newMailer(t)
	ctx := t.Context()

	// Text only: one quoted-printable part.
	if err := m.Send(ctx, welcome()); err != nil {
		t.Fatal(err)
	}

	s := only(t, box)
	if ct := s.Header.Get("Content-Type"); ct != "text/plain; charset=utf-8" || s.Header.Get("Content-Transfer-Encoding") != "quoted-printable" {
		t.Fatalf("text only: %q", ct)
	}

	if id := s.Header.Get("Message-ID"); !strings.HasSuffix(id, "@shop.example>") || len(id) < 30 {
		t.Fatalf("Message-ID = %q", id)
	}

	// HTML only, with a file: mixed, HTML first.
	box.Reset()
	msg := mail.Message{To: welcome().To, HTML: "<p>hi</p>", Attachments: []mail.Attachment{{Name: "a.bin", Data: bytes.Repeat([]byte{7}, 57)}}}
	if err := m.Send(ctx, msg); err != nil {
		t.Fatal(err)
	}

	s = only(t, box)
	if mt, _, _ := mime.ParseMediaType(s.Header.Get("Content-Type")); mt != "multipart/mixed" || s.HTML != "<p>hi</p>" || s.Text != "" || len(s.Attachments) != 1 || s.Header.Get("Subject") != "" {
		t.Fatalf("html with a file: %+v", s)
	}

	// An empty file, and a long one that ends a line exactly.
	box.Reset()
	msg.Attachments = []mail.Attachment{{Name: "empty", Type: "text/plain", Data: nil}, {Name: "full", Data: bytes.Repeat([]byte{9}, 57*3)}}
	if err := m.Send(ctx, msg); err != nil {
		t.Fatal(err)
	}

	if s = only(t, box); len(s.Attachments) != 2 || len(s.Attachments[0].Data) != 0 || len(s.Attachments[1].Data) != 171 {
		t.Fatalf("files = %+v", s.Attachments)
	}
}

// TestHeaderEncoding checks that a long, odd or non-ASCII subject and name
// come back as given, folded under 78 bytes where a space allows.
func TestHeaderEncoding(t *testing.T) {
	m, box, _ := newMailer(t)
	for _, subject := range []string{
		"Plain subject",
		strings.TrimSpace(strings.Repeat("word ", 50)),
		"Prix: 10 € «ça marche», 日本語のテキスト " + strings.Repeat("ü", 80),
		"=?utf-8?q?looks_encoded?=",
		strings.Repeat("x", 200),
		"tab\there",
	} {
		box.Reset()
		msg := welcome()
		msg.Subject = subject
		msg.To = []mail.Address{{Name: subject, Addr: "ada@example.com"}}
		if err := m.Send(t.Context(), msg); err != nil {
			t.Fatal(err)
		}

		s := only(t, box)
		to, err := s.Header.AddressList("To")
		if s.Subject != subject || err != nil || to[0].Name != subject {
			t.Fatalf("subject %q came back as %q, name %v %v", subject, s.Subject, to, err)
		}

		for line := range strings.SplitSeq(string(s.Data[:bytes.Index(s.Data, []byte("\r\n\r\n"))]), "\r\n") {
			// A first line may hold its field name and one long word.
			words := strings.TrimSpace(line)
			if _, value, ok := strings.Cut(line, ": "); ok && !strings.HasPrefix(line, " ") {
				words = value
			}

			if len(line) > 78 && strings.Contains(words, " ") {
				t.Fatalf("a header line of %d bytes with a space to fold at: %q", len(line), line)
			}
		}
	}
}

// TestRefuses checks every message Send refuses before it sends, and that
// no error names the value.
func TestRefuses(t *testing.T) {
	m, box, _ := newMailer(t)
	to := welcome().To
	for _, c := range []struct {
		name string
		edit func(*mail.Message)
		want error
	}{
		{"CR in a name", func(m *mail.Message) {
			m.To = []mail.Address{{Name: "Ada\r\nBcc: x@evil.example", Addr: "ada@example.com"}}
		}, mail.ErrAddress},
		{"LF in an address", func(m *mail.Message) { m.To = []mail.Address{{Addr: "ada@example.com\nBcc: x@evil.example"}} }, mail.ErrAddress},
		{"bad name UTF-8", func(m *mail.Message) { m.To = []mail.Address{{Name: "\xff", Addr: "ada@example.com"}} }, mail.ErrAddress},
		{"no @", func(m *mail.Message) { m.To = []mail.Address{{Addr: "ada"}} }, mail.ErrAddress},
		{"name in Addr", func(m *mail.Message) { m.To = []mail.Address{{Addr: "Ada <ada@example.com>"}} }, mail.ErrAddress},
		{"comment", func(m *mail.Message) { m.Cc = []mail.Address{{Addr: "ada@example.com(x)"}} }, mail.ErrAddress},
		{"domain literal", func(m *mail.Message) { m.Bcc = []mail.Address{{Addr: "ada@[127.0.0.1]"}} }, mail.ErrAddress},
		{"non-ASCII", func(m *mail.Message) { m.To = []mail.Address{{Addr: "zoë@example.com"}} }, mail.ErrAddress},
		{"long local part", func(m *mail.Message) { m.To = []mail.Address{{Addr: strings.Repeat("a", 65) + "@example.com"}} }, mail.ErrAddress},
		{"long domain", func(m *mail.Message) { m.To = []mail.Address{{Addr: "a@" + strings.Repeat("b.", 128) + "com"}} }, mail.ErrAddress},
		{"bad Reply-To", func(m *mail.Message) { m.ReplyTo = []mail.Address{{Addr: "x"}} }, mail.ErrAddress},
		{"bad From", func(m *mail.Message) { m.From = mail.Address{Addr: "x"} }, mail.ErrAddress},
		{"no recipient", func(m *mail.Message) { m.To = nil }, mail.ErrMessage},
		{"only Reply-To", func(m *mail.Message) { m.To, m.ReplyTo = nil, to }, mail.ErrMessage},
		{"too many", func(m *mail.Message) {
			for i := range 100 {
				m.Bcc = append(m.Bcc, mail.Address{Addr: fmt.Sprintf("u%d@example.com", i)})
			}
		}, mail.ErrMessage},
		{"no body", func(m *mail.Message) { m.Text = "" }, mail.ErrMessage},
		{"body not UTF-8", func(m *mail.Message) { m.HTML = "\xff" }, mail.ErrMessage},
		{"LF in subject", func(m *mail.Message) { m.Subject = "Hi\nBcc: x@evil.example" }, mail.ErrHeader},
		{"NUL in subject", func(m *mail.Message) { m.Subject = "Hi\x00" }, mail.ErrHeader},
		{"subject not UTF-8", func(m *mail.Message) { m.Subject = "\xff" }, mail.ErrHeader},
		{"reserved header", func(m *mail.Message) { m.Headers = map[string]string{"bcc": "x@evil.example"} }, mail.ErrHeader},
		{"content header", func(m *mail.Message) { m.Headers = map[string]string{"Content-Type": "text/html"} }, mail.ErrHeader},
		{"bad header name", func(m *mail.Message) { m.Headers = map[string]string{"X Bad": "1"} }, mail.ErrHeader},
		{"empty header name", func(m *mail.Message) { m.Headers = map[string]string{"": "1"} }, mail.ErrHeader},
		{"long header name", func(m *mail.Message) { m.Headers = map[string]string{strings.Repeat("X", 77): "1"} }, mail.ErrHeader},
		{"LF in header value", func(m *mail.Message) { m.Headers = map[string]string{"X-A": "1\r\nBcc: x@evil.example"} }, mail.ErrHeader},
		{"long header value", func(m *mail.Message) { m.Headers = map[string]string{"X-A": strings.Repeat("v", 901)} }, mail.ErrHeader},
		{"no file name", func(m *mail.Message) { m.Attachments = []mail.Attachment{{Data: []byte("x")}} }, mail.ErrHeader},
		{"LF in file name", func(m *mail.Message) { m.Attachments = []mail.Attachment{{Name: "a\r\n.pdf"}} }, mail.ErrHeader},
		{"long file name", func(m *mail.Message) { m.Attachments = []mail.Attachment{{Name: strings.Repeat("a", 256)}} }, mail.ErrHeader},
		{"bad file type", func(m *mail.Message) { m.Attachments = []mail.Attachment{{Name: "a", Type: "not a type"}} }, mail.ErrHeader},
		{"bad ID", func(m *mail.Message) { m.ID = "no-at-sign" }, mail.ErrHeader},
		{"ID with brackets", func(m *mail.Message) { m.ID = "<a@b>" }, mail.ErrHeader},
		{"empty ID side", func(m *mail.Message) { m.ID = "@b" }, mail.ErrHeader},
		{"long ID", func(m *mail.Message) { m.ID = strings.Repeat("a", 250) + "@b" }, mail.ErrHeader},
		{"long address", func(m *mail.Message) {
			m.To = []mail.Address{{Addr: strings.Repeat("a", 64) + "@" + strings.Repeat("b", 63) + "." + strings.Repeat("c", 63) + "." + strings.Repeat("d", 62) + ".com"}}
		}, mail.ErrAddress},
		{"long display name", func(m *mail.Message) {
			m.To = []mail.Address{{Name: strings.Repeat("n", 257), Addr: "ada@example.com"}}
		}, mail.ErrAddress},
		{"long subject", func(m *mail.Message) { m.Subject = strings.Repeat("s", 999) }, mail.ErrHeader},
		{"multipart attachment", func(m *mail.Message) {
			m.Attachments = []mail.Attachment{{Name: "a", Type: "multipart/mixed; boundary=x"}}
		}, mail.ErrHeader},
		{"message attachment", func(m *mail.Message) { m.Attachments = []mail.Attachment{{Name: "a", Type: "message/rfc822"}} }, mail.ErrHeader},
		{"long file type", func(m *mail.Message) {
			m.Attachments = []mail.Attachment{{Name: "a", Type: "application/" + strings.Repeat("x", 116)}}
		}, mail.ErrHeader},
		{"RTLO in file name", func(m *mail.Message) { m.Attachments = []mail.Attachment{{Name: "invoice‮fdp.exe"}} }, mail.ErrHeader},
		{"slash in file name", func(m *mail.Message) { m.Attachments = []mail.Attachment{{Name: "../a.pdf"}} }, mail.ErrHeader},
		{"backslash in file name", func(m *mail.Message) { m.Attachments = []mail.Attachment{{Name: "a\\b.pdf"}} }, mail.ErrHeader},
		{"Received header", func(m *mail.Message) { m.Headers = map[string]string{"Received": "from x"} }, mail.ErrHeader},
		{"Return-Path header", func(m *mail.Message) { m.Headers = map[string]string{"Return-Path": "<x@y>"} }, mail.ErrHeader},
		{"Authentication-Results header", func(m *mail.Message) { m.Headers = map[string]string{"Authentication-Results": "spf=pass"} }, mail.ErrHeader},
		{"DKIM-Signature header", func(m *mail.Message) { m.Headers = map[string]string{"DKIM-Signature": "v=1"} }, mail.ErrHeader},
		{"ARC header", func(m *mail.Message) { m.Headers = map[string]string{"ARC-Seal": "i=1"} }, mail.ErrHeader},
		{"Resent header", func(m *mail.Message) { m.Headers = map[string]string{"resent-from": "x@y"} }, mail.ErrHeader},
		{"too many repeats", func(m *mail.Message) { m.Bcc = slices.Repeat(to, 400) }, mail.ErrMessage},
		{"too many Reply-To", func(m *mail.Message) { m.ReplyTo = slices.Repeat(to, 101) }, mail.ErrMessage},
		{"too many attachments", func(m *mail.Message) {
			m.Attachments = slices.Repeat([]mail.Attachment{{Name: "a.txt", Data: []byte("x")}}, 33)
		}, mail.ErrMessage},
	} {
		msg := welcome()
		c.edit(&msg)
		err := m.Send(t.Context(), msg)
		if !errors.Is(err, c.want) || strings.Contains(err.Error(), "evil") || strings.Contains(err.Error(), "ada@") {
			t.Errorf("%s: Send = %v, want %v", c.name, err, c.want)
		}
	}

	if len(box.Sent()) != 0 {
		t.Fatal("a refused message was sent")
	}

	// The errors carry their problem class.
	if !errors.Is(mail.ErrAddress, problem.Invalid) || !errors.Is(mail.ErrTooLarge, problem.TooLarge) {
		t.Fatalf("ErrAddress = %#v", mail.ErrAddress)
	}
}

// TestTooLarge checks that a message over MaxSize is refused, by its built
// size.
func TestTooLarge(t *testing.T) {
	app, _ := newApp(t)
	cfg := testConfig()
	cfg.MaxSize = 4 << 10
	box := memory.New()
	m, err := mail.NewStore(with(t, app, cfg), box)
	if err != nil {
		t.Fatal(err)
	}

	// 2900 bytes in base64 fit 4 KiB, but not with the headers and parts.
	msg := welcome()
	msg.Attachments = []mail.Attachment{{Name: "a.bin", Data: make([]byte, 2900)}}
	if err := m.Send(t.Context(), msg); !errors.Is(err, mail.ErrTooLarge) || len(box.Sent()) != 0 {
		t.Fatalf("Send = %v", err)
	}
}

// TestFrom checks that a message's own From wins over Config.From, and that
// with neither Send refuses it.
func TestFrom(t *testing.T) {
	m, box, _ := newMailer(t)
	msg := welcome()
	msg.From = mail.Address{Name: "Billing", Addr: "billing@shop.example"}
	if err := m.Send(t.Context(), msg); err != nil || only(t, box).Envelope.From != "billing@shop.example" {
		t.Fatalf("Send = %v", err)
	}

	app, _ := newApp(t)
	cfg := testConfig()
	cfg.From = ""
	bare, err := mail.NewStore(with(t, app, cfg), memory.New())
	if err != nil {
		t.Fatal(err)
	}

	if err := bare.Send(t.Context(), welcome()); !errors.Is(err, mail.ErrMessage) {
		t.Fatalf("Send with no From = %v", err)
	}
}

// TestConfig checks the settings Open and NewStore refuse, all at once.
func TestConfig(t *testing.T) {
	app, _ := newApp(t)
	cfg := mail.Config{Driver: "memory", From: "not an address", URL: config.NewSecret("smtp://u:secret@h")}
	_, err := mail.Open(t.Context(), with(t, app, cfg))
	for _, field := range []string{"From", "Timeout", "DialTimeout", "MaxSize", "MaxRecipients"} {
		if err == nil || !strings.Contains(err.Error(), field) {
			t.Fatalf("Open = %v, want %s refused", err, field)
		}
	}

	if strings.Contains(err.Error(), "secret") {
		t.Fatal("the error shows the URL")
	}

	// A field of another type is refused, naming it.
	bad := apptest.New(t, nil, map[string]any{"MailFrom": 1})
	if _, err := mail.Open(t.Context(), bad); !errors.Is(err, config.ErrDeclaration) || !strings.Contains(err.Error(), "field MailFrom") {
		t.Fatalf("Open with an int MailFrom = %v", err)
	}

	// A From with a CR, through NewStore.
	cfg = testConfig()
	cfg.From = "Shop\r <a@b.example>"
	if _, err := mail.NewStore(with(t, app, cfg), memory.New()); err == nil {
		t.Fatal("NewStore took a bad From")
	}

	if _, err := mail.NewStore(with(t, app, testConfig()), nil); err == nil {
		t.Fatal("NewStore took a nil Store")
	}
}

// TestOpen checks Open on a registered driver, an unknown one and one that
// fails to open, and Close on each kind of mailer.
func TestOpen(t *testing.T) {
	app, _ := newApp(t)
	ctx := t.Context()
	m, err := mail.Open(ctx, with(t, app, testConfig()))
	if err != nil || m.Close() != nil {
		t.Fatalf("Open = %v", err)
	}

	cfg := testConfig()
	cfg.Driver = "nope"
	if _, err := mail.Open(ctx, with(t, app, cfg)); !errors.Is(err, mail.ErrNoDriver) || !strings.Contains(err.Error(), "nope") {
		t.Fatalf("Open(nope) = %v", err)
	}

	cfg.Driver = "mailtest-broken"
	if _, err := mail.Open(ctx, with(t, app, cfg)); err == nil || err.Error() != "mail: driver mailtest-broken: broken" {
		t.Fatalf("Open(broken) = %v", err)
	}

	if !slices.Contains(testkit.Imported("mail"), "memory") {
		t.Fatalf("Drivers = %v", testkit.Imported("mail"))
	}

	s, err := mail.NewStore(with(t, app, testConfig()), memory.New())
	if err != nil || s.Close() != nil {
		t.Fatalf("NewStore = %v", err)
	}

	defer func() {
		if recover() == nil {
			t.Fatal("a second memory driver registered")
		}
	}()

	mail.Register(broken{name: "memory"})
}

// broken is a driver that fails to open, or a store that fails each send.
type broken struct {
	name string
	err  error
}

// Name returns its name.
func (b broken) Name() string { return b.name }

// Open fails.
func (broken) Open(context.Context, mail.Config) (mail.Store, error) {
	return nil, errors.New("broken")
}

// Send returns its error.
func (b broken) Send(context.Context, mail.Envelope, []byte) error { return b.err }

// Close does nothing.
func (broken) Close() error { return nil }

// init registers the broken driver.
func init() { mail.Register(broken{name: "mailtest-broken"}) }

// TestFailures checks a failed send: the error comes back, the log line and
// the Failed event name the stage, the code and the kind, and nobody.
func TestFailures(t *testing.T) {
	for _, c := range []struct {
		err   error
		stage string
		code  int
		kind  string
	}{
		{&mail.ReplyError{Stage: "rcpt", Code: 550, Rcpt: 0}, "rcpt", 550, "error"},
		{&mail.ReplyError{Stage: "connect", Rcpt: -1, Err: context.DeadlineExceeded}, "connect", 0, "timeout"},
		{errors.New("disk full"), "send", 0, "error"},
	} {
		app, out := newApp(t)
		var got testkit.Got[mail.Failed]
		testkit.Events(t, got.Listener())
		m, err := mail.NewStore(with(t, app, testConfig()), broken{err: c.err})
		if err != nil {
			t.Fatal(err)
		}

		if err := m.Send(t.Context(), welcome()); err != c.err {
			t.Fatalf("Send = %v, want %v", err, c.err)
		}

		time.Sleep(100 * time.Millisecond)
		fs := got.List()
		if len(fs) != 1 || fs[0].Stage != c.stage || fs[0].Code != c.code || fs[0].Kind != c.kind || fs[0].Driver != "memory" {
			t.Fatalf("Failed = %+v", fs)
		}

		has(t, out.String(), "level=WARN", `msg="mail failed"`, "stage="+c.stage, "kind="+c.kind)
		if strings.Contains(out.String(), "ada@") {
			t.Fatalf("the log names the recipient: %s", out)
		}
	}
}

// TestReplyError checks the text and the errors a ReplyError wraps.
func TestReplyError(t *testing.T) {
	refused := &mail.ReplyError{Stage: "rcpt", Code: 550, Rcpt: 2}
	if refused.Error() != "mail: rcpt: the server answered 550 to recipient 2" || !errors.Is(refused, mail.ErrRejected) {
		t.Fatalf("refused = %v", refused)
	}

	busy := &mail.ReplyError{Stage: "data", Code: 451, Rcpt: -1}
	if busy.Error() != "mail: data: the server answered 451" || errors.Is(busy, mail.ErrRejected) {
		t.Fatalf("busy = %v", busy)
	}

	down := &mail.ReplyError{Stage: "connect", Rcpt: -1, Err: io.EOF}
	if down.Error() != "mail: connect: EOF" || !errors.Is(down, io.EOF) || errors.Is(down, mail.ErrRejected) {
		t.Fatalf("down = %v", down)
	}
}

// TestEvents checks Sending before a send, with the domains and no address,
// a listener's error that stops it, and Sent after.
func TestEvents(t *testing.T) {
	m, box, _ := newMailer(t)
	stop := errors.New("staging sends to shop.example only")
	var seen []mail.Sending
	var sent testkit.Got[mail.Sent]
	testkit.Events(t,
		event.Before(func(_ context.Context, e mail.Sending) error {
			seen = append(seen, e)
			if slices.ContainsFunc(e.Domains, func(d string) bool { return d != "shop.example" }) {
				return stop
			}

			return nil
		}),
		sent.Listener(),
	)

	// A message to outside is stopped.
	msg := welcome()
	msg.Cc = []mail.Address{{Addr: "Boss@Shop.Example"}}
	if err := m.Send(t.Context(), msg); err != stop || len(box.Sent()) != 0 {
		t.Fatalf("Send = %v", err)
	}

	if len(seen) != 1 || !slices.Equal(seen[0].Domains, []string{"example.com", "shop.example"}) || seen[0].Recipients != 2 || seen[0].Bytes == 0 {
		t.Fatalf("Sending = %+v", seen)
	}

	// One inside goes.
	msg.To = nil
	if err := m.Send(t.Context(), msg); err != nil {
		t.Fatal(err)
	}

	time.Sleep(100 * time.Millisecond)
	if s := sent.List(); len(s) != 1 || s[0].Recipients != 1 || s[0].Driver != "memory" || s[0].Bytes == 0 {
		t.Fatalf("Sent = %+v", s)
	}
}

// TestSpan checks the mail span: its driver, the server's host and the
// reply code of a refused send.
func TestSpan(t *testing.T) {
	tr, spans := testkit.Tracer(t)
	app, _ := newApp(t)
	cfg := testConfig()
	cfg.URL = config.NewSecret("smtps://user:secret@smtp.shop.example:465")
	refused := &mail.ReplyError{Stage: "rcpt", Code: 550, Rcpt: 0}
	m, err := mail.NewStore(with(t, app, cfg), broken{err: refused})
	if err != nil {
		t.Fatal(err)
	}

	sink := span.SinkOf(tr)
	ctx, rec := sink.Start(t.Context(), span.Command, "", "")
	rec.Name = "cmd"
	m.Send(ctx, welcome())
	sink.Finish(rec, 0, span.OK)

	sd := testkit.Find(t, spans.Wait(t, tr), "mail send")
	if testkit.Attr(sd, "velocity.mail.driver").String() != "memory" || testkit.Attr(sd, "server.address").String() != "smtp.shop.example" || testkit.Attr(sd, "velocity.mail.reply_code").Int64() != 550 || !sd.Failed {
		t.Fatalf("span = %+v", sd)
	}
}

// TestViews checks views: the two kinds, a partial layout, escaping in
// HTML only, a view of one kind, and the errors.
func TestViews(t *testing.T) {
	fsys := fstest.MapFS{
		"welcome.txt":         {Data: []byte(`Hi {{.Name}}, welcome.{{template "_sig.txt" .}}`)},
		"welcome.html":        {Data: []byte(`{{template "_layout.html" .}}{{define "content"}}<p>Hi {{.Name}}</p>{{end}}`)},
		"_layout.html":        {Data: []byte(`<html>{{block "content" .}}{{end}}</html>`)},
		"_sig.txt":            {Data: []byte("\n-- Shop")},
		"billing/receipt.txt": {Data: []byte(`Total {{.Total}}`)},
		"notes.md":            {Data: []byte("ignored")},
	}

	v, err := mail.ParseViews(fsys)
	if err != nil {
		t.Fatal(err)
	}

	b, err := v.Render("welcome", map[string]any{"Name": "<Ada>"})
	if err != nil || b.Text != "Hi <Ada>, welcome.\n-- Shop" || b.HTML != "<html><p>Hi &lt;Ada&gt;</p></html>" {
		t.Fatalf("welcome = %+v, %v", b, err)
	}

	if b, err := v.Render("billing/receipt", map[string]any{"Total": 10}); err != nil || b.Text != "Total 10" || b.HTML != "" {
		t.Fatalf("receipt = %+v, %v", b, err)
	}

	// A missing view, a missing key in each kind, and files that do not
	// parse or read.
	if _, err := v.Render("nope", nil); err == nil || err.Error() != "mail: no view nope" {
		t.Fatalf("Render(nope) = %v", err)
	}

	if _, err := v.Render("billing/receipt", map[string]any{}); err == nil {
		t.Fatal("a missing key ran")
	}

	html := fstest.MapFS{"a.html": {Data: []byte(`{{.X}}`)}}
	if v, err := mail.ParseViews(html); err != nil || testkit.ErrOf(v.Render("a", map[string]any{})) == nil {
		t.Fatalf("html missing key: %v", err)
	}

	for _, bad := range []fstest.MapFS{
		{"a.txt": {Data: []byte(`{{`)}},
		{"a.html": {Data: []byte(`{{`)}},
	} {
		if _, err := mail.ParseViews(bad); err == nil {
			t.Errorf("ParseViews(%v) took bad files", bad)
		}
	}

	if _, err := mail.ParseViews(unreadable{fstest.MapFS{"a.txt": {Data: []byte("x")}}}); err == nil {
		t.Fatal("ParseViews took a file that does not read")
	}

	if _, err := mail.ParseViews(errFS{}); err == nil || !strings.HasPrefix(err.Error(), "mail: views:") {
		t.Fatalf("ParseViews(errFS) = %v", err)
	}
}

// errFS is a file system that cannot be read.
type errFS struct{}

// Open fails.
func (errFS) Open(string) (fs.File, error) { return nil, errors.New("unreadable") }

// unreadable lists its files, but none reads.
type unreadable struct{ fstest.MapFS }

// ReadFile fails.
func (unreadable) ReadFile(string) ([]byte, error) { return nil, errors.New("unreadable") }

// TestConcurrent sends from many goroutines through one mailer.
func TestConcurrent(t *testing.T) {
	m, box, _ := newMailer(t)
	var wg sync.WaitGroup
	for range 20 {
		wg.Go(func() {
			if err := m.Send(t.Context(), welcome()); err != nil {
				t.Error(err)
			}
		})
	}

	wg.Wait()
	if len(box.Sent()) != 20 {
		t.Fatalf("%d sent", len(box.Sent()))
	}
}

// BenchmarkSend builds and checks a text and HTML message with one 1 MiB
// file, and keeps it in a memory box, which parses it back.
func BenchmarkSend(b *testing.B) {
	m, box, _ := newMailer(b)
	msg := welcome()
	msg.HTML = strings.Repeat("<p>Hello, welcome to the shop.</p>\n", 100)
	msg.Attachments = []mail.Attachment{{Name: "a.pdf", Type: "application/pdf", Data: bytes.Repeat([]byte{0x5a, 1, 0xff}, 1<<20/3)}}
	for b.Loop() {
		if err := m.Send(b.Context(), msg); err != nil {
			b.Fatal(err)
		}

		box.Reset()
	}
}

// BenchmarkSendSmall builds and keeps a text and HTML welcome.
func BenchmarkSendSmall(b *testing.B) {
	m, box, _ := newMailer(b)
	msg := welcome()
	msg.HTML = "<p>Hi Ada, welcome.</p>"
	for b.Loop() {
		if err := m.Send(b.Context(), msg); err != nil {
			b.Fatal(err)
		}

		box.Reset()
	}
}

// TestRecipientsDeduped checks that an address given twice counts and is
// sent once, so 100 distinct recipients pass with repeats among them.
func TestRecipientsDeduped(t *testing.T) {
	m, box, _ := newMailer(t)
	msg := welcome()
	var many []mail.Address
	for i := range 100 {
		many = append(many, mail.Address{Addr: fmt.Sprintf("u%d@example.com", i)})
	}

	msg.To = many
	msg.Cc = many[:10]
	msg.Bcc = []mail.Address{{Addr: "u1@EXAMPLE.com"}}
	if err := m.Send(t.Context(), msg); err != nil {
		t.Fatal(err)
	}

	if got := box.Sent()[0].Envelope.To; len(got) != 100 {
		t.Fatalf("envelope has %d recipients", len(got))
	}
}

// TestTooLargeBeforeBuild checks that attachments whose base64 alone is
// over MaxSize are refused before the message is built.
func TestTooLargeBeforeBuild(t *testing.T) {
	app, _ := newApp(t)
	cfg := testConfig()
	cfg.MaxSize = 4 << 10
	m, err := mail.NewStore(with(t, app, cfg), memory.New())
	if err != nil {
		t.Fatal(err)
	}

	msg := welcome()
	msg.Attachments = []mail.Attachment{{Name: "a.bin", Data: make([]byte, 4<<10)}}
	allocs := testing.AllocsPerRun(5, func() {
		if err := m.Send(t.Context(), msg); !errors.Is(err, mail.ErrTooLarge) {
			t.Fatalf("Send = %v", err)
		}
	})

	if allocs > 20 {
		t.Errorf("Send allocated %.0f times before refusing", allocs)
	}
}
