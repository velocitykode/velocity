// Package mail sends an app's mail, such as a sign-up welcome or a password
// reset link, through the driver the app's MailDriver names.
//
// Open reads its settings from the app's config struct, as velocity.New
// reads the core services': a field named Mail plus a Config field's name
// sets that setting, such as MailDriver, MailURL or MailFrom, and a setting
// without a field keeps its default:
//
//	import _ "go.vel.build/velocity/mail/smtp"
//
//	type Config struct {
//		MailDriver string        `env:"MAIL_DRIVER" default:"smtp"`
//		MailURL    config.Secret `env:"MAIL_URL"`
//		MailFrom   string        `env:"MAIL_FROM" default:"Shop <hello@shop.example>"`
//	}
//
//	m, err := mail.Open(ctx, app)
//	err = m.Send(ctx, mail.Message{
//		To:      []mail.Address{{Name: u.Name, Addr: u.Email}},
//		Subject: "Welcome",
//		Text:    body.Text,
//		HTML:    body.HTML,
//	})
//
// Send checks the message, builds it once and hands the bytes to the
// driver. It refuses CR, LF and NUL in every header field, an address
// net/mail does not parse back to itself, a domain literal, a non-ASCII
// address and a message over MaxSize. Bcc goes into the envelope only,
// never into a header. Text and HTML go as multipart/alternative, inside
// multipart/mixed with attachments, in quoted-printable and base64.
//
// Three drivers come with the package. mail/smtp speaks SMTP with TLS
// required, mail/log writes each message to a file in Dir, and mail/memory
// keeps them for a test to read back. Another plugs in through Register.
//
// Send in a request goes through the queue: the request pushes a job, and
// the job's handler sends. A job runs at least once, so a send that timed
// out after the server took the mail can send it twice; a fixed Message.ID
// lets the reader's client see the two as one mail.
//
// No error, event or log line holds an address, a name or a subject.
package mail

import (
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	netmail "net/mail"
	"net/url"
	"os"
	"strconv"
	"time"

	velocity "go.vel.build/velocity"
	"go.vel.build/velocity/config"
	"go.vel.build/velocity/internal/appconfig"
	"go.vel.build/velocity/internal/probe"
	"go.vel.build/velocity/internal/registry"
	"go.vel.build/velocity/problem"
)

// Config is the mail settings, which Open and NewStore read from the app's
// Mail fields.
type Config struct {
	// Driver names the driver Open picks: smtp, log or memory.
	Driver string
	// URL is the smtp driver's server, such as
	// smtps://user:password@smtp.example.com:465. It prints as [secret].
	URL config.Secret
	// From is the sender a Message without From gets, such as
	// "Shop <hello@shop.example>".
	From string
	// Dir is the folder the log driver writes each message to.
	Dir string
	// Timeout bounds one whole Send: connect, TLS, auth and data.
	Timeout time.Duration
	// DialTimeout bounds opening the connection.
	DialTimeout time.Duration
	// MaxSize is the largest built message Send accepts, in bytes.
	MaxSize int64
	// MaxRecipients is the most To, Cc and Bcc addresses one Message has.
	MaxRecipients int
	// Hello is the name the smtp driver gives in EHLO; empty uses the
	// host's name.
	Hello string
	// CAFile is a PEM file of the certificates the smtp driver trusts in
	// place of the system roots, for a server on a private CA; empty uses
	// the system roots.
	CAFile string
}

// Roots returns the certificates in CAFile, or nil for the system roots
// when CAFile is empty. It fails with a setting error on CAFile when the
// file cannot be read or holds no PEM certificate. Open checks it, and a
// driver that speaks TLS calls it for its roots.
func (c Config) Roots() (*x509.CertPool, error) {
	if c.CAFile == "" {
		return nil, nil
	}

	b, err := os.ReadFile(c.CAFile)
	if err != nil {
		return nil, config.Invalid("mail", "CAFile", c.CAFile, "cannot be read: "+err.Error())
	}

	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(b) {
		return nil, config.Invalid("mail", "CAFile", c.CAFile, "holds no PEM certificate")
	}

	return pool, nil
}

