// Package queue runs work after the request, out of its path.
//
// A job is the app's struct; JobName names it in the store:
//
//	type Welcome struct {
//		UserID int64 `json:"user_id"`
//	}
//
//	func (Welcome) JobName() string { return "welcome_mail" }
//
// Open opens the queue the app's QueueDriver names. It reads its settings
// from the app's config struct, as velocity.New reads the core services': a
// field named Queue plus a Config field's name sets that setting, such as
// QueueDriver, QueueURL or QueueWorkers, and a setting without a field
// keeps its default. The database driver, the default, comes with the
// package and keeps the jobs in a table of the app's own database;
// queue/redis and queue/memory register the others when the app imports
// them; the database driver keeps the jobs in app.DB. Push adds a job
// through the app's transaction:
//
//	q, err := queue.Open(ctx, app)
//	err = app.DB.Tx(ctx, func(tx *db.Tx) error {
//		u, err := users.Create(ctx, tx, in)
//		if err != nil {
//			return err
//		}
//
//		return q.Push(ctx, tx, Welcome{UserID: u.ID})
//	})
//
// With the database driver the job commits or rolls back with the app's
// writes. The other drivers send it after the commit, never after a
// rollback, so a crash between the commit and the send loses it.
//
// Workers claim due jobs and run their handlers, in the app's process or
// in ./app queue work:
//
//	w := q.Workers()
//	queue.Handle(w, func(ctx context.Context, j Welcome) error { ... })
//	w.Start(ctx)
//	app.OnClose(q.Close)
//
// Each job type is on one queue: default, or the one its Handle's On
// names. Workers claim from QueueQueues, or from every queue their
// handlers use; ./app queue work --queue billing runs a process for that
// queue alone, so a backlog of slow jobs on one queue never holds up
// another. The job name picks the handler; the queue picks the workers.
//
// A job runs at least once: a worker that dies after the handler's work but
// before it marks the job done, or a handler that runs past its lease, means
// the handler runs again. Write handlers so a second run does no harm, such
// as by checking their own row first.
//
// A failed try waits, from 30s doubling to 1h with jitter, then runs again;
// after Tries tries the job is kept as failed, with its last error, until
// ./app queue retry or ./app queue drop. The error is masked as package log
// masks a line; keep a secret out of it. A handler that knows no try can
// fix its job returns Stop(err), and the job is kept as failed at once:
//
//	if errors.Is(err, users.ErrNotFound) {
//		return queue.Stop(err)
//	}
//
// ./app queue table writes the
// database driver's migration files into the app's migrations folder.
package queue

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	velocity "go.vel.build/velocity"
	"go.vel.build/velocity/config"
	"go.vel.build/velocity/db"
	"go.vel.build/velocity/internal/appconfig"
	"go.vel.build/velocity/internal/probe"
	"go.vel.build/velocity/internal/tablefile"
)

// Job is work done after the request. Push puts it on its handler's On
// queue, else on the queue its Queue() string method names, else on default.
type Job interface {
	// JobName picks the job's handler and is stored with each job; it must not
	// change while jobs of that name wait.
	JobName() string
}

// MaxPayload is the largest job Push takes, encoded as JSON, in bytes: a
// claim of 10 jobs reads under 1 MiB of payload. A job carries ids, not
// rows.
const MaxPayload = 64 << 10

// maxName is the longest job or queue name.
const maxName = 64

// defaultQueue is the queue of a job whose Handle has no On.
const defaultQueue = "default"

// PushOption changes one Push.
type PushOption func(*pushOptions)

// pushOptions are the settings of one Push.
type pushOptions struct {
	// delay is the wait before the job may run.
	delay time.Duration
}

// Delay returns an option that makes the job wait d before it may run,
// counted on the database's clock.
func Delay(d time.Duration) PushOption {
	return func(o *pushOptions) { o.delay = d }
}

// Queue holds the app's jobs, their workers and Push; Open makes one. It is
// safe for many goroutines.
type Queue struct {
	// app logs and traces.
	app *velocity.App
	// store keeps the jobs; tx is it when it can push inside the app's
	// transaction, else nil.
	store Store
	tx    TxStore
	// cfg is the settings.
	cfg Config
	// w runs the jobs.
	w *Workers
}

// Open returns the queue the app's QueueDriver and Queue fields name, logging
// and tracing through app. It fails on a bad setting, naming its app field and
// key, an unknown driver, a store that will not open, or the database driver
// without app.DB. That driver's table is checked when the app serves, or at
// once when it does already or runs a command.
func Open(ctx context.Context, app *velocity.App) (*Queue, error) {
	cfg, err := settings(app)
	if err != nil {
		return nil, err
	}

	return open(ctx, app, cfg)
}

