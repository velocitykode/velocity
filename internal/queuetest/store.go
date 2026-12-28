package queuetest

import (
	"cmp"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"go.vel.build/velocity/queue"
)

// Harness is one store for the store suite, and its clock.
type Harness struct {
	// Store is a new, empty store; the test closes it.
	Store queue.Store
	// Advance moves the store's clock on by d. On a real clock it sleeps.
	Advance func(d time.Duration)
}

// tick is the suite's unit of time: short, as a real clock sleeps it, and
// far above the 1ms the stores count in.
const tick = 300 * time.Millisecond

// Stores runs the store suite on each harness, by name, each test on a new
// store.
func Stores(t *testing.T, harnesses map[string]func(t *testing.T) Harness) {
	tests := map[string]func(t testing.TB, h Harness){
		"PushClaim":  testPushClaim,
		"ClaimLimit": testClaimLimit,
		"Delay":      testStoreDelay,
		"Lease":      testLease,
		"Lifecycle":  testLifecycle,
		"Fence":      testStoreFence,
		"Failed":     testFailedList,
		"Counts":     testCounts,
		"Concurrent": testStoreConcurrent,
		"Queues":     testQueues,
		"Planted":    testPlanted,
	}

	for hn, open := range harnesses {
		t.Run(hn, func(t *testing.T) {
			for name, test := range tests {
				t.Run(name, func(t *testing.T) {
					h := open(t)
					t.Cleanup(func() { h.Store.Close() })
					test(t, h)
				})
			}
		})
	}
}

// rec returns a record of name on queue default with payload as a JSON
// string, as Push takes it.
func rec(name, payload string) queue.Record {
	return queue.Record{Queue: "default", Name: name, Payload: strconv.Quote(payload), Traceparent: "tp-" + payload, Tracestate: "ts-" + payload}
}

// pushed pushes recs, failing t on an error.
func pushed(t testing.TB, s queue.Store, recs ...queue.Record) {
	t.Helper()
	if err := s.Push(t.Context(), recs...); err != nil {
		t.Fatal(err)
	}
}

// claims claims up to n jobs on queue default of the names, each leased
// for lease.
func claims(t testing.TB, s queue.Store, lease time.Duration, n int, names ...string) []queue.Record {
	t.Helper()

	return claimsOn(t, s, []string{"default"}, lease, n, names...)
}

// claimsOn claims up to n jobs on the queues of the names, each leased for
// lease.
func claimsOn(t testing.TB, s queue.Store, queues []string, lease time.Duration, n int, names ...string) []queue.Record {
	t.Helper()
	leases := map[string]time.Duration{}
	for _, name := range names {
		leases[name] = lease
	}

	recs, err := s.Claim(t.Context(), queues, leases, n)
	if err != nil {
		t.Fatal(err)
	}

	return recs
}

// payloads returns the payloads of recs, unquoted.
func payloads(recs []queue.Record) []string {
	var out []string
	for _, r := range recs {
		p, _ := strconv.Unquote(r.Payload)
		out = append(out, p)
	}

	return out
}

// ok fails t unless a fenced call held.
func ok(t testing.TB, held bool, err error) {
	t.Helper()
	if err != nil || !held {
		t.Fatalf("fenced call = %v, %v; want true", held, err)
	}
}

// testPushClaim checks that a claim returns due jobs of its names, oldest
// first, with their fields and the claim counted, and not again while
// leased.
func testPushClaim(t testing.TB, h Harness) {
	pushed(t, h.Store, rec("x", "a"), rec("x", "b"), rec("y", "c"))
	got := claims(t, h.Store, time.Hour, 10, "x")
	if fmt.Sprint(payloads(got)) != "[a b]" || got[0].ID == got[1].ID || got[0].ID == 0 {
		t.Fatalf("claimed %+v", got)
	}

	if r := got[0]; r.Name != "x" || r.Attempts != 1 || r.Traceparent != "tp-a" || r.Tracestate != "ts-a" {
		t.Fatalf("record = %+v", r)
	}

	if again := claims(t, h.Store, time.Hour, 10, "x"); len(again) != 0 {
		t.Fatalf("leased jobs claimed again: %+v", again)
	}

	if y := claims(t, h.Store, time.Hour, 10, "x", "y"); fmt.Sprint(payloads(y)) != "[c]" {
		t.Fatalf("claimed %+v", y)
	}
}

