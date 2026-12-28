package queuetest

import (
	"cmp"
	"context"
	"slices"
	"sync"
	"time"

	"go.vel.build/velocity/queue"
)

// init registers the suite's own memory driver, which a test can make
// open a store that already holds jobs.
func init() { queue.Register(memDriver{}) }

// newMem makes the store the memory driver opens; a test replaces it.
var newMem = func() queue.Store { return &mem{} }

// memDriver opens the store newMem makes.
type memDriver struct{}

// Name returns memory.
func (memDriver) Name() string { return "memory" }

// Open returns the store newMem makes.
func (memDriver) Open(context.Context, queue.Config) (queue.Store, error) { return newMem(), nil }

// The states a memJob can be in.
const (
	memReady = iota
	memRunning
	memFailed
)

// memJob is one job of a mem store.
type memJob struct {
	rec   queue.Record
	state int
	// due is when it is due, or its lease ends while running.
	due time.Time
	// failed orders the failed jobs, the last failed highest.
	failed int64
}

// mem is a correct store on the clock time.Now reads, by plain scans; the
// bad stores change it.
type mem struct {
	mu    sync.Mutex
	next  int64
	fails int64
	jobs  []*memJob
}

// Push adds recs, each due after its Delay.
func (s *mem) Push(_ context.Context, recs ...queue.Record) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, r := range recs {
		s.next++
		r.ID, r.Attempts, r.LastError = s.next, 0, ""
		s.jobs = append(s.jobs, &memJob{rec: r, due: time.Now().Add(r.Delay)})
	}

	return nil
}

// Claim leases up to n due jobs of the queues and names, oldest due first.
func (s *mem) Claim(_ context.Context, queues []string, leases map[string]time.Duration, n int) ([]queue.Record, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	// Find the due jobs of the queues and names, oldest due first.
	now := time.Now()
	var due []*memJob
	for _, j := range s.jobs {
		_, named := leases[j.rec.Name]
		if j.state != memFailed && named && slices.Contains(queues, j.rec.Queue) && !j.due.After(now) {
			due = append(due, j)
		}
	}

	slices.SortFunc(due, func(a, b *memJob) int { return cmp.Or(a.due.Compare(b.due), cmp.Compare(a.rec.ID, b.rec.ID)) })

	// Lease up to n of them, each cut as every store cuts it.
	var recs []queue.Record
	for _, j := range due[:min(n, len(due))] {
		j.state, j.due = memRunning, now.Add(leases[j.rec.Name])
		j.rec.Attempts++
		r := j.rec
		r.Payload, r.Traceparent, r.Tracestate = clip(r.Payload), clip(r.Traceparent), clip(r.Tracestate)
		recs = append(recs, r)
	}

	return recs, nil
}

// clip returns s up to MaxPayload+1 bytes.
func clip(s string) string { return s[:min(len(s), queue.MaxPayload+1)] }

// claimed returns r's job while it is still the claim r came from. The
// caller holds mu.
func (s *mem) claimed(r queue.Record) *memJob {
	for _, j := range s.jobs {
		if j.rec.ID == r.ID && j.state == memRunning && j.rec.Attempts == r.Attempts {
			return j
		}
	}

	return nil
}

// end runs f on r's job while r's claim holds.
func (s *mem) end(r queue.Record, f func(j *memJob)) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	j := s.claimed(r)
	if j == nil {
		return false, nil
	}

	f(j)

	return true, nil
}

// Done removes r's job.
func (s *mem) Done(_ context.Context, r queue.Record) (bool, error) {
	return s.end(r, func(j *memJob) {
		s.jobs = slices.DeleteFunc(s.jobs, func(o *memJob) bool { return o == j })
	})
}

// Retry sets r's job due after wait, keeping msg.
func (s *mem) Retry(_ context.Context, r queue.Record, wait time.Duration, msg string) (bool, error) {
	return s.end(r, func(j *memJob) { j.state, j.due, j.rec.LastError = memReady, time.Now().Add(wait), msg })
}

// Fail keeps r's job as failed, with msg.
func (s *mem) Fail(_ context.Context, r queue.Record, msg string) (bool, error) {
	return s.end(r, func(j *memJob) {
		s.fails++
		j.state, j.failed, j.rec.LastError = memFailed, s.fails, msg
	})
}

// PutBack sets r's job due now, its claim not counted.
func (s *mem) PutBack(_ context.Context, r queue.Record) (bool, error) {
	return s.end(r, func(j *memJob) {
		j.state, j.due = memReady, time.Now()
		j.rec.Attempts--
	})
}

// Counts returns the jobs by queue and name, sorted by both.
func (s *mem) Counts(context.Context) ([]queue.Count, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []queue.Count
	for _, j := range s.jobs {
		// Find the job's count, or add it.
		i := slices.IndexFunc(out, func(c queue.Count) bool { return c.Queue == j.rec.Queue && c.Name == j.rec.Name })
		if i < 0 {
			out = append(out, queue.Count{Queue: j.rec.Queue, Name: j.rec.Name})
			i = len(out) - 1
		}

		switch j.state {
		case memReady:
			out[i].Ready++
		case memRunning:
			out[i].Running++
		default:
			out[i].Failed++
		}
	}

	slices.SortFunc(out, func(a, b queue.Count) int { return cmp.Or(cmp.Compare(a.Queue, b.Queue), cmp.Compare(a.Name, b.Name)) })

	return out, nil
}

// Failed returns the n jobs that failed last, newest first.
func (s *mem) Failed(_ context.Context, n int) ([]queue.Record, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var fs []*memJob
	for _, j := range s.jobs {
		if j.state == memFailed {
			fs = append(fs, j)
		}
	}

	slices.SortFunc(fs, func(a, b *memJob) int { return cmp.Compare(b.failed, a.failed) })
	var recs []queue.Record
	for _, j := range fs[:min(n, len(fs))] {
		recs = append(recs, j.rec)
	}

	return recs, nil
}

// Revive sets failed jobs due now, their attempts reset.
func (s *mem) Revive(_ context.Context, id int64, name string) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := int64(0)
	for _, j := range s.jobs {
		if j.state == memFailed && (id == 0 || j.rec.ID == id) && (name == "" || j.rec.Name == name) {
			j.state, j.due, j.rec.Attempts, j.rec.LastError = memReady, time.Now(), 0, ""
			n++
		}
	}

	return n, nil
}

// Drop deletes the failed job with id.
func (s *mem) Drop(_ context.Context, id int64) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := len(s.jobs)
	s.jobs = slices.DeleteFunc(s.jobs, func(j *memJob) bool { return j.rec.ID == id && j.state == memFailed })

	return len(s.jobs) < n, nil
}

// Close does nothing.
func (*mem) Close() error { return nil }
