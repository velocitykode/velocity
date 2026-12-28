package velocity

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"regexp"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.vel.build/velocity/internal/testkit"
	"go.vel.build/velocity/log"

	_ "go.vel.build/velocity/cache/memory"
	_ "go.vel.build/velocity/cache/redis"
	"go.vel.build/velocity/config"
	"go.vel.build/velocity/crypt"
	"go.vel.build/velocity/httpclient"
	"go.vel.build/velocity/internal/tablefile"
	"go.vel.build/velocity/problem"
	"go.vel.build/velocity/ratelimit"
	ratememory "go.vel.build/velocity/ratelimit/memory"
	"go.vel.build/velocity/session"
	_ "go.vel.build/velocity/session/cookie"
	_ "go.vel.build/velocity/session/file"
	"go.vel.build/velocity/storage"
	_ "go.vel.build/velocity/storage/local"
	_ "go.vel.build/velocity/storage/memory"
	"go.vel.build/velocity/web"
)

// ---------------------------------------------------------------------
// New: config and log
// ---------------------------------------------------------------------

// appConfig stands for an app's whole config.
type appConfig struct {
	// Name is the app's display name (APP_NAME, default shop).
	Name string `env:"APP_NAME" default:"shop"`

	// LogFormat is the form of each log line (APP_LOG_STYLE, default json).
	LogFormat string `env:"APP_LOG_STYLE" default:"json"`
}

// TestNewNotStruct checks that New refuses a config that is not a struct.
func TestNewNotStruct(t *testing.T) {
	for _, tt := range []struct {
		cfg  any
		want string
	}{
		{nil, "config: bad declaration: <nil> is not a struct"},
		{&appConfig{}, "config: bad declaration: *velocity.appConfig is not a struct"},
	} {
		if _, err := newApp(tt.cfg); err == nil || err.Error() != tt.want {
			t.Errorf("New(%T) = %v, want %s", tt.cfg, err, tt.want)
		}
	}
}

// newApp is New with CacheDriver memory, StorageDriver local, SessionDriver
// cookie and an AppKey added to cfg when it has no such field.
func newApp(cfg any) (*App, error) { return New(context.Background(), withDrivers(cfg)) }

// testKey is the AppKey withDrivers adds.
var testKey = config.NewSecret(crypt.NewKey())

// withDrivers returns cfg as a struct with a CacheDriver, StorageDriver and
// SessionDriver field, adding each it lacks set to memory, local or cookie,
// and an AppKey when it has none.
func withDrivers(cfg any) any {
	v := reflect.ValueOf(cfg)
	if v.Kind() != reflect.Struct {
		return cfg
	}

	// Copy the fields, then add the missing driver fields. A struct with an
	// unexported field cannot be copied: its test declares the fields.
	var fields []reflect.StructField
	for i := range v.NumField() {
		if !v.Type().Field(i).IsExported() {
			return cfg
		}

		fields = append(fields, v.Type().Field(i))
	}

	added := map[string]reflect.Value{}
	adds := map[string]any{"CacheDriver": "memory", "StorageDriver": "local", "SessionDriver": "cookie", "AppKey": testKey}

	for field, value := range adds {
		if _, ok := v.Type().FieldByName(field); !ok {
			fields = append(fields, reflect.StructField{Name: field, Type: reflect.TypeOf(value)})
			added[field] = reflect.ValueOf(value)
		}
	}

	if len(added) == 0 {
		return cfg
	}

	// Fill a value of the new type.
	out := reflect.New(reflect.StructOf(fields)).Elem()
	for i := range v.NumField() {
		out.Field(i).Set(v.Field(i))
	}

	for field, value := range added {
		out.FieldByName(field).Set(value)
	}

	return out.Interface()
}

// driverConfig names every driver, and the key sessions need.
type driverConfig struct {
	CacheDriver, StorageDriver, SessionDriver string
	AppKey                                    config.Secret
}

// TestNewReportsAll checks that New reports every bad setting at once:
// declarations of every service, then the values each service refuses,
// whatever service they belong to.
func TestNewReportsAll(t *testing.T) {
	// A bad declaration of a log and of a client field come together.
	_, err := newApp(struct {
		LogLevel          int
		HTTPClientRetries string
	}{})
	want := "config: field LogLevel: bad declaration: type int, want string\nconfig: field HTTPClientRetries: bad declaration: type string, want int"
	if err == nil || err.Error() != want {
		t.Errorf("New = %v\nwant %s", err, want)
	}

	// So do bad values of the log, the client, the router and the cache.
	_, err = newApp(struct {
		LogLevel          string
		HTTPClientRetries int
		WebAddr           string
		CacheTTL          time.Duration
	}{"loud", -1, "", -time.Second})
	want = strings.Join([]string{
		`config: field LogLevel: invalid value: log: Level="loud" is not debug, info, warn or error`,
		"config: field CacheTTL: invalid value: cache: TTL=-1s must be above zero",
		"config: field HTTPClientRetries: invalid value: httpclient: Retries=-1 must not be below zero",
		`config: field WebAddr: invalid value: web: Addr="" must be set`,
	}, "\n")
	if err == nil || err.Error() != want {
		t.Errorf("New = %v\nwant %s", err, want)
	}
}

// TestNewNamesKey checks that a setting a service refuses names the key the
// app loads the field from, with its value there, and a field without an
// env tag names the field.
func TestNewNamesKey(t *testing.T) {
	_, err := New(t.Context(), struct {
		CacheDriver   string        `env:"APP_CACHE"`
		StorageDriver string        `env:"FILES"`
		StorageDir    string        `env:"FILES_DIR"`
		AppKey        config.Secret `env:"SHOP_KEY"`
		WebAddr       string
	}{"nope", "local", "", config.NewSecret("short"), ""})
	want := strings.Join([]string{
		`config: APP_CACHE="nope": invalid value: cache: no driver nope: ` + testkit.NoDriver("cache"),
		`config: field WebAddr: invalid value: web: Addr="" must be set`,
		`config: SHOP_KEY="[secret]": invalid value: crypt: Key=[secret] is not base64`,
		`config: FILES_DIR="": invalid value: storage: Dir="" must be set`,
	}, "\n")
	if err == nil || err.Error() != want {
		t.Errorf("New = %v\nwant %s", err, want)
	}
}

// TestNewNoDriver checks that New fails on each service whose driver is not
// registered, with an error on its field.
func TestNewNoDriver(t *testing.T) {
	for _, tt := range []struct {
		name string
		cfg  any
		want string
	}{
		{"cache", driverConfig{"test-none", "test-none", "test-none", testKey}, "config: field CacheDriver: invalid value: cache: no driver test-none: " + testkit.NoDriver("cache") + "\nconfig: field StorageDriver: invalid value: storage: no driver test-none: " + testkit.NoDriver("storage") + "\nconfig: field SessionDriver: invalid value: session: no driver test-none: " + testkit.NoDriver("session")},
		{"storage", driverConfig{"memory", "test-none", "test-none", testKey}, "config: field StorageDriver: invalid value: storage: no driver test-none: " + testkit.NoDriver("storage") + "\nconfig: field SessionDriver: invalid value: session: no driver test-none: " + testkit.NoDriver("session")},
		{"session", driverConfig{"memory", "memory", "test-none", testKey}, `config: field SessionDriver: invalid value: session: no driver test-none: ` + testkit.NoDriver("session")},
		{"ratelimit", struct{ CacheDriver, StorageDriver, RateLimitDriver string }{"memory", "memory", "test-none"}, `config: field RateLimitDriver: invalid value: ratelimit: no driver test-none: ` + testkit.NoDriver("ratelimit")},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, err := New(t.Context(), tt.cfg)
			if err == nil || err.Error() != tt.want {
				t.Fatalf("New = %v\nwant %s", err, tt.want)
			}

			if !errors.Is(err, config.ErrValue) {
				t.Errorf("New = %v, want config.ErrValue", err)
			}
		})
	}
}

// TestNewDriverFields checks that New refuses a config with an empty driver
// field: there is no default driver.
func TestNewDriverFields(t *testing.T) {
	for _, tt := range []struct {
		name string
		cfg  any
		want string
	}{
		{"empty", struct {
			CacheDriver     string `env:"APP_CACHE"`
			StorageDriver   string
			SessionDriver   string
			RateLimitDriver string
		}{}, "config: field CacheDriver: required key not set: set APP_CACHE (see .env.example)\nconfig: field StorageDriver: required key not set: set STORAGE_DRIVER (see .env.example)\nconfig: field SessionDriver: required key not set: set SESSION_DRIVER (see .env.example)\nconfig: field RateLimitDriver: required key not set: set RATELIMIT_DRIVER (see .env.example)"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, err := New(t.Context(), tt.cfg)
			if err == nil || err.Error() != tt.want {
				t.Fatalf("New = %v\nwant %s", err, tt.want)
			}

			// Each is a config error, so web gives it a problem class.
			if !errors.Is(err, config.ErrDeclaration) && !errors.Is(err, config.ErrRequired) {
				t.Errorf("New = %v, not a config error", err)
			}
		})
	}

	// An empty driver is a config.ErrRequired.
	if _, err := New(t.Context(), struct{ CacheDriver, StorageDriver string }{}); !errors.Is(err, config.ErrRequired) {
		t.Errorf("New with empty drivers = %v, want config.ErrRequired", err)
	}
}

// TestNewNoDrivers checks that an app without driver fields starts, serves
// and closes, that its cache and files say what to add, and that a driver
// field in an embedded struct is still refused.
func TestNewNoDrivers(t *testing.T) {
	app, err := New(t.Context(), struct{}{})
	if err != nil {
		t.Fatal(err)
	}

	if app.Cache != nil || app.Files != nil {
		t.Errorf("Cache %v, Files %v, want both nil", app.Cache, app.Files)
	}

	// A handler that uses either gets an error, not a panic.
	app.Web.Handle("GET /cache", func(w http.ResponseWriter, r *http.Request) error {
		return app.Cache.Space("x").Set(r.Context(), "k", nil, 0)
	})
	app.Web.Handle("GET /files", func(w http.ResponseWriter, r *http.Request) error { return app.Files.Serve(w, r, "k") })
	for _, path := range []string{"/cache", "/files"} {
		w := httptest.NewRecorder()
		app.Web.ServeHTTP(w, httptest.NewRequest("GET", path, nil))
		if w.Code != http.StatusInternalServerError {
			t.Errorf("GET %s = %d, want 500", path, w.Code)
		}
	}

	if err := app.Close(); err != nil {
		t.Errorf("Close = %v", err)
	}

	// Only the config's own fields name a driver.
	type Drivers struct{ CacheDriver, StorageDriver string }
	if _, err := New(t.Context(), struct{ Drivers }{Drivers{"memory", "memory"}}); !errors.Is(err, config.ErrDeclaration) {
		t.Errorf("New with embedded driver fields = %v, want config.ErrDeclaration", err)
	}
}

