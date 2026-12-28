// Package sse pushes live updates to browsers as server-sent events: job
// progress, a notification, a dashboard number, a row someone else changed.
//
// A Hub carries events from any process to the streams open on every
// process. Open opens the one the app's SSEDriver names, with the settings
// of the app's SSE fields, such as SSEHeartbeat or SSEReplay; a setting
// without a field keeps its default. SSEDriver has no default: the
// database driver comes with the package and keeps the events in a table
// of app.DB, and sse/memory and sse/redis register the others when the app
// imports them.
//
//	hub, err := sse.Open(ctx, app)
//	app.OnClose(hub.Close)
//
// Every stream ends when ctx is done, so open the hub with the context the
// server's setup gets: the streams end at the first SIGTERM, and the
// server's drain does not wait for them.
//
// Stream is the route's handler. Its func returns the channels of the
// request, which decides who sees what; the route's middleware, such as
// auth.Required, runs as for any route:
//
//	r.Handle("GET /events", hub.Stream(func(r *http.Request) ([]string, error) {
//		id, _ := auth.User(r)
//		return []string{"user." + id}, nil
//	}), auth.Required)
//
// Publish sends an event to one channel, from a handler, a job or a
// command, on any process. Like queue's Push it takes the app's
// transaction: the database driver writes the event through it, so the
// event commits or rolls back with the app's writes; the others send it
// once the transaction commits.
//
//	ev, err := sse.JSON("order.updated", order)
//	err = hub.Publish(ctx, tx, "org."+order.OrgID, ev)
//
// The browser reads the stream with EventSource, which reconnects by
// itself and sends the last event id it saw. The hub then sends what the
// stream missed, kept for SSEReplay, or, past that, an event named reset:
// the page reloads its data. A stream that falls behind by SSEBuffer
// events is closed, and its reconnect gets what it missed the same way.
//
// ./app sse table writes the database driver's migration files.
package sse

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	velocity "go.vel.build/velocity"
	"go.vel.build/velocity/config"
	"go.vel.build/velocity/db"
	"go.vel.build/velocity/internal/appconfig"
	"go.vel.build/velocity/internal/probe"
	"go.vel.build/velocity/internal/tablefile"
)

// MaxData is the largest event data Publish takes, in bytes: an event
// carries ids and small state, and the page fetches the rest.
const MaxData = 64 << 10

// maxName is the longest event name, maxChannel the longest channel name.
const (
	maxName    = 64
	maxChannel = 128
)

// resetName is the event a stream gets when what it missed is not kept.
const resetName = "reset"

// Event is one event.
type Event struct {
	// Name is its event field, which the page's addEventListener picks;
	// "" is message.
	Name string
	// Data is its text, UTF-8; it may hold newlines.
	Data string
}

// JSON returns an event named name whose data is v as JSON.
func JSON(name string, v any) (Event, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return Event{}, fmt.Errorf("sse: event %s: %w", name, err)
	}

	return Event{Name: name, Data: string(b)}, nil
}

// Hub carries events from Publish, on any process, to the streams open on
// this one. Make one with Open. Many goroutines can use one at once.
type Hub struct {
	// app logs.
	app *velocity.App
	// store carries the events; tx is it when it can publish inside the
	// app's transaction, else nil.
	store Store
	tx    TxStore
	// cfg is the settings.
	cfg Config
	// table checks the database driver's table, nil for the others, and
	// checked is set once it passed.
	table   func(ctx context.Context) error
	checked atomic.Bool
	// stop ends the listen loop, and wg waits for it.
	stop context.CancelFunc
	wg   sync.WaitGroup
	// once closes the hub once, keeping its error.
	once sync.Once
	err  error
	// mu guards the streams and their counts.
	mu sync.Mutex
	// channels are the open streams by channel.
	channels map[string]map[*stream]struct{}
	// users counts the open streams by user, anon the anonymous ones by
	// client address; open counts them all.
	users map[string]int
	anon  map[string]int
	open  int
	// draining is true once ctx is done or Close started: no stream opens.
	draining bool
	// watchers get every event delivered here.
	watchers []*watcher
}

