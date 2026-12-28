package redis

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"go.vel.build/velocity/config"
	"go.vel.build/velocity/internal/resp"
	"go.vel.build/velocity/internal/testkit"
	"go.vel.build/velocity/queue"
)

// TestOptions checks the URLs the driver takes and the ones it refuses.
func TestOptions(t *testing.T) {
	opts, err := options("rediss://user:pw@cache.example.com:6380/3")
	if err != nil || opts.Addr != "cache.example.com:6380" || opts.TLS == nil || opts.User != "user" || opts.Password.Reveal() != "pw" || opts.DB != 3 || opts.MaxArray != maxArray {
		t.Fatalf("options = %+v, %v", opts, err)
	}

	if opts, err := options("redis://127.0.0.1"); err != nil || opts.Addr != "127.0.0.1:6379" || opts.TLS != nil {
		t.Fatalf("options = %+v, %v", opts, err)
	}

	for _, raw := range []string{"", "http://x", "redis://", "redis://x?a=1", "redis://x#f", "redis:x", "redis://user@x", "redis://x/a", "redis://x/-1", "%"} {
		if _, err := options(raw); !errors.Is(err, errURL) {
			t.Errorf("options(%q) = %v, want errURL", raw, err)
		}
	}
}

// TestOpenRefuses checks that Open refuses a bad URL without quoting it,
// and a bad prefix.
func TestOpenRefuses(t *testing.T) {
	cfg := queue.DefaultConfig()
	cfg.URL = config.NewSecret("redis://user:hunter2@x/a")
	_, err := driver{}.Open(t.Context(), cfg)
	if _, ok := errors.AsType[*config.SettingError](err); !ok || strings.Contains(err.Error(), "hunter2") {
		t.Fatalf("Open = %v", err)
	}

	cfg.URL = config.NewSecret("redis://x")
	for _, prefix := range []string{"", "a b", "a:b", "a\x7f"} {
		cfg.Prefix = prefix
		if _, err := (driver{}).Open(t.Context(), cfg); err == nil || !strings.Contains(err.Error(), "Prefix") {
			t.Errorf("Open with prefix %q = %v", prefix, err)
		}
	}

	if (driver{}).Name() != "redis" {
		t.Fatal("name")
	}
}

// TestServerErrors checks that each call returns the server's error, and
// a reply of the wrong shape as errReply.
func TestServerErrors(t *testing.T) {
	ctx := t.Context()
	f := startFake(t)
	s := openStore(t, "redis://"+f.addr)
	r := queue.Record{ID: 1, Name: "x", Attempts: 1}
	calls := map[string]func() error{
		"Push": func() error { return s.Push(ctx, queue.Record{Name: "x"}) },
		"Claim": func() error {
			_, err := s.Claim(ctx, []string{"default"}, map[string]time.Duration{"x": time.Second}, 1)
			return err
		},
		"Done":    func() error { _, err := s.Done(ctx, r); return err },
		"Retry":   func() error { _, err := s.Retry(ctx, r, time.Second, "m"); return err },
		"Fail":    func() error { _, err := s.Fail(ctx, r, "m"); return err },
		"PutBack": func() error { _, err := s.PutBack(ctx, r); return err },
		"Counts":  func() error { _, err := s.Counts(ctx); return err },
		"Failed":  func() error { _, err := s.Failed(ctx, 1); return err },
		"Revive":  func() error { _, err := s.Revive(ctx, 0, ""); return err },
		"Drop":    func() error { _, err := s.Drop(ctx, 1); return err },
	}

	// An error reply.
	f.answerWith("-ERR boom\r\n")
	for name, call := range calls {
		if err := call(); err == nil || err.Error() != "resp: server error ERR" {
			t.Errorf("%s = %v, want the server's error", name, err)
		}
	}

	// A reply that is not the array a list needs, or one of the wrong
	// length.
	for _, reply := range []string{":1\r\n", "*1\r\n:1\r\n"} {
		f.answerWith(reply)
		for _, name := range []string{"Claim", "Counts", "Failed"} {
			if err := calls[name](); !errors.Is(err, errReply) {
				t.Errorf("%s on %q = %v, want errReply", name, reply, err)
			}
		}
	}

	// A closed pool.
	s.Close()
	if err := calls["Push"](); !errors.Is(err, resp.ErrClosed) {
		t.Fatalf("Push after Close = %v", err)
	}

	// A server that is not there.
	gone := openStore(t, "redis://127.0.0.1:1")
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	if err := gone.Push(ctx, queue.Record{Name: "x"}); err == nil {
		t.Fatal("Push to no server worked")
	}
}

// TestRegistered checks that importing the package registers redis.
func TestRegistered(t *testing.T) {
	if slices.Contains(testkit.Imported("queue"), "redis") {
		return
	}

	t.Fatalf("drivers %v lack redis", testkit.Imported("queue"))
}

// TestClipLen checks that the claim script gives MaxPayload+1 of a payload.
func TestClipLen(t *testing.T) {
	if clipLen != strconv.Itoa(queue.MaxPayload+1) {
		t.Errorf("clipLen = %s, want %d", clipLen, queue.MaxPayload+1)
	}
}
