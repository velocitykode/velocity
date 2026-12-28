package queue

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go.vel.build/velocity/db"
	"go.vel.build/velocity/internal/mask"
	"go.vel.build/velocity/internal/probe"
	"go.vel.build/velocity/log"
)

// leaseMargin is how long a running job's lease lasts past its Timeout. A
// handler that ignores its context is most often stuck in one call made
// without it; httpclient ends any call within its 30s Timeout, so the job
// is not claimed again while that call runs.
const leaseMargin = 30 * time.Second

// storeTimeout bounds each call to the store the workers make: a claim and
// the write of a job's end. Close stays bounded by Shutdown while a store
// does not answer.
const storeTimeout = 30 * time.Second

// closeGrace is how long Close waits, once it cuts the running jobs at
// Shutdown, for them to be put back.
const closeGrace = time.Second

// The wait between claims while the store is unreachable: it starts at
// downBase and doubles up to downMax.
const (
	downBase = time.Second
	downMax  = 30 * time.Second
)

// The wait before a failed try runs again: it starts at retryBase and
// doubles up to retryMax, and the try waits between half of it and all of
// it ("equal jitter").
const (
	retryBase = 30 * time.Second
	retryMax  = time.Hour
)

// maxError is the most of an error's message a failed job keeps.
const maxError = 2 << 10

// errShutdown is the cause of a running job's context when Close cuts it.
var errShutdown = errors.New("queue: workers closed")

// errStopped is the error of a job whose every try stopped its worker.
var errStopped = errors.New("worker stopped during the job")

// stopError is a handler's error that no try can fix, from Stop.
type stopError struct{ err error }

// Error returns the handler's error.
func (e stopError) Error() string { return e.err.Error() }

// Unwrap returns the handler's error.
func (e stopError) Unwrap() error { return e.err }

// errStop is the error Stop(nil) returns.
var errStop = errors.New("stopped by its handler")

// Stop returns err marked so its job is kept as failed at once, with no more
// tries; queue retry runs it again. A nil err becomes "stopped by its handler".
func Stop(err error) error {
	if err == nil {
		err = errStop
	}

	return stopError{err: err}
}

// decodeError is a payload that no longer decodes into its job's type.
type decodeError struct{ err error }

// Error says the payload does not decode, and why.
func (e decodeError) Error() string { return "payload does not decode: " + e.err.Error() }

// Unwrap returns the decode error.
func (e decodeError) Unwrap() error { return e.err }

// handler runs the jobs of one name.
type handler struct {
	// run decodes the payload and runs the app's func.
	run func(ctx context.Context, payload string) error
	// tries and timeout are the job's own Tries and Timeout.
	tries   int
	timeout time.Duration
	// queue is the queue its jobs go on.
	queue string
}

// HandleOption changes how Handle runs the jobs of one name.
type HandleOption func(*handler)

// Tries returns an option that keeps a job as failed after n tries, in
// place of Config.Tries.
func Tries(n int) HandleOption { return func(h *handler) { h.tries = n } }

// Timeout returns an option that ends each try after d, in place of
// Config.Timeout.
func Timeout(d time.Duration) HandleOption { return func(h *handler) { h.timeout = d } }

// On returns an option that puts the jobs on the queue named name, in
// place of default. A queue's name follows the rules of a job's name.
func On(name string) HandleOption { return func(h *handler) { h.queue = name } }

// queued is a job that names its own queue, for a process that pushes it
// without a handler.
type queued interface{ Queue() string }

// Workers claim due jobs from their queue's store and run their handlers.
// Get them from Queue.Workers.
type Workers struct {
	// q is the queue: its app, store and settings.
	q *Queue
	// mu guards handlers, started and closed.
	mu sync.Mutex
	// handlers run each job name.
	handlers map[string]*handler
	// started and closed report whether Start and Close were called.
	started, closed bool
	// stop ends the claim loop; loopDone is closed once it has ended.
	stop     context.CancelFunc
	loopDone chan struct{}
	// base is the running jobs' context; cut ends it at Shutdown.
	base context.Context
	cut  context.CancelCauseFunc
	// jobs waits for the running jobs; running counts them.
	jobs    sync.WaitGroup
	running atomic.Int32
	// freed wakes the claim loop when a job ends.
	freed chan struct{}
}

