package sse

import (
	"context"
	"encoding/json/v2"
	"errors"
	"strconv"
	"strings"
	"time"

	"go.vel.build/velocity/db"
	"go.vel.build/velocity/internal/tablefile"
)

// init registers the database driver, which comes with the package.
func init() { Register(dbDriver{}) }

// The database driver's limits.
const (
	// page is the most events one read returns; a full page reads again
	// at once.
	page = 500
	// minKeep is the least time an event is kept, so every process reads
	// it before it goes, whatever Replay is.
	minKeep = time.Minute
)

// trimEvery is the wait between deletes of the events past their time.
var trimEvery = time.Minute

// errNoDB is the error for the database driver on an app without a
// database.
var errNoDB = errors.New("needs the app's database: set DB_URL")

// dbDriver keeps the events in the sse_events table of app.DB.
type dbDriver struct{}

// Name returns database.
func (dbDriver) Name() string { return "database" }

// Open returns a store on cfg's database. It reads no table: the hub's Open
// has it checked.
func (dbDriver) Open(_ context.Context, cfg Config) (Store, error) {
	if cfg.db == nil {
		return nil, errNoDB
	}

	pg := cfg.db.Engine() == db.Postgres

	return &dbStore{d: cfg.db, pg: pg, keep: max(cfg.Replay, minKeep), poll: cfg.Poll}, nil
}

// dbStore keeps the events in a table. Listen reads them in commit order:
// on Postgres by transaction id, below the oldest transaction still
// running, so an event whose transaction commits late is never passed
// over; on SQLite by id, as one writer at a time commits in id order.
type dbStore struct {
	// d is the app's database; pg is true for Postgres.
	d  *db.DB
	pg bool
	// keep is how long events stay; poll is the wait between reads.
	keep, poll time.Duration
	// started is true once Listen set the cursor: every event up to xid
	// and id was read.
	started bool
	xid     uint64
	id      int64
	// trimmed is when Listen last deleted old events.
	trimmed time.Time
}

// check reads every column of the sse_events table the hub uses.
func (s *dbStore) check(ctx context.Context) error {
	return tablefile.Check(ctx, s.d, "table sse_events is missing or lacks a column; run ./app sse table, then ./app db migrate", func(ctx context.Context) error {
		if s.pg {
			_, err := db.Exec(ctx, s.d, `SELECT id, xid, channel, name, data, created_at FROM sse_events WHERE 1 = 0`)
			return err
		}

		_, err := db.Exec(ctx, s.d, `SELECT id, channel, name, data, created_at FROM sse_events WHERE 1 = 0`)

		return err
	})
}

// row is an event's row.
type row struct {
	ID      int64  `db:"id"`
	XID     string `db:"xid"`
	Channel string `db:"channel"`
	Name    string `db:"name"`
	Data    string `db:"data"`
}

// message returns the row as a message, its ID the row's place in commit
// order.
func (s *dbStore) message(e row) Message {
	id := strconv.FormatInt(e.ID, 10)
	if s.pg {
		id = e.XID + "-" + id
	}

	return Message{ID: id, Channel: e.Channel, Name: e.Name, Data: e.Data}
}

// Publish adds m through the store's database.
func (s *dbStore) Publish(ctx context.Context, m Message) error { return s.PublishTx(ctx, s.d, m) }

// PublishTx adds m through q.
func (*dbStore) PublishTx(ctx context.Context, q db.Querier, m Message) error {
	_, err := db.Exec(ctx, q, `INSERT INTO sse_events (channel, name, data) VALUES ($1, $2, $3)`, m.Channel, m.Name, m.Data)

	return err
}

// Listen reads the new events every poll, and a full page again at once,
// and deletes the old ones every minute. The first Listen starts after the
// events already there.
func (s *dbStore) Listen(ctx context.Context, fn func(Message)) error {
	if !s.started {
		if err := s.begin(ctx); err != nil {
			return err
		}

		s.started = true
	}

	for {
		n, err := s.read(ctx, fn)
		if err != nil {
			return err
		}

		if err := s.trim(ctx); err != nil {
			return err
		}

		if n == page {
			continue
		}

		select {
		case <-ctx.Done():
			return nil
		case <-time.After(s.poll):
		}
	}
}

// begin sets the cursor after the events already there.
func (s *dbStore) begin(ctx context.Context) error {
	if s.pg {
		x, err := s.xmin(ctx)
		s.xid = x

		return err
	}

	rows, err := db.Query[struct {
		ID int64 `db:"id"`
	}](ctx, s.d, `SELECT COALESCE(MAX(id), 0) AS id FROM sse_events`)
	if err != nil {
		return err
	}

	s.id = rows[0].ID

	return nil
}