// TestNewSettingWithoutDriver checks that New refuses a config that sets up
// a service but names no driver for it, and says which field to add.
func TestNewSettingWithoutDriver(t *testing.T) {
	const (
		cacheField   = "add CacheDriver string `env:\"CACHE_DRIVER\"`"
		storageField = "add StorageDriver string `env:\"STORAGE_DRIVER\"`"
		sessionField = "add SessionDriver string `env:\"SESSION_DRIVER\"`"
		limitField   = "add RateLimitDriver string `env:\"RATELIMIT_DRIVER\"`"
	)
	for _, tt := range []struct {
		name, want string
		cfg        any
	}{
		{"cache address", "config: field CacheDriver: bad declaration: CacheURL is set up but no driver is named: " + cacheField, struct{ CacheURL config.Secret }{}},
		{"cache prefix", "config: field CacheDriver: bad declaration: CachePrefix is set up but no driver is named: " + cacheField, struct{ CachePrefix string }{"app"}},
		{"cache ttl", "config: field CacheDriver: bad declaration: CacheTTL is set up but no driver is named: " + cacheField, struct{ CacheTTL time.Duration }{time.Hour}},
		{"storage folder", "config: field StorageDriver: bad declaration: StorageDir is set up but no driver is named: " + storageField, struct{ StorageDir string }{"files"}},
		{"storage bucket", "config: field StorageDriver: bad declaration: StorageBucket is set up but no driver is named: " + storageField, struct{ StorageBucket string }{"b"}},
		{"session folder", "config: field SessionDriver: bad declaration: SessionDir is set up but no driver is named: " + sessionField, struct{ SessionDir string }{"sessions"}},
		{"session idle", "config: field SessionDriver: bad declaration: SessionIdle is set up but no driver is named: " + sessionField, struct{ SessionIdle time.Duration }{time.Hour}},
		{"session absolute", "config: field SessionDriver: bad declaration: SessionAbsolute is set up but no driver is named: " + sessionField, struct{ SessionAbsolute time.Duration }{time.Hour}},
		{"rate limit size", "config: field RateLimitDriver: bad declaration: RateLimitSize is set up but no driver is named: " + limitField, struct{ RateLimitSize int }{10}},
		{"both", "config: field CacheDriver: bad declaration: CachePrefix is set up but no driver is named: " + cacheField + "\nconfig: field StorageDriver: bad declaration: StorageDir is set up but no driver is named: " + storageField, struct{ CachePrefix, StorageDir string }{}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, err := New(t.Context(), tt.cfg)
			if err == nil || err.Error() != tt.want || !errors.Is(err, config.ErrDeclaration) {
				t.Errorf("New = %v\nwant %s", err, tt.want)
			}
		})
	}

	// A field of the app's own that only starts like one is not a setting.
	app, err := New(t.Context(), struct{ CacheSize, StorageRoom, SessionNumber, RateLimitNote string }{})
	if err != nil {
		t.Fatal(err)
	}

	if err := app.Close(); err != nil {
		t.Error(err)
	}
}

// TestNewDeclaredServices checks that New builds Sessions and RateLimits
// only when the config declares SessionDriver or RateLimitDriver, and needs
// AppKey only for sessions.
func TestNewDeclaredServices(t *testing.T) {
	// Without the fields there are no sessions, no rate limits and no key.
	app, err := New(t.Context(), struct{ CacheDriver, StorageDriver string }{"memory", "memory"})
	if err != nil {
		t.Fatal(err)
	}

	if app.Sessions != nil || app.RateLimits != nil || app.Keys != nil {
		t.Errorf("Sessions %v, RateLimits %v, Keys %v, want all nil", app.Sessions, app.RateLimits, app.Keys)
	}

	if err := app.Close(); err != nil {
		t.Errorf("Close = %v", err)
	}

	// With the fields, New builds both from their settings.
	app, err = New(t.Context(), struct {
		CacheDriver, StorageDriver, SessionDriver, RateLimitDriver string
		RateLimitSize                                              int
		AppKey                                                     config.Secret
	}{"memory", "memory", "cookie", "memory", 10, testKey})
	if err != nil {
		t.Fatal(err)
	}

	defer app.Close()

	if app.Sessions == nil || app.RateLimits == nil {
		t.Fatalf("Sessions %v, RateLimits %v, want both", app.Sessions, app.RateLimits)
	}

	lim, err := ratelimit.New(ratelimit.Config{Name: "api", Rate: 1, Per: time.Hour, Burst: 1}, app.RateLimits)
	if err != nil {
		t.Fatal(err)
	}

	for _, key := range []string{"a", "b"} {
		if ok, _, err := lim.Allow(t.Context(), key); !ok || err != nil {
			t.Errorf("Allow(%s) = %v, %v", key, ok, err)
		}
	}

	// Close closes a store New opened that can be closed.
	closing, err := New(t.Context(), struct{ CacheDriver, StorageDriver, RateLimitDriver string }{"memory", "memory", "test-closer"})
	if err != nil {
		t.Fatal(err)
	}

	store := closing.RateLimits.(*closerStore)
	if err := closing.Close(); err != nil || !store.closed {
		t.Errorf("Close = %v, store closed %v", err, store.closed)
	}

	// A bad rate limit setting names its app field.
	_, err = New(t.Context(), struct {
		CacheDriver, StorageDriver, RateLimitDriver string
		RateLimitSize                               int
	}{"memory", "memory", "memory", 0})
	if want := "config: field RateLimitSize: invalid value: ratelimit: Size=0 must be at least 1"; err == nil || err.Error() != want {
		t.Errorf("New = %v\nwant %s", err, want)
	}
}

// closerStore is a rate limit store that records its Close.
type closerStore struct {
	ratelimit.Store
	closed bool
}

// Close records the call.
func (s *closerStore) Close() error {
	s.closed = true

	return nil
}

// closerDriver opens a closerStore over a memory store.
type closerDriver struct{}

// Name returns test-closer.
func (closerDriver) Name() string { return "test-closer" }

// Open returns a new closerStore.
func (closerDriver) Open(context.Context, ratelimit.StoreConfig) (ratelimit.Store, error) {
	s, err := ratememory.New(10)

	return &closerStore{Store: s}, err
}

func init() { ratelimit.Register(closerDriver{}) }

// clock matches the time of a text or JSON line.
var clock = regexp.MustCompile(`time=\S+ |"time":"[^"]*",`)

// boot runs New with cfg, writes a debug and an info line and returns what
// reached standard output, without the times, or the boot error.
func boot(t *testing.T, cfg any) string {
	t.Helper()
	var bootErr error
	out := stdout(t, func() {
		app, err := newApp(cfg)
		if err != nil {
			bootErr = err
			return
		}

		app.Log.Debug(t.Context(), "detail")
		app.Log.Info(t.Context(), "up")
	})
	if bootErr != nil {
		return bootErr.Error()
	}

	return clock.ReplaceAllString(strings.TrimSpace(out), "")
}

// stdout runs f and returns what it wrote to standard output.
func stdout(t *testing.T, f func()) string {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}

	old := os.Stdout
	os.Stdout = w
	func() {
		defer func() { os.Stdout = old }()
		f()
	}()

	w.Close()
	b, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}

	return string(b)
}

// TestNewLog checks which value the logger gets for a setting: the app's field
// when it has one, else the default.
func TestNewLog(t *testing.T) {
	for _, tt := range []struct {
		name string
		cfg  any
		want string
	}{
		{"no fields", struct{}{}, "level=INFO msg=up"},
		{"format", appConfig{LogFormat: "json"}, `{"level":"INFO","msg":"up"}`},
		{"level", struct{ LogLevel string }{"debug"}, "level=DEBUG msg=detail\nlevel=INFO msg=up"},
		{"empty value", struct{ LogLevel string }{}, `config: field LogLevel: invalid value: log: Level="" is not debug, info, warn or error`},
		{"misspelled field is the app's own", struct{ LogLevle string }{"debug"}, "level=INFO msg=up"},
		{"wrong types", struct {
			LogFormat int
			LogLevel  bool
		}{}, "config: field LogFormat: bad declaration: type int, want string\nconfig: field LogLevel: bad declaration: type bool, want string"},
		{"nil embedded pointer", struct {
			*appConfig
			CacheDriver, StorageDriver, SessionDriver string
			AppKey                                    config.Secret
		}{nil, "memory", "local", "cookie", testKey}, "config: field LogFormat: bad declaration: promoted field"},
		{"promoted field", struct {
			appConfig
			CacheDriver, StorageDriver, SessionDriver string
			AppKey                                    config.Secret
		}{appConfig{LogFormat: "json"}, "memory", "local", "cookie", testKey}, "config: field LogFormat: bad declaration: promoted field"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := boot(t, tt.cfg); got != tt.want {
				t.Errorf("got %s\nwant %s", got, tt.want)
			}
		})
	}
}

// stackConfig stands for an app that sends its log lines by settings.
type stackConfig struct {
	// LogStack is where log lines go (LOG_STACK, default stdout).
	LogStack []string `env:"LOG_STACK" default:"stdout"`

	// LogFile is the log file (LOG_FILE, default app.log).
	LogFile string `env:"LOG_FILE" default:"app.log"`
}

// TestNewLogStack checks that LOG_STACK and LOG_FILE send each line to every
// destination, make the file's folders, and that Close closes the file.
func TestNewLogStack(t *testing.T) {
	t.Chdir(t.TempDir())
	cfg, err := config.Parse[stackConfig]([]string{"LOG_STACK=stderr,file", "LOG_FILE=storage/logs/app.log"})
	if err != nil {
		t.Fatal(err)
	}

	// Boot with standard error caught, and write one line.
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}

	old := os.Stderr
	os.Stderr = w
	app, err := newApp(cfg)
	os.Stderr = old
	if err != nil {
		t.Fatal(err)
	}

	app.Log.Info(t.Context(), "up")
	w.Close()

	// Both destinations have the line.
	errOut, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}

	file, err := os.ReadFile("storage/logs/app.log")
	if err != nil {
		t.Fatal(err)
	}

	for name, got := range map[string][]byte{"stderr": errOut, "file": file} {
		if got := clock.ReplaceAllString(string(got), ""); got != "level=INFO msg=up\n" {
			t.Errorf("%s = %q", name, got)
		}
	}

	// Close closes the file, so closing the logger again fails.
	if err := app.Close(); err != nil {
		t.Fatal(err)
	}

	if err := app.Log.Close(); !errors.Is(err, os.ErrClosed) {
		t.Errorf("Log.Close after App.Close = %v, want os.ErrClosed", err)
	}
}

// TestNewLogStackDefault checks that an app without the fields logs to
// standard output only and makes no file.
func TestNewLogStackDefault(t *testing.T) {
	t.Chdir(t.TempDir())
	cfg, err := config.Parse[stackConfig](nil)
	if err != nil {
		t.Fatal(err)
	}

	if got := boot(t, cfg); got != "level=INFO msg=up" {
		t.Errorf("got %s", got)
	}

	if entries, _ := os.ReadDir("."); len(entries) != 0 {
		t.Errorf("New made %v", entries)
	}
}

// TestNewLogStackRefused checks that a stack or file the logger cannot use
// names the key the app loads the field from, and its value there.
func TestNewLogStackRefused(t *testing.T) {
	t.Chdir(t.TempDir())
	if err := os.WriteFile("taken", nil, 0o600); err != nil {
		t.Fatal(err)
	}

	for _, tt := range []struct {
		name string
		cfg  stackConfig
		want string
	}{
		{"empty", stackConfig{LogStack: []string{}, LogFile: "app.log"}, `config: LOG_STACK="": invalid value: log: Stack=[] must be set`},
		{"unknown", stackConfig{LogStack: []string{"syslog"}, LogFile: "app.log"}, `config: LOG_STACK="syslog": invalid value: log: Stack[0]="syslog" is not stdout, stderr or file`},
		{"duplicate", stackConfig{LogStack: []string{"stderr", "stderr"}, LogFile: "app.log"}, `config: LOG_STACK="stderr,stderr": invalid value: log: Stack[1]="stderr" is listed twice`},
		{"no file", stackConfig{LogStack: []string{"file"}}, `config: LOG_FILE="": invalid value: log: File="" must be set for the file destination`},
		{"cannot open", stackConfig{LogStack: []string{"file"}, LogFile: "taken/app.log"}, `config: LOG_FILE="taken/app.log": invalid value: log: File="taken/app.log" cannot be opened: mkdir taken: not a directory`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := newApp(tt.cfg); err == nil || err.Error() != tt.want {
				t.Errorf("New = %v\nwant %s", err, tt.want)
			}
		})
	}
}

