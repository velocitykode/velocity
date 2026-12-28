package mailtest

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"testing"

	"go.vel.build/velocity/log"
	"go.vel.build/velocity/mail"
)

// errDown is the error a refusing store returns.
var errDown = errors.New("store down")

// recorder is a T that keeps what a test reports instead of failing, and
// ends the goroutine on a Fatal as testing does.
type recorder struct {
	testing.TB
	mu   sync.Mutex
	msgs []string
}

// Helper does nothing.
func (r *recorder) Helper() {}

// Error keeps the message.
func (r *recorder) Error(args ...any) { r.add(fmt.Sprint(args...)) }

// Errorf keeps the message.
func (r *recorder) Errorf(format string, args ...any) { r.add(fmt.Sprintf(format, args...)) }

// Fatal keeps the message and ends the goroutine.
func (r *recorder) Fatal(args ...any) {
	r.Error(args...)
	r.TB.SkipNow()
}

// Fatalf keeps the message and ends the goroutine.
func (r *recorder) Fatalf(format string, args ...any) {
	r.Errorf(format, args...)
	r.TB.SkipNow()
}

// add keeps msg.
func (r *recorder) add(msg string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.msgs = append(r.msgs, msg)
}

// record runs f in a subtest with a recorder and returns what it reported.
func record(t *testing.T, f func(t testing.TB)) []string {
	t.Helper()

	// Run it in a subtest, which a Fatal ends.
	r := &recorder{}
	t.Run("recorded", func(t *testing.T) {
		r.TB = t
		f(r)
	})

	return r.msgs
}

// prefixed reports whether msgs are as many as want, each starting with its
// want.
func prefixed(msgs, want []string) bool {
	if len(msgs) != len(want) {
		return false
	}

	for i, m := range msgs {
		if !strings.HasPrefix(m, want[i]) {
			return false
		}
	}

	return true
}

// keep is a store that keeps each message, or refuses each with err.
type keep struct {
	mu  sync.Mutex
	got []Got
	err error
}

// Send keeps the message, or returns err.
func (k *keep) Send(_ context.Context, env mail.Envelope, data []byte) error {
	if k.err != nil {
		return k.err
	}

	k.mu.Lock()
	defer k.mu.Unlock()
	k.got = append(k.got, Got{Envelope: &env, Data: bytes.Clone(data)})

	return nil
}

// Close does nothing.
func (k *keep) Close() error { return nil }

// sent returns what k kept, changed by each of change.
func (k *keep) sent(change ...func(g *Got)) func() []Got {
	return func() []Got {
		k.mu.Lock()
		defer k.mu.Unlock()
		got := k.got
		for i := range got {
			for _, c := range change {
				c(&got[i])
			}
		}

		return got
	}
}

// TestRun checks that the suite passes a store that keeps each message.
func TestRun(t *testing.T) {
	Run(t, func(t *testing.T) Harness {
		k := &keep{}

		return Harness{Store: k, Sent: func(*testing.T) []Got { return k.sent()() }}
	})
}

// TestMailerNotices checks that the suite fails when its logger or its
// mailer cannot be made.
func TestMailerNotices(t *testing.T) {
	// A logger that cannot be made.
	saved := newLog
	t.Cleanup(func() { newLog = saved })
	newLog = func(log.Config, io.Writer) (*log.Logger, error) { return nil, errors.New("no logger") }
	if got := record(t, func(t testing.TB) { mailer(t, &keep{}) }); !prefixed(got, []string{"no logger"}) {
		t.Errorf("logger: %q", got)
	}

	// A nil store.
	newLog = saved
	if got := record(t, func(t testing.TB) { mailer(t, nil) }); !prefixed(got, []string{"mail: Store is nil"}) {
		t.Errorf("store: %q", got)
	}
}

// TestReadNotices checks that read fails on a message that does not parse.
func TestReadNotices(t *testing.T) {
	if got := record(t, func(t testing.TB) { read(t, Got{}) }); !prefixed(got, []string{"the message does not parse"}) {
		t.Errorf("got %q", got)
	}
}

// TestSendNotices checks that Send fails on a refused send, a lost or
// wrong message, a Bcc in the bytes and a wrong envelope.
func TestSendNotices(t *testing.T) {
	cases := map[string]struct {
		err    error
		change func(g *Got)
		none   bool
		want   string
	}{
		"refused":  {err: errDown, want: "store down"},
		"lost":     {none: true, want: "0 messages, want 1"},
		"subject":  {change: func(g *Got) { g.Data = bytes.Replace(g.Data, []byte("Receipt 1"), []byte("Receipt 9"), 1) }, want: "message = "},
		"bcc":      {change: func(g *Got) { g.Data = append(g.Data, "audit@shop.example"...) }, want: "the Bcc address is in the message"},
		"envelope": {change: func(g *Got) { g.Envelope.From = "x@y" }, want: "envelope = "},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			k := &keep{err: c.err}
			sent := k.sent()
			if c.change != nil {
				sent = k.sent(c.change)
			}

			if c.none {
				sent = func() []Got { return nil }
			}

			got := record(t, func(t testing.TB) { testSend(t, mailer(t, k), sent) })
			if !prefixed(got, []string{c.want}) {
				t.Errorf("got %q", got)
			}
		})
	}
}

// TestConcurrentNotices checks that Concurrent fails on refused sends and
// on subjects that do not match.
func TestConcurrentNotices(t *testing.T) {
	k := &keep{err: errDown}
	got := record(t, func(t testing.TB) { testConcurrent(t, mailer(t, k), k.sent()) })
	want := slices.Repeat([]string{"store down"}, 10)
	if !prefixed(got, append(want, "subjects = []")) {
		t.Errorf("got %q", got)
	}
}

// TestLargeNotices checks that Large fails on a refused send and on a
// message cut short.
func TestLargeNotices(t *testing.T) {
	k := &keep{err: errDown}
	if got := record(t, func(t testing.TB) { testLarge(t, mailer(t, k), k.sent()) }); !prefixed(got, []string{"store down"}) {
		t.Errorf("refused: %q", got)
	}

	k = &keep{}
	short := k.sent(func(g *Got) { g.Data = g.Data[:100] })
	if got := record(t, func(t testing.TB) { testLarge(t, mailer(t, k), short) }); !prefixed(got, []string{"1 messages"}) {
		t.Errorf("short: %q", got)
	}
}
