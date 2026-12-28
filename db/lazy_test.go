package db

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// waitDriver is a driver whose Open waits for release, or for its context
// to end, then returns a pool that never connects.
type waitDriver struct {
	Driver
	// release lets an Open go on.
	release chan struct{}
}

// Open waits, then returns a pool or the context's error.
func (d waitDriver) Open(ctx context.Context, _ string) (*sql.DB, func() error, error) {
	select {
	case <-d.release:
		return sql.OpenDB(nopConnector{}), func() error { return nil }, nil
	case <-ctx.Done():
		return nil, nil, ctx.Err()
	}
}

// deafDriver is a waitDriver whose Open does not heed its context.
type deafDriver struct{ waitDriver }

// Open waits for release.
func (d deafDriver) Open(context.Context, string) (*sql.DB, func() error, error) {
	return d.waitDriver.Open(context.Background(), "")
}

// nopConnector is a connector that never connects.
type nopConnector struct{}

// Connect fails.
func (nopConnector) Connect(context.Context) (driver.Conn, error) {
	return nil, errors.New("no connection")
}

// Driver returns nil: nothing asks for it.
func (nopConnector) Driver() driver.Driver { return nil }

// TestLazyOpenWait checks that a caller waiting on a hung open gives up at
// its own deadline, and that the open itself ends at openTimeout.
func TestLazyOpenWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := &lazy{driver: waitDriver{release: make(chan struct{})}, scheme: "wait"}
		start := time.Now()

		// The first caller starts the open and waits for it.
		first := make(chan error, 1)
		go func() {
			_, err := l.get(context.Background())
			first <- err
		}()

		synctest.Wait()

		// A second caller gives up at its own deadline.
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		if _, err := l.get(ctx); !errors.Is(err, context.DeadlineExceeded) || time.Since(start) != time.Second {
			t.Errorf("second get = %v after %v, want its deadline after 1s", err, time.Since(start))
		}

		// The open ends at openTimeout.
		if err := <-first; !errors.Is(err, context.DeadlineExceeded) || time.Since(start) != openTimeout {
			t.Errorf("first get = %v after %v, want the open's deadline after %v", err, time.Since(start), openTimeout)
		}
	})
}

// TestCloseStopsOpen checks that Close ends an open under way, for a DB and
// for Migrations, in place of waiting for its deadline.
func TestCloseStopsOpen(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// Start an open of each that hangs.
		db := &DB{lazy: &lazy{driver: waitDriver{release: make(chan struct{})}, scheme: "wait"}}
		m := NewMigrations(func(ctx context.Context) (*DB, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		}, nil)
		got, gotM := make(chan error, 1), make(chan error, 1)
		go func() {
			_, err := db.lazy.get(t.Context())
			got <- err
		}()

		go func() {
			_, err := m.conn(t.Context())
			gotM <- err
		}()

		synctest.Wait()

		// Close both.
		start := time.Now()
		if err := errors.Join(db.Close(), m.Close()); err != nil || time.Since(start) != 0 {
			t.Errorf("Close = %v after %v, want nil at once", err, time.Since(start))
		}

		if err := <-got; !errors.Is(err, ErrClosed) {
			t.Errorf("get = %v, want ErrClosed", err)
		}

		if err := <-gotM; !errors.Is(err, context.Canceled) {
			t.Errorf("conn = %v, want context.Canceled", err)
		}
	})
}

// TestLazyCloseDuringOpen checks that Close waits for an open that does not
// stop and closes the pool it brings, and that its waiter gets ErrClosed.
func TestLazyCloseDuringOpen(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d := deafDriver{waitDriver{release: make(chan struct{})}}
		db := &DB{lazy: &lazy{driver: d, scheme: "wait"}}
		got := make(chan error, 1)
		go func() {
			_, err := db.lazy.get(t.Context())
			got <- err
		}()

		synctest.Wait()

		// Close waits for the open.
		closed := make(chan error, 1)
		go func() { closed <- db.Close() }()
		synctest.Wait()
		select {
		case err := <-closed:
			t.Fatalf("Close returned %v before the open ended", err)
		default:
		}

		close(d.release)
		if err := <-closed; err != nil {
			t.Errorf("Close = %v", err)
		}

		if err := <-got; !errors.Is(err, ErrClosed) {
			t.Errorf("get = %v, want ErrClosed", err)
		}

		if db.lazy.pool != nil {
			t.Error("the pool opened after Close is kept")
		}
	})
}

// TestAfterCommitConcurrent checks that goroutines may add to AfterCommit
// at once without losing a func; -race checks the lock.
func TestAfterCommitConcurrent(t *testing.T) {
	tx := &Tx{}
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for range 100 {
				tx.AfterCommit(func() {})
			}
		})
	}

	wg.Wait()
	if len(tx.after) != 800 {
		t.Errorf("after holds %d funcs, want 800", len(tx.after))
	}
}

// TestMigrationsOpenWait checks that a Migrations caller waiting on a hung
// open gives up at its own deadline, and that the open ends at openTimeout.
func TestMigrationsOpenWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := NewMigrations(func(ctx context.Context) (*DB, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		}, nil)
		start := time.Now()

		// The first caller starts the open and waits for it.
		first := make(chan error, 1)
		go func() {
			_, err := m.conn(context.Background())
			first <- err
		}()

		synctest.Wait()

		// A second caller gives up at its own deadline.
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		if _, err := m.conn(ctx); !errors.Is(err, context.DeadlineExceeded) || time.Since(start) != time.Second {
			t.Errorf("second conn = %v after %v, want its deadline after 1s", err, time.Since(start))
		}

		// The open ends at openTimeout.
		if err := <-first; !errors.Is(err, context.DeadlineExceeded) || time.Since(start) != openTimeout {
			t.Errorf("first conn = %v after %v, want the open's deadline after %v", err, time.Since(start), openTimeout)
		}
	})
}

// TestMigrationsCloseDuringOpen checks that Close waits for an open under
// way and closes what it brings, and that a later conn opens again.
func TestMigrationsCloseDuringOpen(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		var mu sync.Mutex
		var opened []*DB
		m := NewMigrations(func(context.Context) (*DB, error) {
			<-release
			d := &DB{lazy: &lazy{}}
			mu.Lock()
			opened = append(opened, d)
			mu.Unlock()

			return d, nil
		}, nil)

		got := make(chan *DB, 1)
		go func() {
			d, _ := m.conn(t.Context())
			got <- d
		}()

		synctest.Wait()

		// Close waits for the open, then closes its database.
		closed := make(chan error, 1)
		go func() { closed <- m.Close() }()
		synctest.Wait()
		select {
		case err := <-closed:
			t.Fatalf("Close returned %v before the open ended", err)
		default:
		}

		close(release)
		if err := <-closed; err != nil {
			t.Errorf("Close = %v", err)
		}

		// The waiting conn gets a database: the one Close closed, or one
		// opened again after it.
		if d := <-got; d == nil {
			t.Error("conn got no database")
		}

		// A later conn has a database, and the first one is closed.
		d, err := m.conn(t.Context())
		mu.Lock()
		defer mu.Unlock()
		if err != nil || d == nil || len(opened) != 2 || !opened[0].lazy.closed || opened[1].lazy.closed {
			t.Errorf("conn after Close = %v, %v; %d opens; want the first closed and a second open", d, err, len(opened))
		}
	})
}
