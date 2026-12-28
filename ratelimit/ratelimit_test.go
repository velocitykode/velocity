package ratelimit

import (
	"context"
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// t0 is the start time of the tests that set the clock by hand.
var t0 = time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)

// stepStore is a Store in a map that runs Limit.Step on nanoseconds since
// 1970, as a Store for many servers does.
type stepStore struct {
	// mu makes each Take one step.
	mu sync.Mutex
	// tats maps each key to its TAT.
	tats map[string]int64
	// base is 1970, the time TATs count from.
	base time.Time
}

// newStepStore returns an empty stepStore.
func newStepStore() *stepStore { return &stepStore{tats: map[string]int64{}, base: time.Unix(0, 0)} }

// Take counts one request of key at now under l, as Store says.
func (s *stepStore) Take(_ context.Context, key string, now time.Time, l Limit) (time.Duration, error) {
	t := int64(now.Sub(s.base))
	s.mu.Lock()
	defer s.mu.Unlock()

	tat, ok := s.tats[key]
	if !ok {
		tat = t
	}

	tat, wait, err := l.Step(tat, t)
	if err != nil {
		return 0, err
	}

	if wait == 0 {
		s.tats[key] = tat
	}

	return time.Duration(wait), nil
}

// take calls m.Take and fails the test on an error.
func take(t *testing.T, m Store, key string, now time.Time, l Limit) time.Duration {
	t.Helper()
	wait, err := m.Take(t.Context(), key, now, l)
	if err != nil {
		t.Fatal(err)
	}

	return wait
}

// Each bad limit is refused by New and by Take.
func TestLimitInvalid(t *testing.T) {
	bad := []Limit{
		{},
		{Rate: 0, Per: time.Second, Burst: 1},
		{Rate: -1, Per: time.Second, Burst: 1},
		{Rate: 1, Per: 0, Burst: 1},
		{Rate: 1, Per: -time.Second, Burst: 1},
		{Rate: 1, Per: time.Second, Burst: 0},
		{Rate: 1, Per: time.Second, Burst: -5},
		{Rate: 1, Per: math.MaxInt64, Burst: 3},
		{Rate: 1, Per: time.Hour, Burst: math.MaxInt},
		{Rate: 1, Per: math.MaxInt64 / 4, Burst: 5},
	}
	for _, l := range bad {
		if _, err := New(Config{Name: "test", Limit: l}, newStepStore()); err == nil {
			t.Errorf("New(%+v) = nil error", l)
		}

		if _, err := newStepStore().Take(t.Context(), "k", t0, l); err == nil {
			t.Errorf("Take(%+v) = nil error", l)
		}
	}
}

// The interval is Per/Rate rounded up, and the tolerance is Burst-1 of them.
func TestLimitGCRA(t *testing.T) {
	cases := []struct {
		l                   Limit
		interval, tolerance int64
	}{
		{Limit{Rate: 1, Per: time.Second, Burst: 1}, 1e9, 0},
		{Limit{Rate: 10, Per: time.Second, Burst: 5}, 1e8, 4e8},
		{Limit{Rate: 3, Per: time.Second, Burst: 2}, 333_333_334, 333_333_334},
		{Limit{Rate: math.MaxInt, Per: 1, Burst: 3}, 1, 2},
		{Limit{Rate: 1, Per: math.MaxInt64, Burst: 1}, math.MaxInt64, 0},
	}
	for _, c := range cases {
		i, tol, err := c.l.gcra()
		if err != nil || i != c.interval || tol != c.tolerance {
			t.Errorf("%+v.gcra() = %d, %d, %v; want %d, %d", c.l, i, tol, err, c.interval, c.tolerance)
		}
	}
}

// step holds the wait at math.MaxInt64, and refuses a request whose TAT
// would pass the int64 range, so time at the end of the range never admits.
func TestStepEdges(t *testing.T) {
	cases := []struct{ tat, now, interval, tolerance, wantTAT, wantWait int64 }{
		{math.MaxInt64, math.MinInt64, 1, 5, math.MaxInt64, math.MaxInt64},
		{math.MaxInt64 - 1, -1, 1, 5, math.MaxInt64 - 1, math.MaxInt64 - 5},
		{math.MaxInt64 - 100, math.MaxInt64 - 200, 10, 0, math.MaxInt64 - 100, 100},
		{math.MaxInt64 - 5, math.MaxInt64 - 200, 10, 0, math.MaxInt64 - 5, math.MaxInt64},
		{0, math.MaxInt64, 1, 0, math.MaxInt64, math.MaxInt64},
		{0, math.MaxInt64 - 10, 10, 0, math.MaxInt64, 0},
		{0, math.MaxInt64 - 10, 11, 0, math.MaxInt64 - 10, math.MaxInt64},
		{-5, -2, 3, 0, 1, 0},
	}
	for _, c := range cases {
		tat, wait := step(c.tat, c.now, c.interval, c.tolerance)
		if tat != c.wantTAT || wait != c.wantWait {
			t.Errorf("step(%d, %d, %d, %d) = %d, %d; want %d, %d", c.tat, c.now, c.interval, c.tolerance, tat, wait, c.wantTAT, c.wantWait)
		}
	}

	// A store read at the end of the int64 range refuses every request.
	m := newStepStore()
	l := Limit{Rate: 1, Per: time.Hour, Burst: 1}
	for range 3 {
		if w := take(t, m, "k", time.Unix(0, math.MaxInt64), l); w != time.Duration(math.MaxInt64) {
			t.Fatalf("far future wait = %v", w)
		}
	}
}

