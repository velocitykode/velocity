package sqlite_test

import (
	"context"
	"errors"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	velocity "go.vel.build/velocity"
	"go.vel.build/velocity/config"
	"go.vel.build/velocity/db"
	"go.vel.build/velocity/event"
	"go.vel.build/velocity/internal/apptest"
	"go.vel.build/velocity/sse"
	_ "go.vel.build/velocity/sse/memory"
	"go.vel.build/velocity/webtest"
)

// init registers a driver whose store refuses every publish, for the event
// a store loses after a commit.
func init() { sse.Register(refusing{}) }

// refusing opens a store that refuses every publish.
type refusing struct{}

// Name returns ssetest-refusing.
func (refusing) Name() string { return "ssetest-refusing" }

// Open returns a store that refuses every publish.
func (refusing) Open(context.Context, sse.Config) (sse.Store, error) { return refusingStore{}, nil }

// refusingStore refuses every publish, and listens until ctx is done.
type refusingStore struct{}

// Publish refuses.
func (refusingStore) Publish(context.Context, sse.Message) error { return errors.New("store down") }

// Listen waits for ctx.
func (refusingStore) Listen(ctx context.Context, _ func(sse.Message)) error {
	<-ctx.Done()
	return nil
}

// Since finds nothing.
func (refusingStore) Since(context.Context, string, []string, int) ([]sse.Message, error) {
	return nil, nil
}

// Close does nothing.
func (refusingStore) Close() error { return nil }

// TestSSE runs the sse database driver's tests on a SQLite file.
func TestSSE(t *testing.T) {
	sseSuite(t, func(t *testing.T) string {
		return "sqlite://" + escape.Replace(filepath.Join(t.TempDir(), "test.db"))
	}, false)
}

// faults fails each SQL statement holding its text, through a db.Statement
// listener.
type faults struct {
	mu   sync.Mutex
	text string
}

// set makes the statements holding text fail; "" fails none.
func (f *faults) set(text string) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.text = text
}

// check fails a statement holding the text.
func (f *faults) check(_ context.Context, s db.Statement) error {
	f.mu.Lock()
	defer f.mu.Unlock()

	if f.text != "" && strings.Contains(s.SQL, f.text) {
		return errors.New("injected fault")
	}

	return nil
}

// sseApp returns an app on the database url names, logging JSON to a
// file, with the sse_events table migrated from dir, and the file.
func sseApp(t *testing.T, url, dir string, fields map[string]any) (*velocity.App, string) {
	t.Helper()

	logFile := filepath.Join(t.TempDir(), "app.log")
	all := map[string]any{"DBURL": config.NewSecret(url), "DBMigrations": dir, "LogStack": []string{"file"}, "LogFile": logFile, "LogFormat": "json", "SSEDriver": "database", "SSEPoll": 10 * time.Millisecond, "SSEBuffer": 1000}
	maps.Copy(all, fields)

	return apptest.New(t, nil, all), logFile
}

// command runs ./shop with args on app, which closes it.
func command(t *testing.T, app *velocity.App, args ...string) error {
	t.Helper()

	app.Commands(sse.Commands()...)
	old := os.Args
	defer func() { os.Args = old }()
	os.Args = append([]string{"shop"}, args...)

	return app.Run(t.Context())
}

// logHas waits up to 3s for the log file to hold want.
func logHas(t *testing.T, file, want string) {
	t.Helper()

	for range 300 {
		if b, _ := os.ReadFile(file); strings.Contains(string(b), want) {
			return
		}

		time.Sleep(10 * time.Millisecond)
	}

	b, _ := os.ReadFile(file)
	t.Fatalf("log lacks %q:\n%s", want, b)
}