// testClaimLimit checks that a claim takes at most n jobs.
func testClaimLimit(t testing.TB, h Harness) {
	pushed(t, h.Store, rec("x", "a"), rec("x", "b"), rec("x", "c"))
	if got := claims(t, h.Store, time.Hour, 2, "x"); fmt.Sprint(payloads(got)) != "[a b]" {
		t.Fatalf("first claim %+v", got)
	}

	if got := claims(t, h.Store, time.Hour, 2, "x"); fmt.Sprint(payloads(got)) != "[c]" {
		t.Fatalf("second claim %+v", got)
	}
}

// testStoreDelay checks that a delayed job is due only after its Delay.
func testStoreDelay(t testing.TB, h Harness) {
	r := rec("x", "a")
	r.Delay = 2 * tick
	pushed(t, h.Store, r)
	if got := claims(t, h.Store, time.Hour, 1, "x"); len(got) != 0 {
		t.Fatal("a delayed job was due at once")
	}

	h.Advance(3 * tick)
	if got := claims(t, h.Store, time.Hour, 1, "x"); len(got) != 1 {
		t.Fatal("a delayed job was not due after its Delay")
	}
}

// testLease checks that a job whose lease ended is claimed again, its
// attempts counted, and that the old claim can no longer end it.
func testLease(t testing.TB, h Harness) {
	pushed(t, h.Store, rec("x", "a"))
	first := claims(t, h.Store, tick, 1, "x")[0]
	h.Advance(2 * tick)
	second := claims(t, h.Store, time.Hour, 1, "x")
	if len(second) != 1 || second[0].ID != first.ID || second[0].Attempts != 2 {
		t.Fatalf("after the lease: %+v", second)
	}

	if held, err := h.Store.Done(t.Context(), first); held || err != nil {
		t.Fatalf("Done of the old claim = %v, %v", held, err)
	}

	held, err := h.Store.Done(t.Context(), second[0])
	ok(t, held, err)
}

// testLifecycle checks Retry, Fail, Revive, PutBack and Done in turn.
func testLifecycle(t testing.TB, h Harness) {
	ctx := t.Context()
	pushed(t, h.Store, rec("x", "a"))

	// Retry: due again after its wait.
	r := claims(t, h.Store, time.Hour, 1, "x")[0]
	held, err := h.Store.Retry(ctx, r, 2*tick, "boom")
	ok(t, held, err)
	if got := claims(t, h.Store, time.Hour, 1, "x"); len(got) != 0 {
		t.Fatal("a retried job was due before its wait")
	}

	h.Advance(3 * tick)
	r = claims(t, h.Store, time.Hour, 1, "x")[0]
	if r.Attempts != 2 {
		t.Fatalf("attempts %d after a retry, want 2", r.Attempts)
	}

	// Fail: listed with its last error, never claimed.
	held, err = h.Store.Fail(ctx, r, "bad")
	ok(t, held, err)
	failed, err := h.Store.Failed(ctx, 10)
	if err != nil || len(failed) != 1 || failed[0].ID != r.ID || failed[0].Name != "x" || failed[0].Attempts != 2 || failed[0].LastError != "bad" {
		t.Fatalf("Failed = %+v, %v", failed, err)
	}

	if got := claims(t, h.Store, time.Hour, 1, "x"); len(got) != 0 {
		t.Fatal("a failed job was claimed")
	}

	// Revive: due now, attempts reset.
	if n, err := h.Store.Revive(ctx, r.ID, ""); n != 1 || err != nil {
		t.Fatalf("Revive = %d, %v", n, err)
	}

	r = claims(t, h.Store, time.Hour, 1, "x")[0]
	if r.Attempts != 1 {
		t.Fatalf("attempts %d after Revive, want 1", r.Attempts)
	}

	// PutBack: due now, the claim not counted.
	held, err = h.Store.PutBack(ctx, r)
	ok(t, held, err)
	r = claims(t, h.Store, time.Hour, 1, "x")[0]
	if r.Attempts != 1 {
		t.Fatalf("attempts %d after PutBack, want 1", r.Attempts)
	}

	held, err = h.Store.Done(ctx, r)
	ok(t, held, err)
	if cs, err := h.Store.Counts(ctx); len(cs) != 0 || err != nil {
		t.Fatalf("Counts after Done = %+v, %v", cs, err)
	}
}