// A new key gets Burst requests at once, then one per interval, and each
// refusal names the exact wait.
func TestBurstThenRate(t *testing.T) {
	m := newStepStore()
	l := Limit{Rate: 2, Per: time.Second, Burst: 3}

	// Spend the burst.
	for i := range 3 {
		if w := take(t, m, "k", t0, l); w != 0 {
			t.Fatalf("burst request %d refused, wait %v", i, w)
		}
	}

	// The next waits one interval, 500ms, and a retry 1ns early fails.
	if w := take(t, m, "k", t0, l); w != 500*time.Millisecond {
		t.Fatalf("wait = %v, want 500ms", w)
	}

	if w := take(t, m, "k", t0.Add(500*time.Millisecond-1), l); w != 1 {
		t.Fatalf("1ns early wait = %v, want 1ns", w)
	}

	if w := take(t, m, "k", t0.Add(500*time.Millisecond), l); w != 0 {
		t.Fatalf("on time refused, wait %v", w)
	}

	// A key left idle for Burst intervals gets its whole burst back.
	later := t0.Add(10 * time.Second)
	for i := range 3 {
		if w := take(t, m, "k", later, l); w != 0 {
			t.Fatalf("refilled request %d refused, wait %v", i, w)
		}
	}
}

// A clock that goes backwards only makes a key wait longer, never admits
// more.
func TestClockBackwards(t *testing.T) {
	m := newStepStore()
	l := Limit{Rate: 1, Per: time.Second, Burst: 1}

	take(t, m, "k", t0, l)
	if w := take(t, m, "k", t0.Add(-time.Hour), l); w != time.Hour+time.Second {
		t.Fatalf("wait after going back an hour = %v", w)
	}

	if w := take(t, m, "k", t0.Add(time.Second), l); w != 0 {
		t.Fatalf("on time after a backward read refused, wait %v", w)
	}
}

// logModel is the reference: a log of the admitted times, with no TAT. A
// request at t is admitted when, for every admitted request i, t - a(i) is at
// least (n - i) intervals minus the tolerance, where n is the new request's
// index. This is the GCRA conformance condition written over the whole
// history (TAT after n requests is the max over i of a(i) + (n-i) intervals).
// The tests keep times and limits small enough that int64 cannot overflow.
type logModel struct {
	interval, tolerance int64
	admitted            []int64
}

// newLogModel returns the reference for l.
func newLogModel(t *testing.T, l Limit) *logModel {
	t.Helper()
	i, tol, err := l.gcra()
	if err != nil {
		t.Fatal(err)
	}

	return &logModel{interval: i, tolerance: tol}
}

// take returns the wait at now, 0 when admitted, and logs an admitted time.
func (m *logModel) take(now int64) int64 {
	// The wait is the largest shortfall over the history.
	n := int64(len(m.admitted))
	var wait int64
	for i, a := range m.admitted {
		wait = max(wait, a+(n-int64(i))*m.interval-m.tolerance-now)
	}

	if wait == 0 {
		m.admitted = append(m.admitted, now)
	}

	return wait
}

// bucketModel is the second reference: the continuous-state leaky bucket of
// ITU-T Rec. I.371, Annex A.2, with content X and last conformance time LCT.
type bucketModel struct {
	interval, tolerance int64
	x, lct              int64
	started             bool
}

// take returns the wait at now, 0 when the request conforms.
func (b *bucketModel) take(now int64) int64 {
	if !b.started {
		b.x, b.lct, b.started = 0, now, true
	}

	// X' = X - (ta - LCT).
	x := b.x - (now - b.lct)
	if x > b.tolerance {
		return x - b.tolerance
	}

	b.x, b.lct = max(x, 0)+b.interval, now

	return 0
}

