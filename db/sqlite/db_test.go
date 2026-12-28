package sqlite_test

import (
	"reflect"
	"strings"
	"testing"
	"time"

	"go.vel.build/velocity/db"
	"go.vel.build/velocity/db/internal/dbtest"
)

// TestSuite runs the suite both engines pass.
func TestSuite(t *testing.T) { dbtest.Run(t, each) }

func TestQueryTimeText(t *testing.T) {
	d, err := dbOpen(t.Context(), "sqlite://:memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	ctx := t.Context()

	// SQLite returns text for a time with no column type.
	got, err := db.Query[time.Time](ctx, d, `SELECT $1`, dbtest.At)
	if err != nil || !got[0].Equal(dbtest.AtUTC) {
		t.Errorf("parameter: %v, %v; want %v", got, err, dbtest.AtUTC)
	}

	got, err = db.Query[time.Time](ctx, d, `SELECT '2026-12-25 10:04:05'`)
	if err != nil || !got[0].Equal(time.Date(2026, 12, 25, 10, 4, 5, 0, time.UTC)) {
		t.Errorf("CURRENT_TIMESTAMP form: %v, %v", got, err)
	}

	// What is not a time fails, without the value in the error.
	_, soon := db.Query[time.Time](ctx, d, `SELECT 'soon'`)
	_, num := db.Query[time.Time](ctx, d, `SELECT 42`)
	_, null := db.Query[time.Time](ctx, d, `SELECT NULL`)
	for want, err := range map[string]error{`"?" is not a time`: soon, "int64 into a time": num, "use *time.Time": null} {
		if err == nil || !strings.Contains(err.Error(), want) || strings.Contains(err.Error(), "soon") {
			t.Errorf("%v; want %q", err, want)
		}
	}
}

// TestReflectLimit pins the guard's other known limit: reflect can convert
// run-time text to the SQL type and call Exec with it.
func TestReflectLimit(t *testing.T) {
	d, err := dbOpen(t.Context(), "sqlite://:memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	built := "CREATE TABLE " + "t (n INTEGER)"
	exec := reflect.ValueOf(db.Exec)
	sqlType := exec.Type().In(2)
	out := exec.Call([]reflect.Value{reflect.ValueOf(t.Context()), reflect.ValueOf(d), reflect.ValueOf(built).Convert(sqlType)})
	if err, _ := out[1].Interface().(error); err != nil || sqlType.String() != "db.constant" {
		t.Fatalf("reflect call: %v, type %s", err, sqlType)
	}
}