// DefaultConfig returns a 30s send, a 10s dial, a 10 MiB message, 100
// recipients and the log driver's folder storage/mail. It names no driver.
func DefaultConfig() Config {
	return Config{Dir: "storage/mail", Timeout: 30 * time.Second, DialTimeout: 10 * time.Second, MaxSize: 10 << 20, MaxRecipients: 100}
}

// Address is one mailbox: a display name and an addr-spec.
type Address struct {
	// Name is the display name, any UTF-8; empty for none.
	Name string
	// Addr is the ASCII addr-spec, such as ada@example.com.
	Addr string
}

// Message is one mail. Send checks it; nothing is checked before.
type Message struct {
	// From is the sender; the zero Address uses Config.From.
	From Address
	// ReplyTo is where replies go, when not to From.
	ReplyTo []Address
	// To and Cc are the recipients the headers show.
	To, Cc []Address
	// Bcc are recipients no header shows.
	Bcc []Address
	// Subject is the subject line, any UTF-8.
	Subject string
	// Text is the text/plain body, and HTML the text/html body; one or
	// both.
	Text, HTML string
	// Attachments are the files sent with it.
	Attachments []Attachment
	// Headers are extra header fields, such as List-Unsubscribe; Send
	// refuses one it writes itself.
	Headers map[string]string
	// ID is the Message-ID without the angle brackets, such as
	// welcome-42@shop.example; empty makes a random one.
	ID string
}

// Attachment is a file sent with the mail.
type Attachment struct {
	// Name is the file name the reader sees.
	Name string
	// Type is the media type; empty detects it from the first 512 bytes.
	Type string
	// Data is the file.
	Data []byte
}

// Envelope is what the SMTP envelope carries: the sender and every
// recipient, Bcc included.
type Envelope struct {
	// From is the sender's addr-spec.
	From string
	// To are the recipients' addr-specs: To, then Cc, then Bcc.
	To []string
}

// Store sends one built message: data is the whole message, with CRLF
// line ends. Many goroutines can call it at once.
type Store interface {
	// Send hands data to the server, or wherever the driver keeps it.
	Send(ctx context.Context, env Envelope, data []byte) error
	// Close frees what the store holds.
	Close() error
}

// Filer is a Store that keeps each message as a file, such as the log
// driver's. Send's log line then holds the file's path.
type Filer interface {
	// File returns the path the message in data is written to.
	File(data []byte) string
}

// Driver opens a store for Open, such as the smtp driver.
type Driver interface {
	// Name returns the name Config.Driver picks it by, such as smtp.
	Name() string
	// Open returns the store for cfg. ctx bounds any work it does to open.
	Open(ctx context.Context, cfg Config) (Store, error)
}

// The errors Send returns before anything is sent. None names the value.
var (
	// ErrAddress is the error for an address that does not parse, holds
	// CR, LF or NUL, is a domain literal or is not ASCII.
	ErrAddress = problem.New(problem.Invalid, "mail: bad address")
	// ErrHeader is the error for CR, LF or NUL in a header field, or an
	// extra header Send writes itself.
	ErrHeader = problem.New(problem.Invalid, "mail: bad header")
	// ErrMessage is the error for a message with no recipient, no body,
	// a body that is not UTF-8 or too many recipients.
	ErrMessage = problem.New(problem.Invalid, "mail: bad message")
	// ErrTooLarge is the error for a message over MaxSize, or over the size
	// the server takes.
	ErrTooLarge = problem.New(problem.TooLarge, "mail: message too large")
	// ErrRejected is wrapped by a ReplyError for every 5xx reply, such as
	// an unknown recipient or a wrong password: trying again gets the same
	// answer. A job returns queue.Stop(err) for it, and queue retry runs the
	// job again once the cause is fixed.
	ErrRejected = errors.New("mail: rejected")
	// ErrNoDriver means no driver is registered under Config.Driver.
	ErrNoDriver = errors.New("mail: no driver")
)

// ReplyError is how a send failed: at Stage, with the server's reply Code,
// or with Err and Code 0 when there was no reply. Error never holds the
// reply's text, which can echo an address back.
type ReplyError struct {
	// Stage is connect, tls, auth, mail, rcpt or data.
	Stage string
	// Code is the SMTP reply code, such as 550; 0 when there was none.
	Code int
	// Rcpt is the refused recipient's index in Envelope.To; -1 when the
	// failure is not a recipient's.
	Rcpt int
	// Err is the cause when there was no reply, such as a refused dial.
	Err error
}