// Open returns the hub the app's SSEDriver names, opened by the driver
// registered under that name, with the settings of the app's SSE fields.
// Every stream ends when ctx is done. The database driver needs app.DB, and
// its table is checked when the app serves, or at once when it does already
// or runs a command. It
// fails when a setting has a value it cannot use, naming the app field and
// its key, SSEDriver is empty, there is no such driver, or the store will
// not open.
func Open(ctx context.Context, app *velocity.App) (*Hub, error) {
	cfg, err := settings(app)
	if err != nil {
		return nil, err
	}

	return open(ctx, app, cfg)
}

// settings returns the settings of the app's SSE fields, on app.DB.
func settings(app *velocity.App) (Config, error) {
	cfg := defaultConfig()
	err := appconfig.Read(app, "SSE", &cfg)
	if app != nil {
		cfg.db = app.DB
	}

	return cfg, err
}

// open returns the hub cfg names, as Open does.
func open(ctx context.Context, app *velocity.App, cfg Config) (*Hub, error) {
	// Check the settings, then find the driver and open its store.
	if err := check(cfg); err != nil {
		return nil, appconfig.Err(app, err)
	}

	d, err := drivers.Find(cfg.Driver, ErrNoDriver)
	if err != nil {
		return nil, appconfig.Err(app, err)
	}

	s, err := d.Open(ctx, cfg)
	if err != nil {
		return nil, appconfig.Err(app, drivers.OpenError(cfg.Driver, err))
	}

	h := &Hub{app: app, store: s, cfg: cfg, channels: map[string]map[*stream]struct{}{}, users: map[string]int{}, anon: map[string]int{}}
	h.tx, _ = s.(TxStore)

	// Check the database driver's table when the server starts.
	if c, ok := s.(interface {
		check(ctx context.Context) error
	}); ok {
		h.table = func(ctx context.Context) error {
			if err := c.check(ctx); err != nil {
				return appconfig.Err(app, drivers.OpenError(cfg.Driver, err))
			}

			h.checked.Store(true)

			return nil
		}

		if err := tablefile.AtStart(ctx, app, h.table); err != nil {
			return nil, err
		}
	}

	// Listen until Close, and end the streams when ctx is done.
	lctx, stop := context.WithCancel(context.WithoutCancel(ctx))
	h.stop = stop
	h.wg.Go(func() { h.listen(lctx) })
	context.AfterFunc(ctx, h.drain)

	return h, nil
}

// retryWait is the wait before Listen runs again after a failure.
var retryWait = time.Second

// listen hands each message of the store to the local streams until ctx
// is done, running Listen again after a failure.
func (h *Hub) listen(ctx context.Context) {
	for {
		err := h.store.Listen(ctx, h.deliver)
		if ctx.Err() != nil {
			return
		}

		// Without its table yet, as while db migrate makes it, there is
		// nothing to warn of: the server's start reports it.
		if h.table == nil || h.checked.Load() || h.table(ctx) == nil {
			h.app.Log.Warn(ctx, "sse: listen failed; trying again", "driver", h.cfg.Driver, "error", err)
		}

		select {
		case <-ctx.Done():
			return
		case <-time.After(retryWait):
		}
	}
}

// deliver gives m to each stream on its channel, and to each watcher.
func (h *Hub) deliver(m Message) {
	h.mu.Lock()
	defer h.mu.Unlock()

	for s := range h.channels[m.Channel] {
		s.send(m)
	}

	for _, w := range h.watchers {
		w.fn(m)
	}
}

// drain ends every stream and lets no new one open.
func (h *Hub) drain() {
	h.mu.Lock()
	defer h.mu.Unlock()

	h.draining = true
	for _, streams := range h.channels {
		for s := range streams {
			s.end(reasonShutdown)
		}
	}
}