// TestVersion checks that Version is a release tag.
func TestVersion(t *testing.T) {
	if !regexp.MustCompile(`^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$`).MatchString(Version) {
		t.Errorf("Version = %q", Version)
	}
}

// ---------------------------------------------------------------------
// Web
// ---------------------------------------------------------------------

// webConfig stands for an app's web settings.
type webConfig struct {
	WebAddr              string
	WebReadHeaderTimeout time.Duration
	WebMaxHeaderBytes    int
	WebShutdown          time.Duration
}

// TestNewWeb checks which web fields New takes and which it refuses.
func TestNewWeb(t *testing.T) {
	for _, tt := range []struct {
		name string
		cfg  any
		want string
	}{
		{"no fields", struct{}{}, ""},
		{"all fields", webConfig{"127.0.0.1:0", time.Second, 1024, time.Second}, ""},
		{"misspelled field is the app's own", struct{ WebAdr string }{}, ""},
		{"wrong types", struct {
			WebAddr     int
			WebShutdown string
		}{}, "config: field WebAddr: bad declaration: type int, want string\nconfig: field WebShutdown: bad declaration: type string, want time.Duration"},
		{"promoted field", struct {
			webConfig
			CacheDriver, StorageDriver, SessionDriver string
			AppKey                                    config.Secret
		}{webConfig{"127.0.0.1:0", time.Second, 1024, time.Second}, "memory", "local", "cookie", testKey}, "config: field WebAddr: bad declaration: promoted field\nconfig: field WebReadHeaderTimeout: bad declaration: promoted field\nconfig: field WebMaxHeaderBytes: bad declaration: promoted field\nconfig: field WebShutdown: bad declaration: promoted field"},
		{"empty address", struct{ WebAddr string }{}, `config: field WebAddr: invalid value: web: Addr="" must be set`},
		{"zero durations", struct {
			WebReadHeaderTimeout time.Duration
			WebShutdown          time.Duration
		}{}, "config: field WebReadHeaderTimeout: invalid value: web: ReadHeaderTimeout=0s must be above zero\nconfig: field WebShutdown: invalid value: web: Shutdown=0s must be above zero"},
		{"negative duration", struct{ WebShutdown time.Duration }{-time.Second}, "config: field WebShutdown: invalid value: web: Shutdown=-1s must be above zero"},
		{"zero header cap", struct{ WebMaxHeaderBytes int }{}, "config: field WebMaxHeaderBytes: invalid value: web: MaxHeaderBytes=0 must be above zero"},
		{"negative header cap", struct{ WebMaxHeaderBytes int }{-1}, "config: field WebMaxHeaderBytes: invalid value: web: MaxHeaderBytes=-1 must be above zero"},
		{"header cap type", struct{ WebMaxHeaderBytes string }{}, "config: field WebMaxHeaderBytes: bad declaration: type string, want int"},
		{"log and web", struct {
			LogLevel int
			WebAddr  string
		}{}, "config: field LogLevel: bad declaration: type int, want string"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			app, err := newApp(tt.cfg)
			if tt.want == "" {
				if err != nil || app.Web == nil {
					t.Errorf("New = %v, %v", app, err)
				}

				return
			}

			if err == nil || err.Error() != tt.want {
				t.Fatalf("got %v\nwant %s", err, tt.want)
			}

			// Each error is a *config.Error of class problem.Invalid.
			if e, ok := errors.AsType[*config.Error](err); !ok || !errors.Is(err, problem.Invalid) {
				t.Errorf("error %#v is not a *config.Error of class invalid", e)
			}
		})
	}
}

// TestAppWeb checks that Web answers with the app's logger behind it.
func TestAppWeb(t *testing.T) {
	app, err := newApp(struct{}{})
	if err != nil {
		t.Fatal(err)
	}

	app.Web.Handle("GET /hi", func(w http.ResponseWriter, _ *http.Request) error {
		_, err := io.WriteString(w, "hi")
		return err
	})

	w := httptest.NewRecorder()
	app.Web.ServeHTTP(w, httptest.NewRequest("GET", "/hi", nil))
	if w.Code != 200 || w.Body.String() != "hi" {
		t.Errorf("got %d %q", w.Code, w.Body)
	}
}

// TestAppWebCrossOrigin checks that an app booted with New refuses a
// cross-origin browser write with no setup, and serves a same-origin one.
func TestAppWebCrossOrigin(t *testing.T) {
	app, err := newApp(struct{}{})
	if err != nil {
		t.Fatal(err)
	}

	app.Web.Handle("POST /orders", func(w http.ResponseWriter, _ *http.Request) error {
		w.WriteHeader(http.StatusCreated)
		return nil
	})

	for _, tt := range []struct {
		site   string
		status int
	}{{"cross-site", http.StatusForbidden}, {"same-origin", http.StatusCreated}} {
		req := httptest.NewRequest("POST", "/orders", nil)
		req.Header.Set("Sec-Fetch-Site", tt.site)
		w := httptest.NewRecorder()
		app.Web.ServeHTTP(w, req)
		if w.Code != tt.status {
			t.Errorf("%s POST = %d, want %d", tt.site, w.Code, tt.status)
		}

		if tt.status == http.StatusForbidden && w.Header().Get("Content-Type") != "application/problem+json" {
			t.Errorf("refusal Content-Type = %q, want application/problem+json", w.Header().Get("Content-Type"))
		}
	}
}

// TestAppServe checks that Serve listens on WebAddr and returns nil once its
// context is done.
func TestAppServe(t *testing.T) {
	// A done context returns its cause, with no setup and no listening.
	addr := freeAddr(t)
	app, err := newApp(struct{ WebAddr string }{addr})
	if err != nil {
		t.Fatal(err)
	}

	app.OnServe(func(context.Context) error {
		t.Error("setup ran for a done context")
		return nil
	})

	stopped := errors.New("stopped")
	ctx, cancel := context.WithCancelCause(t.Context())
	cancel(stopped)
	if err := app.Serve(ctx); !errors.Is(err, stopped) {
		t.Errorf("Serve = %v, want %v", err, stopped)
	}

	ln, err := net.Listen("tcp", addr)
	if err != nil {
		t.Fatalf("port taken after Serve: %v", err)
	}
	ln.Close()

	// An address in use shows Serve listens on WebAddr.
	ln, err = net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	app, err = newApp(struct{ WebAddr string }{ln.Addr().String()})
	if err != nil {
		t.Fatal(err)
	}

	if err := app.Serve(t.Context()); err == nil || !strings.Contains(err.Error(), "address already in use") {
		t.Errorf("Serve on a used address = %v", err)
	}
}

// TestAppOnServe checks that Serve runs each setup once, in the order added,
// before it listens, and that a setup error stops it before it listens.
func TestAppOnServe(t *testing.T) {
	addr := freeAddr(t)
	app, err := newApp(struct{ WebAddr string }{addr})
	if err != nil {
		t.Fatal(err)
	}
	defer app.Close()

	// The second setup fails; the third must not run.
	var ran []string
	bad := errors.New("manifest missing")
	app.OnServe(func(context.Context) error {
		ran = append(ran, "first")
		return nil
	})
	app.OnServe(func(context.Context) error {
		ran = append(ran, "second")
		return bad
	})
	app.OnServe(func(context.Context) error {
		ran = append(ran, "third")
		return nil
	})

	if err := app.Serve(t.Context()); !errors.Is(err, bad) {
		t.Errorf("Serve = %v, want %v", err, bad)
	}

	if got := strings.Join(ran, " "); got != "first second" {
		t.Errorf("setup ran %q, want first second", got)
	}

	// The port stayed free.
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		t.Fatalf("port taken after a setup error: %v", err)
	}
	ln.Close()
}

// serveConfig stands for an app's config with web and log settings.
type serveConfig struct {
	// WebAddr is where the server listens (WEB_ADDR, default :4000).
	WebAddr string `env:"WEB_ADDR" default:":4000"`

	// WebReadHeaderTimeout bounds reading headers, in nanoseconds.
	WebReadHeaderTimeout time.Duration `env:"WEB_READ_HEADER_TIMEOUT" default:"5s"`

	// WebMaxHeaderBytes caps the size of a request's headers.
	WebMaxHeaderBytes int `env:"WEB_MAX_HEADER_BYTES" default:"1048576"`

	// WebShutdown bounds shutdown, in nanoseconds.
	WebShutdown time.Duration `env:"WEB_SHUTDOWN" default:"10s"`

	// LogFormat is the form of each log line.
	LogFormat string `env:"LOG_FORMAT" default:"json"`

	// LogLevel is the lowest level written.
	LogLevel string `env:"LOG_LEVEL" default:"error"`
}

// freeAddr returns a local address with a port that was free a moment ago.
func freeAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	addr := ln.Addr().String()
	if err := ln.Close(); err != nil {
		t.Fatal(err)
	}

	return addr
}

