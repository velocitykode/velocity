package queuetest

import (
	"context"
	"slices"
	"sync"
	"testing"
	"time"

	"go.vel.build/velocity/queue"
)

// bad is a store with some of its calls swapped for wrong ones.
type bad struct {
	queue.Store
	push   func(s queue.Store, ctx context.Context, recs ...queue.Record) error
	claim  func(s queue.Store, ctx context.Context, queues []string, leases map[string]time.Duration, n int) ([]queue.Record, error)
	done   func(s queue.Store, ctx context.Context, r queue.Record) (bool, error)
	retry  func(s queue.Store, ctx context.Context, r queue.Record, wait time.Duration, msg string) (bool, error)
	fail   func(s queue.Store, ctx context.Context, r queue.Record, msg string) (bool, error)
	counts func(s queue.Store, ctx context.Context) ([]queue.Count, error)
	failed func(s queue.Store, ctx context.Context, n int) ([]queue.Record, error)
	revive func(s queue.Store, ctx context.Context, id int64, name string) (int64, error)
	drop   func(s queue.Store, ctx context.Context, id int64) (bool, error)
}

// Push adds recs, or does what push says.
func (b *bad) Push(ctx context.Context, recs ...queue.Record) error {
	if b.push != nil {
		return b.push(b.Store, ctx, recs...)
	}

	return b.Store.Push(ctx, recs...)
}

// Claim claims jobs, or does what claim says.
func (b *bad) Claim(ctx context.Context, queues []string, leases map[string]time.Duration, n int) ([]queue.Record, error) {
	if b.claim != nil {
		return b.claim(b.Store, ctx, queues, leases, n)
	}

	return b.Store.Claim(ctx, queues, leases, n)
}

// Done ends r, or does what done says.
func (b *bad) Done(ctx context.Context, r queue.Record) (bool, error) {
	if b.done != nil {
		return b.done(b.Store, ctx, r)
	}

	return b.Store.Done(ctx, r)
}

// Retry sets r due again, or does what retry says.
func (b *bad) Retry(ctx context.Context, r queue.Record, wait time.Duration, msg string) (bool, error) {
	if b.retry != nil {
		return b.retry(b.Store, ctx, r, wait, msg)
	}

	return b.Store.Retry(ctx, r, wait, msg)
}

// Fail keeps r as failed, or does what fail says.
func (b *bad) Fail(ctx context.Context, r queue.Record, msg string) (bool, error) {
	if b.fail != nil {
		return b.fail(b.Store, ctx, r, msg)
	}

	return b.Store.Fail(ctx, r, msg)
}

// Counts counts the jobs, or does what counts says.
func (b *bad) Counts(ctx context.Context) ([]queue.Count, error) {
	if b.counts != nil {
		return b.counts(b.Store, ctx)
	}

	return b.Store.Counts(ctx)
}

// Failed lists failed jobs, or does what failed says.
func (b *bad) Failed(ctx context.Context, n int) ([]queue.Record, error) {
	if b.failed != nil {
		return b.failed(b.Store, ctx, n)
	}

	return b.Store.Failed(ctx, n)
}

// Revive revives failed jobs, or does what revive says.
func (b *bad) Revive(ctx context.Context, id int64, name string) (int64, error) {
	if b.revive != nil {
		return b.revive(b.Store, ctx, id, name)
	}

	return b.Store.Revive(ctx, id, name)
}

// Drop deletes a failed job, or does what drop says.
func (b *bad) Drop(ctx context.Context, id int64) (bool, error) {
	if b.drop != nil {
		return b.drop(b.Store, ctx, id)
	}

	return b.Store.Drop(ctx, id)
}

// args are a claim's arguments.
type args struct {
	queues []string
	leases map[string]time.Duration
	n      int
}

// claimWith returns a bad store whose claims change their arguments with
// pre and their records with post, each told which claim it is, from 1.
func claimWith(pre func(a *args), post func(s queue.Store, call int, got []queue.Record) []queue.Record) func() *bad {
	return func() *bad {
		var mu sync.Mutex
		calls := 0

		return &bad{claim: func(s queue.Store, ctx context.Context, queues []string, leases map[string]time.Duration, n int) ([]queue.Record, error) {
			// Change the arguments, then claim.
			a := args{queues, leases, n}
			if pre != nil {
				pre(&a)
			}

			got, err := s.Claim(ctx, a.queues, a.leases, a.n)
			if err != nil || post == nil {
				return got, err
			}

			// Change the records, told which claim this is.
			mu.Lock()
			calls++
			call := calls
			mu.Unlock()

			return post(s, call, got), nil
		}}
	}
}

