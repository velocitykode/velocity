// Package memory is the memory driver for queue. Importing this package
// registers the memory driver; Config.Driver memory selects it.
//
// It keeps the jobs in the process: they are lost when it stops, and other
// processes never see them, so it is for development and tests. It cannot
// join the app's transaction: Queue.Push sends a job once the transaction
// commits. It holds at most 100,000 jobs; a Push past that fails.
package memory

import (
	"cmp"
	"container/heap"
	"context"
	"fmt"
	"slices"
	"sync"
	"time"

	"go.vel.build/velocity/queue"
)

func init() { queue.Register(driver{}) }

// driver opens a new, empty store on each Open.
type driver struct{}

// Name returns memory.
func (driver) Name() string { return "memory" }

// Open returns a new, empty store.
func (driver) Open(context.Context, queue.Config) (queue.Store, error) {
	return newStore(time.Now), nil
}

// The states a job can be in.
const (
	ready = iota
	running
	failed
)

// job is one job and where it stands.
type job struct {
	// rec is the job; its Delay is not used.
	rec queue.Record
	// state is ready, running or failed.
	state int
	// due is when a ready job may run, or when a running job's lease ends.
	due time.Time
	// failed orders failed jobs, the last to fail highest.
	failed int64
	// at is the job's place in its line while it is ready or running.
	at int
}

// slot is a queue and a job name: the jobs one line holds.
type slot struct{ queue, name string }

// line is the ready and running jobs of one slot, a heap ordered by due,
// then id.
type line []*job

// before reports whether a is due before b.
func before(a, b *job) bool {
	return cmp.Or(a.due.Compare(b.due), cmp.Compare(a.rec.ID, b.rec.ID)) < 0
}

// The heap.Interface methods.
func (l line) Len() int           { return len(l) }
func (l line) Less(i, j int) bool { return before(l[i], l[j]) }
func (l line) Swap(i, j int) {
	l[i], l[j] = l[j], l[i]
	l[i].at, l[j].at = i, j
}

func (l *line) Push(x any) {
	j := x.(*job)
	j.at = len(*l)
	*l = append(*l, j)
}

func (l *line) Pop() any {
	old := *l
	j := old[len(old)-1]
	*l = old[:len(old)-1]

	return j
}

// store keeps the jobs in a map. Many goroutines can use one at once.
type store struct {
	// now is the store's clock.
	now func() time.Time
	// mu guards the rest.
	mu sync.Mutex
	// jobs are the jobs by id; lines hold the ready and running ones by
	// slot.
	jobs  map[int64]*job
	lines map[slot]*line
	// next is the last id given; fails counts the jobs that failed.
	next, fails int64
}

// newStore returns an empty store on the clock now.
func newStore(now func() time.Time) *store {
	return &store{now: now, jobs: map[int64]*job{}, lines: map[slot]*line{}}
}

// lineOf returns j's line, made when new.
func (s *store) lineOf(j *job) *line {
	k := slot{j.rec.Queue, j.rec.Name}
	l := s.lines[k]
	if l == nil {
		l = &line{}
		s.lines[k] = l
	}

	return l
}

// maxJobs is the most jobs the store holds, failed ones included.
const maxJobs = 100_000

// Push adds jobs, each due after its Delay. A Push that would hold more than
// 100,000 jobs adds none.
func (s *store) Push(_ context.Context, recs ...queue.Record) error {
	// Refuse jobs past the most the store holds, adding none of them.
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.jobs)+len(recs) > maxJobs {
		return fmt.Errorf("queue: memory: holds %d jobs, and %d more is over the most, %d", len(s.jobs), len(recs), maxJobs)
	}

	// Add each, due after its Delay.
	for _, r := range recs {
		s.next++
		r.ID, r.Attempts, r.LastError = s.next, 0, ""
		j := &job{rec: r, due: s.now().Add(r.Delay)}
		s.jobs[r.ID] = j
		heap.Push(s.lineOf(j), j)
	}

	return nil
}

// Claim marks up to n due jobs on the queues, of the names in leases, as
// running, oldest due first.
func (s *store) Claim(_ context.Context, queues []string, leases map[string]time.Duration, n int) ([]queue.Record, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	// Find the lines of the queues and names.
	var ls []*line
	for _, q := range queues {
		for name := range leases {
			if l := s.lines[slot{q, name}]; l != nil {
				ls = append(ls, l)
			}
		}
	}

	// Lease the job due first among the lines' heads, n times at most. A
	// leased job's due moves past now, so it sinks in its line.
	now := s.now()
	var recs []queue.Record
	for len(recs) < n {
		var first *line
		for _, l := range ls {
			if l.Len() > 0 && !(*l)[0].due.After(now) && (first == nil || before((*l)[0], (*first)[0])) {
				first = l
			}
		}

		if first == nil {
			break
		}

		j := (*first)[0]
		j.state, j.due = running, now.Add(leases[j.rec.Name])
		j.rec.Attempts++
		heap.Fix(first, 0)
		r := j.rec
		r.Payload, r.Traceparent, r.Tracestate = clip(r.Payload), clip(r.Traceparent), clip(r.Tracestate)
		recs = append(recs, r)
	}

	return recs, nil
}

