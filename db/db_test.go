package db_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	velocity "go.vel.build/velocity"
	_ "go.vel.build/velocity/cache/memory"
	"go.vel.build/velocity/config"
	"go.vel.build/velocity/db"
	"go.vel.build/velocity/internal/apptest"
	"go.vel.build/velocity/internal/dbhook"
	"go.vel.build/velocity/internal/testkit"
	_ "go.vel.build/velocity/storage/local"
)

// failing is a driver whose Open fails, under the schemes it holds.
type failing struct{ schemes []string }

// Schemes returns its schemes.
func (f failing) Schemes() []string { return f.schemes }

// Engine returns db.SQLite.
func (failing) Engine() db.Engine { return db.SQLite }

// errRefused is the error failing's Open returns.
var errRefused = errors.New("fail: refused")

// Open fails.
func (failing) Open(context.Context, string) (*sql.DB, func() error, error) {
	return nil, nil, errRefused
}

// Kind maps nothing.
func (failing) Kind(error) error { return nil }

// TestOpen checks that the URL's scheme picks the registered driver, and
// the errors when none fits.
func TestOpen(t *testing.T) {
	db.Register(failing{[]string{"test-open", "test-open2"}})

	// An empty URL names the key to set.
	if _, err := open(t, withURL("")); !errors.Is(err, db.ErrURL) || !isSetting(err) || err.Error() != `db: URL="" must be set` {
		t.Errorf("empty: %v; want the ErrURL setting error", err)
	}

	// No scheme is a bad URL, and the error does not show it.
	for _, url := range []string{"app.db", "://x"} {
		if _, err := open(t, withURL(url)); !errors.Is(err, db.ErrURL) || !isSetting(err) || err.Error() != "db: URL=[secret] has no scheme: want scheme://..., such as postgres:// or sqlite://" {
			t.Errorf("%s: %v; want the ErrURL setting error", url, err)
		}
	}

	// A scheme with no driver names the package to import.
	tests := map[string]string{
		"postgres://u@h/x":   `db: no driver postgres: import _ "go.vel.build/velocity/db/postgres"`,
		"postgresql://u@h/x": `db: no driver postgresql: import _ "go.vel.build/velocity/db/postgres"`,
		"sqlite://app.db":    `db: no driver sqlite: import _ "go.vel.build/velocity/db/sqlite"`,
		"mysql://u@h/x":      "db: no driver mysql: " + testkit.NoDriver("db"),
	}
	for url, want := range tests {
		_, err := open(t, withURL(url))
		if !errors.Is(err, db.ErrNoDriver) || err.Error() != want {
			t.Errorf("%s: %v; want %q", url, err, want)
		}
	}

	// Each of the driver's schemes picks it, and its error names the scheme.
	for _, scheme := range []string{"test-open", "test-open2"} {
		if _, err := open(t, withURL(scheme+"://x")); !errors.Is(err, errRefused) || err.Error() != "db: driver "+scheme+": fail: refused" {
			t.Errorf("%s: %v; want db: driver %s: fail: refused", scheme, err, scheme)
		}
	}
}