// TestAppServe checks that an app booted from its config serves its routes
// and stops cleanly when ctx is cancelled.
func TestAppServeLive(t *testing.T) {
	// Load the config with a free port.
	addr := freeAddr(t)
	cfg, err := config.Parse[serveConfig]([]string{"WEB_ADDR=" + addr, "WEB_SHUTDOWN=5s", "WEB_MAX_HEADER_BYTES=1024"})
	if err != nil {
		t.Fatal(err)
	}

	// Boot the app and add a route.
	app, err := newApp(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer app.Close()

	app.Web.Handle("GET /ping", func(w http.ResponseWriter, _ *http.Request) error { return web.JSON(w, "pong") })

	// Serve in the background.
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	result := make(chan error, 1)
	var wg sync.WaitGroup
	wg.Go(func() { result <- app.Serve(ctx) })
	defer wg.Wait()

	// Retry until the server answers, bounded by a deadline.
	c := &http.Client{Timeout: 10 * time.Second}
	deadline := time.Now().Add(10 * time.Second)
	var res *http.Response
	for {
		res, err = c.Get("http://" + addr + "/ping")
		if err == nil {
			break
		}

		select {
		case err := <-result:
			t.Fatalf("Serve returned %v before answering", err)
		case <-time.After(10 * time.Millisecond):
		}

		if time.Now().After(deadline) {
			t.Fatalf("server never answered: %v", err)
		}
	}

	// The route answers.
	b, err := io.ReadAll(res.Body)
	res.Body.Close()
	if err != nil {
		t.Fatal(err)
	}

	if res.StatusCode != 200 || strings.TrimSpace(string(b)) != `"pong"` {
		t.Errorf("GET /ping = %d %q", res.StatusCode, b)
	}

	if res.Header.Get(web.RequestIDHeader) == "" {
		t.Error("response has no request id")
	}

	// Headers well over WEB_MAX_HEADER_BYTES get 431; 16 KiB is far under the
	// 1 MB default.
	req, err := http.NewRequest("GET", "http://"+addr+"/ping", nil)
	if err != nil {
		t.Fatal(err)
	}

	req.Header.Set("X-Pad", strings.Repeat("a", 16<<10))
	big, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	big.Body.Close()

	if big.StatusCode != http.StatusRequestHeaderFieldsTooLarge {
		t.Errorf("GET /ping with big headers = %d, want 431", big.StatusCode)
	}

	// Cancel stops it cleanly.
	cancel()
	select {
	case err := <-result:
		if err != nil {
			t.Errorf("Serve = %v, want nil", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Serve did not return after cancel")
	}
}

// TestAppServeBadAddr checks that Serve returns the listen error for an
// address it cannot use.
func TestAppServeBadAddr(t *testing.T) {
	// Hold a port so the app cannot listen on it.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	app, err := newApp(struct{ WebAddr string }{ln.Addr().String()})
	if err != nil {
		t.Fatal(err)
	}

	// Serve fails at once.
	if err := app.Serve(t.Context()); err == nil || errors.Is(err, http.ErrServerClosed) {
		t.Errorf("Serve = %v, want the listen error", err)
	}
}

// TestNewWeb checks that New builds the router without any web field.
func TestNewWebDefault(t *testing.T) {
	app, err := newApp(struct{}{})
	if err != nil {
		t.Fatal(err)
	}

	if app.Web == nil {
		t.Fatal("App.Web is nil")
	}
}

// TestNewWebInvalid checks that New refuses a web setting it cannot use.
func TestNewWebInvalid(t *testing.T) {
	for _, tt := range []struct {
		name string
		cfg  any
	}{
		{"empty addr", struct{ WebAddr string }{""}},
		{"zero read header timeout", struct{ WebReadHeaderTimeout time.Duration }{0}},
		{"negative read header timeout", struct{ WebReadHeaderTimeout time.Duration }{-time.Second}},
		{"zero shutdown", struct{ WebShutdown time.Duration }{0}},
		{"negative shutdown", struct{ WebShutdown time.Duration }{-1}},
		{"zero max header bytes", struct{ WebMaxHeaderBytes int }{0}},
		{"negative max header bytes", struct{ WebMaxHeaderBytes int }{-1}},
		{"from parsed config", func() any {
			cfg, err := config.Parse[serveConfig]([]string{"WEB_SHUTDOWN=0"})
			if err != nil {
				t.Fatal(err)
			}

			return cfg
		}()},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, err := newApp(tt.cfg)
			if _, ok := errors.AsType[*config.Error](err); !ok {
				t.Fatalf("New = %v, want a *config.Error", err)
			}

			if !errors.Is(err, problem.Invalid) {
				t.Errorf("New = %v, want class invalid", err)
			}
		})
	}
}

// embeddedWeb is embedded to test a promoted web field.
type embeddedWeb struct {
	// WebAddr is promoted into the struct that embeds it.
	WebAddr string
}

// TestNewWebDeclaration checks that a web field of the wrong type, or a
// promoted one, is refused like a log field.
func TestNewWebDeclaration(t *testing.T) {
	for _, tt := range []struct {
		name  string
		cfg   any
		field string
	}{
		{"addr type", struct{ WebAddr int }{8080}, "WebAddr"},
		{"timeout as int", struct{ WebReadHeaderTimeout int64 }{5}, "WebReadHeaderTimeout"},
		{"shutdown as string", struct{ WebShutdown string }{"10s"}, "WebShutdown"},
		{"origins as string", struct{ WebTrustedOrigins string }{"https://app.example.com"}, "WebTrustedOrigins"},
		{"promoted", struct {
			embeddedWeb
			CacheDriver, StorageDriver, SessionDriver string
			AppKey                                    config.Secret
		}{embeddedWeb{"127.0.0.1:0"}, "memory", "local", "cookie", testKey}, "WebAddr"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, err := newApp(tt.cfg)
			if !errors.Is(err, config.ErrDeclaration) {
				t.Fatalf("New = %v, want config.ErrDeclaration", err)
			}

			if e, ok := errors.AsType[*config.Error](err); !ok || e.Field != tt.field {
				t.Errorf("New = %v, want field %s", err, tt.field)
			}
		})
	}
}

// frontend is the origin of an app's frontend on its own domain.
const frontend = "https://app.example.com"

// originsConfig stands for an app that sets only its trusted origins.
type originsConfig struct {
	// WebTrustedOrigins are the origins of its frontends (WEB_TRUSTED_ORIGINS).
	WebTrustedOrigins []string `env:"WEB_TRUSTED_ORIGINS"`
}

// corsConfig stands for an app that also sets its CORS answers.
type corsConfig struct {
	// WebTrustedOrigins are the origins of its frontends (WEB_TRUSTED_ORIGINS,
	// default none).
	WebTrustedOrigins []string `env:"WEB_TRUSTED_ORIGINS" default:""`
	// WebCORSMethods are the methods its frontends may send (WEB_CORS_METHODS).
	WebCORSMethods []string `env:"WEB_CORS_METHODS" default:"GET,POST,PUT,PATCH,DELETE"`
	// WebCORSHeaders are the headers its frontends may send (WEB_CORS_HEADERS).
	WebCORSHeaders []string `env:"WEB_CORS_HEADERS" default:"Content-Type,Authorization"`
	// WebCORSCredentials lets its frontends send cookies (WEB_CORS_CREDENTIALS).
	WebCORSCredentials bool `env:"WEB_CORS_CREDENTIALS" default:"false"`
	// WebCORSMaxAge is how long a browser keeps a preflight (WEB_CORS_MAX_AGE).
	WebCORSMaxAge time.Duration `env:"WEB_CORS_MAX_AGE" default:"2h"`
	// WebCORSExpose are the headers its frontends may read (WEB_CORS_EXPOSE).
	WebCORSExpose []string `env:"WEB_CORS_EXPOSE" default:"X-Request-Id,Retry-After"`
}

// bootOrigins loads T from environ, boots the app and adds a PUT route.
func bootOrigins[T any](t *testing.T, environ ...string) *App {
	t.Helper()
	cfg, err := config.Parse[T](environ)
	if err != nil {
		t.Fatal(err)
	}

	app, err := newApp(cfg)
	if err != nil {
		t.Fatal(err)
	}

	app.Web.Handle("PUT /orders/{id}", func(w http.ResponseWriter, _ *http.Request) error { return web.JSON(w, "saved") })
	app.Web.Handle("POST /orders", func(w http.ResponseWriter, _ *http.Request) error { return web.JSON(w, "made") })

	return app
}

// sendFrom sends one request from origin through app and returns the answer.
func sendFrom(app *App, method, target, origin string, header ...string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, target, nil)
	req.Header.Set("Origin", origin)
	req.Header.Set("Sec-Fetch-Site", "cross-site")
	for i := 0; i+1 < len(header); i += 2 {
		req.Header.Set(header[i], header[i+1])
	}

	rec := httptest.NewRecorder()
	app.Web.ServeHTTP(rec, req)

	return rec
}

// TestNewTrustedOrigins checks that WEB_TRUSTED_ORIGINS alone lets a
// frontend send a JSON PUT: the preflight gets the default methods and
// headers, the PUT runs and can be read, and credentials stay off.
func TestNewTrustedOrigins(t *testing.T) {
	app := bootOrigins[originsConfig](t, "WEB_TRUSTED_ORIGINS="+frontend)

	// The preflight answers 204 with the defaults.
	pre := sendFrom(app, "OPTIONS", "/orders/7", frontend, "Access-Control-Request-Method", "PUT", "Access-Control-Request-Headers", "content-type")
	h := pre.Header()
	if pre.Code != 204 || h.Get("Access-Control-Allow-Origin") != frontend {
		t.Errorf("preflight = %d %v", pre.Code, h)
	}

	if got := h.Get("Access-Control-Allow-Methods"); got != "GET, POST, PUT, PATCH, DELETE" {
		t.Errorf("Access-Control-Allow-Methods = %q", got)
	}

	if got := h.Get("Access-Control-Allow-Headers"); got != "Content-Type, Authorization" {
		t.Errorf("Access-Control-Allow-Headers = %q", got)
	}

	// The PUT runs and carries the origin, without credentials.
	if got := h.Get("Access-Control-Max-Age"); got != "7200" {
		t.Errorf("Access-Control-Max-Age = %q, want 7200", got)
	}

	put := sendFrom(app, "PUT", "/orders/7", frontend, "Content-Type", "application/json")
	if got := put.Header().Get("Access-Control-Expose-Headers"); got != "X-Request-Id, Retry-After" {
		t.Errorf("Access-Control-Expose-Headers = %q, want X-Request-Id, Retry-After", got)
	}

	if put.Code != 200 || strings.TrimSpace(put.Body.String()) != `"saved"` || put.Header().Get("Access-Control-Allow-Origin") != frontend {
		t.Errorf("PUT = %d %q %v", put.Code, put.Body, put.Header())
	}

	for _, rec := range []*httptest.ResponseRecorder{pre, put} {
		if v, ok := rec.Header()["Access-Control-Allow-Credentials"]; ok {
			t.Errorf("Access-Control-Allow-Credentials = %q, want none", v)
		}
	}
}

// TestNewOriginsUnlisted checks that an origin not listed still gets 403
// with class cross origin for a write, and no CORS headers.
func TestNewOriginsUnlisted(t *testing.T) {
	for _, environ := range [][]string{{"WEB_TRUSTED_ORIGINS=" + frontend}, {"WEB_TRUSTED_ORIGINS="}} {
		app := bootOrigins[corsConfig](t, environ...)
		rec := sendFrom(app, "POST", "/orders", "https://evil.example")
		if rec.Code != 403 || !strings.Contains(rec.Body.String(), `"class":"cross origin"`) {
			t.Errorf("%v: POST = %d %s, want 403 cross origin", environ, rec.Code, rec.Body)
		}

		if v := rec.Header().Get("Access-Control-Allow-Origin"); v != "" {
			t.Errorf("%v: Access-Control-Allow-Origin = %q", environ, v)
		}
	}
}

// TestNewCORSOff checks that without trusted origins the defaults send
// nothing: no CORS headers and no Vary, even for a preflight.
func TestNewCORSOff(t *testing.T) {
	app := bootOrigins[corsConfig](t)
	rec := sendFrom(app, "OPTIONS", "/orders/7", frontend, "Access-Control-Request-Method", "PUT")
	for k := range rec.Header() {
		if strings.HasPrefix(k, "Access-Control-") || k == "Vary" {
			t.Errorf("%s = %q with CORS off", k, rec.Header()[k])
		}
	}
}

// TestNewCORSOverrides checks that the app's values replace the defaults.
func TestNewCORSOverrides(t *testing.T) {
	app := bootOrigins[corsConfig](t, "WEB_TRUSTED_ORIGINS="+frontend+",https://admin.example.com",
		"WEB_CORS_METHODS=PUT", "WEB_CORS_HEADERS=X-Token", "WEB_CORS_CREDENTIALS=true", "WEB_CORS_MAX_AGE=10m", "WEB_CORS_EXPOSE=X-Total,X-Page")

	rec := sendFrom(app, "OPTIONS", "/orders/7", "https://admin.example.com", "Access-Control-Request-Method", "PUT")
	want := map[string]string{
		"Access-Control-Allow-Origin":      "https://admin.example.com",
		"Access-Control-Allow-Methods":     "PUT",
		"Access-Control-Allow-Headers":     "X-Token",
		"Access-Control-Allow-Credentials": "true",
		"Access-Control-Max-Age":           "600",
	}
	for k, v := range want {
		if got := rec.Header().Get(k); got != v {
			t.Errorf("%s = %q, want %q", k, got, v)
		}
	}

	// A PUT names the app's exposed headers.
	put := sendFrom(app, "PUT", "/orders/7", "https://admin.example.com")
	if got := put.Header().Get("Access-Control-Expose-Headers"); got != "X-Total, X-Page" {
		t.Errorf("Access-Control-Expose-Headers = %q, want X-Total, X-Page", got)
	}
}