// testStoreFence checks that each call that ends a claim does nothing for
// a claim that no longer holds.
func testStoreFence(t testing.TB, h Harness) {
	ctx := t.Context()
	pushed(t, h.Store, rec("x", "a"))
	r := claims(t, h.Store, time.Hour, 1, "x")[0]
	stale := r
	stale.Attempts++
	for name, call := range map[string]func(queue.Record) (bool, error){
		"Done":    func(r queue.Record) (bool, error) { return h.Store.Done(ctx, r) },
		"Retry":   func(r queue.Record) (bool, error) { return h.Store.Retry(ctx, r, tick, "x") },
		"Fail":    func(r queue.Record) (bool, error) { return h.Store.Fail(ctx, r, "x") },
		"PutBack": func(r queue.Record) (bool, error) { return h.Store.PutBack(ctx, r) },
	} {
		if held, err := call(stale); held || err != nil {
			t.Errorf("%s of a stale claim = %v, %v", name, held, err)
		}
	}

	// Ended once, the claim ends no more.
	held, err := h.Store.Done(ctx, r)
	ok(t, held, err)
	if held, err := h.Store.Retry(ctx, r, tick, "x"); held || err != nil {
		t.Fatalf("Retry after Done = %v, %v", held, err)
	}
}

// failAll claims every job of the names and fails each, in claim order.
func failAll(t testing.TB, s queue.Store, names ...string) []queue.Record {
	t.Helper()
	recs := claims(t, s, time.Hour, 100, names...)
	for _, r := range recs {
		held, err := s.Fail(t.Context(), r, "bad "+payloads([]queue.Record{r})[0])
		ok(t, held, err)
	}

	return recs
}

// testFailedList checks the failed list's order, Revive by name and for
// all, and Drop.
func testFailedList(t testing.TB, h Harness) {
	ctx := t.Context()
	pushed(t, h.Store, rec("x", "a"), rec("x", "b"), rec("y", "c"))
	failAll(t, h.Store, "x", "y")

	// Newest first, at most n.
	got, err := h.Store.Failed(ctx, 2)
	if err != nil || fmt.Sprint(payloadsOf(got)) != "[bad c bad b]" {
		t.Fatalf("Failed(2) = %+v, %v", got, err)
	}

	// Revive by name, then the rest, then nothing.
	if n, err := h.Store.Revive(ctx, 0, "y"); n != 1 || err != nil {
		t.Fatalf("Revive y = %d, %v", n, err)
	}

	if n, err := h.Store.Revive(ctx, 0, ""); n != 2 || err != nil {
		t.Fatalf("Revive all = %d, %v", n, err)
	}

	if n, err := h.Store.Revive(ctx, 999, ""); n != 0 || err != nil {
		t.Fatalf("Revive 999 = %d, %v", n, err)
	}

	// Drop deletes a failed job only.
	recs := failAll(t, h.Store, "x")
	pushed(t, h.Store, rec("z", "d"))
	ready := claims(t, h.Store, time.Hour, 1, "z")[0]
	if held, err := h.Store.Drop(ctx, ready.ID); held || err != nil {
		t.Fatalf("Drop of a running job = %v, %v", held, err)
	}

	held, err := h.Store.Drop(ctx, recs[0].ID)
	ok(t, held, err)
	if held, err := h.Store.Drop(ctx, recs[0].ID); held || err != nil {
		t.Fatalf("second Drop = %v, %v", held, err)
	}

	if n, err := h.Store.Revive(ctx, recs[1].ID, "y"); n != 0 || err != nil {
		t.Fatalf("Revive of an x job by name y = %d, %v", n, err)
	}
}

