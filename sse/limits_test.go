package sse

import (
	"context"
	"strings"
	"testing"
	"time"

	"go.vel.build/velocity/event"
	"go.vel.build/velocity/webtest"
)

// TestReplayBudget checks that a reconnect gets at most 100 events, or 4
// MiB of data, by default, and a reset past either.
func TestReplayBudget(t *testing.T) {
	if defaultConfig().ReplayMax != 100 {
		t.Fatalf("ReplayMax = %d", defaultConfig().ReplayMax)
	}

	big := strings.Repeat("d", MaxData)
	for _, tt := range []struct {
		name  string
		n     int
		data  string
		reset bool
	}{{"100 small", 100, "x", false}, {"64 big", 64, big, false}, {"65 big", 65, big, true}} {
		t.Run(tt.name, func(t *testing.T) {
			r := newRig(t, nil)
			for i := range tt.n {
				r.f.since = append(r.f.since, Message{ID: string(rune('a' + i%26)), Channel: "c", Name: "old", Data: tt.data})
			}

			s := webtest.New(t, r.app.Web).Header("Last-Event-ID", "1").Stream("/events?ch=c")
			if e := s.Next(); (e.Name == "reset") != tt.reset {
				t.Fatalf("first event = %q, want reset %v", e.Name, tt.reset)
			}

			s.Close()
		})
	}
}

// TestAnonymousPerAddress checks that one client address opens at most 20
// anonymous streams, and a signed-in user still gets in.
func TestAnonymousPerAddress(t *testing.T) {
	r := newRig(t, map[string]any{"SSEMaxPerUser": 1, "SSEMaxStreams": 30})
	c := webtest.New(t, r.app.Web)
	for range 20 {
		c.Stream("/events?ch=a")
	}

	waitFor(t, "20 streams", func() bool { return len(r.streams()) == 20 })
	c.Stream("/events?ch=a").Ended()
	ada := c.Header("X-User", "ada").Stream("/events?ch=a")
	waitFor(t, "ada's stream", func() bool { return len(r.streams()) == 21 })
	ada.Close()
}

// TestTooManyChannels checks that a stream of more than 64 channels is the
// app's error.
func TestTooManyChannels(t *testing.T) {
	r := newRig(t, nil)
	chs := make([]string, 65)
	for i := range chs {
		chs[i] = "c" + strings.Repeat("x", i)
	}

	webtest.New(t, r.app.Web).Get("/events?ch=" + strings.Join(chs, ",")).Status(500)
	webtest.New(t, r.app.Web).Stream("/events?ch=" + strings.Join(chs[:64], ",")).Close()
}

// TestCredentialExpiry checks that a stream ends once its credential
// expires, and that a signed-in stream lives at most 15 minutes.
func TestCredentialExpiry(t *testing.T) {
	r := newRig(t, nil)
	reasons := make(chan string, 1)
	r.app.Events(event.After(func(_ context.Context, e Closed) { reasons <- e.Reason }))
	s := webtest.New(t, r.app.Web).Header("X-User", "ada").Header("X-Expires", "200ms").Stream("/events?ch=a")
	s.Ended()
	if got := <-reasons; got != reasonExpired {
		t.Errorf("reason = %s", got)
	}

	cfg := defaultConfig()
	if maxAge(cfg, "ada") != 15*time.Minute || maxAge(cfg, "") != time.Hour {
		t.Errorf("max age = %s, %s", maxAge(cfg, "ada"), maxAge(cfg, ""))
	}

	cfg.MaxAge = time.Minute
	if maxAge(cfg, "ada") != time.Minute {
		t.Errorf("short max age = %s", maxAge(cfg, "ada"))
	}
}