// TestNewOriginsInvalid checks that a bad origin, method or header from the
// environment is a config error from New, never a panic.
func TestNewOriginsInvalid(t *testing.T) {
	for _, tt := range []struct {
		name, env, field string
	}{
		{"wildcard origin", "WEB_TRUSTED_ORIGINS=*", "WebTrustedOrigins"},
		{"null origin", "WEB_TRUSTED_ORIGINS=null", "WebTrustedOrigins"},
		{"trailing slash", "WEB_TRUSTED_ORIGINS=https://x/", "WebTrustedOrigins"},
		{"second origin bad", "WEB_TRUSTED_ORIGINS=" + frontend + ",app.example.com", "WebTrustedOrigins"},
		{"upper-case host", "WEB_TRUSTED_ORIGINS=https://App.Example.com", "WebTrustedOrigins"},
		{"upper-case scheme", "WEB_TRUSTED_ORIGINS=HTTPS://app.example.com", "WebTrustedOrigins"},
		{"default https port", "WEB_TRUSTED_ORIGINS=https://app.example.com:443", "WebTrustedOrigins"},
		{"default http port", "WEB_TRUSTED_ORIGINS=http://app.example.com:80", "WebTrustedOrigins"},
		{"wildcard host", "WEB_TRUSTED_ORIGINS=https://*.example.com", "WebTrustedOrigins"},
		{"userinfo", "WEB_TRUSTED_ORIGINS=https://u:p@app.example.com", "WebTrustedOrigins"},
		{"trailing question mark", "WEB_TRUSTED_ORIGINS=https://app.example.com?", "WebTrustedOrigins"},
		{"trailing hash", "WEB_TRUSTED_ORIGINS=https://app.example.com#", "WebTrustedOrigins"},
		{"wildcard method", "WEB_CORS_METHODS=*", "WebCORSMethods"},
		{"wildcard expose", "WEB_CORS_EXPOSE=*", "WebCORSExpose"},
		{"bad expose", "WEB_CORS_EXPOSE=X Bad", "WebCORSExpose"},
		{"negative max age", "WEB_CORS_MAX_AGE=-1s", "WebCORSMaxAge"},
		{"max age not whole seconds", "WEB_CORS_MAX_AGE=1500ms", "WebCORSMaxAge"},
		{"two methods in one", "WEB_CORS_METHODS=PUT DELETE", "WebCORSMethods"},
		{"bad header", "WEB_CORS_HEADERS=X Token", "WebCORSHeaders"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cfg, err := config.Parse[corsConfig]([]string{tt.env, "WEB_TRUSTED_ORIGINS=" + frontend})
			if err != nil {
				t.Fatal(err)
			}

			_, err = newApp(cfg)
			e, ok := errors.AsType[*config.Error](err)
			if !ok || !errors.Is(err, config.ErrValue) || e.Field != tt.field {
				t.Errorf("New = %v, want a config.ErrValue for %s", err, tt.field)
			}
		})
	}
}

// TestNewOriginsIPv6 checks that an IPv6 origin with a port is taken.
func TestNewOriginsIPv6(t *testing.T) {
	app := bootOrigins[corsConfig](t, "WEB_TRUSTED_ORIGINS=https://[::1]:3000")
	if got := sendFrom(app, "PUT", "/orders/7", "https://[::1]:3000").Header().Get("Access-Control-Allow-Origin"); got != "https://[::1]:3000" {
		t.Errorf("Access-Control-Allow-Origin = %q", got)
	}
}

// ---------------------------------------------------------------------
// Cache
// ---------------------------------------------------------------------

// keyServer is a fake redis on 127.0.0.1 that records the key of each SET
// and answers +OK.
type keyServer struct {
	addr string
	mu   sync.Mutex
	keys []string
}

// startKeyServer starts a keyServer that stops when the test ends.
func startKeyServer(t *testing.T) *keyServer {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	s := &keyServer{addr: ln.Addr().String()}
	var wg sync.WaitGroup
	t.Cleanup(func() {
		_ = ln.Close()
		wg.Wait()
	})

	wg.Go(func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}

			wg.Go(func() { s.serve(c) })
		}
	})

	return s
}

// serve reads each command on c, an array of bulk strings, and answers it.
func (s *keyServer) serve(c net.Conn) {
	defer c.Close()
	r := bufio.NewReader(c)
	for {
		args, err := readCommand(r)
		if err != nil {
			return
		}

		if args[0] == "SET" {
			s.mu.Lock()
			s.keys = append(s.keys, args[1])
			s.mu.Unlock()
		}

		if _, err := io.WriteString(c, "+OK\r\n"); err != nil {
			return
		}
	}
}

// readCommand reads one array of bulk strings.
func readCommand(r *bufio.Reader) ([]string, error) {
	line, err := r.ReadString('\n')
	if err != nil {
		return nil, err
	}

	n, _ := strconv.Atoi(strings.TrimSpace(line[1:]))
	args := make([]string, n)
	for i := range args {
		head, err := r.ReadString('\n')
		if err != nil {
			return nil, err
		}

		size, _ := strconv.Atoi(strings.TrimSpace(head[1:]))
		buf := make([]byte, size+2)
		if _, err := io.ReadFull(r, buf); err != nil {
			return nil, err
		}

		args[i] = string(buf[:size])
	}

	return args, nil
}

// appMeta is a section an app may embed.
type appMeta struct{ Name string }

// TestNewCache checks the cache New opens from the app's Cache fields: the
// prefix comes from CachePrefix, else a Name that can be a prefix, else
// cache.
func TestNewCache(t *testing.T) {
	s := startKeyServer(t)
	url := config.NewSecret("redis://" + s.addr)
	for _, tt := range []struct {
		name string
		cfg  any
		want string
	}{
		{"prefix", struct {
			Name          string
			CacheDriver   string
			CacheURL      config.Secret
			CachePrefix   string
			CacheTTL      time.Duration
			CacheMaxBytes int64
		}{"shop", "redis", url, "billing", time.Minute, 1 << 20}, "billing:s:k"},
		{"empty prefix falls back to Name", struct {
			Name        string
			CacheDriver string
			CacheURL    config.Secret
			CachePrefix string
		}{"shop", "redis", url, ""}, "shop:s:k"},
		{"no prefix field", struct {
			Name        string
			CacheDriver string
			CacheURL    config.Secret
		}{"shop", "redis", url}, "shop:s:k"},
		{"no Name", struct {
			CacheDriver string
			CacheURL    config.Secret
		}{"redis", url}, "cache:s:k"},
		{"Name not a string", struct {
			Name        int
			CacheDriver string
			CacheURL    config.Secret
		}{7, "redis", url}, "cache:s:k"},
		{"promoted Name", struct {
			appMeta
			CacheDriver   string
			CacheURL      config.Secret
			StorageDriver string
			SessionDriver string
			AppKey        config.Secret
		}{appMeta{"shop"}, "redis", url, "local", "cookie", testKey}, "cache:s:k"},
		{"Name with a colon", struct {
			Name        string
			CacheDriver string
			CacheURL    config.Secret
		}{"shop:eu", "redis", url}, "cache:s:k"},
		{"Name over 250 bytes", struct {
			Name        string
			CacheDriver string
			CacheURL    config.Secret
		}{strings.Repeat("n", 251), "redis", url}, "cache:s:k"},
		{"Name with a control byte", struct {
			Name        string
			CacheDriver string
			CacheURL    config.Secret
		}{"shop\n", "redis", url}, "cache:s:k"},
		{"Secret Name", struct {
			Name        config.Secret
			CacheDriver string
			CacheURL    config.Secret
		}{config.NewSecret("shop"), "redis", url}, "cache:s:k"},
		{"nil embedded Name", struct {
			*appMeta
			CacheDriver   string
			CacheURL      config.Secret
			StorageDriver string
			SessionDriver string
			AppKey        config.Secret
		}{nil, "redis", url, "local", "cookie", testKey}, "cache:s:k"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			app, err := newApp(tt.cfg)
			if err != nil {
				t.Fatal(err)
			}

			if err := app.Cache.Space("s").Set(t.Context(), "k", []byte("v"), 0); err != nil {
				t.Fatal(err)
			}

			if err := app.Close(); err != nil {
				t.Errorf("Close: %v", err)
			}

			s.mu.Lock()
			defer s.mu.Unlock()
			if got := s.keys[len(s.keys)-1]; got != tt.want {
				t.Errorf("key = %q, want %q", got, tt.want)
			}
		})
	}
}

// TestNewCacheDefault checks that an app without cache fields gets the
// memory cache.
func TestNewCacheDefault(t *testing.T) {
	app, err := newApp(struct{}{})
	if err != nil {
		t.Fatal(err)
	}

	ctx := t.Context()
	if err := app.Cache.Space("s").Set(ctx, "k", []byte("v"), 0); err != nil {
		t.Fatal(err)
	}

	if v, ok, err := app.Cache.Space("s").Get(ctx, "k"); string(v) != "v" || !ok || err != nil {
		t.Errorf("Get = %q, %v, %v", v, ok, err)
	}

	if err := app.Close(); err != nil {
		t.Errorf("Close: %v", err)
	}
}

// TestNewCacheRefused checks each cache setting New refuses, as a
// *config.Error of class invalid that names the field and never the URL.
func TestNewCacheRefused(t *testing.T) {
	for _, tt := range []struct {
		name string
		cfg  any
		want string
	}{
		{"Secret LogLevel", struct{ LogLevel config.Secret }{config.NewSecret("info")}, "config: field LogLevel: bad declaration: type config.Secret, want string"},
		{"prefix with a colon", struct {
			Name        string
			CachePrefix string
		}{"shop", "a:b"}, `config: field CachePrefix: invalid value: cache: Prefix="a:b" is not a name: holds a colon`},
		{"unknown driver", struct{ CacheDriver string }{"file"}, `config: field CacheDriver: invalid value: cache: no driver file: ` + testkit.NoDriver("cache")},
		{"negative TTL and MaxBytes", struct {
			CacheTTL      time.Duration
			CacheMaxBytes int64
		}{-time.Second, -1}, "config: field CacheTTL: invalid value: cache: TTL=-1s must be above zero"},
		{"bad URL", struct {
			CacheDriver string
			CacheURL    config.Secret
		}{"redis", config.NewSecret("http://u:hunter2@host")}, "config: field CacheURL: invalid value: cache: URL=[secret] is not redis:// or rediss://, [user:password@]host[:port][/db], nothing more"},
		{"bad Name and bad URL", struct {
			Name        string
			CacheDriver string
			CacheURL    config.Secret
		}{"shop:eu", "redis", config.NewSecret("http://u:hunter2@host")}, "config: field CacheURL: invalid value: cache: URL=[secret] is not redis:// or rediss://, [user:password@]host[:port][/db], nothing more"},
		{"URL type", struct{ CacheURL int }{}, "config: field CacheURL: bad declaration: type int, want config.Secret"},
		{"URL as string", struct{ CacheURL string }{}, "config: field CacheURL: bad declaration: type string, want config.Secret"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, err := newApp(tt.cfg)
			if err == nil || err.Error() != tt.want {
				t.Fatalf("got %v\nwant %s", err, tt.want)
			}

			if e, ok := errors.AsType[*config.Error](err); !ok || !errors.Is(err, problem.Invalid) {
				t.Errorf("error %#v is not a *config.Error of class invalid", e)
			}
		})
	}
}

// ---------------------------------------------------------------------
// HTTP client
// ---------------------------------------------------------------------

// TestNewHTTPClient checks that New builds HTTPClient from the defaults and
// the app's HTTPClient fields, and refuses a value or field it cannot use.
func TestNewHTTPClient(t *testing.T) {
	// No fields: the defaults.
	app, err := newApp(struct{}{})
	if err != nil || app.HTTPClient == nil {
		t.Fatalf("New = %v, %v", app, err)
	}

	// A value the client cannot use.
	_, err = newApp(struct{ HTTPClientTimeout time.Duration }{-time.Second})
	if err == nil || err.Error() != "config: field HTTPClientTimeout: invalid value: httpclient: Timeout=-1s must be above zero" {
		t.Errorf("negative timeout = %v", err)
	}

	// A field of the wrong type.
	_, err = newApp(struct{ HTTPClientMaxBody int }{})
	if e, ok := errors.AsType[*config.Error](err); !ok || e.Field != "HTTPClientMaxBody" || !errors.Is(err, config.ErrDeclaration) {
		t.Errorf("wrong type = %v", err)
	}
}

