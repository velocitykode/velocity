package queue

import (
	"bytes"
	"context"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"go.vel.build/velocity/internal/apptest"
	"go.vel.build/velocity/log"
)

// hangStore is a store whose Claim gives job once, then waits for its
// context to end. It records whether each call had a deadline.
type hangStore struct {
	Store
	// mu guards job and deadlines.
	mu sync.Mutex
	// job is the job the first Claim returns, if any.
	job *Record
	// deadlines holds, per call, whether its context had a deadline.
	deadlines []bool
	// release, when not nil, makes a waiting Claim give job after all.
	release chan struct{}
	// back holds the ids PutBack got.
	back []int64
}

// note records whether ctx has a deadline.
func (s *hangStore) note(ctx context.Context) {
	_, ok := ctx.Deadline()
	s.mu.Lock()
	s.deadlines = append(s.deadlines, ok)
	s.mu.Unlock()
}

// Claim gives the job once, then waits for ctx to end. With release, it
// waits first, then gives the job.
func (s *hangStore) Claim(ctx context.Context, _ []string, _ map[string]time.Duration, _ int) ([]Record, error) {
	s.note(ctx)
	s.mu.Lock()
	j := s.job
	s.job = nil
	s.mu.Unlock()
	if j != nil && s.release == nil {
		return []Record{*j}, nil
	}

	select {
	case <-s.release:
		return []Record{*j}, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// PutBack records the call and reports the job set due.
func (s *hangStore) PutBack(ctx context.Context, r Record) (bool, error) {
	s.note(ctx)
	s.mu.Lock()
	s.back = append(s.back, r.ID)
	s.mu.Unlock()

	return true, nil
}

// Done records the call and reports the job removed.
func (s *hangStore) Done(ctx context.Context, _ Record) (bool, error) {
	s.note(ctx)

	return true, nil
}

// hangWorkers returns workers on st with a handler for welcome, logging to
// logs.
func hangWorkers(t *testing.T, st Store, logs *bytes.Buffer) *Workers {
	l, err := log.NewWriter(log.DefaultConfig(), logs)
	if err != nil {
		t.Fatal(err)
	}

	q := &Queue{app: apptest.New(t, l), store: st, cfg: DefaultConfig()}
	q.w = &Workers{q: q, handlers: map[string]*handler{}, freed: make(chan struct{}, 1)}
	Handle(q.w, func(context.Context, welcome) error { return nil })

	return q.w
}

// TestCloseClaimHangs checks that Close returns within Shutdown and a
// second while a claim waits on a store that does not answer, and that the
// claim ends at its own 30s deadline.
func TestCloseClaimHangs(t *testing.T) {
	var logs bytes.Buffer
	st := &hangStore{}
	w := hangWorkers(t, st, &logs)
	synctest.Test(t, func(t *testing.T) {
		// Start with a log value on the context, and let the loop wait in
		// its claim.
		w.Start(log.With(t.Context(), "run", "r1"))
		synctest.Wait()

		// Close returns at Shutdown plus closeGrace.
		start := time.Now()
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}

		if took := time.Since(start); took != w.q.cfg.Shutdown+closeGrace {
			t.Errorf("Close took %v, want %v", took, w.q.cfg.Shutdown+closeGrace)
		}

		// The claim ends at its deadline, and the loop with it.
		<-w.loopDone
		if time.Since(start) != storeTimeout {
			t.Errorf("claim ended after %v, want %v", time.Since(start), storeTimeout)
		}
	})

	if len(st.deadlines) != 1 || !st.deadlines[0] {
		t.Errorf("claims with a deadline = %v, want [true]", st.deadlines)
	}

	if !strings.Contains(logs.String(), "queue: store unreachable") {
		t.Errorf("logs = %s, want the store unreachable", logs.String())
	}

	// Close names the claim, not jobs, as what was left, with the log
	// values of the context the workers started on.
	var warned string
	for line := range strings.Lines(logs.String()) {
		if strings.Contains(line, "queue: claim still waiting on the store at close") {
			warned = line
		}
	}

	if !strings.Contains(warned, "run=r1") || strings.Contains(logs.String(), "jobs still running") {
		t.Errorf("logs = %s, want the claim named at close with run=r1", logs.String())
	}
}

// TestWorkDeadlines checks that Work's claim and the write of a job's end
// each have a deadline.
func TestWorkDeadlines(t *testing.T) {
	var logs bytes.Buffer
	st := &hangStore{job: &Record{ID: 1, Queue: "default", Name: "welcome_mail", Payload: `{"user_id":1}`, Attempts: 1}}
	w := hangWorkers(t, st, &logs)
	synctest.Test(t, func(t *testing.T) {
		n, err := w.Work(t.Context(), nil)
		if n != 1 || err == nil {
			t.Errorf("Work = %d, %v; want 1 and the second claim's deadline", n, err)
		}
	})

	if len(st.deadlines) != 3 || !st.deadlines[0] || !st.deadlines[1] || !st.deadlines[2] {
		t.Errorf("calls with a deadline = %v, want claim, done, claim all true", st.deadlines)
	}
}

// TestCloseThenClaimReturns checks that jobs a claim returns after Close
// stopped the loop are put back, uncounted, and never run.
func TestCloseThenClaimReturns(t *testing.T) {
	var logs bytes.Buffer
	st := &hangStore{job: &Record{ID: 7, Queue: "default", Name: "welcome_mail", Payload: `{"user_id":1}`, Attempts: 1}}
	w := hangWorkers(t, st, &logs)
	ran := 0
	w.handlers["welcome_mail"].run = func(context.Context, string) error {
		ran++
		return nil
	}

	synctest.Test(t, func(t *testing.T) {
		// Close returns while the claim still waits; the channel is made in
		// the bubble, so the wait on it is durable.
		st.release = make(chan struct{})
		w.Start(t.Context())
		synctest.Wait()
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}

		// The claim then returns its job: it goes back and the loop ends.
		close(st.release)
		<-w.loopDone
	})

	if ran != 0 || len(st.back) != 1 || st.back[0] != 7 {
		t.Errorf("ran %d, put back %v; want 0 and [7]", ran, st.back)
	}

	if len(st.deadlines) != 2 || !st.deadlines[1] {
		t.Errorf("calls with a deadline = %v, want the claim and the put back", st.deadlines)
	}
}