// TestAppDB checks app.DB: velocity.New builds it from the DB fields and
// refuses a bad one by its key, connects nothing until the first query, tries
// a failed connect again at the next one, and refuses a query after Close.
// Without DBURL there is none.
func TestAppDB(t *testing.T) {
	ctx := t.Context()

	// A bad value names the key the field is loaded from.
	type withKey struct {
		CacheDriver   string
		StorageDriver string
		StorageDir    string
		DBURL         config.Secret `env:"DB_URL"`
	}
	_, err := velocity.New(ctx, withKey{"memory", "local", t.TempDir(), config.NewSecret("app.db")})
	if e, ok := errors.AsType[*config.Error](err); !ok || e.Key != "DB_URL" || e.Field != "DBURL" || !errors.Is(err, db.ErrURL) || err.Error() != `config: DB_URL="[secret]": invalid value: db: URL=[secret] has no scheme: want scheme://..., such as postgres:// or sqlite://` {
		t.Errorf("New = %v; want the error on DB_URL", err)
	}

	// A scheme no driver opens names the field and the import.
	_, err = velocity.New(ctx, withKey{"memory", "local", t.TempDir(), config.NewSecret("postgres://u@h/x")})
	if !errors.Is(err, db.ErrNoDriver) || err.Error() != `config: DB_URL="[secret]": invalid value: db: no driver postgres: import _ "go.vel.build/velocity/db/postgres"` {
		t.Errorf("New = %v; want ErrNoDriver on DB_URL", err)
	}

	// A field of another type is refused.
	cfg := struct {
		CacheDriver, StorageDriver, DBURL string
		DBMaxOpenConns                    string
	}{"memory", "local", "sqlite://x", "9"}
	if _, err := velocity.New(ctx, cfg); !errors.Is(err, config.ErrDeclaration) || !strings.Contains(err.Error(), "config: field DBURL: bad declaration: type string, want config.Secret\nconfig: field DBMaxOpenConns: bad declaration: type string, want int") {
		t.Errorf("New = %v; want the two declaration errors", err)
	}

	// New connects nothing: the driver fails at each query, not before.
	db.Register(failing{[]string{"test-appdb"}})
	app := apptest.New(t, nil, map[string]any{"DBURL": config.NewSecret("test-appdb://x")})
	if app.DB == nil || app.DB.Engine() != db.SQLite {
		t.Fatalf("app.DB = %v", app.DB)
	}

	for range 2 {
		if _, err := db.Exec(ctx, app.DB, `SELECT 1`); !errors.Is(err, errRefused) {
			t.Errorf("Exec = %v; want the driver's error", err)
		}
	}

	if err := app.DB.Tx(ctx, func(*db.Tx) error { return nil }); !errors.Is(err, errRefused) {
		t.Errorf("Tx = %v; want the driver's error", err)
	}

	begin := dbhook.Begin.(func(context.Context, *db.DB) (*db.Tx, func() error, error))
	if _, _, err := begin(ctx, app.DB); !errors.Is(err, errRefused) {
		t.Errorf("begin = %v; want the driver's error", err)
	}

	if _, err := db.Migrate(ctx, app.DB, fstest.MapFS{"0001_a.sql": {Data: []byte(`SELECT 1`)}}); !errors.Is(err, errRefused) {
		t.Errorf("Migrate = %v; want the driver's error", err)
	}

	// Seed fails when its database does not open.
	broken := db.NewMigrations(func(context.Context) (*db.DB, error) { return nil, errRefused }, fstest.MapFS{})
	if err := broken.Seed(ctx, func(context.Context, *db.Tx) error { return nil }, io.Discard); !errors.Is(err, errRefused) {
		t.Errorf("Seed = %v; want the open's error", err)
	}

	// After Close a query fails; a pool that never opened closes twice.
	if err := errors.Join(app.DB.Close(), app.DB.Close()); err != nil {
		t.Fatal(err)
	}

	if _, err := db.Query[int](ctx, app.DB, `SELECT 1`); !errors.Is(err, db.ErrClosed) {
		t.Errorf("Query after Close = %v", err)
	}

	// No DBURL, or an empty one, is no database.
	if app := apptest.New(t, nil); app.DB != nil {
		t.Errorf("app.DB without DBURL = %v", app.DB)
	}

	if app := apptest.New(t, nil, map[string]any{"DBURL": config.NewSecret("")}); app.DB != nil {
		t.Errorf("app.DB with an empty DBURL = %v", app.DB)
	}
}

// TestDefaultConfig checks the defaults the doc names.
func TestDefaultConfig(t *testing.T) {
	if got := db.DefaultConfig(); got != (db.Config{MaxOpenConns: 25, MaxIdleConns: 25, ConnMaxLifetime: 30 * time.Minute, Migrations: "database/migrations"}) {
		t.Errorf("DefaultConfig = %+v", got)
	}
}