// TestAppHTTPClient checks that a call made from a route passes the route's
// request id on as X-Request-Id, and that HTTPClientAllow opens loopback.
func TestAppHTTPClient(t *testing.T) {
	var got string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Get("X-Request-Id")
		io.WriteString(w, "ok")
	}))
	defer upstream.Close()

	// Each call writes one line to the app's log.
	out := capture(t, struct{ HTTPClientAllow []string }{[]string{"127.0.0.1/32"}}, func(app *App) {
		app.Web.Handle("GET /call", func(w http.ResponseWriter, r *http.Request) error {
			resp, err := app.HTTPClient.Get(r.Context(), upstream.URL)
			if err != nil {
				return err
			}
			defer resp.Body.Close()

			_, err = io.Copy(w, resp.Body)

			return err
		})

		req := httptest.NewRequest("GET", "/call", nil)
		req.Header.Set("X-Request-Id", "req-42")
		rec := httptest.NewRecorder()
		app.Web.ServeHTTP(rec, req)
		if rec.Code != 200 || rec.Body.String() != "ok" || got != "req-42" {
			t.Errorf("got %d %q, upstream saw id %q", rec.Code, rec.Body, got)
		}
	})
	if !strings.Contains(out, `msg="http call" method=GET host=127.0.0.1:`) {
		t.Errorf("log = %s", out)
	}

	// Without Allow, the default client refuses loopback.
	app, err := newApp(struct{}{})
	if err != nil {
		t.Fatal(err)
	}

	if _, err := app.HTTPClient.Get(t.Context(), upstream.URL); !errors.Is(err, httpclient.ErrBlocked) {
		t.Errorf("default client = %v, want ErrBlocked", err)
	}
}

// TestAppHTTPClientLog checks that the app's own HTTPClientLog wins over the
// app log, and that a nil one turns the call lines off.
func TestAppHTTPClientLog(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {}))
	defer upstream.Close()

	allow := []string{"127.0.0.1/32"}
	var own bytes.Buffer
	ownLog, err := log.NewWriter(log.Config{Format: "text", Level: "info"}, &own)
	if err != nil {
		t.Fatal(err)
	}

	for _, tt := range []struct {
		name string
		log  *log.Logger
		want string
	}{
		{"own logger", ownLog, "msg=\"http call\""},
		{"nil", nil, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			own.Reset()
			out := capture(t, struct {
				HTTPClientAllow []string
				HTTPClientLog   *log.Logger
			}{allow, tt.log}, func(app *App) {
				resp, err := app.HTTPClient.Get(t.Context(), upstream.URL)
				if err != nil {
					t.Fatal(err)
				}

				resp.Body.Close()
			})
			if strings.Contains(out, "http call") || !strings.Contains(own.String(), tt.want) {
				t.Errorf("app log %q, own log %q", out, own.String())
			}
		})
	}
}

// capture runs New with cfg, then f with the app, and returns what reached
// standard output.
func capture(t *testing.T, cfg any, f func(*App)) string {
	t.Helper()

	return stdout(t, func() {
		app, err := newApp(cfg)
		if err != nil {
			t.Fatal(err)
		}

		f(app)
	})
}

// allowConfig is an app config with the HTTP client's allow list.
type allowConfig struct {
	HTTPClientAllow []string `env:"HTTP_CLIENT_ALLOW" default:""`
}

// TestNewHTTPClientAllow checks HTTP_CLIENT_ALLOW from the environment: a
// good list opens loopback, an empty one keeps it refused, and a range that
// does not parse or is IPv4-mapped is a config.Error naming HTTPClientAllow.
func TestNewHTTPClientAllow(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {}))
	defer upstream.Close()

	for _, tt := range []struct {
		env  string
		want string
		open bool
	}{
		{"HTTP_CLIENT_ALLOW=127.0.0.1/32,10.20.0.0/16", "", true},
		{"HTTP_CLIENT_ALLOW=", "", false},
		{"PATH=/usr/bin", "", false},
		{"HTTP_CLIENT_ALLOW=10.0.0.0/33", `config: HTTP_CLIENT_ALLOW="10.0.0.0/33": invalid value: httpclient: Allow="10.0.0.0/33" is not a range such as 10.20.0.0/16`, false},
		{"HTTP_CLIENT_ALLOW=::ffff:10.0.0.0/104,nope", "config: HTTP_CLIENT_ALLOW=\"::ffff:10.0.0.0/104,nope\": invalid value: httpclient: Allow=\"::ffff:10.0.0.0/104\" is IPv4-mapped; write it as IPv4\nconfig: HTTP_CLIENT_ALLOW=\"::ffff:10.0.0.0/104,nope\": invalid value: httpclient: Allow=\"nope\" is not a range such as 10.20.0.0/16", false},
	} {
		cfg, err := config.Parse[allowConfig]([]string{tt.env})
		if err != nil {
			t.Fatalf("%s: Parse = %v", tt.env, err)
		}

		app, err := newApp(cfg)
		if tt.want != "" {
			if e, ok := errors.AsType[*config.Error](err); !ok || e.Field != "HTTPClientAllow" || !errors.Is(err, config.ErrValue) || err.Error() != tt.want {
				t.Errorf("%s: New = %v", tt.env, err)
			}

			continue
		}

		if err != nil {
			t.Fatalf("%s: New = %v", tt.env, err)
		}

		resp, err := app.HTTPClient.Get(t.Context(), upstream.URL)
		if err == nil {
			resp.Body.Close()
		}

		if tt.open != (err == nil) || !tt.open && !errors.Is(err, httpclient.ErrBlocked) {
			t.Errorf("%s: Get = %v", tt.env, err)
		}
	}

	// A field of another type is refused.
	_, err := newApp(struct{ HTTPClientAllow string }{})
	if e, ok := errors.AsType[*config.Error](err); !ok || e.Field != "HTTPClientAllow" || !errors.Is(err, config.ErrDeclaration) {
		t.Errorf("string field = %v", err)
	}
}

// proxiesConfig is an app config with web's trusted proxies.
type proxiesConfig struct {
	WebProxies []string `env:"WEB_PROXIES" default:""`
}

// TestNewWebProxies checks WEB_PROXIES from the environment: a good list
// makes ratelimit.ClientIP read X-Forwarded-For from those peers, an empty
// one ignores the header, and a range that does not parse or is
// IPv4-mapped is a config.Error naming WebProxies.
func TestNewWebProxies(t *testing.T) {
	for _, tt := range []struct {
		env  string
		want string
		key  string
	}{
		{"WEB_PROXIES=10.0.0.0/16,2001:db8:ffff::/48", "", "203.0.113.7"},
		{"WEB_PROXIES=", "", "10.0.1.5"},
		{"PATH=/usr/bin", "", "10.0.1.5"},
		{"WEB_PROXIES=10.0.0.0/33", `config: WEB_PROXIES="10.0.0.0/33": invalid value: web: Proxies="10.0.0.0/33" is not a range such as 10.20.0.0/16`, ""},
		{"WEB_PROXIES=::ffff:10.0.0.0/104", `config: WEB_PROXIES="::ffff:10.0.0.0/104": invalid value: web: Proxies="::ffff:10.0.0.0/104" is IPv4-mapped; write it as IPv4`, ""},
	} {
		cfg, err := config.Parse[proxiesConfig]([]string{tt.env})
		if err != nil {
			t.Fatalf("%s: Parse = %v", tt.env, err)
		}

		app, err := newApp(cfg)
		if tt.want != "" {
			if e, ok := errors.AsType[*config.Error](err); !ok || e.Field != "WebProxies" || !errors.Is(err, config.ErrValue) || err.Error() != tt.want {
				t.Errorf("%s: New = %v", tt.env, err)
			}

			continue
		}

		if err != nil {
			t.Fatalf("%s: New = %v", tt.env, err)
		}

		// Ask the router for the key of a request through the proxy.
		app.Web.Handle("GET /key", func(w http.ResponseWriter, req *http.Request) error {
			_, err := io.WriteString(w, ratelimit.ClientIP(req))

			return err
		})
		req := httptest.NewRequest("GET", "/key", nil)
		req.RemoteAddr = "10.0.1.5:1"
		req.Header.Set("X-Forwarded-For", "6.6.6.6, 203.0.113.7")
		w := httptest.NewRecorder()
		app.Web.ServeHTTP(w, req)
		if got := w.Body.String(); got != tt.key {
			t.Errorf("%s: key = %q, want %q", tt.env, got, tt.key)
		}

		app.Close()
	}

	// A field of another type is refused.
	_, err := newApp(struct{ WebProxies string }{})
	if e, ok := errors.AsType[*config.Error](err); !ok || e.Field != "WebProxies" || !errors.Is(err, config.ErrDeclaration) {
		t.Errorf("string field = %v", err)
	}
}

// ---------------------------------------------------------------------
// Rate limit
// ---------------------------------------------------------------------

// newLimiter returns a limiter of burst requests then one an hour, in its
// own Memory.
func newLimiter(t *testing.T, burst int) *ratelimit.Limiter {
	t.Helper()
	store, err := ratememory.New(100)
	if err != nil {
		t.Fatal(err)
	}

	lim, err := ratelimit.New(ratelimit.Config{Name: "test", Rate: 1, Per: time.Hour, Burst: burst}, store)
	if err != nil {
		t.Fatal(err)
	}

	return lim
}

// A trusted frontend's page can read Retry-After on a 429: the app's default
// CORS Expose list names it, over a live 127.0.0.1 server.
func TestRateLimitWebCORS(t *testing.T) {
	app := bootOrigins[originsConfig](t, "WEB_TRUSTED_ORIGINS="+frontend)
	app.Web.Handle("GET /limited", func(w http.ResponseWriter, r *http.Request) error { return web.JSON(w, "ok") },
		web.Limit(newLimiter(t, 1), ratelimit.ClientIP))
	srv := httptest.NewServer(app.Web)
	defer srv.Close()

	// Send two requests from the frontend; the second is refused.
	c := &http.Client{Timeout: 5 * time.Second}
	var resp *http.Response
	for range 2 {
		req, err := http.NewRequest("GET", srv.URL+"/limited", nil)
		if err != nil {
			t.Fatal(err)
		}

		req.Header.Set("Origin", frontend)
		if resp, err = c.Do(req); err != nil {
			t.Fatal(err)
		}

		io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
	}

	// The 429 names the origin and exposes Retry-After to its page.
	h := resp.Header
	if resp.StatusCode != 429 || h.Get("Retry-After") != "3600" || h.Get("Access-Control-Allow-Origin") != frontend ||
		!strings.Contains(h.Get("Access-Control-Expose-Headers"), "Retry-After") {
		t.Fatalf("429 from the frontend: %d headers %v", resp.StatusCode, h)
	}
}

// ---------------------------------------------------------------------
// Storage
// ---------------------------------------------------------------------

// storageConfig stands for an app's storage settings and key.
type storageConfig struct {
	AppKey         config.Secret
	StorageDriver  string
	StorageDir     string
	StorageMaxSize int64
}

