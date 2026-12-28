package queue

import (
	"context"
	"errors"
	"time"

	"go.vel.build/velocity/db"
	"go.vel.build/velocity/internal/queuehook"
	"go.vel.build/velocity/internal/registry"
)

// init gives the queue suite a queue's store.
func init() { queuehook.Store = func(q any) any { return q.(*Queue).store } }

// Record is one job as a store keeps it.
type Record struct {
	// ID names the job in its store; Push leaves it 0 and the store sets
	// it.
	ID int64
	// Queue is the queue the job is on; Name is its JobName; Payload is
	// the job as JSON.
	Queue   string
	Name    string
	Payload string
	// Attempts counts the claims of the job, the one that returned it
	// included.
	Attempts int
	// Traceparent and Tracestate name the span that pushed the job, or "".
	Traceparent, Tracestate string
	// Delay is the wait before a pushed job may run, for Push.
	Delay time.Duration
	// LastError is a failed job's last error, from Failed.
	LastError string
}

// Count is the jobs of one name on one queue, by state.
type Count struct {
	// Queue and Name are the jobs' queue and name.
	Queue, Name string
	// Ready, Running and Failed count the jobs waiting or due, claimed,
	// and kept as failed.
	Ready, Running, Failed int64
}

// Store is a driver: where the jobs live, keeping time by its own clock. A
// method that ends a claimed job takes the Record Claim returned, and reports
// false, doing nothing, when the job was claimed again since. One that can
// write in the app's transaction is also a TxStore.
type Store interface {
	// Push adds jobs, each due after its Delay.
	Push(ctx context.Context, recs ...Record) error
	// Claim leases up to n due jobs on queues, for the names and durations in
	// leases, counts each claim in Attempts and returns them. A job whose lease
	// ended is due again.
	Claim(ctx context.Context, queues []string, leases map[string]time.Duration, n int) ([]Record, error)
	// Done removes a job that succeeded.
	Done(ctx context.Context, r Record) (bool, error)
	// Retry sets a job due again after wait, keeping msg as its last error.
	Retry(ctx context.Context, r Record, wait time.Duration, msg string) (bool, error)
	// Fail keeps a job as failed, with msg as its last error.
	Fail(ctx context.Context, r Record, msg string) (bool, error)
	// PutBack sets a job due now, its claim not counted.
	PutBack(ctx context.Context, r Record) (bool, error)
	// Counts returns the jobs by queue and name, sorted by both.
	Counts(ctx context.Context) ([]Count, error)
	// Failed returns the n failed jobs that failed last, newest first.
	Failed(ctx context.Context, n int) ([]Record, error)
	// Revive sets failed jobs due now with attempts reset, the one with id or
	// every one for id 0, of name unless name is "", and returns how many.
	Revive(ctx context.Context, id int64, name string) (int64, error)
	// Drop deletes the failed job with id, and reports whether there was
	// one.
	Drop(ctx context.Context, id int64) (bool, error)
	// Close releases what the store holds, such as connections.
	Close() error
}

// TxStore is a store that can also write a job inside the app's own
// transaction, with PushTx, so it commits or rolls back with the app's
// writes. A store that is not one gets the job once the transaction commits.
// Of the framework's drivers only the database driver is one.
type TxStore interface {
	Store
	// PushTx adds jobs through q, the app's *db.Tx or *db.DB.
	PushTx(ctx context.Context, q db.Querier, recs ...Record) error
}

// Driver opens a store for Open, such as the redis driver.
type Driver interface {
	// Name returns the name Config.Driver picks it by, such as redis.
	Name() string
	// Open returns the store for cfg. ctx bounds any work it does to open.
	Open(ctx context.Context, cfg Config) (Store, error)
}

// ErrNoDriver means no driver is registered under Config.Driver.
var ErrNoDriver = errors.New("queue: no driver")

// drivers is the drivers Register keeps.
var drivers = registry.New[Driver]("queue", "memory", "redis")

// Register makes d available to Open under its name; a driver package calls
// it in init. It panics when another driver has the name.
func Register(d Driver) { drivers.Add(d.Name(), d) }
