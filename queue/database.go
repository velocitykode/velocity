package queue

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"go.vel.build/velocity/db"
	"go.vel.build/velocity/internal/tablefile"
)

// init registers the database driver, which comes with the package.
func init() { Register(dbDriver{}) }

// ownTable reads none of the jobs table's rows, only the columns every step
// of it has: it fails on a jobs table the queue did not make.
const ownTable = `SELECT id, queue, name, payload, state, attempts, run_at FROM jobs WHERE 1 = 0`

// errNoDB is the error for the database driver on an app without a
// database.
var errNoDB = errors.New("needs the app's database: set DB_URL")

// dbDriver keeps the jobs in the jobs table of app.DB.
type dbDriver struct{}

// Name returns database.
func (dbDriver) Name() string { return "database" }

// Open returns a store on cfg's database. It reads no table: the queue's
// Open has it checked.
func (dbDriver) Open(_ context.Context, cfg Config) (Store, error) {
	if cfg.db == nil {
		return nil, errNoDB
	}

	return dbStore{q: cfg.db}, nil
}

// dbStore runs the queue's SQL through q: the app's *db.DB, or a
// transaction Work was given.
type dbStore struct {
	// q runs the SQL.
	q db.Querier
}

// check reads every column of the jobs table the queue uses.
func (s dbStore) check(ctx context.Context) error {
	return tablefile.Check(ctx, s.q, "table jobs is missing or lacks a column; run ./app queue table, then ./app db migrate", func(ctx context.Context) error {
		_, err := db.Exec(ctx, s.q, `SELECT id, queue, name, payload, state, attempts, run_at, traceparent, tracestate, last_error, created_at, failed_at FROM jobs WHERE 1 = 0`)
		return err
	})
}

// row is a job's row as the claim returns it.
type row struct {
	ID          int64  `db:"id"`
	Queue       string `db:"queue"`
	Name        string `db:"name"`
	Payload     string `db:"payload"`
	Attempts    int    `db:"attempts"`
	Traceparent string `db:"traceparent"`
	Tracestate  string `db:"tracestate"`
}

// Push adds jobs through the store's database.
func (s dbStore) Push(ctx context.Context, recs ...Record) error { return s.PushTx(ctx, s.q, recs...) }

// PushTx adds jobs through q, each due after its Delay on the database's
// clock.
func (dbStore) PushTx(ctx context.Context, q db.Querier, recs ...Record) error {
	for _, r := range recs {
		var err error
		if q.Engine() == db.Postgres {
			_, err = db.Exec(ctx, q, `INSERT INTO jobs (queue, name, payload, run_at, traceparent, tracestate) VALUES ($1, $2, $3, now() + make_interval(secs => $4), $5, $6)`, r.Queue, r.Name, r.Payload, r.Delay.Seconds(), r.Traceparent, r.Tracestate)
		} else {
			_, err = db.Exec(ctx, q, `INSERT INTO jobs (queue, name, payload, run_at, traceparent, tracestate) VALUES ($1, $2, $3, strftime('%Y-%m-%d %H:%M:%f', 'now', '+' || $4 || ' seconds'), $5, $6)`, r.Queue, r.Name, r.Payload, r.Delay.Seconds(), r.Traceparent, r.Tracestate)
		}

		if err != nil {
			return err
		}
	}

	return nil
}

// clipLen is MaxPayload+1: a claim reads at most that many characters of a
// job's payload and trace headers, so a row written far over MaxPayload is
// not read whole; its payload, cut, does not decode, and the workers fail
// it. pgClipLen, 64*MaxPayload+1, is the payload's on Postgres: jsonb gives
// JSON back with a space after each comma and colon and each number in
// full, 1e+308 as 309 digits, so a payload Push took can come back up to
// about 45 times longer.
const (
	clipLen   = "65537"
	pgClipLen = "4194305"
)

// maxClaimBytes is the most one claim reads, 64 MiB, of the payloads and
// trace headers as the claim cuts them; the rows past it stay due for the
// next claim. pgSize and liteSize measure a row that way.
const (
	maxClaimBytes = "67108864"
	pgSize        = "octet_length(left(payload::text, " + pgClipLen + ")) + octet_length(left(traceparent, " + clipLen + ")) + octet_length(left(tracestate, " + clipLen + "))"
	liteSize      = "length(CAST(substr(payload, 1, " + clipLen + ") AS BLOB)) + length(CAST(substr(traceparent, 1, " + clipLen + ") AS BLOB)) + length(CAST(substr(tracestate, 1, " + clipLen + ") AS BLOB))"
)