// Close ends every stream, stops listening and closes the store. A later
// Close returns the first one's error.
func (h *Hub) Close() error {
	h.once.Do(func() {
		h.drain()
		h.stop()
		h.wg.Wait()
		h.err = h.store.Close()
	})

	return h.err
}

// Publish sends e to every stream on channel, on every process. tx is the
// app's *db.Tx, its *db.DB, or nil. The database driver writes the event
// through tx, so inside a transaction it commits or rolls back with the
// app's writes. The other drivers send it once a *db.Tx commits, and never
// after a rollback; with a *db.DB or nil they send it at once. Publish
// fails on a bad channel or name, data that is not UTF-8 or is over
// MaxData, before anything is sent.
func (h *Hub) Publish(ctx context.Context, tx db.Querier, channel string, e Event) error {
	if err := checkEvent(channel, e); err != nil {
		return err
	}

	// Publish in a span: inside the transaction, after its commit, or at
	// once.
	op := probe.Start(ctx, probe.Publish, channel, e.Name, nil)
	m := Message{Channel: channel, Name: e.Name, Data: e.Data}
	sqltx, inTx := tx.(*db.Tx)
	var err error
	switch {
	case h.tx != nil && tx != nil:
		err = h.tx.PublishTx(op.Inside(ctx), tx, m)
	case inTx:
		sqltx.AfterCommit(func() { h.send(context.WithoutCancel(ctx), m) })
		op.End(0, nil)

		return nil
	default:
		err = h.store.Publish(op.Inside(ctx), m)
	}

	op.End(0, err)
	if err != nil {
		return fmt.Errorf("sse: publish to %s: %w", channel, err)
	}

	h.published(ctx, m)

	return nil
}

// send publishes m once its transaction committed. A store that fails then
// loses the event: the line says so.
func (h *Hub) send(ctx context.Context, m Message) {
	if err := h.store.Publish(ctx, m); err != nil {
		h.app.Log.Error(ctx, "sse: event lost: publish after commit failed", "channel", m.Channel, "event", m.Name, "error", err)
		return
	}

	h.published(ctx, m)
}

// checkEvent fails on a bad channel, a bad name, or data that is not
// UTF-8 or is over MaxData.
func checkEvent(channel string, e Event) error {
	if err := checkChannel(channel); err != nil {
		return err
	}

	switch {
	case len(e.Name) > maxName:
		return fmt.Errorf("sse: event name %q is over %d bytes", e.Name, maxName)
	case !line(e.Name):
		return fmt.Errorf("sse: event name %q holds a CR, LF or NUL", e.Name)
	case e.Name == resetName:
		return fmt.Errorf("sse: event name %s is the hub's own", resetName)
	case len(e.Data) > MaxData:
		return fmt.Errorf("sse: event %s data is %d bytes, over MaxData %d", e.Name, len(e.Data), MaxData)
	case !utf8.ValidString(e.Data):
		return fmt.Errorf("sse: event %s data is not UTF-8", e.Name)
	}

	return nil
}

// line reports whether s holds no CR, LF or NUL, so it fits one field.
func line(s string) bool {
	for i := range len(s) {
		if c := s[i]; c == '\r' || c == '\n' || c == 0 {
			return false
		}
	}

	return true
}

// checkChannel fails unless name is 1 to 128 bytes of a-z, 0-9, _, ., :
// and -.
func checkChannel(name string) error {
	if name == "" || len(name) > maxChannel {
		return fmt.Errorf("sse: channel %q must be 1 to %d bytes", name, maxChannel)
	}

	for i := range len(name) {
		c := name[i]
		if ('a' > c || c > 'z') && ('0' > c || c > '9') && c != '_' && c != '.' && c != ':' && c != '-' {
			return fmt.Errorf("sse: channel %q may hold only a-z, 0-9, _, ., : and -", name)
		}
	}

	return nil
}

