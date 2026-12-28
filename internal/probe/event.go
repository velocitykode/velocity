package probe

import (
	"context"
	"fmt"
	"reflect"
	"slices"
	"sync"
	"sync/atomic"
	"time"
)

// The limits of a bus's goroutine.
const (
	// queueSize is the most after events waiting for their listeners.
	queueSize = 4096
	// drainEvery is how often the goroutine runs the waiting listeners.
	drainEvery = 20 * time.Millisecond
)

// closeWait bounds the listeners Close still runs. Tests change it.
var closeWait = 5 * time.Second

// Listener is one listener, as package event makes it.
type Listener struct {
	// Type is the event type it takes.
	Type reflect.Type
	// Before is true for a listener that runs before the action.
	Before bool
	// Fn is a func(context.Context, T) error before the action, else a
	// func(context.Context, T).
	Fn any
}

// ListenerOf returns the listener of an event.Event. Package event sets it
// in init; it takes any because event imports this package.
var ListenerOf func(e any) Listener

// insideKey marks the context a listener runs in, so the work it does
// reaches no listener.
type insideKey struct{}

// inside reports whether ctx is a listener's.
func inside(ctx context.Context) bool { return ctx.Value(insideKey{}) != nil }

// point is an event point of one type.
type point interface {
	// before reports whether its listeners run before the action.
	before() bool
	// add adds fn, which has the point's func type, for b.
	add(b *Bus, fn any)
	// remove drops b's listeners.
	remove(b *Bus)
}

// registry holds the event points by type; packages add theirs in init.
var registry sync.Map

// entry is one listener of a point and the bus it belongs to.
type entry[F any] struct {
	bus *Bus
	fn  F
}

// list is a point's listeners, replaced whole on each change so a reader
// needs one atomic load.
type list[F any] struct {
	// mu guards changes.
	mu sync.Mutex
	// ls is nil while no listener waits.
	ls atomic.Pointer[[]entry[F]]
}

// add adds fn for b.
func (l *list[F]) add(b *Bus, fn F) {
	l.mu.Lock()
	defer l.mu.Unlock()

	var next []entry[F]
	if old := l.ls.Load(); old != nil {
		next = slices.Clone(*old)
	}

	next = append(next, entry[F]{b, fn})
	l.ls.Store(&next)
}

// remove drops b's listeners; none left stores nil.
func (l *list[F]) remove(b *Bus) {
	l.mu.Lock()
	defer l.mu.Unlock()

	old := l.ls.Load()
	if old == nil {
		return
	}

	next := slices.DeleteFunc(slices.Clone(*old), func(e entry[F]) bool { return e.bus == b })
	if len(next) == 0 {
		l.ls.Store(nil)
		return
	}

	l.ls.Store(&next)
}

// Before is the point of an event T whose listeners run before the action
// and can stop it.
type Before[T any] struct {
	list[func(context.Context, T) error]
}

// NewBefore returns the point of before event T and registers it.
func NewBefore[T any]() *Before[T] {
	p := &Before[T]{}
	registry.Store(reflect.TypeFor[T](), p)

	return p
}

// On reports whether a listener waits for T.
func (p *Before[T]) On() bool { return p.ls.Load() != nil }

// Check runs the listeners for e in order, on the calling goroutine, and
// returns the first error, which stops the action. A panic is returned as an
// error. Inside a listener it runs none.
func (p *Before[T]) Check(ctx context.Context, e T) error {
	ls := p.ls.Load()
	if ls == nil || inside(ctx) {
		return nil
	}

	ctx = context.WithValue(ctx, insideKey{}, true)
	for _, l := range *ls {
		if err := checkOne(ctx, l.fn, e); err != nil {
			return err
		}
	}

	return nil
}

// checkOne runs fn, turning a panic into an error.
func checkOne[T any](ctx context.Context, fn func(context.Context, T) error, e T) (err error) {
	defer func() {
		if v := recover(); v != nil {
			err = fmt.Errorf("event: %s listener panicked: %v", reflect.TypeFor[T](), v)
		}
	}()

	return fn(ctx, e)
}

func (p *Before[T]) before() bool { return true }

func (p *Before[T]) add(b *Bus, fn any) { p.list.add(b, fn.(func(context.Context, T) error)) }

func (p *Before[T]) remove(b *Bus) { p.list.remove(b) }

// After is the point of an event T whose listeners run after the action,
// on the bus's goroutine.
type After[T any] struct {
	list[func(context.Context, T)]
	// prep readies an event on the goroutine before its listeners get it,
	// such as replacing the literals of its SQL; nil does nothing.
	prep func(*T)
}

// NewAfter returns the point of after event T, readied by prep, and
// registers it.
func NewAfter[T any](prep func(*T)) *After[T] {
	p := &After[T]{prep: prep}
	registry.Store(reflect.TypeFor[T](), p)

	return p
}

// On reports whether a listener waits for T.
func (p *After[T]) On() bool { return p.ls.Load() != nil }

