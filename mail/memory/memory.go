// Package memory is the mail driver for tests: a Box keeps every message
// sent through it, for the test to read back.
//
//	box := memory.New()
//	m, err := mail.NewStore(app, box)
//	// ... run the code under test ...
//	sent := box.Sent()
//	if len(sent) != 1 || sent[0].Envelope.To[0] != "ada@example.com" || !strings.Contains(sent[0].Text, "Welcome") {
//		t.Fatalf("sent = %+v", sent)
//	}
//
// Sent parses the bytes the mail package built, as a server gets them, so
// a test checks the mail, not the struct the app passed. Importing the
// package also registers the driver memory, which opens a new Box.
package memory

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"mime/quotedprintable"
	netmail "net/mail"
	"net/textproto"
	"strings"
	"sync"

	"go.vel.build/velocity/mail"
)

// init registers the driver.
func init() { mail.Register(driver{}) }

// driver opens a new Box.
type driver struct{}

// Name returns memory.
func (driver) Name() string { return "memory" }

// Open returns a new Box.
func (driver) Open(context.Context, mail.Config) (mail.Store, error) { return New(), nil }

// Box keeps every message sent through it. Many goroutines can use one.
type Box struct {
	// mu guards sent.
	mu sync.Mutex
	// sent is the messages, oldest first.
	sent []Sent
}

// Sent is one message as the server would get it.
type Sent struct {
	// Envelope is the sender and every recipient, Bcc included.
	Envelope mail.Envelope
	// Data is the message as built.
	Data []byte
	// Header is its header fields, as written.
	Header netmail.Header
	// Subject is the subject, decoded.
	Subject string
	// Text and HTML are the bodies, decoded, with LF line ends.
	Text, HTML string
	// Attachments are the files, decoded, with their names and types.
	Attachments []mail.Attachment
}

// New returns an empty Box.
func New() *Box { return &Box{} }

// Send parses data and keeps it. It fails on bytes that are not a message
// it can read.
func (b *Box) Send(_ context.Context, env mail.Envelope, data []byte) error {
	s, err := parse(data)
	if err != nil {
		return fmt.Errorf("mail/memory: %w", err)
	}

	s.Envelope = mail.Envelope{From: env.From, To: append([]string(nil), env.To...)}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.sent = append(b.sent, s)

	return nil
}

// Sent returns the messages sent so far, oldest first.
func (b *Box) Sent() []Sent {
	b.mu.Lock()
	defer b.mu.Unlock()

	return append([]Sent(nil), b.sent...)
}

// Reset drops the messages kept.
func (b *Box) Reset() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.sent = nil
}

// Close does nothing; the messages stay.
func (b *Box) Close() error { return nil }

// parse reads data into a Sent: its header, subject and every part.
func parse(data []byte) (Sent, error) {
	m, err := netmail.ReadMessage(bytes.NewReader(data))
	if err != nil {
		return Sent{}, err
	}

	s := Sent{Data: append([]byte(nil), data...), Header: m.Header}
	if s.Subject, err = new(mime.WordDecoder).DecodeHeader(m.Header.Get("Subject")); err != nil {
		return Sent{}, err
	}

	return s, s.part(textproto.MIMEHeader(m.Header), m.Body)
}

// part reads one entity with header h and body r into s, and the parts
// inside a multipart one.
func (s *Sent) part(h textproto.MIMEHeader, r io.Reader) error {
	// A multipart entity: read each part.
	typ, params, err := mime.ParseMediaType(h.Get("Content-Type"))
	if err != nil {
		return err
	}

	if strings.HasPrefix(typ, "multipart/") {
		mr := multipart.NewReader(r, params["boundary"])
		for {
			p, err := mr.NextRawPart()
			if errors.Is(err, io.EOF) {
				return nil
			}

			if err != nil {
				return err
			}

			if err := s.part(p.Header, p); err != nil {
				return err
			}
		}
	}

	// A leaf: decode it.
	switch h.Get("Content-Transfer-Encoding") {
	case "quoted-printable":
		r = quotedprintable.NewReader(r)
	case "base64":
		r = base64.NewDecoder(base64.StdEncoding, r)
	}

	body, err := io.ReadAll(r)
	if err != nil {
		return err
	}

	// Keep it as an attachment, or as a body.
	if _, dp, err := mime.ParseMediaType(h.Get("Content-Disposition")); err == nil {
		s.Attachments = append(s.Attachments, mail.Attachment{Name: dp["filename"], Type: typ, Data: body})
		return nil
	}

	text := strings.ReplaceAll(string(body), "\r\n", "\n")
	if typ == "text/html" {
		s.HTML = text
	} else {
		s.Text = text
	}

	return nil
}
