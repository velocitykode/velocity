package log

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"go.vel.build/velocity/internal/apptest"
	"go.vel.build/velocity/internal/mailtest"
	"go.vel.build/velocity/internal/testkit"
	vlog "go.vel.build/velocity/log"
	"go.vel.build/velocity/mail"
)

// open returns the driver's store on a new folder, and the folder.
func open(t *testing.T) (mail.Store, string) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "mail")
	cfg := mail.DefaultConfig()
	cfg.Dir = dir
	s, err := driver{}.Open(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}

	return s, dir
}

// files returns the messages in dir, by file name.
func files(t *testing.T, dir string) []mailtest.Got {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}

	var got []mailtest.Got
	for _, e := range entries {
		data, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			t.Fatal(err)
		}

		got = append(got, mailtest.Got{Data: data})
	}

	return got
}

// TestConformance runs the driver suite, reading each message back from
// its file.
func TestConformance(t *testing.T) {
	mailtest.Run(t, func(t *testing.T) mailtest.Harness {
		s, dir := open(t)
		return mailtest.Harness{Store: s, Sent: func(t *testing.T) []mailtest.Got { return files(t, dir) }}
	})
}

// TestFile checks the file's name, mode and folder mode, and the log line
// that names it with no address.
func TestFile(t *testing.T) {
	s, dir := open(t)
	defer s.Close()

	out := &bytes.Buffer{}
	l, err := vlog.NewWriter(vlog.DefaultConfig(), out)
	if err != nil {
		t.Fatal(err)
	}

	cfg := mail.DefaultConfig()
	cfg.Driver = "log"
	m, err := mail.NewStore(apptest.New(t, l, apptest.Fields("Mail", cfg)), s)
	if err != nil {
		t.Fatal(err)
	}

	msg := mail.Message{
		From:    mail.Address{Addr: "hello@shop.example"},
		To:      []mail.Address{{Addr: "ada@example.com"}},
		Subject: "Welcome",
		Text:    "Hi.",
		ID:      "welcome-42/../../x@shop.example",
	}
	if err := m.Send(t.Context(), msg); err != nil {
		t.Fatal(err)
	}

	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 1 {
		t.Fatalf("files = %v, %v", entries, err)
	}

	name := entries[0].Name()
	if !strings.HasSuffix(name, "-welcome-42_.._.._x@shop.example.eml") || len(name) != len("20261226-150405-welcome-42_.._.._x@shop.example.eml") {
		t.Fatalf("file name = %q", name)
	}

	fi, _ := entries[0].Info()
	di, _ := os.Stat(dir)
	if fi.Mode().Perm() != 0o600 || di.Mode().Perm() != 0o700 {
		t.Fatalf("modes = %v, %v", fi.Mode(), di.Mode())
	}

	line := out.String()
	if !strings.Contains(line, `msg="mail sent"`) || !strings.Contains(line, "path="+filepath.Join(dir, name)) || strings.Contains(line, "ada@") {
		t.Fatalf("log = %s", line)
	}
}

// TestSendAtOnce sends one message from many goroutines, as two jobs for one
// user can: each Send works, and one whole file is there and nothing else.
func TestSendAtOnce(t *testing.T) {
	s, dir := open(t)
	defer s.Close()

	data := []byte("Date: Sat, 26 Dec 2026 15:04:05 +0000\r\nMessage-ID: <welcome-3@shop.example>\r\n\r\n" + strings.Repeat("Hi.", 1000))
	errs := make([]error, 8)
	var wg sync.WaitGroup
	for i := range errs {
		wg.Go(func() {
			for range 100 {
				errs[i] = errors.Join(errs[i], s.Send(t.Context(), mail.Envelope{}, data))
			}
		})
	}

	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		t.Errorf("Send = %v", err)
	}

	got := files(t, dir)
	if len(got) != 1 || !bytes.Equal(got[0].Data, data) {
		t.Errorf("%d files, want one with the whole message", len(got))
	}
}

// TestNames checks the names of messages that lack a Date or a
// Message-ID, or have a long one.
func TestNames(t *testing.T) {
	for data, want := range map[string]string{
		"not a message":                                          "00000000-000000-no-id.eml",
		"Subject: x\r\n\r\nbody":                                 "00000000-000000-no-id.eml",
		"Message-ID: <a b>\r\n\r\nx":                             "00000000-000000-a_b.eml",
		"Date: Sat, 26 Dec 2026 15:04:05 +0000\r\n\r\nx":         "20261226-150405-no-id.eml",
		"Message-ID: <" + strings.Repeat("a", 200) + ">\r\n\r\n": "00000000-000000-" + strings.Repeat("a", 120) + ".eml",
	} {
		if got := name([]byte(data)); got != want {
			t.Errorf("name(%q) = %q, want %q", data, got, want)
		}
	}
}

// TestOpenFails checks an empty Dir, a Dir that cannot be made, and a
// failed write.
func TestOpenFails(t *testing.T) {
	cfg := mail.DefaultConfig()
	cfg.Dir = ""
	if _, err := (driver{}).Open(t.Context(), cfg); err == nil {
		t.Fatal("Open took an empty Dir")
	}

	file := filepath.Join(t.TempDir(), "file")
	os.WriteFile(file, nil, 0o600)
	cfg.Dir = filepath.Join(file, "mail")
	if _, err := (driver{}).Open(t.Context(), cfg); err == nil {
		t.Fatal("Open made a folder under a file")
	}

	// A folder that cannot be opened.
	locked := filepath.Join(t.TempDir(), "locked")
	os.Mkdir(locked, 0o000)
	t.Cleanup(func() { os.Chmod(locked, 0o700) })
	cfg.Dir = locked
	if _, err := (driver{}).Open(t.Context(), cfg); err == nil {
		t.Fatal("Open took a folder it cannot open")
	}

	// A folder that turned read only.
	s, dir := open(t)
	defer s.Close()
	os.Chmod(dir, 0o500)
	t.Cleanup(func() { os.Chmod(dir, 0o700) })
	if err := s.Send(t.Context(), mail.Envelope{}, []byte("x")); err == nil || !strings.HasPrefix(err.Error(), "mail/log:") {
		t.Fatalf("Send = %v", err)
	}

	if !slices.Contains(testkit.Imported("mail"), "log") {
		t.Fatalf("Drivers = %v", testkit.Imported("mail"))
	}
}

// BenchmarkSend writes a small message to a file.
func BenchmarkSend(b *testing.B) {
	dir := b.TempDir()
	cfg := mail.DefaultConfig()
	cfg.Driver, cfg.Dir = "log", dir
	s, err := driver{}.Open(b.Context(), cfg)
	if err != nil {
		b.Fatal(err)
	}

	defer s.Close()
	l, _ := vlog.NewWriter(vlog.DefaultConfig(), io.Discard)
	m, err := mail.NewStore(apptest.New(b, l, apptest.Fields("Mail", cfg)), s)
	if err != nil {
		b.Fatal(err)
	}

	msg := mail.Message{From: mail.Address{Addr: "hello@shop.example"}, To: []mail.Address{{Addr: "ada@example.com"}}, Subject: "Welcome", Text: "Hi.", HTML: "<p>Hi.</p>"}
	for b.Loop() {
		if err := m.Send(b.Context(), msg); err != nil {
			b.Fatal(err)
		}
	}
}
