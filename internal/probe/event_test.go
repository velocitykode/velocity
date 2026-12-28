package probe

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// The test events: one before, one after, and one no point knows.
type (
	guarded struct{ N int }
	watched struct{ N int }
	unknown struct{}
)

// The test points; watched doubles N on the goroutine.
var (
	guardPoint = NewBefore[guarded]()
	watchPoint = NewAfter(func(e *watched) { e.N *= 2 })
)

// lines keeps the warning and error lines a bus writes.
type lines struct {
	mu   sync.Mutex
	list []string
}

// write returns a func that keeps a line with level.
func (l *lines) write(level string) func(string, ...any) {
	return func(msg string, args ...any) {
		l.mu.Lock()
		defer l.mu.Unlock()

		l.list = append(l.list, level+" "+msg+" "+fmt.Sprint(args...))
	}
}

// all returns the lines joined.
func (l *lines) all() string {
	l.mu.Lock()
	defer l.mu.Unlock()

	return strings.Join(l.list, "\n")
}

// attach adds ls on a new bus and closes it at cleanup.
func attach(t *testing.T, logs *lines, ls ...Listener) *Bus {
	t.Helper()
	b, err := Attach(ls, logs.write("WARN"), logs.write("ERROR"))
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(b.Close)

	return b
}

// before returns a Before listener of guarded.
func before(f func(context.Context, guarded) error) Listener {
	return Listener{Type: reflect.TypeFor[guarded](), Before: true, Fn: f}
}

// after returns an After listener of watched.
func after(f func(context.Context, watched)) Listener {
	return Listener{Type: reflect.TypeFor[watched](), Fn: f}
}

// TestAttachErrors checks that a type no point knows and a listener of the
// wrong side are refused, and nothing is added.
func TestAttachErrors(t *testing.T) {
	noop := func(context.Context, guarded) error { return nil }
	for _, tt := range []struct {
		l    Listener
		want string
	}{
		{Listener{Type: reflect.TypeFor[unknown](), Fn: func(context.Context, unknown) {}}, "probe.unknown is not an event"},
		{Listener{Type: reflect.TypeFor[guarded](), Fn: func(context.Context, guarded) {}}, "probe.guarded happens before its action; use event.Before"},
		{Listener{Type: reflect.TypeFor[watched](), Before: true, Fn: func(context.Context, watched) error { return nil }}, "probe.watched happens after its action; use event.After"},
	} {
		_, err := Attach([]Listener{before(noop), tt.l}, nil, nil)
		if err == nil || err.Error() != "event: "+tt.want {
			t.Errorf("Attach = %v, want %s", err, tt.want)
		}
	}

	if guardPoint.On() {
		t.Fatal("a refused Attach added a listener")
	}
}

// TestBefore checks that Before listeners run in order, that an error
// stops the rest, that a listener's own work reaches none, that a panic
// comes back as an error, and that Close removes them.
func TestBefore(t *testing.T) {
	ctx := context.Background()
	if guardPoint.On() || guardPoint.Check(ctx, guarded{}) != nil {
		t.Fatal("a point with no listener ran something")
	}

	// Two listeners on one bus, a third on another.
	var order []string
	stop := errors.New("stop")
	logs := &lines{}
	b := attach(t, logs,
		before(func(ctx context.Context, e guarded) error {
			order = append(order, "first")

			// Work inside a listener reaches no listener.
			if err := guardPoint.Check(ctx, guarded{N: 99}); err != nil {
				return err
			}

			if e.N == 1 {
				return stop
			}

			return nil
		}),
		before(func(context.Context, guarded) error {
			order = append(order, "second")
			return nil
		}),
	)
	other := attach(t, logs, before(func(_ context.Context, e guarded) error {
		if e.N == 2 {
			panic("boom")
		}

		return nil
	}))

	if err := guardPoint.Check(ctx, guarded{}); err != nil || strings.Join(order, " ") != "first second" {
		t.Fatalf("Check = %v, order %v", err, order)
	}

	order = nil
	if err := guardPoint.Check(ctx, guarded{N: 1}); err != stop || strings.Join(order, " ") != "first" {
		t.Fatalf("Check = %v, order %v", err, order)
	}

	if err := guardPoint.Check(ctx, guarded{N: 2}); err == nil || err.Error() != "event: probe.guarded listener panicked: boom" {
		t.Fatalf("Check = %v", err)
	}

	// Closing one bus keeps the other's listener; closing both leaves none.
	b.Close()
	b.Close()
	if !guardPoint.On() {
		t.Fatal("Close removed another bus's listener")
	}

	other.Close()
	guardPoint.remove(other)
	if guardPoint.On() || logs.all() != "" {
		t.Fatalf("On after Close, logs %q", logs.all())
	}
}