// Handle makes w run jobs of T's name with run; it calls JobName on T's zero
// value, so JobName must not read fields. It panics on a bad name or option, a
// name that has a handler, or a call after Start.
func Handle[T Job](w *Workers, run func(ctx context.Context, job T) error, opts ...HandleOption) {
	// Check the name and the options.
	var zero T
	name := zero.JobName()
	if err := checkName(name); err != nil {
		panic(err.Error())
	}

	if run == nil {
		panic("queue: Handle with a nil func for job " + name)
	}

	h := &handler{tries: w.q.cfg.Tries, timeout: w.q.cfg.Timeout}
	for _, opt := range opts {
		opt(h)
	}

	if h.tries < 1 || h.tries > maxTries || h.timeout <= 0 || h.timeout > maxTimeout {
		panic(fmt.Sprintf("queue: job %s has Tries %d and Timeout %v; Tries must be 1 to %d and Timeout above zero and at most %v", name, h.tries, h.timeout, maxTries, maxTimeout))
	}

	// Pick the queue: On, else the job's own Queue, else default. The two
	// must agree when both are set.
	own, hasOwn := any(zero).(queued)
	switch {
	case hasOwn && h.queue != "" && h.queue != own.Queue():
		panic(fmt.Sprintf("queue: job %s has On(%q) but its Queue method returns %q", name, h.queue, own.Queue()))
	case hasOwn:
		h.queue = own.Queue()
	case h.queue == "":
		h.queue = defaultQueue
	}

	if err := checkQueue(h.queue); err != nil {
		panic(err.Error())
	}

	// Decode each payload into a T for run.
	// A payload over MaxPayload, as only a write to the store itself leaves
	// it, says so: a claim cuts one far over it.
	h.run = func(ctx context.Context, payload string) error {
		var job T
		if err := json.Unmarshal([]byte(payload), &job); err != nil {
			if len(payload) > MaxPayload {
				err = fmt.Errorf("%d bytes as the store gave it, over MaxPayload: %w", len(payload), err)
			}

			return decodeError{err}
		}

		return run(ctx, job)
	}

	// Add it, once, before Start.
	w.mu.Lock()
	defer w.mu.Unlock()
	switch {
	case w.started:
		panic("queue: Handle after Start for job " + name)
	case w.handlers[name] != nil:
		panic("queue: job " + name + " already has a handler")
	}

	w.handlers[name] = h
}

// Start claims and runs jobs in the background until ctx ends or Close, and
// running jobs go on up to Shutdown. It panics when called twice or after
// Close.
func (w *Workers) Start(ctx context.Context) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.started || w.closed {
		panic("queue: Start after Start or Close")
	}

	// The loop ends with ctx; the jobs outlive it until Close cuts them.
	// Neither joins a trace ctx may hold: each try is its own.
	w.started = true
	ctx = probe.Untraced(ctx)
	var loop context.Context
	loop, w.stop = context.WithCancel(ctx)
	w.base, w.cut = context.WithCancelCause(context.WithoutCancel(ctx))
	w.loopDone = make(chan struct{})
	go w.loop(loop, w.snapshot())
}