// Error says the stage and the code or the cause.
func (e *ReplyError) Error() string {
	s := "mail: " + e.Stage
	if e.Code != 0 {
		s += ": the server answered " + strconv.Itoa(e.Code)
	}

	if e.Rcpt >= 0 {
		s += " to recipient " + strconv.Itoa(e.Rcpt)
	}

	if e.Err != nil {
		s += ": " + e.Err.Error()
	}

	return s
}

// Unwrap returns ErrRejected for a 5xx reply, and Err.
func (e *ReplyError) Unwrap() []error {
	var errs []error
	if e.Code >= 500 {
		errs = append(errs, ErrRejected)
	}

	if e.Err != nil {
		errs = append(errs, e.Err)
	}

	return errs
}

// drivers is the drivers Register keeps.
var drivers = registry.New[Driver]("mail", "log", "memory", "smtp")

// Register makes d available to Open under its name; a driver package calls
// it in init. It panics when another driver has the name.
func Register(d Driver) { drivers.Add(d.Name(), d) }

// Mailer sends messages through one Store. Many goroutines can use one.
type Mailer struct {
	// app logs each send.
	app *velocity.App
	// store sends the bytes, and driver names it.
	store  Store
	driver string
	// host is the server's host for the span, or "".
	host string
	// from is Config.From, parsed.
	from Address
	// cfg is the settings.
	cfg Config
	// closer is the store Open opened, for Close.
	closer io.Closer
}

// Open returns the mailer the app's MailDriver names, with the settings of
// the app's Mail fields, logging through app. It makes no connection: the
// smtp driver connects on each Send. It fails when a setting has a value
// it cannot use, naming the app field and its key, there is no such
// driver, or the store will not open.
func Open(ctx context.Context, app *velocity.App) (*Mailer, error) {
	// Read and check the settings, then find the driver and open its store.
	cfg, from, err := settings(app)
	if err != nil {
		return nil, err
	}

	d, err := drivers.Find(cfg.Driver, ErrNoDriver)
	if err != nil {
		return nil, err
	}

	s, err := d.Open(ctx, cfg)
	if err != nil {
		return nil, drivers.OpenError(cfg.Driver, err)
	}

	m := newMailer(app, cfg, from, s)
	m.closer = s

	return m, nil
}

// NewStore returns a mailer over a Store the app provides, such as a
// memory box in a test, with the settings of the app's Mail fields. The
// app closes s; Close leaves it open.
func NewStore(app *velocity.App, s Store) (*Mailer, error) {
	cfg, from, err := settings(app)
	if err != nil {
		return nil, err
	}

	if s == nil {
		return nil, errors.New("mail: Store is nil")
	}

	return newMailer(app, cfg, from, s), nil
}

// newMailer returns the mailer over s, naming the server's host for spans.
func newMailer(app *velocity.App, cfg Config, from Address, s Store) *Mailer {
	m := &Mailer{app: app, store: s, driver: cfg.Driver, from: from, cfg: cfg}
	if u, err := url.Parse(cfg.URL.Reveal()); err == nil {
		m.host = u.Hostname()
	}

	return m
}

// settings returns the settings of the app's Mail fields, checked, and
// From parsed.
func settings(app *velocity.App) (Config, Address, error) {
	cfg := DefaultConfig()
	if err := appconfig.Read(app, "Mail", &cfg); err != nil {
		return Config{}, Address{}, err
	}

	from, err := check(cfg)

	return cfg, from, appconfig.Err(app, err)
}