// randomLimit returns a small limit, so boundaries are hit often.
func randomLimit(r *rand.Rand) Limit {
	return Limit{Rate: 1 + r.IntN(7), Per: time.Duration(1 + r.IntN(50)), Burst: 1 + r.IntN(6)}
}

// Limit.Step, through a store, answers as both references on random request
// sequences, steps of 0 to 2 intervals with a few backward ones, so most
// requests fall on or next to a bucket boundary. On each refusal it also checks that a retry
// 1ns before the wait fails and one at the wait goes ahead.
func TestReferenceModels(t *testing.T) {
	r := rand.New(rand.NewPCG(1, 2))
	for run := range 2000 {
		l := randomLimit(r)
		interval, tolerance, _ := l.gcra()
		m := newStepStore()
		ref := newLogModel(t, l)
		bucket := &bucketModel{interval: interval, tolerance: tolerance}
		now := t0.UnixNano()
		for k := range 200 {
			// Step by 0 to 2 intervals, sometimes backwards.
			d := r.Int64N(2*interval + 1)
			if r.IntN(20) == 0 {
				d = -d
			}

			now += d
			want := ref.take(now)
			if b := bucket.take(now); b != want {
				t.Fatalf("run %d step %d: bucket wait %d, log wait %v", run, k, b, want)
			}

			got := take(t, m, "k", time.Unix(0, now), l)
			if int64(got) != want {
				t.Fatalf("run %d step %d %+v at %d: Step wait %d, log wait %v", run, k, l, now, got, want)
			}

			if got == 0 {
				continue
			}

			// The retry 1ns early fails with a 1ns wait and changes nothing.
			if w := take(t, m, "k", time.Unix(0, now+int64(got)-1), l); w != 1 {
				t.Fatalf("run %d step %d: early retry wait %v, want 1ns", run, k, w)
			}

			// The retry on time goes ahead in all three.
			now += int64(got)
			if take(t, m, "k", time.Unix(0, now), l) != 0 || ref.take(now) != 0 || bucket.take(now) != 0 {
				t.Fatalf("run %d step %d: retry at the wait refused", run, k)
			}
		}
	}
}

// Over any window of an admitted sequence, the admitted count never exceeds
// Burst + Rate x elapsed / Per. The small limits keep the products in int64.
func TestWindowBound(t *testing.T) {
	r := rand.New(rand.NewPCG(3, 4))
	for run := range 300 {
		l := randomLimit(r)
		m := newStepStore()
		var admitted []int64
		now := t0.UnixNano()
		for range 300 {
			now += r.Int64N(int64(l.Per) + 1)
			if take(t, m, "k", time.Unix(0, now), l) == 0 {
				admitted = append(admitted, now)
			}
		}

		// (count - Burst) x Per <= elapsed x Rate for every window.
		for i := range admitted {
			for j := i; j < len(admitted); j++ {
				count := int64(j - i + 1)
				if (count-int64(l.Burst))*int64(l.Per) > (admitted[j]-admitted[i])*int64(l.Rate) {
					t.Fatalf("run %d %+v: %d admitted in %dns", run, l, count, admitted[j]-admitted[i])
				}
			}
		}
	}
}

// storeFunc is a Store that answers with a function.
type storeFunc func(ctx context.Context, key string, now time.Time, l Limit) (time.Duration, error)

// Take calls f.
func (f storeFunc) Take(ctx context.Context, key string, now time.Time, l Limit) (time.Duration, error) {
	return f(ctx, key, now, l)
}

// failStore is a Store that always fails.
var failStore = storeFunc(func(context.Context, string, time.Time, Limit) (time.Duration, error) {
	return 0, errors.New("down")
})

// New checks its arguments, Allow passes on a store's error, and a store's
// wait of 0 or less lets the request go ahead.
func TestNew(t *testing.T) {
	l := Limit{Rate: 1, Per: time.Second, Burst: 1}
	lim, err := New(Config{Name: "test", Limit: l}, failStore)
	if err != nil {
		t.Fatal(err)
	}

	if ok, _, err := lim.Allow(t.Context(), "k"); ok || err == nil {
		t.Fatalf("Allow on a failed store = %v, %v", ok, err)
	}

	// A store that answers -3s.
	lim, _ = New(Config{Name: "test", Limit: l}, storeFunc(func(context.Context, string, time.Time, Limit) (time.Duration, error) {
		return -3 * time.Second, nil
	}))
	if ok, _, err := lim.Allow(t.Context(), "k"); !ok || err != nil {
		t.Fatalf("Allow with wait -3s = %v, %v", ok, err)
	}

	if lim, err := New(Config{Name: "test", Limit: l}, nil); lim != nil || err == nil || err.Error() != "ratelimit: Store is nil" {
		t.Errorf("New with a nil store = %v, %v", lim, err)
	}
}