// Work runs the due jobs it can claim, one at a time in this goroutine, until
// none is due, and returns how many ran. The database driver works through a
// non-nil tx, such as a test's, to run jobs pushed there; the error joins each
// failed try and a store error that stopped it.
func (w *Workers) Work(ctx context.Context, tx db.Querier) (int, error) {
	w.mu.Lock()
	s := w.snapshot()
	w.mu.Unlock()

	// Work through tx when the store can.
	st := w.q.store
	if o, ok := st.(interface{ on(q db.Querier) Store }); ok && tx != nil {
		st = o.on(tx)
	}

	n := 0
	var errs []error
	for {
		// Claim one job, within the store's deadline.
		cctx, cancel := context.WithTimeout(ctx, storeTimeout)
		jobs, err := st.Claim(cctx, s.queues, s.leases, 1)
		cancel()
		if err != nil {
			return n, errors.Join(append(errs, err)...)
		}

		if len(jobs) == 0 {
			return n, errors.Join(errs...)
		}

		if err := w.run(ctx, st, s, jobs[0]); err != nil {
			errs = append(errs, err)
		}

		n++
	}
}

// Close stops claiming, waits up to Shutdown for running jobs, then cuts them;
// a job that ends within a second more, or that a claim returns after Close,
// is put back uncounted. It returns then even when the store hangs: each
// store call has 30s, a job still going is not recorded, a cut call leaves its
// jobs claimed until their lease ends, and a later Close returns nil.
func (w *Workers) Close() error {
	// Close once; before Start there is nothing to stop.
	w.mu.Lock()
	closed, started := w.closed, w.started
	w.closed = true
	w.mu.Unlock()
	if closed || !started {
		return nil
	}

	// Stop claiming, then wait for the claim loop and the jobs, up to
	// Shutdown. The loop starts no job once it has ended.
	w.stop()
	idle := make(chan struct{})
	go func() {
		<-w.loopDone
		w.jobs.Wait()
		close(idle)
	}()

	wait := time.NewTimer(w.q.cfg.Shutdown)
	defer wait.Stop()
	select {
	case <-idle:
		return nil
	case <-wait.C:
	}

	// Cut the jobs still running, and give them closeGrace to be put back.
	w.cut(errShutdown)
	grace := time.NewTimer(closeGrace)
	defer grace.Stop()
	select {
	case <-idle:
	case <-grace.C:
		// Name what is left: jobs, or a claim the store has not answered,
		// with the log values of the context the workers started on.
		ctx := context.WithoutCancel(w.base)
		if n := w.running.Load(); n > 0 {
			w.q.app.Log.Warn(ctx, "queue: jobs still running at close", "count", n)
		} else {
			w.q.app.Log.Warn(ctx, "queue: claim still waiting on the store at close", "driver", w.q.cfg.Driver)
		}
	}

	return nil
}

// snapshot is the handlers a claim loop or a Work call runs with.
type snapshot struct {
	// handlers run each name.
	handlers map[string]*handler
	// queues are the queues to claim from: Config.Queues, else every
	// queue a handler puts jobs on, sorted.
	queues []string
	// leases are each name's lease: its Timeout plus leaseMargin.
	leases map[string]time.Duration
	// src starts each try's trace, or is nil when tracing is off.
	src *probe.Source
}

// snapshot returns the handlers as they are now, with the app's tracer.
// w.mu must be held.
func (w *Workers) snapshot() snapshot {
	s := snapshot{handlers: map[string]*handler{}, leases: map[string]time.Duration{}, src: probe.AppSource(w.q.app)}
	for name, h := range w.handlers {
		s.handlers[name], s.leases[name] = h, h.timeout+leaseMargin
		if len(w.q.cfg.Queues) == 0 && !slices.Contains(s.queues, h.queue) {
			s.queues = append(s.queues, h.queue)
		}
	}

	slices.Sort(s.queues)
	if len(w.q.cfg.Queues) > 0 {
		s.queues = w.q.cfg.Queues
	}

	return s
}