// check refuses settings Send cannot work with, and returns From parsed.
func check(cfg Config) (Address, error) {
	var errs []error
	var from Address
	if cfg.From != "" {
		a, err := netmail.ParseAddress(cfg.From)
		if err == nil {
			from = Address{Name: a.Name, Addr: a.Address}
			err = checkAddress(from)
		}

		if err != nil {
			errs = append(errs, config.Invalid("mail", "From", cfg.From, "is not one address"))
		}
	}

	if cfg.Timeout <= 0 {
		errs = append(errs, config.Invalid("mail", "Timeout", cfg.Timeout, "must be above zero"))
	}

	if cfg.DialTimeout <= 0 {
		errs = append(errs, config.Invalid("mail", "DialTimeout", cfg.DialTimeout, "must be above zero"))
	}

	if cfg.MaxSize <= 0 {
		errs = append(errs, config.Invalid("mail", "MaxSize", cfg.MaxSize, "must be above zero"))
	}

	if cfg.MaxRecipients <= 0 {
		errs = append(errs, config.Invalid("mail", "MaxRecipients", cfg.MaxRecipients, "must be above zero"))
	}

	if _, err := cfg.Roots(); err != nil {
		errs = append(errs, err)
	}

	return from, errors.Join(errs...)
}

// Close closes the store Open opened. A Store given to NewStore stays open.
func (m *Mailer) Close() error {
	if m.closer == nil {
		return nil
	}

	return m.closer.Close()
}

// Send checks msg, builds it and hands it to the store within Timeout. A
// failure after the checks is a *ReplyError from the smtp driver, or the
// store's error.
func (m *Mailer) Send(ctx context.Context, msg Message) error {
	// Check and build the message.
	if msg.From == (Address{}) {
		msg.From = m.from
	}

	env, err := envelope(msg, m.cfg.MaxRecipients)
	if err != nil {
		return err
	}

	// Refuse what cannot fit before building it: the bodies and the
	// attachments in base64 already pass MaxSize.
	if n := estimate(msg); n > m.cfg.MaxSize {
		return fmt.Errorf("%w: at least %d bytes, over MaxSize %d", ErrTooLarge, n, m.cfg.MaxSize)
	}

	data := build(msg, time.Now())
	if int64(len(data)) > m.cfg.MaxSize {
		return fmt.Errorf("%w: %d bytes, over MaxSize %d", ErrTooLarge, len(data), m.cfg.MaxSize)
	}

	// Let the Sending listeners stop it.
	if sending.On() {
		if err := sending.Check(ctx, Sending{Domains: domains(env.To), Recipients: len(env.To), Bytes: len(data)}); err != nil {
			return err
		}
	}

	// Send it within Timeout, in a mail span.
	ctx, cancel := context.WithTimeout(ctx, m.cfg.Timeout)
	defer cancel()

	start := time.Now()
	op := probe.Start(ctx, probe.Mail, m.driver, m.host, nil)
	err = m.store.Send(op.Inside(ctx), env, data)
	took := time.Since(start)
	stage, code := "send", 0
	if re, ok := errors.AsType[*ReplyError](err); ok {
		stage, code = re.Stage, re.Code
	}

	op.End(code, err)

	// Log it and tell the listeners.
	m.ended(ctx, env, data, stage, code, took, err)

	return err
}

// ended logs how a send ended and emits Sent or Failed.
func (m *Mailer) ended(ctx context.Context, env Envelope, data []byte, stage string, code int, took time.Duration, err error) {
	ctx = context.WithoutCancel(ctx)
	if err != nil {
		kind := probe.ErrorKind(err)
		m.app.Log.Warn(ctx, "mail failed", "driver", m.driver, "stage", stage, "code", code, "kind", kind, "duration", took, "error", err.Error())
		if failed.On() {
			failed.Emit(ctx, Failed{Driver: m.driver, Stage: stage, Code: code, Kind: kind, Duration: took})
		}

		return
	}

	args := []any{"driver", m.driver, "recipients", len(env.To), "bytes", len(data), "duration", took}
	if f, ok := m.store.(Filer); ok {
		args = append(args, "path", f.File(data))
	}

	m.app.Log.Info(ctx, "mail sent", args...)
	if sent.On() {
		sent.Emit(ctx, Sent{Driver: m.driver, Recipients: len(env.To), Bytes: len(data), Duration: took})
	}
}

// estimate returns the fewest bytes msg can build to: its bodies, and its
// attachments as base64.
func estimate(msg Message) int64 {
	n := int64(len(msg.Text) + len(msg.HTML))
	for _, a := range msg.Attachments {
		n += int64(len(a.Data)+2) / 3 * 4
	}

	return n
}
