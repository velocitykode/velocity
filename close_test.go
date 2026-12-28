package velocity

import (
	"context"
	"database/sql"
	"reflect"
	"slices"
	"testing"

	"go.vel.build/velocity/config"
	"go.vel.build/velocity/db"
)

// closeDriver is a database driver the close order test names; New never
// opens it.
type closeDriver struct{}

// Schemes returns test-close.
func (closeDriver) Schemes() []string { return []string{"test-close"} }

// Engine returns db.SQLite.
func (closeDriver) Engine() db.Engine { return db.SQLite }

// Open is never called.
func (closeDriver) Open(context.Context, string) (*sql.DB, func() error, error) {
	panic("test-close opened")
}

// Kind maps nothing.
func (closeDriver) Kind(error) error { return nil }

// init registers the driver.
func init() { db.Register(closeDriver{}) }

// TestCloseOrder checks the order closeSteps writes down: the OnClose funcs,
// then DB, then the tracer, then the other core services with the logger
// last.
func TestCloseOrder(t *testing.T) {
	cfg := struct {
		CacheDriver, StorageDriver, StorageDir string
		TraceEndpoint                          string
		DBURL                                  config.Secret
	}{"memory", "local", t.TempDir(), "http://127.0.0.1:1", config.NewSecret("test-close://x")}
	a, err := New(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}

	defer a.Close()
	if a.DB == nil || a.tracer == nil {
		t.Fatalf("DB %v, tracer %v", a.DB, a.tracer)
	}

	// Name each step by its func.
	ptr := func(f any) uintptr { return reflect.ValueOf(f).Pointer() }
	first, second := func() error { return nil }, func() error { return nil }
	want := []uintptr{ptr(second), ptr(first), ptr(a.DB.Close), ptr(a.closeTracer)}
	for _, v := range slices.Backward(a.closers) {
		want = append(want, ptr(v.Close))
	}

	steps := a.closeSteps([]func() error{first, second})
	got := make([]uintptr, len(steps))
	for i, s := range steps {
		got[i] = ptr(s)
	}

	if !reflect.DeepEqual(got, want) {
		t.Fatalf("steps %v, want %v", got, want)
	}

	// The logger closes last.
	if c := a.closers[0]; c != any(a.Log) {
		t.Fatalf("first closer %T, want the logger", c)
	}
}