// TestAfter checks that After listeners get the readied event on the
// goroutine, with the caller's values but not its end, that their own work
// reaches none, and that a panic is logged.
func TestAfter(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		watchPoint.Emit(context.Background(), watched{N: 1})
		if watchPoint.On() {
			t.Fatal("On with no listener")
		}

		type key struct{}
		got := make(chan string, 4)
		logs := &lines{}
		attach(t, logs, after(func(ctx context.Context, e watched) {
			if e.N == 6 {
				panic("boom")
			}

			// Work inside a listener reaches no listener.
			watchPoint.Emit(ctx, watched{N: 100})
			got <- fmt.Sprintf("%d %v %v", e.N, ctx.Value(key{}), ctx.Err())
		}))

		// The caller's context ends before the listener runs.
		ctx, cancel := context.WithCancel(context.WithValue(context.Background(), key{}, "v"))
		watchPoint.Emit(ctx, watched{N: 2})
		watchPoint.Emit(ctx, watched{N: 4})
		cancel()
		if len(got) != 0 {
			t.Fatal("a listener ran on the caller's goroutine")
		}

		time.Sleep(drainEvery)
		synctest.Wait()
		if a, b := <-got, <-got; a != "4 v <nil>" || b != "8 v <nil>" || len(got) != 0 {
			t.Fatalf("listener got %q, %q", a, b)
		}

		// A panic is logged.
		watchPoint.Emit(ctx, watched{N: 3})
		time.Sleep(drainEvery)
		synctest.Wait()
		if !strings.Contains(logs.all(), "ERROR event: listener panicked eventprobe.watchedpanicboom") {
			t.Fatalf("logs = %q", logs.all())
		}
	})
}

// TestAfterFull checks that a full queue drops events and counts them, and
// that Close warns about them.
func TestAfterFull(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		logs := &lines{}
		var n int
		b := attach(t, logs, after(func(context.Context, watched) { n++ }))
		for range queueSize + 3 {
			watchPoint.Emit(t.Context(), watched{})
		}

		// The first drop of the burst is logged at once, the rest are not.
		if got := strings.Count(logs.all(), "WARN event: queue full, events dropped"); got != 1 {
			t.Fatalf("burst logged %d times: %q", got, logs.all())
		}

		b.Close()
		if n != queueSize || !strings.Contains(logs.all(), "WARN event: events not delivered count3") {
			t.Fatalf("ran %d, logs %q", n, logs.all())
		}
	})
}

// TestAfterFullBursts checks that a new burst, after the queue had room,
// is logged again once warnEvery has passed, and not before.
func TestAfterFullBursts(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		logs := &lines{}
		b := attach(t, logs, after(func(context.Context, watched) {}))
		for _, gap := range []time.Duration{drainEvery, warnEvery, drainEvery} {
			for range queueSize + 1 {
				watchPoint.Emit(t.Context(), watched{})
			}

			time.Sleep(gap)
			synctest.Wait()
		}

		b.Close()
		if got := strings.Count(logs.all(), "WARN event: queue full, events dropped"); got != 2 {
			t.Fatalf("bursts logged %d times: %q", got, logs.all())
		}
	})
}

// TestCloseLimit checks that Close runs what waits within closeWait, drops
// the rest, and returns even while a listener never does.
func TestCloseLimit(t *testing.T) {
	old := closeWait
	closeWait = time.Second
	t.Cleanup(func() { closeWait = old })

	synctest.Test(t, func(t *testing.T) {
		// Each listener takes the whole limit: the second is dropped.
		logs := &lines{}
		var n int
		b := attach(t, logs, after(func(context.Context, watched) {
			n++
			time.Sleep(closeWait + time.Millisecond)
		}))
		watchPoint.Emit(t.Context(), watched{})
		watchPoint.Emit(t.Context(), watched{})
		b.Close()
		if n != 1 || !strings.Contains(logs.all(), "count1") {
			t.Fatalf("ran %d, logs %q", n, logs.all())
		}

		// A listener that hangs: Close gives up after the limit.
		release := make(chan struct{})
		b = attach(t, logs, after(func(context.Context, watched) { <-release }))
		watchPoint.Emit(t.Context(), watched{})
		start := time.Now()
		b.Close()
		if time.Since(start) != closeWait+time.Second {
			t.Fatalf("Close took %v", time.Since(start))
		}

		close(release)
	})
}