// payloadsOf returns the last errors of recs.
func payloadsOf(recs []queue.Record) []string {
	var out []string
	for _, r := range recs {
		out = append(out, r.LastError)
	}

	return out
}

// testCounts checks the counts by name and state.
func testCounts(t testing.TB, h Harness) {
	ctx := t.Context()
	if cs, err := h.Store.Counts(ctx); len(cs) != 0 || err != nil {
		t.Fatalf("Counts of an empty store = %+v, %v", cs, err)
	}

	pushed(t, h.Store, rec("y", "a"), rec("y", "b"), rec("y", "c"), rec("x", "d"))
	claims(t, h.Store, time.Hour, 1, "y")
	failAll(t, h.Store, "x")
	cs, err := h.Store.Counts(ctx)
	want := []queue.Count{{Queue: "default", Name: "x", Failed: 1}, {Queue: "default", Name: "y", Ready: 2, Running: 1}}
	if err != nil || !slices.Equal(cs, want) {
		t.Fatalf("Counts = %+v, %v; want %+v", cs, err, want)
	}
}

// testStoreConcurrent checks that claims from many goroutines take each job
// once.
func testStoreConcurrent(t testing.TB, h Harness) {
	const jobs = 200
	recs := make([]queue.Record, jobs)
	for i := range recs {
		recs[i] = rec("x", fmt.Sprint(i))
	}

	pushed(t, h.Store, recs...)
	var mu sync.Mutex
	seen := map[int64]int{}
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for {
				got, err := h.Store.Claim(t.Context(), []string{"default"}, map[string]time.Duration{"x": time.Hour}, 5)
				if err != nil || len(got) == 0 {
					return
				}

				mu.Lock()
				for _, r := range got {
					seen[r.ID]++
				}

				mu.Unlock()
			}
		})
	}

	wg.Wait()
	if len(seen) != jobs {
		t.Fatalf("claimed %d of %d jobs", len(seen), jobs)
	}

	for id, n := range seen {
		if n != 1 {
			t.Fatalf("job %d claimed %d times", id, n)
		}
	}
}

// on returns rec moved to queue q.
func on(q string, r queue.Record) queue.Record {
	r.Queue = q

	return r
}