// onClaim returns a bad store whose claim number call has its records
// changed by f.
func onClaim(call int, f func(got []queue.Record) []queue.Record) func() *bad {
	return claimWith(nil, func(_ queue.Store, c int, got []queue.Record) []queue.Record {
		if c == call {
			return f(got)
		}

		return got
	})
}

// attempts sets the attempts of each of got to n.
func attempts(n int) func(got []queue.Record) []queue.Record {
	return func(got []queue.Record) []queue.Record {
		for i := range got {
			got[i].Attempts = n
		}

		return got
	}
}

// storeCase is one store test run on a store that gets one thing wrong.
type storeCase struct {
	test func(t testing.TB, h Harness)
	bad  func() *bad
	want []string
}

// fake is a count no store holds.
var fake = queue.Count{Queue: "default", Name: "ghost", Ready: 1}

// storeCases are the store suite's checks, each failed by a store.
var storeCases = map[string]storeCase{
	// Each test passes a store that gets nothing wrong.
	"PushClaim ok":  {test: testPushClaim},
	"ClaimLimit ok": {test: testClaimLimit},
	"Delay ok":      {test: testStoreDelay},
	"Lease ok":      {test: testLease},
	"Lifecycle ok":  {test: testLifecycle},
	"Fence ok":      {test: testStoreFence},
	"Failed ok":     {test: testFailedList},
	"Counts ok":     {test: testCounts},
	"Concurrent ok": {test: testStoreConcurrent},
	"Queues ok":     {test: testQueues},
	"Planted ok":    {test: testPlanted},

	// The helpers fail on an error.
	"push error": {test: testPushClaim, bad: func() *bad {
		return &bad{push: func(queue.Store, context.Context, ...queue.Record) error { return errBroken }}
	}, want: []string{"broken"}},
	"claim error": {test: testPushClaim, bad: func() *bad {
		return &bad{claim: func(queue.Store, context.Context, []string, map[string]time.Duration, int) ([]queue.Record, error) {
			return nil, errBroken
		}}
	}, want: []string{"broken"}},

	// PushClaim.
	"PushClaim order": {test: testPushClaim, bad: onClaim(1, func(got []queue.Record) []queue.Record {
		slices.Reverse(got)
		return got
	}), want: []string{"claimed [{"}},
	"PushClaim fields": {test: testPushClaim, bad: onClaim(1, attempts(0)), want: []string{"record = "}},
	"PushClaim lease": {test: testPushClaim, bad: claimWith(nil, func(s queue.Store, _ int, got []queue.Record) []queue.Record {
		for _, r := range got {
			s.PutBack(context.Background(), r)
		}

		return got
	}), want: []string{"leased jobs claimed again"}},
	"PushClaim names": {test: testPushClaim, bad: onClaim(3, func([]queue.Record) []queue.Record { return nil }), want: []string{"claimed []"}},

	// ClaimLimit.
	"ClaimLimit n":    {test: testClaimLimit, bad: claimWith(func(a *args) { a.n++ }, nil), want: []string{"first claim"}},
	"ClaimLimit rest": {test: testClaimLimit, bad: onClaim(2, func([]queue.Record) []queue.Record { return nil }), want: []string{"second claim"}},

	// Delay.
	"Delay ignored": {test: testStoreDelay, bad: func() *bad {
		return &bad{push: func(s queue.Store, ctx context.Context, recs ...queue.Record) error {
			for i := range recs {
				recs[i].Delay = 0
			}

			return s.Push(ctx, recs...)
		}}
	}, want: []string{"a delayed job was due at once"}},
	"Delay never": {test: testStoreDelay, bad: func() *bad {
		return &bad{push: func(s queue.Store, ctx context.Context, recs ...queue.Record) error {
			for i := range recs {
				recs[i].Delay = time.Hour
			}

			return s.Push(ctx, recs...)
		}}
	}, want: []string{"a delayed job was not due after its Delay"}},

	// Lease.
	"Lease kept": {test: testLease, bad: claimWith(func(a *args) {
		for name := range a.leases {
			a.leases[name] = time.Hour
		}
	}, nil), want: []string{"after the lease: []"}},
	"Lease fence": {test: testLease, bad: func() *bad {
		return &bad{done: func(queue.Store, context.Context, queue.Record) (bool, error) { return true, nil }}
	}, want: []string{"Done of the old claim = true"}},
	"Lease done": {test: testLease, bad: func() *bad {
		return &bad{done: func(queue.Store, context.Context, queue.Record) (bool, error) { return false, nil }}
	}, want: []string{"fenced call = false, <nil>; want true"}},

	// Lifecycle.
	"Lifecycle retry wait": {test: testLifecycle, bad: func() *bad {
		return &bad{retry: func(s queue.Store, ctx context.Context, r queue.Record, _ time.Duration, msg string) (bool, error) {
			return s.Retry(ctx, r, 0, msg)
		}}
	}, want: []string{"a retried job was due before its wait"}},
	"Lifecycle retry attempts": {test: testLifecycle, bad: onClaim(3, attempts(9)), want: []string{"attempts 9 after a retry"}},
	"Lifecycle failed list": {test: testLifecycle, bad: func() *bad {
		return &bad{failed: func(queue.Store, context.Context, int) ([]queue.Record, error) { return nil, nil }}
	}, want: []string{"Failed = []"}},
	"Lifecycle failed claimed": {test: testLifecycle, bad: claimWith(nil, func(s queue.Store, _ int, got []queue.Record) []queue.Record {
		if len(got) == 0 {
			got, _ = s.Failed(context.Background(), 10)
		}

		return got
	}), want: []string{"a failed job was claimed"}},
	"Lifecycle revive": {test: testLifecycle, bad: func() *bad {
		return &bad{revive: func(queue.Store, context.Context, int64, string) (int64, error) { return 0, nil }}
	}, want: []string{"Revive = 0"}},
	"Lifecycle revive attempts":  {test: testLifecycle, bad: onClaim(5, attempts(9)), want: []string{"attempts 9 after Revive"}},
	"Lifecycle putback attempts": {test: testLifecycle, bad: onClaim(6, attempts(9)), want: []string{"attempts 9 after PutBack"}},
	"Lifecycle counts": {test: testLifecycle, bad: func() *bad {
		return &bad{counts: func(queue.Store, context.Context) ([]queue.Count, error) { return []queue.Count{fake}, nil }}
	}, want: []string{"Counts after Done"}},

	// Fence.
	"Fence stale": {test: testStoreFence, bad: func() *bad {
		return &bad{done: func(s queue.Store, ctx context.Context, r queue.Record) (bool, error) {
			s.Done(ctx, r)

			return true, nil
		}}
	}, want: []string{"Done of a stale claim = true"}},
	"Fence after done": {test: testStoreFence, bad: func() *bad {
		return &bad{retry: func(queue.Store, context.Context, queue.Record, time.Duration, string) (bool, error) {
			return true, nil
		}}
	}, want: []string{"Retry of a stale claim = true", "Retry after Done = true"}},

	// Failed.
	"Failed order": {test: testFailedList, bad: func() *bad {
		return &bad{failed: func(s queue.Store, ctx context.Context, n int) ([]queue.Record, error) {
			got, err := s.Failed(ctx, n)
			slices.Reverse(got)

			return got, err
		}}
	}, want: []string{"Failed(2) = "}},
	"Failed revive name": {test: testFailedList, bad: reviveWhen(func(id int64, name string) bool { return name == "y" }), want: []string{"Revive y = 0"}},
	"Failed revive all":  {test: testFailedList, bad: reviveWhen(func(id int64, name string) bool { return id == 0 && name == "" }), want: []string{"Revive all = 0"}},
	"Failed revive 999": {test: testFailedList, bad: func() *bad {
		return &bad{revive: func(s queue.Store, ctx context.Context, id int64, name string) (int64, error) {
			if id == 999 {
				return 1, nil
			}

			return s.Revive(ctx, id, name)
		}}
	}, want: []string{"Revive 999 = 1"}},
	"Failed drop running": {test: testFailedList, bad: func() *bad {
		return &bad{drop: func(queue.Store, context.Context, int64) (bool, error) { return true, nil }}
	}, want: []string{"Drop of a running job = true"}},
	"Failed drop twice": {test: testFailedList, bad: func() *bad {
		dropped := map[int64]bool{}

		return &bad{drop: func(s queue.Store, ctx context.Context, id int64) (bool, error) {
			if dropped[id] {
				return true, nil
			}

			held, err := s.Drop(ctx, id)
			dropped[id] = held

			return held, err
		}}
	}, want: []string{"second Drop = true"}},
	"Failed revive other name": {test: testFailedList, bad: func() *bad {
		return &bad{revive: func(s queue.Store, ctx context.Context, id int64, name string) (int64, error) {
			if id != 0 && name != "" {
				return 1, nil
			}

			return s.Revive(ctx, id, name)
		}}
	}, want: []string{"Revive of an x job by name y = 1"}},

	// Counts.
	"Counts empty": {test: testCounts, bad: func() *bad {
		return &bad{counts: func(queue.Store, context.Context) ([]queue.Count, error) { return []queue.Count{fake}, nil }}
	}, want: []string{"Counts of an empty store"}},
	"Counts wrong": {test: testCounts, bad: dropFirstCount, want: []string{"Counts = "}},

	// Concurrent.
	"Concurrent lost": {test: testStoreConcurrent, bad: claimWith(nil, func(_ queue.Store, call int, got []queue.Record) []queue.Record {
		if call > 1 {
			return nil
		}

		return got
	}), want: []string{"claimed 5 of 200 jobs"}},
	"Concurrent twice": {test: testStoreConcurrent, bad: claimWith(nil, func(_ queue.Store, _ int, got []queue.Record) []queue.Record {
		return append(got, got...)
	}), want: []string{"job "}},

	// Queues.
	"Queues mail": {test: testQueues, bad: claimWith(func(a *args) { a.queues = []string{"billing", "mail"} }, nil), want: []string{"claim of mail = "}},
	"Queues names": {test: testQueues, bad: claimWith(func(a *args) {
		a.leases = map[string]time.Duration{"x": time.Hour, "y": time.Hour}
	}, nil), want: []string{"claim of billing x = "}},
	"Queues retry": {test: testQueues, bad: claimWith(func(a *args) {
		if slices.Contains(a.queues, "other") {
			a.queues = append(a.queues, "billing")
		}
	}, nil), want: []string{"claim of mail after retry = "}},
	"Queues both":   {test: testQueues, bad: onClaim(4, func(got []queue.Record) []queue.Record { return got[:1] }), want: []string{"claim of both = "}},
	"Queues counts": {test: testQueues, bad: dropFirstCount, want: []string{"Counts = "}},
	"Queues failed": {test: testQueues, bad: func() *bad {
		return &bad{failed: func(queue.Store, context.Context, int) ([]queue.Record, error) { return nil, nil }}
	}, want: []string{"Failed = []"}},
	"Queues revive": {test: testQueues, bad: reviveWhen(func(_ int64, name string) bool { return name == "x" }), want: []string{"Revive x = 0"}},
	"Queues mail after revive": {test: testQueues, bad: onClaim(5, func([]queue.Record) []queue.Record {
		return []queue.Record{{Queue: "mail"}}
	}), want: []string{"claim of mail after revive = "}},
	"Queues billing after revive": {test: testQueues, bad: onClaim(6, attempts(9)), want: []string{"claim of billing after revive = "}},
	"Queues failed after drop": {test: testQueues, bad: func() *bad {
		return &bad{failed: func(s queue.Store, ctx context.Context, n int) ([]queue.Record, error) {
			got, err := s.Failed(ctx, n)
			if len(got) == 0 {
				got = []queue.Record{{Queue: "billing"}}
			}

			return got, err
		}}
	}, want: []string{"Failed after Drop = "}},

	// Planted.
	"Planted batch": {test: testPlanted, bad: claimWith(func(a *args) { a.n = 1 }, nil), want: []string{"claimed 1 jobs, want 2"}},
	"Planted cut": {test: testPlanted, bad: onClaim(1, func(got []queue.Record) []queue.Record {
		got[0].Traceparent = ""
		return got
	}), want: []string{"planted job = "}},
	"Planted good": {test: testPlanted, bad: onClaim(1, func(got []queue.Record) []queue.Record {
		got[1].Payload = `"bad"`
		return got
	}), want: []string{"second job = "}},
}