// TestNewKeys checks that New keeps the keyring it builds from AppKey, so a
// value sealed under AppKey opens and one sealed under a replaced key does
// not, and that Keys is nil without a key.
func TestNewKeys(t *testing.T) {
	// Seal a value under the app's key and one under a replaced key.
	key := crypt.NewKey()
	sealed := map[string]string{}
	for name, k := range map[string]string{"current": key, "replaced": crypt.NewKey()} {
		keys, err := crypt.New(crypt.Config{Key: config.NewSecret(k)})
		if err != nil {
			t.Fatal(err)
		}

		if sealed[name], err = keys.Encrypt("test", []byte("hi")); err != nil {
			t.Fatal(err)
		}
	}

	// The app's keyring opens the first and refuses the second. An
	// AppOldKeys field is the app's own: New does not read it.
	app, err := newApp(struct {
		AppKey     config.Secret
		AppOldKeys []config.Secret
	}{config.NewSecret(key), []config.Secret{config.NewSecret("short")}})
	if err != nil {
		t.Fatal(err)
	}

	if got, err := app.Keys.Decrypt("test", sealed["current"]); err != nil || string(got) != "hi" {
		t.Errorf("Keys.Decrypt = %q, %v", got, err)
	}

	if _, err := app.Keys.Decrypt("test", sealed["replaced"]); !errors.Is(err, crypt.ErrDecrypt) {
		t.Errorf("Keys.Decrypt of the replaced key's value = %v, want ErrDecrypt", err)
	}

	// Sessions are sealed with the keyring, so an app without a key is
	// refused on AppKey, naming the key it is loaded from.
	for _, tt := range []struct {
		cfg  any
		want string
	}{
		{driverConfig{CacheDriver: "memory", StorageDriver: "memory", SessionDriver: "cookie"}, "config: field AppKey: required key not set: set APP_KEY; sessions are sealed with it"},
		{struct {
			CacheDriver, StorageDriver, SessionDriver string
			AppKey                                    config.Secret `env:"SECRET"`
		}{"memory", "memory", "cookie", config.Secret{}}, "config: field AppKey: required key not set: set SECRET; sessions are sealed with it"},
	} {
		_, err := New(t.Context(), tt.cfg)
		if !errors.Is(err, config.ErrRequired) || err.Error() != tt.want {
			t.Errorf("New without AppKey = %v\nwant %s", err, tt.want)
		}
	}
}

// TestNewSessions checks that New builds Sessions on the driver
// SessionDriver names, from the Session fields, and names the app field of
// a bad setting.
func TestNewSessions(t *testing.T) {
	// The file driver keeps a session the middleware saves.
	dir := t.TempDir()
	app, err := newApp(struct {
		SessionDriver string
		SessionDir    string
		SessionIdle   time.Duration
	}{"file", dir, time.Minute})
	if err != nil {
		t.Fatal(err)
	}

	h := app.Sessions.Middleware(func(w http.ResponseWriter, r *http.Request) error {
		session.From(r).Put("k", "v")
		return nil
	})
	w := httptest.NewRecorder()
	if err := h(w, httptest.NewRequest("GET", "https://shop.example/", nil)); err != nil || !strings.HasPrefix(w.Header().Get("Set-Cookie"), "__Host-session=") {
		t.Errorf("Middleware = %v, Set-Cookie %q", err, w.Header().Get("Set-Cookie"))
	}

	if entries, err := os.ReadDir(dir); err != nil || len(entries) == 0 {
		t.Errorf("SessionDir holds %d files, %v", len(entries), err)
	}

	if err := app.Close(); err != nil {
		t.Errorf("Close = %v", err)
	}

	// A bad setting names its app field.
	_, err = newApp(struct{ SessionIdle time.Duration }{})
	if want := "config: field SessionIdle: invalid value: session: Idle=0s must be above zero"; err == nil || err.Error() != want {
		t.Errorf("New = %v\nwant %s", err, want)
	}
}

// TestNewFiles checks that New fills Files from the Storage fields and seals
// links with Key.
func TestNewFiles(t *testing.T) {
	ctx := t.Context()
	key := crypt.NewKey()

	// A memory store with a key makes links.
	app, err := newApp(storageConfig{AppKey: config.NewSecret(key), StorageDriver: "memory", StorageDir: "x", StorageMaxSize: 1})
	if err != nil {
		t.Fatal(err)
	}

	if _, err := app.Files.Put(ctx, "a", strings.NewReader("hi")); err != nil {
		t.Fatal(err)
	}

	if u, err := app.Files.URL(ctx, "a", time.Minute); err != nil || !strings.HasPrefix(u, "/files?t=") {
		t.Errorf("URL = %q, %v", u, err)
	}

	// A field named Key is the app's own, of any type.
	if _, err := newApp(struct{ Key string }{"sk_live_x"}); err != nil {
		t.Errorf("New with the app's own Key field = %v", err)
	}

	// With no fields, New fills Files and writes nothing to disk.
	app, err = newApp(struct{}{})
	if err != nil || app.Files == nil {
		t.Fatalf("New = %v, %v", app, err)
	}

	if _, err := os.Stat("storage/files"); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("New made storage/files: %v", err)
	}

	// Bad values stop boot, each reported; newApp adds SessionDriver, and
	// sessions need the key storageConfig leaves empty.
	noKey := "config: field AppKey: required key not set: set APP_KEY; sessions are sealed with it"
	for _, tt := range []struct {
		cfg  any
		want string
	}{
		{storageConfig{AppKey: config.NewSecret("short"), StorageDriver: "memory", StorageMaxSize: 1}, "config: field AppKey: invalid value: crypt: Key=[secret] is not base64"},
		{storageConfig{StorageDriver: "ftp", StorageMaxSize: 1}, "config: field StorageDriver: invalid value: storage: no driver ftp: " + testkit.NoDriver("storage") + "\n" + noKey},
		{storageConfig{StorageDriver: "memory"}, "config: field StorageMaxSize: invalid value: storage: MaxSize=0 must be above zero\n" + noKey},
		{struct{ StorageLinkPath string }{"files"}, `config: field StorageLinkPath: invalid value: storage: LinkPath="files" is not a path such as /files`},
		{struct{ AppKey string }{}, "config: field AppKey: bad declaration: type string, want config.Secret"},
		{struct{ StorageTypes string }{}, "config: field StorageTypes: bad declaration: type string, want []string"},
	} {
		if _, err := newApp(tt.cfg); err == nil || err.Error() != tt.want {
			t.Errorf("New(%+v) = %v\nwant %s", tt.cfg, err, tt.want)
		}
	}
}

// ---------------------------------------------------------------------
// Close
// ---------------------------------------------------------------------

// errFilesClosed is the error the closing store's Close returns.
var errFilesClosed = errors.New("files closed")

// closingStore is a storage driver whose Close fails, so App.Close shows it
// was called.
type closingStore struct{ closed bool }

// Put keeps nothing.
func (s *closingStore) Put(context.Context, string, io.Reader, storage.Info) error { return nil }

// Open finds nothing.
func (s *closingStore) Open(context.Context, string) (io.ReadSeekCloser, storage.Info, error) {
	return nil, storage.Info{}, storage.ErrNotFound
}

// Delete removes nothing.
func (s *closingStore) Delete(context.Context, string) error { return nil }

// URL has no links.
func (s *closingStore) URL(context.Context, string, time.Duration) (string, error) {
	return "", storage.ErrNoLinks
}

// Close marks the store closed and fails.
func (s *closingStore) Close() error {
	s.closed = true

	return errFilesClosed
}

// store is the closing store the test driver opened last.
var store *closingStore

// storeDriver is a storage driver for the tests.
type storeDriver struct {
	// name is its name.
	name string
	// open opens its store.
	open func(storage.Config) (storage.Store, error)
}

// Name returns d's name.
func (d storeDriver) Name() string { return d.name }

// Open opens d's store.
func (d storeDriver) Open(_ context.Context, cfg storage.Config) (storage.Store, error) {
	return d.open(cfg)
}

// closingDriver opens a store that fails to close, and keeps it in store.
var closingDriver = storeDriver{"test-closing", func(storage.Config) (storage.Store, error) {
	store = &closingStore{}

	return store, nil
}}

// init registers the test storage drivers.
func init() {
	storage.Register(closingDriver)
	storage.Register(brokenDriver)
}

// brokenDriver fails to open.
var brokenDriver = storeDriver{"test-broken", func(storage.Config) (storage.Store, error) { return nil, errors.New("no disk") }}

// TestAppClose checks that Close closes the services and returns their
// errors.
func TestAppClose(t *testing.T) {
	app, err := newApp(struct{ StorageDriver string }{"test-closing"})
	if err != nil {
		t.Fatal(err)
	}

	if err := app.Close(); !errors.Is(err, errFilesClosed) || !store.closed {
		t.Errorf("Close = %v, closed %v; want the store's error", err, store.closed)
	}

	// A zero App has nothing to close.
	if err := new(App).Close(); err != nil {
		t.Errorf("zero App Close = %v", err)
	}
}

// TestAppOnClose checks that Close runs the OnClose funcs last added first,
// before the core services and with the logger still open, keeps going
// after an error and joins every error.
func TestAppOnClose(t *testing.T) {
	file := t.TempDir() + "/app.log"
	app, err := newApp(struct {
		LogStack      []string
		LogFile       string
		StorageDriver string
	}{[]string{"file"}, file, "test-closing"})
	if err != nil {
		t.Fatal(err)
	}

	// Three funcs: each notes whether the store was open, and logs.
	var calls []string
	first := errors.New("pool: close: broken pipe")
	third := errors.New("sessions: close: timeout")
	add := func(name string, err error) {
		app.OnClose(func() error {
			calls = append(calls, fmt.Sprintf("%s open=%v", name, !store.closed))
			app.Log.Info(t.Context(), "closing "+name)

			return err
		})
	}

	add("first", first)
	add("second", nil)
	add("third", third)

	// Close runs them last added first, then the services, and joins it all.
	err = app.Close()
	if want := []string{"third open=true", "second open=true", "first open=true"}; !slices.Equal(calls, want) {
		t.Errorf("calls %q, want %q", calls, want)
	}

	if err == nil || err.Error() != "sessions: close: timeout\npool: close: broken pipe\n"+errFilesClosed.Error() {
		t.Errorf("Close = %v; want the funcs' errors, then the store's", err)
	}

	// The logger closed last: every func's line reached the file.
	logs, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}

	for _, name := range []string{"first", "second", "third"} {
		if !strings.Contains(string(logs), "closing "+name) {
			t.Errorf("log lacks %q:\n%s", "closing "+name, logs)
		}
	}
}

// TestAppCloseTwice checks that a second Close does nothing and returns nil,
// and that OnClose after Close runs its func at once.
func TestAppCloseTwice(t *testing.T) {
	app, err := newApp(struct{ StorageDriver string }{"test-closing"})
	if err != nil {
		t.Fatal(err)
	}

	runs := 0
	app.OnClose(func() error { runs++; return errors.New("pool: closed") })
	if err := app.Close(); err == nil || runs != 1 {
		t.Fatalf("Close = %v, runs %d; want an error, 1", err, runs)
	}

	// A second Close runs nothing and fails nothing.
	if err := app.Close(); err != nil || runs != 1 {
		t.Errorf("second Close = %v, runs %d; want nil, 1", err, runs)
	}

	// A func added after Close runs at once; its error has no caller.
	late := false
	app.OnClose(func() error { late = true; return errors.New("late: closed") })
	if !late {
		t.Error("OnClose after Close did not run its func")
	}

	if err := app.Close(); err != nil {
		t.Errorf("Close after a late OnClose = %v, want nil", err)
	}
}

// panicOnClose panics as an OnClose func; its name shows in the stack.
func panicOnClose() error { panic("pool: close: nil conn") }

