package mcp

import (
	"context"
	"encoding/json/jsontext"
	"errors"
	"net/http"
	"testing"

	"go.vel.build/velocity/ai"
	"go.vel.build/velocity/auth"
	"go.vel.build/velocity/internal/authctx"
	"go.vel.build/velocity/internal/mcphook"
	"go.vel.build/velocity/internal/testkit"
	"go.vel.build/velocity/problem"
)

func TestASCIIJSON(t *testing.T) {
	in := jsontext.Value("{\"a\":\"x\u202ey\",\"b\":\"\u0440\u0430\u0443\u0440\u0430l\",\"c\":\"z\u200b\",\"d\":\"\U0001F600\",\"e\":\"\x7f\"}")
	want := `{"a":"x\u202ey","b":"\u0440\u0430\u0443\u0440\u0430l","c":"z\u200b","d":"\ud83d\ude00","e":"\u007f"}`
	if got := asciiJSON(in); got != want {
		t.Fatalf("asciiJSON = %s", got)
	}

	if !jsontext.Value(want).IsValid() {
		t.Fatal("not JSON")
	}
}

func TestAnswerer(t *testing.T) {
	with := func(user string, c auth.Caller) context.Context {
		return authctx.With(t.Context(), user, c, nil)
	}

	for _, c := range []struct {
		name string
		ctx  context.Context
		ok   bool
	}{
		{"no identity", t.Context(), true},
		{"owner by session", with("u1", auth.Caller{Kind: auth.KindUser, ID: "u1", Via: "session"}), true},
		{"owner by API key", with("u1", auth.Caller{Kind: auth.KindUser, ID: "u1", Via: "apikey:K"}), true},
		{"another user", with("u2", auth.Caller{Kind: auth.KindUser, ID: "u2", Via: "session"}), false},
		{"acting for the owner", with("u1", auth.Caller{Kind: auth.KindUser, ID: "x", For: "u1", Via: "bearer"}), false},
		{"an agent", with("u1", auth.Caller{Kind: auth.KindAgent, ID: "bot", Via: "oauth:g"}), false},
	} {
		err := answerer(c.ctx, "u1")
		if (err == nil) != c.ok || err != nil && !errors.Is(err, problem.Forbidden) {
			t.Errorf("%s: answerer = %v", c.name, err)
		}
	}

	// Decide and Settle refuse before anything else.
	s := &Server{}
	agent := with("u1", auth.Caller{Kind: auth.KindAgent, ID: "bot"})
	if err := s.Decide(agent, "a", "u1", ai.Decision{Approved: true}); !errors.Is(err, errNotOwner) {
		t.Fatalf("Decide by an agent = %v", err)
	}

	if err := s.Settle(agent, "a", "u1", true); !errors.Is(err, errNotOwner) {
		t.Fatalf("Settle by an agent = %v", err)
	}
}

func TestApprovalsNoDB(t *testing.T) {
	s := &Server{}
	if _, err := s.Approval(t.Context(), "a", "u1"); !errors.Is(err, ErrNoApproval) {
		t.Fatalf("Approval = %v", err)
	}

	if p, err := s.Pending(t.Context(), "u1"); err != nil || len(p) != 0 {
		t.Fatalf("Pending = %v %v", p, err)
	}

	if err := s.Decide(t.Context(), "a", "u1", ai.Decision{}); !errors.Is(err, ErrNoApproval) {
		t.Fatalf("Decide = %v", err)
	}

	if err := s.Settle(t.Context(), "a", "u1", true); !errors.Is(err, ErrNoApproval) {
		t.Fatalf("Settle = %v", err)
	}

	// The errors' classes.
	for err, c := range map[error]*problem.Class{ErrNoApproval: problem.NotFound, ErrDecided: problem.Conflict, ErrInDoubt: problem.Conflict, ErrNotLive: problem.Forbidden} {
		if !errors.Is(err, c) || c.Status() == http.StatusOK {
			t.Errorf("%v is not %v", err, c)
		}
	}
}

func TestApprovalRow(t *testing.T) {
	r := approvalRow{ID: "a", Owner: "u1", Caller: `{"Kind":"agent","ID":"bot","For":"u1","Via":"oauth:g"}`, Tool: "t", Input: "{}", State: ai.Waiting, Expires: 2000}
	if !r.lapsed(2000) || r.lapsed(1999) {
		t.Fatal("waiting row lapse")
	}

	r.State = ai.Running
	if r.lapsed(5000) {
		t.Fatal("a running row lapsed")
	}

	a := r.approval()
	if a.Caller.Via != "oauth:g" || a.Expires.UnixMilli() != 2000 || a.State != ai.Running {
		t.Fatalf("approval = %+v", a)
	}

	// The clock is the hook's.
	clock := testkit.FakeClock(t, &mcphook.Now)
	if now() != clock.T.UnixMilli() {
		t.Fatal("now does not read the hook")
	}
}