// loop claims due jobs while a worker is free and runs each in its own
// goroutine, until ctx ends.
func (w *Workers) loop(ctx context.Context, s snapshot) {
	defer close(w.loopDone)

	down := time.Duration(0)
	for {
		// Wait for a free worker.
		free := w.q.cfg.Workers - int(w.running.Load())
		if free == 0 {
			select {
			case <-w.freed:
				continue
			case <-ctx.Done():
				return
			}
		}

		// Claim, uncut by ctx so a claim that ran is never lost, within the
		// store's deadline; while the store is unreachable, say so once and
		// wait longer each time.
		cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), storeTimeout)
		jobs, err := w.q.store.Claim(cctx, s.queues, s.leases, free)
		cancel()
		if err != nil {
			if down == 0 {
				w.q.app.Log.Warn(ctx, "queue: store unreachable", "driver", w.q.cfg.Driver, "error", err)
			}

			down = min(max(2*down, downBase), downMax)
			if !sleep(ctx, down) {
				return
			}

			continue
		}

		if down != 0 {
			w.q.app.Log.Warn(ctx, "queue: store back", "driver", w.q.cfg.Driver)
			down = 0
		}

		// A claim that returns after Close stopped the loop starts nothing:
		// its jobs go back, uncounted, and the loop ends.
		if ctx.Err() != nil {
			w.putBack(ctx, jobs)
			return
		}

		// Run each job; claim again at once while every worker was used.
		for _, j := range jobs {
			w.running.Add(1)
			w.jobs.Go(func() {
				defer w.free()
				w.run(w.base, w.q.store, s, j)
			})
		}

		if len(jobs) == free {
			continue
		}

		if !sleep(ctx, w.q.cfg.Poll) {
			return
		}
	}
}

// putBack sets jobs due again, their claim not counted, each within the
// store's deadline, and logs one it cannot.
func (w *Workers) putBack(ctx context.Context, jobs []Record) {
	for _, j := range jobs {
		pctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), storeTimeout)
		ok, err := w.q.store.PutBack(pctx, j)
		cancel()
		w.recorded(ctx, ok, err)
	}
}

// free counts a job's end and wakes the claim loop.
func (w *Workers) free() {
	w.running.Add(-1)
	select {
	case w.freed <- struct{}{}:
	default:
	}
}

// sleep waits d, and reports false when ctx ended first.
func sleep(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-ctx.Done():
		return false
	}
}

// run runs one try of j in its own trace, then records how it ended
// in st. It returns the try's error, wrapped with the job.
func (w *Workers) run(base context.Context, st Store, s snapshot, j Record) error {
	// Start the try's trace, continuing the push's, with its log pairs.
	h := s.handlers[j.Name]
	ctx, root := probe.Begin(base, s.src, probe.Job, j.Traceparent, j.Tracestate)
	if root.Valid() {
		root.Job(j.Name, j.ID, j.Attempts)
	}

	ctx = log.With(ctx, "job", j.Name, "job_id", j.ID, "attempt", j.Attempts)

	// Run the handler, unless each earlier try stopped its worker.
	start := time.Now()
	var stack []byte
	err := errStopped
	if j.Attempts <= h.tries {
		stack, err = call(ctx, h, j.Payload)
	}

	took := time.Since(start)

	// Record the end, within the store's deadline, then end the trace.
	code := probe.CodeOf(err)
	if stack != nil {
		code = probe.Panic
	}

	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), storeTimeout)
	defer cancel()
	err = w.record(rctx, base, st, h, j, took, err, stack)
	root.End("", 0, code)

	return err
}

// call runs h on payload within h's timeout, and returns the stack of a
// panic with its error. An error whose methods panic, such as a nil pointer,
// counts as a panic of the handler.
func call(ctx context.Context, h *handler, payload string) (stack []byte, err error) {
	stop := false
	defer func() {
		if v := recover(); v != nil {
			stack, err = debug.Stack(), fmt.Errorf("panic: %v", v)
			if stop {
				err = Stop(err)
			}
		}
	}()

	ctx, cancel := context.WithTimeout(ctx, h.timeout)
	defer cancel()

	// Read the error once here, where a panic of its methods is caught.
	if err = h.run(ctx, payload); err != nil {
		_, stop = errors.AsType[stopError](err)
		_ = err.Error()
		_ = errors.Is(err, errStopped)
	}

	return nil, err
}