// TestAppClosePanic checks that a panicking OnClose func stops nothing:
// every other func and every core service closes, then the panic goes up
// with the stack of the func that panicked.
func TestAppClosePanic(t *testing.T) {
	file := t.TempDir() + "/app.log"
	app, err := newApp(struct {
		LogStack      []string
		LogFile       string
		StorageDriver string
	}{[]string{"file"}, file, "test-closing"})
	if err != nil {
		t.Fatal(err)
	}

	// The first func added runs last, after the one that panics.
	var calls []string
	app.OnClose(func() error { calls = append(calls, "first"); return nil })
	app.OnClose(panicOnClose)
	app.OnClose(func() error { calls = append(calls, "third"); return nil })

	// Close panics with the func's value and stack, after closing it all.
	var got any
	var stack string
	func() {
		defer func() {
			got = recover()
			stack = string(debug.Stack())
		}()
		app.Close()
	}()

	if got != "pool: close: nil conn" || !strings.Contains(stack, "panicOnClose") {
		t.Errorf("recovered %v, stack has panicOnClose %v; want the func's panic", got, strings.Contains(stack, "panicOnClose"))
	}

	if want := []string{"third", "first"}; !slices.Equal(calls, want) {
		t.Errorf("calls %q, want %q", calls, want)
	}

	// The store and the logger closed: a line after Close misses the file.
	if !store.closed {
		t.Error("store open after the panic")
	}

	app.Log.Info(t.Context(), "after close")
	logs, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}

	if strings.Contains(string(logs), "after close") {
		t.Error("logger open after the panic")
	}

	// The app counts as closed.
	if err := app.Close(); err != nil {
		t.Errorf("Close after the panic = %v, want nil", err)
	}

	select {
	case <-app.Done():
	default:
		t.Error("Done not closed after the panic")
	}
}

// TestAppOnCloseNil checks that OnClose refuses a nil func at the call.
func TestAppOnCloseNil(t *testing.T) {
	defer func() {
		if got := recover(); got != "velocity: OnClose with a nil func" {
			t.Errorf("recovered %v", got)
		}
	}()

	new(App).OnClose(nil)
	t.Error("OnClose(nil) did not panic")
}

// TestAppOnServeNil checks that OnServe refuses a nil func when it is added,
// not when Serve runs it.
func TestAppOnServeNil(t *testing.T) {
	defer func() {
		if got := recover(); got != "velocity: OnServe with a nil func" {
			t.Errorf("OnServe(nil) panicked with %v", got)
		}
	}()
	new(App).OnServe(nil)
	t.Error("OnServe(nil) did not panic")
}

// TestAppCloseDone checks that a second Close made while the first runs
// returns nil at once, and that Done is closed only when the first ends.
func TestAppCloseDone(t *testing.T) {
	app := new(App)
	done := app.Done()
	started := make(chan struct{})
	release := make(chan struct{})
	app.OnClose(func() error {
		close(started)
		<-release

		return nil
	})

	// The first Close blocks in the func.
	first := make(chan error, 1)
	go func() { first <- app.Close() }()
	<-started

	// The second returns nil at once; Done stays open.
	if err := app.Close(); err != nil {
		t.Errorf("second Close = %v, want nil", err)
	}

	select {
	case <-done:
		t.Fatal("Done closed before the first Close finished")
	case <-time.After(100 * time.Millisecond):
	}

	// The first finishes, then Done is closed; Done is the same channel.
	close(release)
	if err := <-first; err != nil {
		t.Fatal(err)
	}

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Done not closed after Close")
	}

	if app.Done() != done {
		t.Error("Done returned another channel")
	}
}

// TestAppCloseInside checks that an OnClose func can call Close: it returns
// nil at once, and everything still closes.
func TestAppCloseInside(t *testing.T) {
	app, err := newApp(struct{ StorageDriver string }{"test-closing"})
	if err != nil {
		t.Fatal(err)
	}

	var calls []string
	app.OnClose(func() error { calls = append(calls, "first"); return nil })
	app.OnClose(func() error {
		calls = append(calls, fmt.Sprintf("inner Close=%v", app.Close()))
		return nil
	})

	if err := app.Close(); !errors.Is(err, errFilesClosed) {
		t.Errorf("Close = %v, want the store's error", err)
	}

	if want := []string{"inner Close=<nil>", "first"}; !slices.Equal(calls, want) || !store.closed {
		t.Errorf("calls %q, store closed %v; want %q, true", calls, store.closed, want)
	}

	select {
	case <-app.Done():
	default:
		t.Error("Done not closed after Close")
	}
}

// TestAppOnCloseConcurrent checks that OnClose is safe to call from many
// goroutines, and that Close runs every func added.
func TestAppOnCloseConcurrent(t *testing.T) {
	app := new(App)
	var runs atomic.Int64
	var wg sync.WaitGroup
	for range 50 {
		wg.Go(func() { app.OnClose(func() error { runs.Add(1); return nil }) })
	}

	wg.Wait()

	// Close races more OnClose calls: each func runs once, in Close or at
	// once.
	for range 50 {
		wg.Go(func() { app.OnClose(func() error { runs.Add(1); return nil }) })
	}

	if err := app.Close(); err != nil {
		t.Fatal(err)
	}

	wg.Wait()
	if n := runs.Load(); n != 100 {
		t.Errorf("funcs ran %d times, want 100", n)
	}
}

// TestNewStorageFails checks that a driver error that is not a setting error
// stops boot as it is, after closing what started.
func TestNewStorageFails(t *testing.T) {
	_, err := newApp(struct{ StorageDriver string }{"test-broken"})
	if err == nil || err.Error() != "storage: driver test-broken: no disk" {
		t.Fatalf("New = %v", err)
	}

	if _, ok := errors.AsType[*config.Error](err); ok {
		t.Errorf("New = %v, a config.Error", err)
	}
}

// TestZeroAppClose checks that Close on an App New did not make does not
// fail.
func TestZeroAppClose(t *testing.T) {
	if err := (&App{}).Close(); err != nil {
		t.Errorf("Close = %v", err)
	}
}

// TestNewMadeKey checks that New builds the sessions on the AppKey
// config.Load writes in a source checkout whose .env lacks it.
func TestNewMadeKey(t *testing.T) {
	// Work in a checkout whose .env names the drivers but no key.
	t.Chdir(t.TempDir())
	files := map[string]string{"go.mod": "module shop\n", ".env": "VEL_TEST_CACHE=memory\nVEL_TEST_STORAGE=memory\nVEL_TEST_SESSION=cookie\n"}
	for name, text := range files {
		if err := os.WriteFile(name, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	for _, key := range []string{"VEL_TEST_CACHE", "VEL_TEST_STORAGE", "VEL_TEST_SESSION", "VEL_TEST_APP_KEY"} {
		t.Setenv(key, "")
		if err := os.Unsetenv(key); err != nil {
			t.Fatal(err)
		}
	}

	// Load writes the key; New seals the sessions with it.
	cfg, err := config.Load[struct {
		CacheDriver   string        `env:"VEL_TEST_CACHE"`
		StorageDriver string        `env:"VEL_TEST_STORAGE"`
		SessionDriver string        `env:"VEL_TEST_SESSION"`
		AppKey        config.Secret `env:"VEL_TEST_APP_KEY"`
	}]()
	if err != nil {
		t.Fatal(err)
	}

	app, err := New(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer app.Close()

	if app.Sessions == nil || app.Keys == nil {
		t.Errorf("Sessions %v, Keys %v; want both", app.Sessions, app.Keys)
	}
}

// TestAppOnServeAdds checks that a setup added by a setup runs once, after
// the ones added before it, and that its error stops Serve before it listens
// and closes what the setups opened, the last opened first.
func TestAppOnServeAdds(t *testing.T) {
	addr := freeAddr(t)
	app, err := newApp(struct{ WebAddr string }{addr})
	if err != nil {
		t.Fatal(err)
	}

	// The first setup adds a third, which adds a fourth that fails.
	var ran []string
	bad := errors.New("no workers")
	step := func(name string, more func(), err error) func(context.Context) error {
		return func(context.Context) error {
			ran = append(ran, name)
			app.OnClose(func() error { ran = append(ran, "close "+name); return nil })
			if more != nil {
				more()
			}

			return err
		}
	}
	app.OnServe(step("first", func() { app.OnServe(step("third", func() { app.OnServe(step("fourth", nil, bad)) }, nil)) }, nil))
	app.OnServe(step("second", nil, nil))

	if err := app.Listen(t.Context()); !errors.Is(err, bad) {
		t.Errorf("Listen = %v, want %v", err, bad)
	}

	if got, want := strings.Join(ran, ", "), "first, second, third, fourth, close fourth, close third, close second, close first"; got != want {
		t.Errorf("ran %q, want %q", got, want)
	}

	// The port stayed free.
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		t.Fatalf("port taken after a setup error: %v", err)
	}
	ln.Close()
}

// TestAppTables checks that a table check waits for Serve, which runs them
// all before any setup and joins their errors, and runs at once with a nil
// app, in a setup and in a command.
func TestAppTables(t *testing.T) {
	fakeOut(t)
	one, two := errors.New("table one"), errors.New("table two")
	fail := func(err error) func(context.Context) error { return func(context.Context) error { return err } }

	// A nil app has no start to wait for.
	if err := tablefile.AtStart(t.Context(), (*App)(nil), fail(one)); !errors.Is(err, one) {
		t.Errorf("nil app = %v", err)
	}

	// Both wait, then Serve names both and runs no setup.
	app := &App{}
	setup := false
	app.OnServe(func(context.Context) error { setup = true; return nil })
	if err := errors.Join(tablefile.AtStart(t.Context(), app, fail(one)), tablefile.AtStart(t.Context(), app, fail(two))); err != nil {
		t.Errorf("before the start = %v", err)
	}

	if err := app.Serve(t.Context()); !errors.Is(err, one) || !errors.Is(err, two) || setup {
		t.Errorf("Serve = %v, setup ran %v", err, setup)
	}

	// In a setup it runs at once.
	app = &App{}
	app.OnServe(func(ctx context.Context) error { return tablefile.AtStart(ctx, app, fail(two)) })
	if err := app.Serve(t.Context()); !errors.Is(err, two) {
		t.Errorf("in a setup = %v", err)
	}

	// So it does in a command.
	app = &App{}
	if err, _, _ := run(t, app, []string{"open"}, Command{Name: "open", Help: "Open.", Run: func(ctx context.Context, app *App, _ Input) error {
		return tablefile.AtStart(ctx, app, fail(one))
	}}); !errors.Is(err, one) {
		t.Errorf("in a command = %v", err)
	}
}

// TestCommandMissingTable checks that a command that fails for a missing
// table or column gets the kept checks' message before its own error, another failure
// does not, and neither does a db command.
func TestCommandMissingTable(t *testing.T) {
	fakeOut(t)
	hint := errors.New("run ./app db migrate")
	for _, tc := range []struct {
		group string
		err   error
		want  string
	}{
		{"", errors.New(`relation "?" does not exist (SQLSTATE 42P01)`), "run ./app db migrate\nrelation \"?\" does not exist (SQLSTATE 42P01)"},
		{"keys", errors.New("no such table: api_keys"), "run ./app db migrate\nno such table: api_keys"},
		{"", errors.New(`column "?" does not exist (SQLSTATE 42703)`), "run ./app db migrate\ncolumn \"?\" does not exist (SQLSTATE 42703)"},
		{"", errors.New("no such column: actor"), "run ./app db migrate\nno such column: actor"},
		{"", errors.New("table api_keys has no column named actor"), "run ./app db migrate\ntable api_keys has no column named actor"},
		{"db", errors.New("no such table: users"), "no such table: users"},
		{"", errors.New("boom"), "boom"},
	} {
		app := &App{}
		_ = tablefile.AtStart(t.Context(), app, func(context.Context) error { return hint })
		args := []string{"go"}
		if tc.group != "" {
			args = []string{tc.group, "go"}
		}

		err, _, _ := run(t, app, args, Command{Group: tc.group, Name: "go", Help: "Go.", Run: func(context.Context, *App, Input) error { return tc.err }})
		if err == nil || err.Error() != tc.want {
			t.Errorf("%s %v = %v, want %q", tc.group, tc.err, err, tc.want)
		}
	}
}