// TestNewName checks that New refuses an empty Name or one with a colon,
// and that each key reaches the store under the Name.
func TestNewName(t *testing.T) {
	l := Limit{Rate: 1, Per: time.Second, Burst: 1}
	for name, want := range map[string]string{"": `ratelimit: Name="" must be set`, "a:b": `ratelimit: Name="a:b" must not hold a colon`} {
		if _, err := New(Config{Name: name, Limit: l}, newStepStore()); err == nil || err.Error() != want {
			t.Errorf("New(Name %q) = %v, want %s", name, err, want)
		}
	}

	var got string
	lim, err := New(Config{Name: "login", Limit: l}, storeFunc(func(_ context.Context, key string, _ time.Time, _ Limit) (time.Duration, error) {
		got = key
		return 0, nil
	}))
	if err != nil {
		t.Fatal(err)
	}

	if _, _, err := lim.Allow(t.Context(), "203.0.113.7"); err != nil || got != "login:203.0.113.7" {
		t.Errorf("store key = %q, %v; want login:203.0.113.7", got, err)
	}
}

// TestSharedStore checks that two limiters on one store count apart, even
// for the same key.
func TestSharedStore(t *testing.T) {
	m := newStepStore()
	api, _ := New(Config{Name: "api", Rate: 10, Per: time.Second, Burst: 20}, m)
	login, _ := New(Config{Name: "login", Rate: 5, Per: time.Minute, Burst: 1}, m)
	if ok, _, _ := login.Allow(t.Context(), "k"); !ok {
		t.Fatal("first login refused")
	}

	if ok, _, _ := api.Allow(t.Context(), "k"); !ok {
		t.Error("api refused after one login: the limiters share the key")
	}

	if ok, _, _ := login.Allow(t.Context(), "k"); ok {
		t.Error("second login allowed past Burst 1")
	}
}

// TestNewMessages checks that New and Step name the field they refuse.
func TestNewMessages(t *testing.T) {
	for _, tt := range []struct {
		l    Limit
		want string
	}{
		{Limit{}, "ratelimit: Rate=0 must be at least 1\nratelimit: Per=0s must be above zero\nratelimit: Burst=0 must be at least 1"},
		{Limit{Rate: 1, Per: -time.Second, Burst: 1}, "ratelimit: Per=-1s must be above zero"},
		{Limit{Rate: 1, Per: time.Second}, "ratelimit: Burst=0 must be at least 1"},
		{Limit{Rate: 1, Per: time.Hour, Burst: math.MaxInt}, fmt.Sprintf("ratelimit: Burst=%d times Per/Rate overflows a time.Duration", math.MaxInt)},
	} {
		if _, err := New(Config{Name: "test", Limit: tt.l}, newStepStore()); err == nil || err.Error() != tt.want {
			t.Errorf("New(%+v) = %v, want %s", tt.l, err, tt.want)
		}

		if _, _, err := tt.l.Step(0, 0); err == nil || err.Error() != tt.want {
			t.Errorf("Step on %+v = %v, want %s", tt.l, err, tt.want)
		}
	}

	// A bad name and a bad limit are both reported.
	want := "ratelimit: Name=\"a:b\" must not hold a colon\nratelimit: Rate=0 must be at least 1"
	if _, err := New(Config{Name: "a:b", Per: time.Second, Burst: 1}, newStepStore()); err == nil || err.Error() != want {
		t.Errorf("New with a bad name and limit = %v, want %s", err, want)
	}
}

// Allow reads the clock: in a synctest bubble, a refused key goes ahead
// once the fake clock passes the wait.
func TestAllowClock(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		lim, err := New(Config{Name: "test", Rate: 5, Per: time.Second, Burst: 2}, newStepStore())
		if err != nil {
			t.Fatal(err)
		}

		for range 2 {
			if ok, _, _ := lim.Allow(t.Context(), "k"); !ok {
				t.Fatal("burst refused")
			}
		}

		ok, wait, err := lim.Allow(t.Context(), "k")
		if ok || wait != 200*time.Millisecond || err != nil {
			t.Fatalf("over burst = %v, %v, %v", ok, wait, err)
		}

		time.Sleep(wait - 1)
		if ok, _, _ := lim.Allow(t.Context(), "k"); ok {
			t.Fatal("allowed 1ns early")
		}

		time.Sleep(1)
		if ok, _, _ := lim.Allow(t.Context(), "k"); !ok {
			t.Fatal("refused on time")
		}
	})
}
