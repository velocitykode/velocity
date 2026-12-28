// Package mailtest is the suite every mail driver passes. Only the drivers'
// tests import it.
package mailtest

import (
	"bytes"
	"fmt"
	"io"
	netmail "net/mail"
	"slices"
	"strconv"
	"sync"
	"testing"

	"go.vel.build/velocity/internal/apptest"
	"go.vel.build/velocity/log"
	"go.vel.build/velocity/mail"
)

// Harness is one store for the suite, and what it sent.
type Harness struct {
	// Store is a new store; the suite closes it.
	Store mail.Store
	// Sent returns each message the store took so far, in order.
	Sent func(t *testing.T) []Got
}

// Got is one message a store took.
type Got struct {
	// Envelope is its envelope, or nil when the store does not keep it.
	Envelope *mail.Envelope
	// Data is the message, with CRLF or LF line ends.
	Data []byte
}

// Run runs the suite on stores open makes, each test on a new one.
func Run(t *testing.T, open func(t *testing.T) Harness) {
	for name, test := range map[string]func(t testing.TB, m *mail.Mailer, sent func() []Got){
		"Send":       testSend,
		"Concurrent": testConcurrent,
		"Large":      testLarge,
	} {
		t.Run(name, func(t *testing.T) {
			h := open(t)
			t.Cleanup(func() { h.Store.Close() })
			test(t, mailer(t, h.Store), func() []Got { return h.Sent(t) })
		})
	}
}

// newLog makes the suite's logger; the suite's own tests replace it.
var newLog = log.NewWriter

// mailer returns a mailer over s that logs nowhere.
func mailer(t testing.TB, s mail.Store) *mail.Mailer {
	t.Helper()
	l, err := newLog(log.DefaultConfig(), io.Discard)
	if err != nil {
		t.Fatal(err)
	}

	app := apptest.New(t, l, map[string]any{"MailDriver": "suite", "MailFrom": "Shop <hello@shop.example>"})
	m, err := mail.NewStore(app, s)
	if err != nil {
		t.Fatal(err)
	}

	return m
}

// receipt returns a message to two recipients and a Bcc, with a file.
func receipt(n int, file []byte) mail.Message {
	return mail.Message{
		To:          []mail.Address{{Name: "Ada", Addr: "ada@example.com"}},
		Cc:          []mail.Address{{Addr: "grace@example.org"}},
		Bcc:         []mail.Address{{Addr: "audit@shop.example"}},
		Subject:     "Receipt " + strconv.Itoa(n),
		Text:        "Thanks.\n",
		HTML:        "<p>Thanks.</p>",
		Attachments: []mail.Attachment{{Name: "receipt.pdf", Type: "application/pdf", Data: file}},
	}
}

// read parses g's message, failing t when it does not parse.
func read(t testing.TB, g Got) *netmail.Message {
	t.Helper()
	m, err := netmail.ReadMessage(bytes.NewReader(g.Data))
	if err != nil {
		t.Fatalf("the message does not parse: %v", err)
	}

	return m
}

// testSend checks that one message arrives whole: its subject, its file,
// its envelope, and no Bcc in its bytes.
func testSend(t testing.TB, m *mail.Mailer, sent func() []Got) {
	if err := m.Send(t.Context(), receipt(1, []byte("%PDF-1.7"))); err != nil {
		t.Fatal(err)
	}

	got := sent()
	if len(got) != 1 {
		t.Fatalf("%d messages, want 1", len(got))
	}

	msg := read(t, got[0])
	if msg.Header.Get("Subject") != "Receipt 1" || !bytes.Contains(got[0].Data, []byte(`filename=receipt.pdf`)) {
		t.Fatalf("message = %s", got[0].Data)
	}

	if bytes.Contains(got[0].Data, []byte("audit@")) {
		t.Fatal("the Bcc address is in the message")
	}

	want := []string{"ada@example.com", "grace@example.org", "audit@shop.example"}
	if e := got[0].Envelope; e != nil && (e.From != "hello@shop.example" || !slices.Equal(e.To, want)) {
		t.Fatalf("envelope = %+v", e)
	}
}

// testConcurrent checks that sends from many goroutines each arrive once.
func testConcurrent(t testing.TB, m *mail.Mailer, sent func() []Got) {
	var wg sync.WaitGroup
	for i := range 10 {
		wg.Go(func() {
			if err := m.Send(t.Context(), receipt(i, nil)); err != nil {
				t.Error(err)
			}
		})
	}

	wg.Wait()
	var subjects []string
	for _, g := range sent() {
		subjects = append(subjects, read(t, g).Header.Get("Subject"))
	}

	slices.Sort(subjects)
	want := make([]string, 10)
	for i := range want {
		want[i] = "Receipt " + strconv.Itoa(i)
	}

	slices.Sort(want)
	if !slices.Equal(subjects, want) {
		t.Fatalf("subjects = %v", subjects)
	}
}

// testLarge checks that a message with a 2 MiB file arrives whole.
func testLarge(t testing.TB, m *mail.Mailer, sent func() []Got) {
	file := bytes.Repeat([]byte{0, 0xff, 0x10}, 2<<20/3)
	if err := m.Send(t.Context(), receipt(2, file)); err != nil {
		t.Fatal(err)
	}

	got := sent()
	if len(got) != 1 || len(got[0].Data) < len(file)*4/3 {
		t.Fatalf("%s", fmt.Sprint(len(got), " messages"))
	}

	read(t, got[0])
}