// Claim marks up to n due jobs on the queues, of the names in leases, as
// running, with FOR UPDATE SKIP LOCKED on Postgres and under SQLite's write
// lock. Due means ready and past run_at, or running past its lease. On
// Postgres one queue is one index scan; with more, each queue is read on
// its own, in the due index's order, then the oldest n are taken.
func (s dbStore) Claim(ctx context.Context, queues []string, leases map[string]time.Duration, n int) ([]Record, error) {
	// With no queue or no name there is nothing to claim.
	if len(queues) == 0 || len(leases) == 0 {
		return nil, nil
	}

	// Each name's lease in seconds; a map of names to finite seconds always
	// encodes.
	secs := make(map[string]float64, len(leases))
	for name, d := range leases {
		secs[name] = d.Seconds()
	}

	b, _ := json.Marshal(secs)
	qs, _ := json.Marshal(queues)
	var rows []row
	var err error
	switch {
	case s.q.Engine() == db.Postgres && len(queues) == 1:
		rows, err = db.Query[row](ctx, s.q, `UPDATE jobs AS j
SET state = 'running', attempts = j.attempts + 1, run_at = now() + make_interval(secs => ($1::jsonb ->> j.name)::float8)
WHERE j.id IN (
	SELECT id FROM (
		SELECT id, sum(`+pgSize+`) OVER (ORDER BY run_at, id) AS total FROM (
			SELECT id, run_at, payload, traceparent, tracestate FROM jobs
			WHERE queue = $3 AND state <> 'failed' AND run_at <= now() AND name IN (SELECT jsonb_object_keys($1::jsonb))
			ORDER BY run_at, id
			LIMIT $2
			FOR UPDATE SKIP LOCKED) AS c) AS w
	WHERE total <= `+maxClaimBytes+`)
RETURNING j.id, j.queue, j.name, left(j.payload::text, `+pgClipLen+`) AS payload, j.attempts, left(j.traceparent, `+clipLen+`) AS traceparent, left(j.tracestate, `+clipLen+`) AS tracestate`, string(b), n, queues[0])
	case s.q.Engine() == db.Postgres:
		rows, err = db.Query[row](ctx, s.q, `UPDATE jobs AS j
SET state = 'running', attempts = j.attempts + 1, run_at = now() + make_interval(secs => ($1::jsonb ->> j.name)::float8)
WHERE j.id IN (
	SELECT id FROM (
		SELECT id, sum(`+pgSize+`) OVER (ORDER BY run_at, id) AS total FROM (
			SELECT d.* FROM jsonb_array_elements_text($3::jsonb) AS q(name), LATERAL (
				SELECT id, run_at, payload, traceparent, tracestate FROM jobs
				WHERE queue = q.name AND state <> 'failed' AND run_at <= now() AND name IN (SELECT jsonb_object_keys($1::jsonb))
				ORDER BY run_at, id
				LIMIT $2
				FOR UPDATE SKIP LOCKED) AS d
			ORDER BY d.run_at, d.id
			LIMIT $2) AS c) AS w
	WHERE total <= `+maxClaimBytes+`)
RETURNING j.id, j.queue, j.name, left(j.payload::text, `+pgClipLen+`) AS payload, j.attempts, left(j.traceparent, `+clipLen+`) AS traceparent, left(j.tracestate, `+clipLen+`) AS tracestate`, string(b), n, string(qs))
	default:
		rows, err = db.Query[row](ctx, s.q, `UPDATE jobs
SET state = 'running', attempts = attempts + 1, run_at = strftime('%Y-%m-%d %H:%M:%f', 'now', '+' || json_extract($1, '$."' || name || '"') || ' seconds')
WHERE id IN (
	SELECT id FROM (
		SELECT id, sum(`+liteSize+`) OVER (ORDER BY run_at, id) AS total FROM (
			SELECT id, run_at, payload, traceparent, tracestate FROM jobs
			WHERE state <> 'failed' AND run_at <= strftime('%Y-%m-%d %H:%M:%f', 'now') AND queue IN (SELECT value FROM json_each($3)) AND name IN (SELECT key FROM json_each($1))
			ORDER BY run_at, id
			LIMIT $2))
	WHERE total <= `+maxClaimBytes+`)
RETURNING id, queue, name, substr(payload, 1, `+clipLen+`) AS payload, attempts, substr(traceparent, 1, `+clipLen+`) AS traceparent, substr(tracestate, 1, `+clipLen+`) AS tracestate`, string(b), n, string(qs))
	}

	recs := make([]Record, len(rows))
	for i, r := range rows {
		recs[i] = Record{ID: r.ID, Queue: r.Queue, Name: r.Name, Payload: r.Payload, Attempts: r.Attempts, Traceparent: r.Traceparent, Tracestate: r.Tracestate}
	}

	return recs, err
}

// Done deletes a job that succeeded.
func (s dbStore) Done(ctx context.Context, r Record) (bool, error) {
	n, err := db.Exec(ctx, s.q, `DELETE FROM jobs WHERE id = $1 AND attempts = $2 AND state = 'running'`, r.ID, r.Attempts)

	return n == 1, err
}

// Retry sets a job ready again after wait, keeping msg.
func (s dbStore) Retry(ctx context.Context, r Record, wait time.Duration, msg string) (bool, error) {
	var n int64
	var err error
	if s.q.Engine() == db.Postgres {
		n, err = db.Exec(ctx, s.q, `UPDATE jobs SET state = 'ready', run_at = now() + make_interval(secs => $3), last_error = $4 WHERE id = $1 AND attempts = $2 AND state = 'running'`, r.ID, r.Attempts, wait.Seconds(), msg)
	} else {
		n, err = db.Exec(ctx, s.q, `UPDATE jobs SET state = 'ready', run_at = strftime('%Y-%m-%d %H:%M:%f', 'now', '+' || $3 || ' seconds'), last_error = $4 WHERE id = $1 AND attempts = $2 AND state = 'running'`, r.ID, r.Attempts, wait.Seconds(), msg)
	}

	return n == 1, err
}

