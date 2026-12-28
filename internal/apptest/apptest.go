// Package apptest builds an app for the tests of the packages that read
// their settings from the app's config struct by prefix: db, queue, mail,
// auth/apikey, sse and websocket. Only tests import it.
package apptest

import (
	"maps"
	"reflect"
	"slices"
	"testing"

	velocity "go.vel.build/velocity"
	_ "go.vel.build/velocity/cache/memory"
	"go.vel.build/velocity/log"
	_ "go.vel.build/velocity/storage/local"
)

// Fields returns each exported field of the struct cfg as an app field
// named prefix plus the field's name, such as DBURL for URL of db.Config.
func Fields(prefix string, cfg any) map[string]any {
	v := reflect.ValueOf(cfg)
	fields := map[string]any{}
	for i := range v.NumField() {
		if f := v.Type().Field(i); f.IsExported() {
			fields[prefix+f.Name] = v.Field(i).Interface()
		}
	}

	return fields
}

// New returns an app from velocity.New whose config struct declares each
// of fields, on the memory cache and the local storage, logging to l, or
// where its Log fields say when l is nil. A later map's field wins. The
// app closes at cleanup.
func New(tb testing.TB, l *log.Logger, fields ...map[string]any) *velocity.App {
	tb.Helper()

	// Merge the fields onto the drivers every app names.
	all := map[string]any{"CacheDriver": "memory", "StorageDriver": "local", "StorageDir": tb.TempDir()}
	for _, f := range fields {
		maps.Copy(all, f)
	}

	// Build the config struct, its fields sorted by name.
	names := slices.Sorted(maps.Keys(all))
	sf := make([]reflect.StructField, len(names))
	for i, name := range names {
		sf[i] = reflect.StructField{Name: name, Type: reflect.TypeOf(all[name])}
	}

	cfg := reflect.New(reflect.StructOf(sf)).Elem()
	for i, name := range names {
		cfg.Field(i).Set(reflect.ValueOf(all[name]))
	}

	// Start the app, and log where the test asks.
	app, err := velocity.New(tb.Context(), cfg.Interface())
	if err != nil {
		tb.Fatal(err)
	}

	tb.Cleanup(func() { app.Close() })
	if l != nil {
		app.Log = l
	}

	return app
}