// record writes how j's try ended, err nil for success, logs a failure and
// emits its event. A try cut at shutdown is put back instead. It returns
// err wrapped with the job, joined with a store error.
func (w *Workers) record(ctx, base context.Context, st Store, h *handler, j Record, took time.Duration, err error, stack []byte) error {
	l := w.q.app.Log

	// A try that succeeded: delete the job.
	if err == nil {
		ok, stErr := st.Done(ctx, j)
		w.recorded(ctx, ok, stErr)
		if jobDone.On() {
			jobDone.Emit(ctx, Done{Queue: j.Queue, Name: j.Name, ID: j.ID, Attempt: j.Attempts, Duration: took})
		}

		return stErr
	}

	// A try cut at shutdown: put it back for another worker, uncounted.
	if errors.Is(context.Cause(base), errShutdown) {
		ok, stErr := st.PutBack(ctx, j)
		w.recorded(ctx, ok, stErr)
		if stErr == nil && ok {
			l.Info(ctx, "job put back at shutdown")
		}

		return stErr
	}

	// A failed try: keep the job as failed after its last try, or when no
	// try can fix it, such as a Stop, else run it again after a wait.
	// The log keeps 2 KiB of the error and of a panic's value, as the store
	// does, with the same secrets masked; a panic's stack goes to the debug
	// level alone.
	kind := probe.ErrorKind(err)
	msg := errorText(err.Error())
	args := []any{"error", msg}
	if stack != nil {
		kind = "panic"
		args = append(args, "panic", errorText(strings.TrimPrefix(err.Error(), "panic: ")))
		l.Debug(ctx, "job panic stack", "stack", string(stack))
	}

	_, bad := errors.AsType[decodeError](err)
	_, stop := errors.AsType[stopError](err)
	final := bad || stop || errors.Is(err, errStopped) || j.Attempts >= h.tries
	var ok bool
	var stErr error
	if final {
		ok, stErr = st.Fail(ctx, j, msg)
		l.Error(ctx, "job failed for good", append([]any{"attempts", j.Attempts}, args...)...)
	} else {
		wait := backoff(j.Attempts)
		ok, stErr = st.Retry(ctx, j, wait, msg)
		write := l.Warn
		if stack != nil {
			write = l.Error
		}

		write(ctx, "job failed", append([]any{"retry_in", wait.Round(time.Second).String()}, args...)...)
	}

	w.recorded(ctx, ok, stErr)
	if jobFailed.On() {
		jobFailed.Emit(ctx, Failed{Queue: j.Queue, Name: j.Name, ID: j.ID, Attempt: j.Attempts, Duration: took, Kind: kind, Final: final})
	}

	return errors.Join(fmt.Errorf("queue: job %s %d try %d: %w", j.Name, j.ID, j.Attempts, err), stErr)
}

// recorded logs a try whose end could not be written: the store failed, or
// another worker claimed the job again after its lease ended.
func (w *Workers) recorded(ctx context.Context, ok bool, err error) {
	switch {
	case err != nil:
		w.q.app.Log.Error(ctx, "queue: job end not recorded", "error", err)
	case !ok:
		w.q.app.Log.Warn(ctx, "queue: job claimed again after its lease ended; its end is not recorded")
	}
}

// backoff returns the wait after the failed try attempt: half to all of
// retryBase doubled per earlier try, up to retryMax. An attempt below 1, as
// a store row may hold, counts as the first.
func backoff(attempt int) time.Duration {
	base := min(retryMax, retryBase<<min(max(attempt, 1)-1, 7))

	return base/2 + rand.N(base/2)
}

// errorText returns an error's message s as a failed job keeps it: up to
// maxError bytes, the secrets in its URLs and its bearer tokens masked.
func errorText(s string) string { return cutText(mask.Text(s, maxError), maxError) }

// cutText returns s up to n bytes, on a rune boundary.
func cutText(s string, n int) string {
	if len(s) <= n {
		return s
	}

	return strings.ToValidUTF8(s[:n], "")
}