// clip returns s up to MaxPayload+1 bytes, as every store's claim gives
// it, so the workers see a job over MaxPayload and fail it.
func clip(s string) string { return s[:min(len(s), queue.MaxPayload+1)] }

// claimed returns r's job while it is still the claim r came from.
func (s *store) claimed(r queue.Record) *job {
	if j := s.jobs[r.ID]; j != nil && j.state == running && j.rec.Attempts == r.Attempts {
		return j
	}

	return nil
}

// Done removes a job that succeeded.
func (s *store) Done(_ context.Context, r queue.Record) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	j := s.claimed(r)
	if j == nil {
		return false, nil
	}

	heap.Remove(s.lineOf(j), j.at)
	delete(s.jobs, r.ID)

	return true, nil
}

// Retry sets a job due again after wait, keeping msg.
func (s *store) Retry(_ context.Context, r queue.Record, wait time.Duration, msg string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	j := s.claimed(r)
	if j == nil {
		return false, nil
	}

	j.state, j.due, j.rec.LastError = ready, s.now().Add(wait), msg
	heap.Fix(s.lineOf(j), j.at)

	return true, nil
}

// Fail keeps a job as failed, with msg.
func (s *store) Fail(_ context.Context, r queue.Record, msg string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	j := s.claimed(r)
	if j == nil {
		return false, nil
	}

	s.fails++
	j.state, j.failed, j.rec.LastError = failed, s.fails, msg
	heap.Remove(s.lineOf(j), j.at)

	return true, nil
}

// PutBack sets a job due now, its claim not counted.
func (s *store) PutBack(_ context.Context, r queue.Record) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	j := s.claimed(r)
	if j == nil {
		return false, nil
	}

	j.state, j.due = ready, s.now()
	j.rec.Attempts--
	heap.Fix(s.lineOf(j), j.at)

	return true, nil
}

// Counts returns the jobs by queue and name, sorted by both.
func (s *store) Counts(context.Context) ([]queue.Count, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	type key struct{ queue, name string }
	by := map[key]*queue.Count{}
	for _, j := range s.jobs {
		k := key{j.rec.Queue, j.rec.Name}
		c := by[k]
		if c == nil {
			c = &queue.Count{Queue: k.queue, Name: k.name}
			by[k] = c
		}

		switch j.state {
		case ready:
			c.Ready++
		case running:
			c.Running++
		default:
			c.Failed++
		}
	}

	out := make([]queue.Count, 0, len(by))
	for _, c := range by {
		out = append(out, *c)
	}

	slices.SortFunc(out, func(a, b queue.Count) int { return cmp.Or(cmp.Compare(a.Queue, b.Queue), cmp.Compare(a.Name, b.Name)) })

	return out, nil
}

// Failed returns the n jobs that failed last, newest first.
func (s *store) Failed(_ context.Context, n int) ([]queue.Record, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var fs []*job
	for _, j := range s.jobs {
		if j.state == failed {
			fs = append(fs, j)
		}
	}

	slices.SortFunc(fs, func(a, b *job) int { return cmp.Compare(b.failed, a.failed) })
	recs := make([]queue.Record, 0, min(n, len(fs)))
	for _, j := range fs[:min(n, len(fs))] {
		recs = append(recs, j.rec)
	}

	return recs, nil
}

// Revive sets failed jobs due now, their attempts reset.
func (s *store) Revive(_ context.Context, id int64, name string) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := int64(0)
	for _, j := range s.jobs {
		if j.state == failed && (id == 0 || j.rec.ID == id) && (name == "" || j.rec.Name == name) {
			j.state, j.due, j.rec.Attempts, j.rec.LastError = ready, s.now(), 0, ""
			heap.Push(s.lineOf(j), j)
			n++
		}
	}

	return n, nil
}

// Drop deletes the failed job with id.
func (s *store) Drop(_ context.Context, id int64) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if j := s.jobs[id]; j == nil || j.state != failed {
		return false, nil
	}

	delete(s.jobs, id)

	return true, nil
}

// Close does nothing: the jobs go with the store.
func (*store) Close() error { return nil }