// sseSuite runs the database driver's tests on the database url gives;
// pg is true for Postgres.
func sseSuite(t *testing.T, newURL func(t *testing.T) string, pg bool) {
	url, dir := newURL(t), t.TempDir()
	ctx := t.Context()
	idPattern := regexp.MustCompile(`^[0-9]+$`)
	if pg {
		idPattern = regexp.MustCompile(`^[0-9]+-[0-9]+$`)
	}

	// sse table writes the table's files, once, and db migrate runs them.
	for _, args := range [][]string{{"sse", "table", "--dir", dir}, {"sse", "table", "--dir", dir}, {"db", "migrate"}, {"sse", "table", "--dir", dir}} {
		a, _ := sseApp(t, url, dir, nil)
		if err := command(t, a, args...); err != nil {
			t.Fatalf("%s = %v", args, err)
		}
	}

	if files, _ := filepath.Glob(filepath.Join(dir, "*_sse_events_1.*.sql")); len(files) != 2 {
		t.Fatalf("migration files = %q", files)
	}

	// A database whose sse_events table the hub did not make gets no
	// files.
	other, _ := sseApp(t, newURL(t), dir, nil)
	if _, err := db.Exec(ctx, other.DB, `CREATE TABLE sse_events (x integer)`); err != nil {
		t.Fatal(err)
	}

	if err := command(t, other, "sse", "table", "--dir", t.TempDir()); err == nil || !strings.Contains(err.Error(), "already has a table named sse_events that the hub did not make") {
		t.Fatalf("sse table on a foreign table = %v", err)
	}

	// An event already there is not sent.
	f := &faults{}
	app, logFile := sseApp(t, url, dir, nil)
	app.Events(event.Before(f.check))
	if _, err := db.Exec(ctx, app.DB, `INSERT INTO sse_events (channel, name, data) VALUES ('a', 'old', 'x')`); err != nil {
		t.Fatal(err)
	}

	// The first Listen and its first trim fail once each, then go on.
	if pg {
		f.set("pg_snapshot_xmin(pg_current_snapshot())::text")
	} else {
		f.set("MAX(id)")
	}

	hub, err := sse.Open(ctx, app)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { hub.Close() })
	waitCount(t, logFile, "sse: listen failed; trying again", 1)
	f.set("DELETE FROM sse_events")
	waitCount(t, logFile, "sse: listen failed; trying again", 2)
	f.set("")

	app.Web.Handle("GET /events", hub.Stream(func(r *http.Request) ([]string, error) {
		return strings.Split(r.URL.Query().Get("ch"), ","), nil
	}))

	c := webtest.New(t, app.Web)
	s := c.Stream("/events?ch=a")
	publish := func(tx db.Querier, ch, name string) error {
		return hub.Publish(ctx, tx, ch, sse.Event{Name: name, Data: name + " data"})
	}

	next := func(s *webtest.Stream, want string) webtest.Event {
		t.Helper()
		e := s.Next().Is(want)
		if !idPattern.MatchString(e.ID) || e.Data != want+" data" {
			t.Fatalf("event = %+v", e)
		}

		return e
	}

	// Outside a transaction; inside one that commits; not one that rolls
	// back.
	if err := publish(nil, "a", "plain"); err != nil {
		t.Fatal(err)
	}

	first := next(s, "plain")
	if err := app.DB.Tx(ctx, func(tx *db.Tx) error { return publish(tx, "a", "committed") }); err != nil {
		t.Fatal(err)
	}

	errRollback := errors.New("roll back")
	if err := app.DB.Tx(ctx, func(tx *db.Tx) error { return errors.Join(publish(tx, "a", "rolled"), errRollback) }); !errors.Is(err, errRollback) {
		t.Fatal(err)
	}

	if err := publish(app.DB, "a", "after"); err != nil {
		t.Fatal(err)
	}

	next(s, "committed")
	next(s, "after")

	// On Postgres a transaction that commits late is still sent: the read
	// waits for it, then sends both in commit order.
	if pg {
		inserted, release, done := make(chan struct{}), make(chan struct{}), make(chan error, 1)
		go func() {
			done <- app.DB.Tx(ctx, func(tx *db.Tx) error {
				err := publish(tx, "a", "held")
				close(inserted)
				<-release

				return err
			})
		}()

		<-inserted
		if err := publish(nil, "a", "later"); err != nil {
			t.Fatal(err)
		}

		time.Sleep(100 * time.Millisecond)
		close(release)
		if err := <-done; err != nil {
			t.Fatal(err)
		}

		next(s, "held")
		next(s, "later")
	}

	// More than a page in one commit: every event, in order.
	if err := app.DB.Tx(ctx, func(tx *db.Tx) error {
		for i := range 600 {
			if err := publish(tx, "a", "burst"+strconv.Itoa(i)); err != nil {
				return err
			}
		}

		return nil
	}); err != nil {
		t.Fatal(err)
	}

	for i := range 600 {
		next(s, "burst"+strconv.Itoa(i))
	}

	// A reconnect gets what it missed on its channels only.
	for _, ch := range []string{"b", "c", "b"} {
		if err := publish(nil, ch, "missed-"+ch); err != nil {
			t.Fatal(err)
		}
	}

	again := c.Header("Last-Event-ID", first.ID).Stream("/events?ch=b")
	next(again, "missed-b")
	next(again, "missed-b")
	again.Close()

	// An id that is not one, or that the table does not hold, gets a
	// reset.
	ids := []string{"x", "a-1", "9-x", "99999999-99999999", "99999999"}
	if pg {
		ids = append(ids, "1")
	}

	for _, id := range ids {
		r := c.Header("Last-Event-ID", id).Stream("/events?ch=b")
		r.Next().Is("reset")
		r.Close()
	}

	// A replay whose reads fail ends the stream.
	exists := "WHERE id = $1"
	if pg {
		exists = "AND id = $2"
	}

	for _, text := range []string{exists, " IN (SELECT "} {
		f.set(text)
		c.Header("Last-Event-ID", first.ID).Stream("/events?ch=b").Ended()
		f.set("")
	}

	logHas(t, logFile, "sse: replay: injected fault")

	// A publish the table refuses fails.
	f.set("INSERT INTO sse_events")
	if err := publish(nil, "a", "refused"); err == nil || !strings.Contains(err.Error(), "sse: publish to a: ") {
		t.Fatalf("publish with a failing insert = %v", err)
	}

	// A read that fails is read again from where it stopped: nothing is
	// lost.
	reads := []string{"ORDER BY id LIMIT 500"}
	if pg {
		reads = []string{"ORDER BY xid, id LIMIT 500", "pg_snapshot_xmin(pg_current_snapshot())::text"}
	}

	for _, text := range reads {
		before := logCount(logFile, "sse: listen failed")
		f.set(text)
		if err := publish(nil, "a", "during"); err != nil {
			t.Fatal(err)
		}

		waitCount(t, logFile, "sse: listen failed", before+1)
		f.set("")
		next(s, "during")
	}

	// A store without transactions publishes once the transaction
	// commits, never after a rollback; one that fails then loses the
	// event, with a line.
	sent := make(chan sse.Published, 4)
	for _, driver := range []string{"memory", "ssetest-refusing"} {
		app, logFile := sseApp(t, url, dir, map[string]any{"SSEDriver": driver})
		app.Events(event.After(func(_ context.Context, e sse.Published) { sent <- e }))
		h, err := sse.Open(ctx, app)
		if err != nil {
			t.Fatal(err)
		}

		if err := app.DB.Tx(ctx, func(tx *db.Tx) error {
			return errors.Join(h.Publish(ctx, tx, "m", sse.Event{Name: "rolled"}), errRollback)
		}); !errors.Is(err, errRollback) {
			t.Fatal(err)
		}

		if err := app.DB.Tx(ctx, func(tx *db.Tx) error { return h.Publish(ctx, tx, "m", sse.Event{Name: driver}) }); err != nil {
			t.Fatal(err)
		}

		if err := h.Publish(ctx, app.DB, "m", sse.Event{Name: "direct"}); driver == "memory" && err != nil {
			t.Fatal(err)
		}

		h.Close()
		if driver != "memory" {
			logHas(t, logFile, "sse: event lost: publish after commit failed")
		}
	}

	for _, want := range []string{"memory", "direct"} {
		select {
		case e := <-sent:
			if e.Channel != "m" || e.Name != want {
				t.Errorf("published %+v, want %s", e, want)
			}
		case <-time.After(3 * time.Second):
			t.Fatalf("no Published event for %s", want)
		}
	}
}

// waitCount waits up to 3s for the log file to hold text n times.
func waitCount(t *testing.T, file, text string, n int) {
	t.Helper()

	for range 300 {
		if logCount(file, text) >= n {
			return
		}

		time.Sleep(10 * time.Millisecond)
	}

	t.Fatalf("log holds %q %d times, want %d", text, logCount(file, text), n)
}

// logCount returns how many times the log file holds text.
func logCount(file, text string) int {
	b, _ := os.ReadFile(file)
	return strings.Count(string(b), text)
}
