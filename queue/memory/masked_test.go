package memory

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"go.vel.build/velocity/internal/apptest"
	"go.vel.build/velocity/internal/queuehook"
	"go.vel.build/velocity/log"
	"go.vel.build/velocity/queue"
)

// failing is a job that fails with Text, by a panic or an error.
type failing struct {
	Text  string
	Panic bool
}

// JobName names it.
func (failing) JobName() string { return "failing" }

// TestErrorMasked checks that the error kept for a failed job, and the log
// line of it, hide the passwords and tokens in URLs and bearer tokens, also
// where the error is cut, and that the rest of an error stays as it is.
func TestErrorMasked(t *testing.T) {
	// Open a queue that logs to logs.
	var logs bytes.Buffer
	l, err := log.NewWriter(log.DefaultConfig(), &logs)
	if err != nil {
		t.Fatal(err)
	}

	cfg := queue.DefaultConfig()
	cfg.Driver = "memory"
	q, err := queue.Open(t.Context(), apptest.New(t, l, apptest.Fields("Queue", cfg)))
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { q.Close() })

	// Fail a job with each text, both ways, on its only try.
	queue.Handle(q.Workers(), func(_ context.Context, j failing) error {
		if j.Panic {
			panic(j.Text)
		}

		return errors.New(j.Text)
	}, queue.Tries(1))
	fill := strings.Repeat("w", 2<<10-34)
	texts := []struct{ text, want string }{
		{"open postgres://ada:hush1@db.example/app: refused", "open postgres://%5Bsecret%5D@db.example/app: refused"},
		{"get https://h.example/?page=2&token=hush2 failed", "get https://h.example/?page=2&token=%5Bsecret%5D failed"},
		{"sent Authorization: Bearer hush3", "sent Authorization: Bearer [secret]"},
		{fill + " https://hush4hush4hush4hush4@h.example/", fill + " https://[secret]"},
		{"connect postgres://ada:/hush5@db.example/app: timeout", "connect postgres://%5Bsecret%5D@db.example/app: timeout"},
		{`parse "postgres://ada:x hush6@db.example/app": net/url: invalid userinfo`, `parse "postgres://%5Bsecret%5D@db.example/app": net/url: invalid userinfo`},
		{"GET /reset?token=hush7", "GET /reset?token=%5Bsecret%5D"},
		{"mail to ada@example.com refused at 12:30", "mail to ada@example.com refused at 12:30"},
		{"line one\n\tline \"two\"", "line one\n\tline \"two\""},
	}
	var want []string
	for _, c := range texts {
		for _, p := range []bool{false, true} {
			if err := q.Push(t.Context(), nil, failing{c.text, p}); err != nil {
				t.Fatal(err)
			}
		}

		want = append(want, c.want, "panic: "+c.want)
	}

	if n, err := q.Workers().Work(t.Context(), nil); n != len(want) || err == nil {
		t.Fatalf("Work = %d, %v, want %d failed jobs", n, err, len(want))
	}

	// Compare what the store keeps.
	recs, err := queuehook.Store(q).(queue.Store).Failed(t.Context(), len(want)+1)
	if err != nil || len(recs) != len(want) {
		t.Fatalf("Failed = %d jobs, %v, want %d", len(recs), err, len(want))
	}

	for _, r := range recs {
		if !slices.Contains(want, r.LastError) {
			t.Errorf("LastError = %q", r.LastError)
		}
	}

	// The log hides the same.
	if strings.Contains(logs.String(), "hush") {
		t.Errorf("the log shows a secret: %s", logs.String())
	}
}
