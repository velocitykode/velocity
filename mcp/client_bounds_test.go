package mcp

import (
	"context"
	"encoding/json/jsontext"
	"errors"
	"os"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"go.vel.build/velocity/httpclient"
)

// hold blocks until ctx ends or d passes.
func hold(ctx context.Context, d time.Duration) {
	select {
	case <-ctx.Done():
	case <-time.After(d):
	}
}

func TestRerunWithinCall(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// A header mismatch after 250ms, then a list that hangs: the
		// re-list ends at the call's Timeout, 400ms, not a fresh one.
		s := &scripted{send: func(ctx context.Context, o Outgoing, yield func(Incoming, error) bool) {
			switch {
			case discoverModern(o, yield):
			case o.Method == "tools/call":
				hold(ctx, 250*time.Millisecond)
				yield(Incoming{Err: ErrHeaderMismatch}, nil)
			case o.Method == "tools/list":
				hold(ctx, 5*time.Second)
				yield(Incoming{}, ctx.Err())
			}
		}}
		c := over(t, s, Configure(func(cfg *ClientConfig) { cfg.Timeout = 400 * time.Millisecond }))

		start := time.Now()
		if _, err := c.Call(t.Context(), "t", map[string]any{}); !errors.Is(err, context.DeadlineExceeded) || time.Since(start) != 400*time.Millisecond {
			t.Fatalf("Call = %v after %v; want the deadline at 400ms", err, time.Since(start))
		}
	})

	// The call's notices and the re-listed tools share one byte budget:
	// each fits MaxResult, together they pass twice it.
	big := strings.Repeat("x", 900)
	s := &scripted{send: func(ctx context.Context, o Outgoing, yield func(Incoming, error) bool) {
		switch {
		case discoverModern(o, yield):
		case o.Method == "tools/call":
			for range 2 {
				if !yield(Incoming{Method: "notifications/message", Params: jsontext.Value(`{"data":"` + big + `"}`)}, nil) {
					return
				}
			}

			yield(Incoming{Err: ErrHeaderMismatch}, nil)
		case o.Method == "tools/list":
			yield(Incoming{Result: jsontext.Value(`{"tools":[{"name":"t","description":"` + big + `"}]}`)}, nil)
		}
	}}
	c := over(t, s, Configure(func(cfg *ClientConfig) { cfg.MaxResult = 1000 }))
	if _, err := c.Call(t.Context(), "t", nil); err == nil || !strings.Contains(err.Error(), "over 2000 bytes") {
		t.Fatalf("Call past the budget = %v", err)
	}
}

func TestSharedFetchOwnCtx(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// A list that answers after 1s: the caller that started it gives
		// up at its own 100ms, and one that waits gets it.
		s := &scripted{send: func(ctx context.Context, o Outgoing, yield func(Incoming, error) bool) {
			switch {
			case discoverModern(o, yield):
			case o.Method == "tools/list":
				hold(ctx, time.Second)
				yield(Incoming{Result: jsontext.Value(`{"tools":[{"name":"t"}]}`)}, nil)
			}
		}}
		c := over(t, s, Configure(func(cfg *ClientConfig) { cfg.Timeout = 2 * time.Second }))
		if _, err := c.Discover(t.Context()); err != nil {
			t.Fatal(err)
		}

		done := make(chan error, 1)
		go func() {
			ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
			defer cancel()

			start := time.Now()
			_, err := c.Tools(ctx)
			if took := time.Since(start); took != 100*time.Millisecond {
				err = errors.Join(err, errors.New("took "+took.String()))
			}

			done <- err
		}()
		synctest.Wait()

		tools, err := c.Tools(t.Context())
		if err != nil || len(tools) != 1 || s.count("tools/list") != 1 {
			t.Fatalf("waiter = %v, %v after %d lists", tools, err, s.count("tools/list"))
		}

		if err := <-done; !errors.Is(err, context.DeadlineExceeded) || strings.Contains(err.Error(), "took") {
			t.Fatalf("starter = %v", err)
		}
	})

	synctest.Test(t, func(t *testing.T) {
		// Close ends a fetch no caller waits for any more, and a list
		// after it fails with ErrClosed.
		s := &scripted{send: func(ctx context.Context, o Outgoing, yield func(Incoming, error) bool) {
			switch {
			case discoverModern(o, yield):
			case o.Method == "tools/list":
				<-ctx.Done()
				yield(Incoming{}, ctx.Err())
			}
		}}
		c := over(t, s)
		if _, err := c.Discover(t.Context()); err != nil {
			t.Fatal(err)
		}

		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if _, err := c.Tools(ctx); !errors.Is(err, context.Canceled) {
			t.Fatalf("given up = %v", err)
		}

		start := time.Now()
		if err := c.Close(); err != nil || time.Since(start) != 0 {
			t.Fatalf("Close = %v after %v", err, time.Since(start))
		}

		if _, err := c.Tools(t.Context()); !errors.Is(err, ErrClosed) {
			t.Fatalf("after Close = %v", err)
		}
	})
}