// settings returns the queue settings of the app's Queue fields, on
// app.DB.
func settings(app *velocity.App) (Config, error) {
	cfg := DefaultConfig()
	err := appconfig.Read(app, "Queue", &cfg)
	if app != nil {
		cfg.db = app.DB
	}

	return cfg, err
}

// open returns the queue cfg names, as Open does.
func open(ctx context.Context, app *velocity.App, cfg Config) (*Queue, error) {
	// Check the settings, then find the driver and open its store.
	if err := check(cfg); err != nil {
		return nil, appconfig.Err(app, err)
	}

	d, err := drivers.Find(cfg.Driver, ErrNoDriver)
	if err != nil {
		return nil, err
	}

	s, err := d.Open(ctx, cfg)
	if err != nil {
		return nil, drivers.OpenError(cfg.Driver, err)
	}

	// Check the database driver's table when the server starts.
	if c, ok := s.(interface {
		check(ctx context.Context) error
	}); ok {
		check := func(ctx context.Context) error {
			if err := c.check(ctx); err != nil {
				return drivers.OpenError(cfg.Driver, err)
			}

			return nil
		}

		if err := tablefile.AtStart(ctx, app, check); err != nil {
			return nil, err
		}
	}

	q := &Queue{app: app, store: s, cfg: cfg}
	q.tx, _ = s.(TxStore)
	q.w = &Workers{q: q, handlers: map[string]*handler{}, freed: make(chan struct{}, 1)}

	return q, nil
}

// Workers returns the queue's workers, which run its jobs once given their
// handlers.
func (q *Queue) Workers() *Workers { return q.w }

// Close stops the workers, as Workers.Close does, then closes the store.
func (q *Queue) Close() error { return errors.Join(q.w.Close(), q.store.Close()) }

// Push adds job through tx, the app's *db.Tx, its *db.DB or nil: the database
// driver writes it in tx, and the others send it once a *db.Tx commits, losing
// it on a crash in between, or at once without one. It fails before sending on
// a bad name or queue, a negative Delay, or a payload over MaxPayload.
func (q *Queue) Push(ctx context.Context, tx db.Querier, job Job, opts ...PushOption) error {
	// Check the name and the queue.
	name := job.JobName()
	if err := checkName(name); err != nil {
		return err
	}

	queue := q.queueOf(name, job)
	if err := checkQueue(queue); err != nil {
		return err
	}

	// Check the options.
	var o pushOptions
	for _, opt := range opts {
		opt(&o)
	}

	if o.delay < 0 {
		return fmt.Errorf("queue: job %s has Delay %v, below zero", name, o.delay)
	}

	// Encode the job.
	payload, err := json.Marshal(job)
	if err != nil {
		return fmt.Errorf("queue: job %s: %w", name, err)
	}

	if len(payload) > MaxPayload {
		return fmt.Errorf("queue: job %s is %d bytes, over MaxPayload %d", name, len(payload), MaxPayload)
	}

	// Push it in a push span, keeping the span as the try's parent: inside
	// the transaction, after its commit, or at once.
	op := probe.Start(ctx, probe.Push, name, "", nil)
	parent, state := op.Traceparent()
	rec := Record{Queue: queue, Name: name, Payload: string(payload), Delay: o.delay, Traceparent: parent, Tracestate: state}
	sqltx, inTx := tx.(*db.Tx)
	switch {
	case q.tx != nil && tx != nil:
		err = q.tx.PushTx(op.Inside(ctx), tx, rec)
	case inTx:
		sqltx.AfterCommit(func() { q.send(context.WithoutCancel(ctx), rec) })
		op.End(0, nil)

		return nil
	default:
		err = q.store.Push(op.Inside(ctx), rec)
	}

	op.End(0, err)
	if err != nil {
		return fmt.Errorf("queue: push %s: %w", name, err)
	}

	q.pushed(ctx, queue, name)

	return nil
}

// queueOf returns the queue of job, named name: its handler's, else its own
// Queue method's, else default.
func (q *Queue) queueOf(name string, job Job) string {
	q.w.mu.Lock()
	h := q.w.handlers[name]
	q.w.mu.Unlock()
	if h != nil {
		return h.queue
	}

	if j, ok := job.(queued); ok {
		return j.Queue()
	}

	return defaultQueue
}

