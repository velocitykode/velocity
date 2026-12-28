package postgres_test

import (
	"errors"
	"strings"
	"testing"
	"time"

	"go.vel.build/velocity/db"
	_ "go.vel.build/velocity/db/postgres"
	"go.vel.build/velocity/problem"
)

// TestOpen checks the URLs the driver refuses, and a server that is not there.
func TestOpen(t *testing.T) {
	ctx := t.Context()
	if _, err := openCfg(ctx, withURL("postgres://u@h/x#frag")); !errors.Is(err, db.ErrURL) {
		t.Errorf("fragment: %v; want ErrURL", err)
	}

	for _, url := range []string{"postgres://u@127.0.0.1:1/x?connect_timeout=1", "postgresql://u@127.0.0.1:1/x"} {
		if _, err := openCfg(ctx, withURL(url)); err == nil {
			t.Errorf("%s: no error", url)
		}
	}
}

// TestKind checks that each Postgres constraint error maps to its db error.
func TestKind(t *testing.T) {
	each(t, func(t *testing.T, d *db.DB) {
		ctx := t.Context()
		if _, err := db.Exec(ctx, d, `CREATE TABLE t (id INTEGER PRIMARY KEY, name TEXT NOT NULL UNIQUE, n INTEGER CHECK (n > 0), p INTEGER REFERENCES t (id))`); err != nil {
			t.Fatal(err)
		}

		if _, err := db.Exec(ctx, d, `INSERT INTO t (id, name, n) VALUES (1, 'a', 1)`); err != nil {
			t.Fatal(err)
		}

		_, unique := db.Exec(ctx, d, `INSERT INTO t (id, name, n) VALUES (2, 'a', 1)`)
		_, null := db.Exec(ctx, d, `INSERT INTO t (id, name, n) VALUES (3, NULL, 1)`)
		_, check := db.Exec(ctx, d, `INSERT INTO t (id, name, n) VALUES (4, 'd', -1)`)
		_, fk := db.Exec(ctx, d, `INSERT INTO t (id, name, n, p) VALUES (5, 'e', 1, 99)`)
		_, other := db.Exec(ctx, d, `SELEC 1`)
		tests := []struct {
			name  string
			err   error
			want  error
			class *problem.Class
		}{
			{"unique", unique, db.ErrUnique, problem.Conflict},
			{"not null", null, db.ErrNotNull, problem.Invalid},
			{"check", check, db.ErrCheck, problem.Invalid},
			{"foreign key", fk, db.ErrForeignKey, problem.Conflict},
		}
		for _, tt := range tests {
			if !errors.Is(tt.err, tt.want) || !errors.Is(tt.err, tt.class) {
				t.Errorf("%s: %v; want %v", tt.name, tt.err, tt.want)
			}
		}

		if other == nil || errors.Is(other, db.ErrUnique) {
			t.Errorf("other error: %v", other)
		}
	})
}

// TestTimezone checks that a Postgres session runs in UTC unless the URL
// sets its own timezone, and that times read back in UTC either way.
func TestTimezone(t *testing.T) {
	url := serverURL(t)

	sep := "?"
	if strings.Contains(url, "?") {
		sep = "&"
	}

	for u, want := range map[string]string{url: "UTC", url + sep + "TimeZone=Asia/Karachi": "Asia/Karachi"} {
		d, err := openCfg(t.Context(), withURL(u))
		if err != nil {
			t.Fatal(err)
		}

		tz, err := db.Query[string](t.Context(), d, `SHOW timezone`)
		if err != nil || tz[0] != want {
			t.Errorf("%s: timezone %v, %v; want %s", u, tz, err, want)
		}

		now, err := db.Query[time.Time](t.Context(), d, `SELECT now()`)
		if err != nil || now[0].Location() != time.UTC {
			t.Errorf("%s: now %v, %v; want UTC", u, now, err)
		}

		d.Close()
	}
}