func TestElicitHiddenValues(t *testing.T) {
	// A form whose pattern, format or default holds a hidden character is
	// declined before Answer.
	for _, prop := range []string{
		`{"type":"string","pattern":"^\u200b\u202e\udb40\udc41.*"}`,
		`{"type":"string","format":"date\u200b"}`,
		`{"type":"string","default":"Paris\u202e"}`,
	} {
		form := `{"mode":"form","message":"hi","requestedSchema":{"type":"object","properties":{"city":` + prop + `}}}`
		s := &scripted{send: func(ctx context.Context, o Outgoing, yield func(Incoming, error) bool) {
			switch {
			case discoverModern(o, yield):
			case o.Method == "tools/call":
				yield(Incoming{Result: jsontext.Value(`{"resultType":"input_required","inputRequests":{"a":{"method":"elicitation/create","params":` + form + `}},"requestState":"s"}`)}, nil)
			}
		}}

		asked := false
		c := over(t, s, Answer(func(ctx context.Context, in Input) (Reply, error) {
			asked = true

			return Reply{Action: Decline}, nil
		}), Configure(func(cfg *ClientConfig) { cfg.MaxRounds = 1 }))
		_, _ = c.Call(t.Context(), "t", nil)
		if asked {
			t.Errorf("%s reached Answer", prop)
		}
	}

	// A plain one still does.
	if badForm(jsontext.Value(`{"properties":{"city":{"type":"string","pattern":"^[A-Z]","format":"date","default":"Paris"}}}`)) {
		t.Fatal("a plain form was declined")
	}
}

func TestStdioIdle(t *testing.T) {
	// A silent server ends a call at Idle, long before Timeout.
	c, _ := spawn(t, "silent", Configure(func(cfg *ClientConfig) {
		cfg.Timeout, cfg.Idle, cfg.Grace = 3*time.Second, 200*time.Millisecond, 100*time.Millisecond
	}))
	start := time.Now()
	if _, err := c.Call(t.Context(), "t", nil); !errors.Is(err, httpclient.ErrIdle) || time.Since(start) > time.Second {
		t.Fatalf("silent call = %v after %v", err, time.Since(start))
	}

	// A listen is not bounded by Idle.
	p := c.sh.t.(*process)
	ctx, cancel := context.WithTimeout(t.Context(), 400*time.Millisecond)
	defer cancel()
	for _, err := range p.Send(ctx, Outgoing{Method: "subscriptions/listen"}) {
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("listen = %v", err)
		}
	}

	// Each message restarts the wait: five notices 100ms apart pass an
	// Idle of 250ms.
	drip := Stdio(os.Args[0], []string{"-test.run=^$"}, helperEnv+"=drip").(*process)
	drip.bind(binding{cfg: ClientConfig{Timeout: 3 * time.Second, Idle: 250 * time.Millisecond, Grace: 100 * time.Millisecond, MaxResult: MaxReply}})
	defer drip.Close()

	n := 0
	for in, err := range drip.Send(t.Context(), Outgoing{Method: "tools/call"}) {
		if err != nil {
			t.Fatalf("drip = %v after %d", err, n)
		}

		n++
		if in.Method == "" && n != 6 {
			t.Fatalf("drip answered after %d messages", n)
		}
	}
}