// reviveWhen returns a bad store whose Revive revives nothing when when
// holds.
func reviveWhen(when func(id int64, name string) bool) func() *bad {
	return func() *bad {
		return &bad{revive: func(s queue.Store, ctx context.Context, id int64, name string) (int64, error) {
			if when(id, name) {
				return 0, nil
			}

			return s.Revive(ctx, id, name)
		}}
	}
}

// dropFirstCount returns a bad store whose Counts leaves out the first
// count.
func dropFirstCount() *bad {
	return &bad{counts: func(s queue.Store, ctx context.Context) ([]queue.Count, error) {
		cs, err := s.Counts(ctx)
		if len(cs) > 0 {
			cs = cs[1:]
		}

		return cs, err
	}}
}

// TestStoresNotices checks that each store test passes a store that gets
// nothing wrong, and fails one that gets its check wrong.
func TestStoresNotices(t *testing.T) {
	for name, c := range storeCases {
		t.Run(name, func(t *testing.T) {
			got := recordSynced(t, memory, func(t testing.TB, s queue.Store) {
				// The store, made wrong where the case says.
				b := &bad{}
				if c.bad != nil {
					b = c.bad()
				}

				b.Store = s
				c.test(t, Harness{Store: b, Advance: time.Sleep})
			})
			if !prefixed(got, c.want) {
				t.Errorf("got %q, want %q", got, c.want)
			}
		})
	}
}