// send pushes rec once its transaction committed. A store that fails then
// loses the job: the line says so.
func (q *Queue) send(ctx context.Context, rec Record) {
	if err := q.store.Push(ctx, rec); err != nil {
		q.app.Log.Error(ctx, "queue: job lost: push after commit failed", "job", rec.Name, "error", err)
		return
	}

	q.pushed(ctx, rec.Queue, rec.Name)
}

// pushed emits the Pushed event of a job named name on queue.
func (q *Queue) pushed(ctx context.Context, queue, name string) {
	if jobPushed.On() {
		jobPushed.Emit(ctx, Pushed{Queue: queue, Name: name})
	}
}

// checkName fails unless the job name name is 1 to 64 bytes of a-z, 0-9,
// _, . and -.
func checkName(name string) error { return checkWord("job name", name) }

// checkQueue fails unless the queue name name follows the job name rules.
func checkQueue(name string) error { return checkWord("queue name", name) }

// checkWord fails unless name, a kind of name, is 1 to 64 bytes of a-z,
// 0-9, _, . and -.
func checkWord(kind, name string) error {
	if name == "" || len(name) > maxName {
		return fmt.Errorf("queue: %s %q must be 1 to %d bytes", kind, name, maxName)
	}

	for i := range len(name) {
		c := name[i]
		if ('a' > c || c > 'z') && ('0' > c || c > '9') && c != '_' && c != '.' && c != '-' {
			return fmt.Errorf("queue: %s %q may hold only a-z, 0-9, _, . and -", kind, name)
		}
	}

	return nil
}

// Config is the queue's settings, which Open reads from the app's Queue
// fields.
type Config struct {
	// Driver names the driver Open opens: database, redis or memory.
	Driver string
	// URL is the redis driver's server, such as
	// rediss://user:password@host:6379/0. It can hold a password, so it
	// prints as [secret].
	URL config.Secret
	// Prefix starts every key the redis driver writes. Two apps on one
	// server each set their own.
	Prefix string
	// Queues are the queues this process's workers claim from; empty means
	// every queue its handlers put jobs on.
	Queues []string
	// Workers is the jobs run at once in this process.
	Workers int
	// Poll is the wait between claims when none was due.
	Poll time.Duration
	// Tries is the attempts before a job is kept as failed, unless its
	// Handle sets its own.
	Tries int
	// Timeout is the longest run of one attempt, unless its Handle sets
	// its own.
	Timeout time.Duration
	// Shutdown bounds the wait for running jobs at Close.
	Shutdown time.Duration
	// db is app.DB, for the database driver.
	db *db.DB
}

// DefaultConfig returns the database driver, prefix queue, 10 workers, a
// 1s poll, 8 tries, a 1m timeout and a 10s shutdown.
func DefaultConfig() Config {
	return Config{Driver: "database", Prefix: "queue", Workers: 10, Poll: time.Second, Tries: 8, Timeout: time.Minute, Shutdown: 10 * time.Second}
}

// The tops of Workers, Tries and Timeout. A redis claim of more than about
// 10,000 jobs is over its reply's cap; 100 tries at the hour-long top wait
// are days of retries; a lease is Timeout plus 30s.
const (
	maxWorkers = 1024
	maxTries   = 100
	maxTimeout = 24 * time.Hour
)

// check returns a SettingError for each value of cfg it cannot use.
func check(cfg Config) error {
	var errs []error
	if cfg.Workers < 1 || cfg.Workers > maxWorkers {
		errs = append(errs, config.Invalid("queue", "Workers", cfg.Workers, fmt.Sprintf("must be 1 to %d", maxWorkers)))
	}

	if cfg.Tries < 1 || cfg.Tries > maxTries {
		errs = append(errs, config.Invalid("queue", "Tries", cfg.Tries, fmt.Sprintf("must be 1 to %d", maxTries)))
	}

	for _, d := range []struct {
		field string
		v     time.Duration
	}{{"Poll", cfg.Poll}, {"Shutdown", cfg.Shutdown}} {
		if d.v <= 0 {
			errs = append(errs, config.Invalid("queue", d.field, d.v, "must be above zero"))
		}
	}

	if cfg.Timeout <= 0 || cfg.Timeout > maxTimeout {
		errs = append(errs, config.Invalid("queue", "Timeout", cfg.Timeout, "must be above zero and at most 24h"))
	}

	for _, name := range cfg.Queues {
		if checkQueue(name) != nil {
			errs = append(errs, config.Invalid("queue", "Queues", name, "must name queues of 1 to 64 bytes of a-z, 0-9, _, . and -"))
		}
	}

	return errors.Join(errs...)
}