// TestOpenRefuses checks that Open refuses each pool setting it cannot use
// before a driver connects.
func TestOpenRefuses(t *testing.T) {
	for _, tt := range []struct {
		edit func(*db.Config)
		want string
	}{
		{func(c *db.Config) { c.MaxOpenConns = 0 }, "db: MaxOpenConns=0 must be above zero"},
		{func(c *db.Config) { c.MaxIdleConns = -1 }, "db: MaxIdleConns=-1 must not be below zero"},
		{func(c *db.Config) { c.ConnMaxLifetime = 0 }, "db: ConnMaxLifetime=0s must be above zero"},
		{func(c *db.Config) { c.Migrations = "" }, `db: Migrations="" must name a folder`},
		{func(c *db.Config) { c.URL, c.MaxOpenConns, c.ConnMaxLifetime = config.NewSecret("x"), 0, 0 }, "db: URL=[secret] has no scheme: want scheme://..., such as postgres:// or sqlite://\ndb: MaxOpenConns=0 must be above zero\ndb: ConnMaxLifetime=0s must be above zero"},
	} {
		cfg := withURL("test-open://x")
		tt.edit(&cfg)
		if _, err := open(t, cfg); !isSetting(err) || err.Error() != tt.want {
			t.Errorf("Open = %v, want the SettingError %s", err, tt.want)
		}
	}

	// No idle connection is a setting the pool takes.
	cfg := withURL("test-open://x")
	cfg.MaxIdleConns = 0
	if _, err := open(t, cfg); !errors.Is(err, errRefused) {
		t.Errorf("Open with no idle connections = %v, want the driver's error", err)
	}
}

// TestConfigPrintsNoURL checks that printing a Config hides the URL.
func TestConfigPrintsNoURL(t *testing.T) {
	cfg := withURL("postgres://app:hunter2@db.example/app")
	for _, verb := range []string{"%v", "%+v", "%#v", "%s"} {
		if out := fmt.Sprintf(verb, cfg); strings.Contains(out, "hunter2") {
			t.Errorf("%s shows the URL: %s", verb, out)
		}
	}
}

// isSetting reports whether err is a *config.SettingError.
func isSetting(err error) bool {
	_, ok := errors.AsType[*config.SettingError](err)

	return ok
}

// TestRegister checks that the registry lists each scheme, and that a second
// driver for a scheme panics.
func TestRegister(t *testing.T) {
	db.Register(failing{[]string{"test-register", "test-register2"}})
	if got := testkit.Imported("db"); !slices.Contains(got, "test-register") || !slices.Contains(got, "test-register2") || !slices.IsSorted(got) {
		t.Errorf("Drivers = %q", got)
	}

	defer func() {
		if got := recover(); got != "db: Register called twice for driver test-register2" {
			t.Errorf("panic %v", got)
		}
	}()

	db.Register(failing{[]string{"test-register3", "test-register2"}})
}

// TestEngine checks each engine's name.
func TestEngine(t *testing.T) {
	for e, want := range map[db.Engine]string{db.Postgres: "postgres", db.SQLite: "sqlite", 9: "Engine(9)"} {
		if e.String() != want {
			t.Errorf("%d: %q, want %q", e, e.String(), want)
		}
	}
}

// The row types Query refuses.
type (
	emptyTag struct {
		A int `db:""`
	}
	unexported struct {
		a int `db:"a"`
	}
	twoFields struct {
		A int `db:"a"`
		B int `db:"a"`
	}
	pointerEmbed struct {
		*stamps
	}
	// stamps is embedded by pointer in pointerEmbed.
	stamps struct {
		At int `db:"at"`
	}
)

// TestQueryBadType checks that Query refuses a row type it cannot fill,
// before it touches the database.
func TestQueryBadType(t *testing.T) {
	var d *db.DB
	ctx := t.Context()
	checks := map[string]error{}
	_, checks["empty db tag"] = db.Query[emptyTag](ctx, d, `SELECT 1 AS a`)
	_, checks["is unexported"] = db.Query[unexported](ctx, d, `SELECT 1 AS a`)
	_, checks[`two fields for column "a"`] = db.Query[twoFields](ctx, d, `SELECT 1 AS a`)
	_, checks["embedded pointer"] = db.Query[pointerEmbed](ctx, d, `SELECT 1 AS at`)

	// The same type fails the same way from the cache.
	_, checks["empty db tag "] = db.Query[emptyTag](ctx, d, `SELECT 1 AS a`)
	for want, err := range checks {
		if err == nil || !strings.Contains(err.Error(), strings.TrimSpace(want)) {
			t.Errorf("%v; want %q", err, want)
		}
	}
}

// withURL returns db's default config with url.
func withURL(url string) db.Config {
	cfg := db.DefaultConfig()
	cfg.URL = config.NewSecret(url)

	return cfg
}

// open opens the database cfg names, connected and checked.
func open(t *testing.T, cfg db.Config) (*db.DB, error) {
	t.Helper()

	return dbhook.Open.(func(context.Context, db.Config) (*db.DB, error))(t.Context(), cfg)
}
