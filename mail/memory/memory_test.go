package memory

import (
	"slices"
	"testing"

	"go.vel.build/velocity/internal/mailtest"
	"go.vel.build/velocity/internal/testkit"
	"go.vel.build/velocity/mail"
)

// TestConformance runs the driver suite on a box, and on the store the
// driver opens.
func TestConformance(t *testing.T) {
	sent := func(b *Box) func(t *testing.T) []mailtest.Got {
		return func(t *testing.T) []mailtest.Got {
			var got []mailtest.Got
			for _, s := range b.Sent() {
				got = append(got, mailtest.Got{Envelope: &s.Envelope, Data: s.Data})
			}

			return got
		}
	}

	mailtest.Run(t, func(t *testing.T) mailtest.Harness {
		b := New()
		return mailtest.Harness{Store: b, Sent: sent(b)}
	})

	mailtest.Run(t, func(t *testing.T) mailtest.Harness {
		s, err := driver{}.Open(t.Context(), mail.DefaultConfig())
		if err != nil {
			t.Fatal(err)
		}

		return mailtest.Harness{Store: s, Sent: sent(s.(*Box))}
	})
}

// TestBox checks Reset and Close, and that the box is registered.
func TestBox(t *testing.T) {
	b := New()
	env := mail.Envelope{From: "a@b.example", To: []string{"c@d.example"}}
	if err := b.Send(t.Context(), env, []byte("Subject: hi\r\nContent-Type: text/plain\r\n\r\nbody\r\n")); err != nil {
		t.Fatal(err)
	}

	if s := b.Sent(); len(s) != 1 || s[0].Text != "body\n" || s[0].Subject != "hi" || s[0].Envelope.To[0] != "c@d.example" {
		t.Fatalf("Sent = %+v", s)
	}

	b.Reset()
	if len(b.Sent()) != 0 || b.Close() != nil {
		t.Fatal("Reset kept a message")
	}

	if !slices.Contains(testkit.Imported("mail"), "memory") {
		t.Fatalf("Drivers = %v", testkit.Imported("mail"))
	}
}

// TestBadData checks that bytes the box cannot read fail the send.
func TestBadData(t *testing.T) {
	b := New()
	for _, data := range []string{
		"no header end",
		"Subject: =?bad-charset?q?x?=\r\nContent-Type: text/plain\r\n\r\nx",
		"Content-Type: not a type\r\n\r\nx",
		"Content-Type: multipart/mixed; boundary=b\r\n\r\n--b\r\nContent-Type: text/plain\r\n\r\nno end",
		"Content-Type: multipart/mixed; boundary=b\r\n\r\n--b\r\nContent-Type: bad type\r\n\r\nx\r\n--b--\r\n",
		"Content-Type: text/plain\r\nContent-Transfer-Encoding: base64\r\n\r\n!!!!",
		"Content-Type: multipart/mixed; boundary=b\r\n\r\n--b\r\nno colon here\r\n\r\nx\r\n--b--\r\n",
	} {
		if err := b.Send(t.Context(), mail.Envelope{}, []byte(data)); err == nil {
			t.Errorf("Send(%q) took it", data)
		}
	}

	if len(b.Sent()) != 0 {
		t.Fatal("a bad message was kept")
	}
}