// Fail keeps a job as failed, with msg.
func (s dbStore) Fail(ctx context.Context, r Record, msg string) (bool, error) {
	var n int64
	var err error
	if s.q.Engine() == db.Postgres {
		n, err = db.Exec(ctx, s.q, `UPDATE jobs SET state = 'failed', failed_at = now(), last_error = $3 WHERE id = $1 AND attempts = $2 AND state = 'running'`, r.ID, r.Attempts, msg)
	} else {
		n, err = db.Exec(ctx, s.q, `UPDATE jobs SET state = 'failed', failed_at = strftime('%Y-%m-%d %H:%M:%f', 'now'), last_error = $3 WHERE id = $1 AND attempts = $2 AND state = 'running'`, r.ID, r.Attempts, msg)
	}

	return n == 1, err
}

// PutBack sets a job ready now, its claim not counted.
func (s dbStore) PutBack(ctx context.Context, r Record) (bool, error) {
	var n int64
	var err error
	if s.q.Engine() == db.Postgres {
		n, err = db.Exec(ctx, s.q, `UPDATE jobs SET state = 'ready', attempts = attempts - 1, run_at = now() WHERE id = $1 AND attempts = $2 AND state = 'running'`, r.ID, r.Attempts)
	} else {
		n, err = db.Exec(ctx, s.q, `UPDATE jobs SET state = 'ready', attempts = attempts - 1, run_at = strftime('%Y-%m-%d %H:%M:%f', 'now') WHERE id = $1 AND attempts = $2 AND state = 'running'`, r.ID, r.Attempts)
	}

	return n == 1, err
}

// stateCount is the number of jobs of one queue and name in one state.
type stateCount struct {
	Queue string `db:"queue"`
	Name  string `db:"name"`
	State string `db:"state"`
	N     int64  `db:"n"`
}

// Counts returns the jobs by queue and name.
func (s dbStore) Counts(ctx context.Context) ([]Count, error) {
	rows, err := db.Query[stateCount](ctx, s.q, `SELECT queue, name, state, count(*) AS n FROM jobs GROUP BY queue, name, state ORDER BY queue, name, state`)
	var out []Count
	for _, r := range rows {
		if len(out) == 0 || out[len(out)-1].Queue != r.Queue || out[len(out)-1].Name != r.Name {
			out = append(out, Count{Queue: r.Queue, Name: r.Name})
		}

		c := &out[len(out)-1]
		switch r.State {
		case "ready":
			c.Ready = r.N
		case "running":
			c.Running = r.N
		default:
			c.Failed = r.N
		}
	}

	return out, err
}

// failedRow is a job kept as failed.
type failedRow struct {
	ID        int64  `db:"id"`
	Queue     string `db:"queue"`
	Name      string `db:"name"`
	Attempts  int    `db:"attempts"`
	LastError string `db:"last_error"`
}

// Failed returns the n newest failed jobs.
func (s dbStore) Failed(ctx context.Context, n int) ([]Record, error) {
	rows, err := db.Query[failedRow](ctx, s.q, `SELECT id, queue, name, attempts, last_error FROM jobs WHERE state = 'failed' ORDER BY failed_at DESC, id DESC LIMIT $1`, n)
	recs := make([]Record, len(rows))
	for i, r := range rows {
		recs[i] = Record{ID: r.ID, Queue: r.Queue, Name: r.Name, Attempts: r.Attempts, LastError: r.LastError}
	}

	return recs, err
}

// Revive sets failed jobs ready now, their attempts reset.
func (s dbStore) Revive(ctx context.Context, id int64, name string) (int64, error) {
	if s.q.Engine() == db.Postgres {
		return db.Exec(ctx, s.q, `UPDATE jobs SET state = 'ready', attempts = 0, run_at = now(), failed_at = NULL, last_error = '' WHERE state = 'failed' AND ($1 = 0 OR id = $1) AND ($2 = '' OR name = $2)`, id, name)
	}

	return db.Exec(ctx, s.q, `UPDATE jobs SET state = 'ready', attempts = 0, run_at = strftime('%Y-%m-%d %H:%M:%f', 'now'), failed_at = NULL, last_error = '' WHERE state = 'failed' AND ($1 = 0 OR id = $1) AND ($2 = '' OR name = $2)`, id, name)
}

// Drop deletes the failed job with id.
func (s dbStore) Drop(ctx context.Context, id int64) (bool, error) {
	n, err := db.Exec(ctx, s.q, `DELETE FROM jobs WHERE id = $1 AND state = 'failed'`, id)

	return n == 1, err
}

// Close does nothing: the app closes its database.
func (dbStore) Close() error { return nil }

// on returns the store working through q, a transaction Work was given.
func (dbStore) on(q db.Querier) Store { return dbStore{q: q} }