// Config is the hub's settings, which Open reads from the app's SSE
// fields.
type Config struct {
	// Driver names the driver Open opens: database, memory or redis. It
	// has no default.
	Driver string
	// URL is the redis driver's server, such as
	// rediss://user:password@host:6379/0. It can hold a password, so it
	// prints as [secret].
	URL config.Secret
	// Prefix starts the key the redis driver writes. Two apps on one
	// server each set their own.
	Prefix string
	// Heartbeat is the wait between comment lines on an idle stream, so
	// proxies keep it open.
	Heartbeat time.Duration
	// Retry is the browser's wait before it reconnects; each stream gets
	// Retry plus a random part up to Retry.
	Retry time.Duration
	// Buffer is the events a stream may fall behind by before it is
	// closed.
	Buffer int
	// MaxStreams bounds the streams open on this process.
	MaxStreams int
	// MaxPerUser bounds the streams of one user on this process.
	MaxPerUser int
	// Write bounds the write of one event to a stream.
	Write time.Duration
	// Replay is how long events are kept for a stream that reconnects; 0
	// sends every reconnect a reset.
	Replay time.Duration
	// ReplayMax is the most events one reconnect gets; past it, or past 4
	// MiB of their data, a reset.
	ReplayMax int
	// MaxAge ends a stream once it is open this long, at most 15 minutes
	// for a signed-in user, plus a random part up to a tenth of it. The
	// browser reconnects, so auth and the channels run again: it bounds
	// how long a stream outlives a sign-out. A stream also ends when its
	// credential expires, such as a JWT's exp.
	MaxAge time.Duration
	// Poll is the database driver's wait between reads when none was new.
	Poll time.Duration
	// db is app.DB, for the database driver.
	db *db.DB
}

// defaultConfig returns no driver, prefix sse, a 15s heartbeat, a 3s
// retry, a 64-event buffer, 5000 streams per process and 10 per user, a
// 10s write, a 2m replay of at most 100 events, a 1h max age and a 250ms
// poll.
//
// The heartbeat is the WHATWG HTML authoring note's "every 15 seconds or
// so", under the 60s idle timeout of common proxies. The retry is about
// the browsers' own wait, with the random part spreading the reconnects
// after a deploy closes every stream at once. 5000 streams use about 145
// MB, at the 29 KiB per idle stream measured through the router. The
// replay covers a reconnect, a rolling deploy and a change of network.
// The max age keeps a stream from outliving a sign-out by more than 66
// minutes, at one reconnect per stream per hour.
func defaultConfig() Config {
	return Config{Prefix: "sse", Heartbeat: 15 * time.Second, Retry: 3 * time.Second, Buffer: 64, MaxStreams: 5000, MaxPerUser: 10, Write: 10 * time.Second, Replay: 2 * time.Minute, ReplayMax: 100, MaxAge: time.Hour, Poll: 250 * time.Millisecond}
}

// check returns a SettingError for each value of cfg it cannot use.
func check(cfg Config) error {
	var errs []error
	for _, d := range []struct {
		field string
		v     time.Duration
	}{{"Heartbeat", cfg.Heartbeat}, {"Retry", cfg.Retry}, {"Write", cfg.Write}, {"MaxAge", cfg.MaxAge}, {"Poll", cfg.Poll}} {
		if d.v <= 0 {
			errs = append(errs, config.Invalid("sse", d.field, d.v, "must be above zero"))
		}
	}

	if cfg.Replay < 0 {
		errs = append(errs, config.Invalid("sse", "Replay", cfg.Replay, "must not be below zero"))
	}

	for _, n := range []struct {
		field string
		v     int
	}{{"Buffer", cfg.Buffer}, {"MaxStreams", cfg.MaxStreams}, {"MaxPerUser", cfg.MaxPerUser}, {"ReplayMax", cfg.ReplayMax}} {
		if n.v < 1 {
			errs = append(errs, config.Invalid("sse", n.field, n.v, "must be at least 1"))
		}
	}

	return errors.Join(errs...)
}