// Emit hands e to each listener's bus without waiting: a full queue drops
// it and counts it. Inside a listener it hands nothing.
func (p *After[T]) Emit(ctx context.Context, e T) {
	ls := p.ls.Load()
	if ls == nil || inside(ctx) {
		return
	}

	// The listeners run after the request: keep its values, not its end.
	ctx = context.WithValue(context.WithoutCancel(ctx), insideKey{}, true)
	for _, l := range *ls {
		l.bus.send(func() {
			v := e
			if p.prep != nil {
				p.prep(&v)
			}

			l.bus.run(func() { l.fn(ctx, v) }, reflect.TypeFor[T]())
		})
	}
}

func (p *After[T]) before() bool { return false }

func (p *After[T]) add(b *Bus, fn any) { p.list.add(b, fn.(func(context.Context, T))) }

func (p *After[T]) remove(b *Bus) { p.list.remove(b) }

// Bus is the listeners one app added, and the goroutine that runs its after
// listeners.
type Bus struct {
	// points are the points it added listeners to.
	points []point
	// warn writes a warning line; fail writes an error line.
	warn, fail func(msg string, args ...any)
	// queue carries the after jobs; nil without after listeners.
	queue chan func()
	// dropped counts the jobs the full queue refused; dropping is true from
	// the first drop of a burst until a job fits again.
	dropped  atomic.Int64
	dropping atomic.Bool
	// warned is when the last drop warning was written, in Unix ns.
	warned atomic.Int64
	// stop ends the goroutine; done is closed when it has ended.
	stop, done chan struct{}
	// once closes once.
	once sync.Once
}

// Attach adds the listeners and, when one runs after its action, starts the
// goroutine that runs them. warn and fail write a warning and an error line.
// It fails on a type that is no event, or a listener of the wrong side.
func Attach(ls []Listener, warn, fail func(msg string, args ...any)) (*Bus, error) {
	// Find each listener's point before adding any.
	b := &Bus{warn: warn, fail: fail}
	pts := make([]point, len(ls))
	after := false
	for i, l := range ls {
		v, ok := registry.Load(l.Type)
		if !ok {
			return nil, fmt.Errorf("event: %s is not an event", l.Type)
		}

		p := v.(point)
		switch {
		case p.before() && !l.Before:
			return nil, fmt.Errorf("event: %s happens before its action; use event.Before", l.Type)
		case !p.before() && l.Before:
			return nil, fmt.Errorf("event: %s happens after its action; use event.After", l.Type)
		}

		pts[i], after = p, after || !l.Before
	}

	// Start the goroutine first, so no event finds the queue missing.
	if after {
		b.queue, b.stop, b.done = make(chan func(), queueSize), make(chan struct{}), make(chan struct{})
		go b.loop()
	}

	for i, l := range ls {
		pts[i].add(b, l.Fn)
		if !slices.Contains(b.points, pts[i]) {
			b.points = append(b.points, pts[i])
		}
	}

	return b, nil
}

// warnEvery is the least time between two drop warnings, so a queue that
// stays full does not flood the log.
const warnEvery = time.Minute

// send queues job without waiting; a full queue drops it, and the first
// drop of each burst writes a warning line, at most one each warnEvery.
func (b *Bus) send(job func()) {
	select {
	case b.queue <- job:
		if b.dropping.Load() {
			b.dropping.Store(false)
		}
	default:
		b.dropped.Add(1)
		if b.dropping.CompareAndSwap(false, true) {
			if now := time.Now().UnixNano(); now-b.warned.Load() >= int64(warnEvery) {
				b.warned.Store(now)
				b.warn("event: queue full, events dropped", "queue", queueSize)
			}
		}
	}
}

// loop runs the waiting jobs every drainEvery until stop, then the rest
// within closeWait.
func (b *Bus) loop() {
	defer close(b.done)

	tick := time.NewTicker(drainEvery)
	defer tick.Stop()

	for {
		select {
		case <-tick.C:
			b.drain(time.Time{})
		case <-b.stop:
			b.drain(time.Now().Add(closeWait))
			return
		}
	}
}

// drain runs the jobs in the queue, until by when it is not zero; the jobs
// left then are dropped.
func (b *Bus) drain(by time.Time) {
	for {
		select {
		case job := <-b.queue:
			if !by.IsZero() && time.Now().After(by) {
				b.dropped.Add(1)
				continue
			}

			job()
		default:
			return
		}
	}
}

// run calls a listener of t, logging a panic.
func (b *Bus) run(f func(), t reflect.Type) {
	defer func() {
		if v := recover(); v != nil {
			b.fail("event: listener panicked", "event", t.String(), "panic", fmt.Sprint(v))
		}
	}()

	f()
}

// Close removes the listeners, runs the after jobs still waiting within 5s,
// and writes a warning line when jobs were dropped. A later Close does
// nothing.
func (b *Bus) Close() {
	b.once.Do(func() {
		for _, p := range b.points {
			p.remove(b)
		}

		if b.queue == nil {
			return
		}

		close(b.stop)
		// A listener that never returns cannot hold Close past the limit.
		select {
		case <-b.done:
		case <-time.After(closeWait + time.Second):
		}

		if n := b.dropped.Load(); n > 0 {
			b.warn("event: events not delivered", "count", n)
		}
	})
}