// testQueues checks that a claim takes jobs from its queues only, that
// each job keeps its queue through retry, failure and revive, and that the
// counts and the failed list name it.
func testQueues(t testing.TB, h Harness) {
	ctx := t.Context()
	pushed(t, h.Store, on("billing", rec("x", "a")), on("mail", rec("x", "b")), on("billing", rec("y", "c")))

	// A claim of mail takes mail's job only, even for every name.
	got := claimsOn(t, h.Store, []string{"mail"}, time.Hour, 10, "x", "y")
	if fmt.Sprint(payloads(got)) != "[b]" || got[0].Queue != "mail" {
		t.Fatalf("claim of mail = %+v", got)
	}

	// A claim of billing takes its jobs of the names asked only.
	got = claimsOn(t, h.Store, []string{"billing"}, time.Hour, 10, "x")
	if fmt.Sprint(payloads(got)) != "[a]" || got[0].Queue != "billing" {
		t.Fatalf("claim of billing x = %+v", got)
	}

	// A retried job comes back on its own queue.
	held, err := h.Store.Retry(ctx, got[0], 0, "again")
	ok(t, held, err)
	if got := claimsOn(t, h.Store, []string{"mail", "other"}, time.Hour, 10, "x", "y"); len(got) != 0 {
		t.Fatalf("claim of mail after retry = %+v", got)
	}

	got = claimsOn(t, h.Store, []string{"billing", "mail"}, time.Hour, 10, "x", "y")
	slices.SortFunc(got, func(a, b queue.Record) int { return cmp.Compare(a.Name, b.Name) })
	if fmt.Sprint(payloads(got)) != "[a c]" || got[0].Queue != "billing" || got[1].Queue != "billing" {
		t.Fatalf("claim of both = %+v", got)
	}

	// The counts and the failed list name the queue.
	held, err = h.Store.Fail(ctx, got[0], "bad")
	ok(t, held, err)
	cs, err := h.Store.Counts(ctx)
	want := []queue.Count{{Queue: "billing", Name: "x", Failed: 1}, {Queue: "billing", Name: "y", Running: 1}, {Queue: "mail", Name: "x", Running: 1}}
	if err != nil || !slices.Equal(cs, want) {
		t.Fatalf("Counts = %+v, %v; want %+v", cs, err, want)
	}

	failed, err := h.Store.Failed(ctx, 10)
	if err != nil || len(failed) != 1 || failed[0].Queue != "billing" || failed[0].Name != "x" {
		t.Fatalf("Failed = %+v, %v", failed, err)
	}

	// Revive by name puts the job back on its own queue.
	if n, err := h.Store.Revive(ctx, 0, "x"); n != 1 || err != nil {
		t.Fatalf("Revive x = %d, %v", n, err)
	}

	if got := claimsOn(t, h.Store, []string{"mail"}, time.Hour, 10, "x"); len(got) != 0 {
		t.Fatalf("claim of mail after revive = %+v", got)
	}

	got = claimsOn(t, h.Store, []string{"billing"}, time.Hour, 10, "x")
	if fmt.Sprint(payloads(got)) != "[a]" || got[0].Attempts != 1 {
		t.Fatalf("claim of billing after revive = %+v", got)
	}

	// Drop deletes a failed job on any queue.
	held, err = h.Store.Fail(ctx, got[0], "bad")
	ok(t, held, err)
	held, err = h.Store.Drop(ctx, got[0].ID)
	ok(t, held, err)
	if failed, err := h.Store.Failed(ctx, 10); len(failed) != 0 || err != nil {
		t.Fatalf("Failed after Drop = %+v, %v", failed, err)
	}
}

// testPlanted checks that a stored job far over MaxPayload, as a write to
// the store itself can leave, is claimed with the rest of its batch, its
// payload and trace headers cut short of their whole length, so the workers
// fail it alone and the other jobs run.
func testPlanted(t testing.TB, h Harness) {
	big := strconv.Quote(strings.Repeat("x", 5<<20))
	pushed(t, h.Store, queue.Record{Queue: "default", Name: "a", Payload: big, Traceparent: big, Tracestate: big}, rec("a", "good"))
	got := claims(t, h.Store, time.Minute, 2, "a")
	if len(got) != 2 {
		t.Fatalf("claimed %d jobs, want 2", len(got))
	}

	// The payload is cut over MaxPayload, at 64*MaxPayload+1 on Postgres,
	// whose jsonb gives JSON back longer; the trace headers at MaxPayload+1.
	want := big[:queue.MaxPayload+1]
	r := got[0]
	if n := len(r.Payload); n <= queue.MaxPayload || n > 64*queue.MaxPayload+1 || r.Payload != big[:n] || r.Traceparent != want || r.Tracestate != want {
		t.Errorf("planted job = payload %d, traceparent %d, tracestate %d bytes; want over %d and cut", len(r.Payload), len(r.Traceparent), len(r.Tracestate), queue.MaxPayload)
	}

	if got[1].Payload != strconv.Quote("good") {
		t.Errorf("second job = %q, want the good one whole", got[1].Payload)
	}
}