// xmin returns the oldest transaction id still running: every one below it
// has committed or rolled back.
func (s *dbStore) xmin(ctx context.Context) (uint64, error) {
	rows, err := db.Query[struct {
		X string `db:"x"`
	}](ctx, s.d, `SELECT pg_snapshot_xmin(pg_current_snapshot())::text AS x`)
	if err != nil {
		return 0, err
	}

	return strconv.ParseUint(rows[0].X, 10, 64)
}

// read hands fn the next page of events after the cursor, moves the cursor
// on, and returns how many it read.
func (s *dbStore) read(ctx context.Context, fn func(Message)) (int, error) {
	var rows []row
	var x uint64
	var err error
	if s.pg {
		// Read only below the oldest running transaction.
		if x, err = s.xmin(ctx); err != nil {
			return 0, err
		}

		rows, err = db.Query[row](ctx, s.d, `SELECT id, xid::text AS xid, channel, name, data FROM sse_events WHERE (xid, id) > ($1::text::xid8, $2) AND xid < $3::text::xid8 ORDER BY xid, id LIMIT 500`, strconv.FormatUint(s.xid, 10), s.id, strconv.FormatUint(x, 10))
	} else {
		rows, err = db.Query[row](ctx, s.d, `SELECT id, '' AS xid, channel, name, data FROM sse_events WHERE id > $1 ORDER BY id LIMIT 500`, s.id)
	}

	if err != nil {
		return 0, err
	}

	for _, e := range rows {
		fn(s.message(e))
		s.id = e.ID
		if s.pg {
			s.xid, _ = strconv.ParseUint(e.XID, 10, 64)
		}
	}

	// A short page read every event below x: go on from x.
	if s.pg && len(rows) < page && x > s.xid {
		s.xid, s.id = x, 0
	}

	return len(rows), nil
}

// trim deletes the events older than keep, once every trimEvery.
func (s *dbStore) trim(ctx context.Context) error {
	if time.Since(s.trimmed) < trimEvery {
		return nil
	}

	var err error
	if s.pg {
		_, err = db.Exec(ctx, s.d, `DELETE FROM sse_events WHERE created_at < now() - make_interval(secs => $1)`, s.keep.Seconds())
	} else {
		_, err = db.Exec(ctx, s.d, `DELETE FROM sse_events WHERE created_at < strftime('%Y-%m-%d %H:%M:%f', 'now', '-' || $1 || ' seconds')`, s.keep.Seconds())
	}

	if err == nil {
		s.trimmed = time.Now()
	}

	return err
}

// Since returns up to n events on channels after the one with id, or
// ErrGone when there is no such event.
func (s *dbStore) Since(ctx context.Context, id string, channels []string, n int) ([]Message, error) {
	// Find the event the stream saw last.
	x, num, ok := s.parse(id)
	if !ok {
		return nil, ErrGone
	}

	chs, _ := json.Marshal(channels)
	var rows []row
	var err error
	if s.pg {
		rows, err = db.Query[row](ctx, s.d, `SELECT id, xid::text AS xid, channel, name, data FROM sse_events WHERE xid = $1::text::xid8 AND id = $2`, x, num)
	} else {
		rows, err = db.Query[row](ctx, s.d, `SELECT id, '' AS xid, channel, name, data FROM sse_events WHERE id = $1`, num)
	}

	switch {
	case err != nil:
		return nil, err
	case len(rows) == 0:
		return nil, ErrGone
	}

	// Read what came after it, in commit order.
	if s.pg {
		rows, err = db.Query[row](ctx, s.d, `SELECT id, xid::text AS xid, channel, name, data FROM sse_events WHERE (xid, id) > ($1::text::xid8, $2) AND xid < pg_snapshot_xmin(pg_current_snapshot()) AND channel IN (SELECT jsonb_array_elements_text($3::jsonb)) ORDER BY xid, id LIMIT $4`, x, num, string(chs), n)
	} else {
		rows, err = db.Query[row](ctx, s.d, `SELECT id, '' AS xid, channel, name, data FROM sse_events WHERE id > $1 AND channel IN (SELECT value FROM json_each($2)) ORDER BY id LIMIT $3`, num, string(chs), n)
	}

	if err != nil {
		return nil, err
	}

	msgs := make([]Message, len(rows))
	for i, e := range rows {
		msgs[i] = s.message(e)
	}

	return msgs, nil
}

// parse returns the transaction id and the id of an event's ID: xid-id on
// Postgres, id on SQLite.
func (s *dbStore) parse(id string) (x string, num int64, ok bool) {
	n := id
	if s.pg {
		if x, n, ok = strings.Cut(id, "-"); !ok {
			return "", 0, false
		}

		if _, err := strconv.ParseUint(x, 10, 64); err != nil {
			return "", 0, false
		}
	}

	num, err := strconv.ParseInt(n, 10, 64)

	return x, num, err == nil
}

// Close does nothing: the database is the app's.
func (*dbStore) Close() error { return nil }
