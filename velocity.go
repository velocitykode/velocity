// Package velocity boots a Velocity application: [New] starts the core
// services from the app's config struct, [App.Commands] adds the app's
// commands, and [App.Run] runs the one the arguments name or, with none,
// serves.
//
// [App.Schedule] lists the commands the platform runs on a timer, each as a
// process of its own, such as ./app digest send. The app runs no timer:
// ./app schedule writes the list as JSON for the platform to read, and Run
// refuses an entry it cannot list before it serves or runs a command.
//
// The framework finds settings by field name. A field named after a setting
// of a core service, its prefix plus the setting's name, gives that setting
// its value, such as LogLevel for Level of [log.Config], WebAddr for Addr of
// [web.Config] or SessionIdle for Idle of [session.Config]. The prefixes are
// Log, Web, Cache, Storage, Session, RateLimit, HTTPClient, Trace, DB and
// App, the last for Key of [crypt.Config]. A setting without a field keeps its
// default, and a field is declared in the struct itself, not promoted from
// an embedded one. HTTPClientAllow and WebProxies are each a []string of
// ranges such as 10.20.0.0/16, and TraceHeaders a [config.Secret] of key=value pairs split
// by commas. Name, when declared, names the service in each trace, and
// [App.Trace] sends the traces to the app's own exporter in place of
// TraceEndpoint. Traces that could not be sent by Close are a warning line,
// not an error. A field's env tag only names its key: an error about the
// field names the key to set, and key generate writes AppKey's key, or
// APP_KEY when it has no tag.
//
// DBURL names the app's database: New builds App.DB from the DB fields,
// such as DBMaxOpenConns for MaxOpenConns of [db.Config]. It connects on its
// first query. The built-ins db migrate and db status run the migration
// files in DBMigrations, database/migrations by default, read from disk;
// [SeedCommand] adds db seed. Packages queue, mail, auth/apikey, sse,
// websocket, ai, oauth and mcp read their settings from the same struct,
// by the same rules, when the app opens them: the prefixes are Queue, Mail,
// APIKey, SSE, WS, AI, OAuth, MCP and MCPClient. Each Open, and mcp's
// Connect, takes the app, not a config, so main names no package's
// settings.
//
// The core links no driver. A driver registers when the app imports its
// package, and CacheDriver, StorageDriver, SessionDriver and RateLimitDriver
// pick one by name. New builds Cache, Files, Sessions and RateLimits only
// when the app declares the field, and then it must be set. A setting of one
// of the four, such as StorageDir, needs the driver field beside it.
// The app keeps the blank imports in drivers.go:
//
//	import (
//		_ "go.vel.build/velocity/cache/memory"
//		_ "go.vel.build/velocity/session/cookie"
//		_ "go.vel.build/velocity/storage/local"
//	)
//
// AppKey, a [config.Secret] from crypt.NewKey, seals file links and
// sessions: New builds App.Keys from it, and an app that declares
// SessionDriver must set it. A new AppKey replaces the old one: sessions and
// values sealed with the old key stop opening. In a source checkout with a
// .env, config.Load writes one when it is missing, as its package doc says,
// and ./app key generate writes a new one.
package velocity

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"

	"go.vel.build/velocity/cache"
	"go.vel.build/velocity/config"
	"go.vel.build/velocity/crypt"
	"go.vel.build/velocity/db"
	"go.vel.build/velocity/httpclient"
	"go.vel.build/velocity/internal/appconfig"
	"go.vel.build/velocity/internal/dbhook"
	"go.vel.build/velocity/internal/probe"
	"go.vel.build/velocity/internal/tablefile"
	"go.vel.build/velocity/log"
	"go.vel.build/velocity/ratelimit"
	"go.vel.build/velocity/session"
	"go.vel.build/velocity/storage"
	"go.vel.build/velocity/trace"
	"go.vel.build/velocity/web"
)

// init lets package queue start its roots on an app's tracer, the packages
// that read config by prefix read the app's, and the packages with a table
// check it when the app serves.
func init() {
	probe.AppSource = func(app any) *probe.Source { return probe.SourceOf(app.(*App).tracer) }
	appconfig.Read = readConfig
	appconfig.Err = configErr
	tablefile.AtStart = atStart
	tablefile.CheckAll = func(ctx context.Context, app any) error { return app.(*App).checkTables(ctx) }
}

// atStart keeps check for app's start, or runs it now when app is nil or
// has started.
func atStart(ctx context.Context, app any, check func(context.Context) error) error {
	a, _ := app.(*App)
	if a == nil {
		return check(ctx)
	}

	// Keep it until the app starts.
	a.mu.Lock()
	started := a.started
	if !started {
		a.tables = append(a.tables, check)
	}
	a.mu.Unlock()

	if started {
		return check(ctx)
	}

	return nil
}

// readConfig sets the fields of dst from the app's config fields named
// prefix plus each field's name. A nil or zero app reads nothing.
func readConfig(app any, prefix string, dst any) error {
	a, _ := app.(*App)
	if a == nil || !a.cfg.IsValid() {
		return nil
	}

	return errors.Join(override(a.cfg, prefix, dst)...)
}

// configErr names the app field and key of each setting error in err. A
// nil or zero app leaves err as it is.
func configErr(app any, err error) error {
	a, _ := app.(*App)
	if err == nil || a == nil || !a.cfg.IsValid() {
		return err
	}

	return appError(a.cfg, err)
}

// Version is the framework's release version.
const Version = "v0.96.2"

// App is the running core services.
type App struct {
	// Log writes the app's log lines to the destinations LogStack lists.
	Log *log.Logger
	// Web routes the requests Serve answers.
	Web *web.Router
	// Cache keeps values for a while. Its key prefix is CachePrefix, else
	// the app's Name when it can be one, else cache. It is nil unless the
	// app declares CacheDriver; its calls then fail with cache.ErrNoDriver.
	Cache *cache.Cache
	// HTTPClient sends requests to other services, logs each call to Log and
	// passes the request id on as X-Request-Id. An HTTPClientLog, a
	// *log.Logger, or HTTPClientRequestID field, nil included, takes the
	// place of either.
	HTTPClient *httpclient.Client
	// Files keeps the app's files. It is nil unless the app declares
	// StorageDriver; its calls then fail with storage.ErrNoDriver.
	Files *storage.Files
	// Keys is the keyring of AppKey. It is nil when AppKey is empty.
	Keys *crypt.Keyring
	// Sessions loads and saves each request's session, sealed with Keys,
	// once the app adds its Middleware. It is nil unless the app declares
	// SessionDriver.
	Sessions *session.Manager
	// RateLimits keeps the counts of the app's limiters. It is nil unless
	// the app declares RateLimitDriver.
	RateLimits ratelimit.Store
	// DB is the database DBURL names, with the settings of the DB fields.
	// It connects on first use, so New touches no database. It is nil when
	// DBURL is empty or not declared.
	DB *db.DB
	// cfg is the app's config struct, which the packages that read config
	// by prefix read; zero in a zero App.
	cfg reflect.Value
	// web is the server's settings.
	web web.Config
	// tracer sends the traces, or is nil when tracing is off.
	tracer *trace.Tracer
	// trace is the tracer's settings, which Trace starts a tracer with.
	trace trace.Config
	// migrations is the folder db migrate and db status read, from
	// DBMigrations.
	migrations string
	// keyEnv is the key AppKey is loaded from, which key generate writes;
	// empty means APP_KEY.
	keyEnv string
	// closers are the services Close closes, in start order.
	closers []io.Closer
	// commands are the app's commands, in the order added.
	commands []Command
	// schedule are the entries the platform runs on a timer, in the order
	// added, and planned the same once Run has checked them.
	schedule []Entry
	planned  []planned
	// name is the app's Name field, or "" without one.
	name string
	// args are the program's arguments; nil means os.Args.
	args []string
	// onServe is the setup Serve runs before it listens, in the order added.
	onServe []func(context.Context) error
	// tables are the checks of the tables the opened packages own, which
	// Serve runs first; started is set once the app serves or runs a
	// command, and a check runs at once from then on.
	tables  []func(context.Context) error
	started bool
	// mu guards tables, started, onClose, closing and done.
	mu sync.Mutex
	// onClose are the funcs Close runs before the core services, in the
	// order added.
	onClose []func() error
	// closing reports whether Close has started.
	closing bool
	// done is closed when the first Close ends; made on first use.
	done chan struct{}
}

// New starts the core services from cfg, the app's config struct, on the
// drivers its CacheDriver, StorageDriver, SessionDriver and RateLimitDriver
// name. ctx bounds the work a driver does to open. It reports every field
// it refuses at once, before any service starts. With good fields, it
// reports every setting the services refuse at once, and then closes what
// it started.
func New(ctx context.Context, cfg any) (*App, error) {
	// The config must be a struct.
	v := reflect.ValueOf(cfg)
	if v.Kind() != reflect.Struct {
		return nil, &config.Error{Err: fmt.Errorf("%w: %T is not a struct", config.ErrDeclaration, cfg)}
	}

	// Read every setting the app has a field for, and refuse the config if
	// a field is bad, before any service starts.
	st, err := read(v)
	if err != nil {
		return nil, err
	}

	// Build every service, checking each one's settings, and report every
	// problem at once. A package checks its settings before it touches
	// anything, so a bad setting opens nothing.
	a := &App{cfg: v, migrations: st.db.Migrations, web: st.web, trace: st.trace, keyEnv: envKey(v, "AppKey", "APP_KEY"), name: appName(v)}
	var errs []error
	opened := func(c io.Closer) { a.closers = append(a.closers, c) }

	// Start the logger first and close it last, after every service that
	// logs; it opens the log file when LogStack lists it. Without one, a
	// logger that writes nowhere lets the web and client settings be
	// checked; the app is refused anyway.
	logger, err := log.New(st.log)
	if err != nil {
		errs = append(errs, appError(v, err))
		logger, _ = log.NewWriter(log.DefaultConfig(), io.Discard)
	} else {
		a.Log = logger
		opened(logger)
	}

	// Open the cache when the app declares one; it connects on first use.
	if declares(v, "CacheDriver") {
		if a.Cache, err = openCache(ctx, v, st.cache); err != nil {
			errs = append(errs, err)
		} else {
			opened(a.Cache)
		}
	}

	// Build the HTTP client. It logs each call to the logger and passes the
	// request id on, unless the app has its own HTTPClientLog, nil included.
	if !declares(v, prefixes["httpclient"]+"Log") {
		st.hooks.Log = logger
	}

	if a.HTTPClient, err = httpclient.New(st.client, st.hooks.Log, st.hooks.RequestID); err != nil {
		errs = append(errs, appError(v, err))
	} else {
		opened(a.HTTPClient)
	}

	// Build the router, which checks the web settings and trusts the app's
	// origins.
	if a.Web, err = web.New(st.web, logger); err != nil {
		errs = append(errs, appError(v, err))
	}

	// Start the tracer when the app sets an endpoint, and trace each
	// request with it; it sends what waits when the app closes.
	if a.tracer, err = trace.New(st.trace, nil); err != nil {
		errs = append(errs, appError(v, err))
	} else if a.tracer != nil && a.Web != nil {
		a.Web.Trace(a.tracer)
	}

	// Say once that a tracer with no rate sends every trace.
	if a.tracer != nil && st.trace.Rate == 0 {
		logger.Warn(ctx, "trace: TraceRate is 0, so every trace is sent with no cap")
	}

	// Build the database when DBURL names one. It connects on first use.
	if st.db.URL != (config.Secret{}) {
		if a.DB, err = dbhook.New.(func(db.Config) (*db.DB, error))(st.db); err != nil {
			errs = append(errs, noDriver(v, err, "DBURL", "[secret]", db.ErrNoDriver))
		}
	}

	// Build the keyring when the app has a key; it seals file links.
	var links storage.Signer
	if st.key.Key != (config.Secret{}) {
		if a.Keys, err = crypt.New(st.key); err != nil {
			errs = append(errs, appError(v, err))
		} else {
			links = a.Keys
		}
	}

	// Start the file storage when the app declares one. It touches no disk
	// until first used.
	if declares(v, "StorageDriver") {
		if a.Files, err = storage.New(ctx, st.storage, links); err != nil {
			errs = append(errs, noDriver(v, err, "StorageDriver", st.storage.Driver, storage.ErrNoDriver))
		} else {
			opened(a.Files)
		}
	}

	// Open the rate limit store when the app declares one.
	if declares(v, "RateLimitDriver") {
		if a.RateLimits, err = ratelimit.OpenStore(ctx, st.rate); err != nil {
			errs = append(errs, noDriver(v, err, "RateLimitDriver", st.rate.Driver, ratelimit.ErrNoDriver))
		} else if c, ok := a.RateLimits.(io.Closer); ok {
			opened(c)
		}
	}

	// Start the sessions when the app declares them. They are sealed with
	// the keyring, so the app must have a key; a bad key is reported above.
	if declares(v, "SessionDriver") {
		switch {
		case st.key.Key == config.Secret{}:
			errs = append(errs, &config.Error{Err: fmt.Errorf("%w: set %s; sessions are sealed with it", config.ErrRequired, a.keyEnv), Field: "AppKey"})
		case a.Keys != nil:
			if a.Sessions, err = session.New(st.session, a.Keys); err != nil {
				errs = append(errs, noDriver(v, err, "SessionDriver", st.session.Driver, session.ErrNoDriver))
			} else {
				opened(a.Sessions)
			}
		}
	}

	// Refuse the config if a service refused its settings, closing what
	// started.
	if err := errors.Join(errs...); err != nil {
		return nil, errors.Join(err, a.Close())
	}

	return a, nil
}

// settings are the settings of each core service, from the app's fields.
type settings struct {
	log     log.Config
	web     web.Config
	cache   cache.Config
	client  httpclient.Config
	hooks   hooks
	storage storage.Config
	session session.Config
	rate    ratelimit.StoreConfig
	db      db.Config
	key     crypt.Config
	trace   trace.Config
}

// hooks are the HTTP client's logger and request id func, which the app may
// set with HTTPClientLog and HTTPClientRequestID.
type hooks struct {
	Log       *log.Logger
	RequestID func(context.Context) string
}

// read returns the settings the app's fields give, starting from each
// service's defaults, and every field it refuses: a driver field that is
// empty or missing beside its settings, a promoted field, one of the wrong
// type or a bad HTTPClientAllow or WebProxies range.
func read(v reflect.Value) (settings, error) {
	// Every driver field the config declares is set; there is no default.
	errs := []error{checkDrivers(v)}

	// Set each setting the app has a field for, named its prefix plus the
	// setting. An unset cache prefix falls back later, and the client's
	// request id passes the request's on.
	st := settings{
		log:     log.DefaultConfig(),
		web:     web.DefaultConfig(),
		cache:   cache.DefaultConfig(),
		client:  httpclient.DefaultConfig(),
		hooks:   hooks{RequestID: web.RequestID},
		storage: storage.DefaultConfig(),
		session: session.DefaultConfig(),
		rate:    ratelimit.DefaultStoreConfig(),
		db:      db.DefaultConfig(),
		key:     crypt.DefaultConfig(),
		trace:   trace.DefaultConfig(),
	}
	st.cache.Prefix = ""
	errs = append(errs, override(v, prefixes["log"], &st.log)...)
	errs = append(errs, override(v, prefixes["web"], &st.web, "Proxies")...)
	errs = append(errs, override(v, prefixes["cache"], &st.cache)...)
	errs = append(errs, override(v, prefixes["storage"], &st.storage)...)
	errs = append(errs, override(v, prefixes["session"], &st.session)...)
	errs = append(errs, override(v, prefixes["ratelimit"], &st.rate)...)
	errs = append(errs, override(v, prefixes["crypt"], &st.key)...)
	errs = append(errs, override(v, prefixes["db"], &st.db)...)

	// HTTPClientAllow is text, as config.Load fills it: parse each range.
	var lists struct{ Allow []string }
	errs = append(errs, override(v, prefixes["httpclient"], &lists)...)
	errs = append(errs, override(v, prefixes["httpclient"], &st.client, "Allow")...)
	errs = append(errs, override(v, prefixes["httpclient"], &st.hooks)...)
	st.client.Allow, errs = rangeList(v, "httpclient", "Allow", lists.Allow, errs)

	// WebProxies is text too: parse each range.
	var proxies struct{ Proxies []string }
	errs = append(errs, override(v, prefixes["web"], &proxies)...)
	st.web.Proxies, errs = rangeList(v, "web", "Proxies", proxies.Proxies, errs)

	// TraceHeaders is text too, key=value pairs: parse it.
	var secrets struct{ Headers config.Secret }
	errs = append(errs, override(v, prefixes["trace"], &secrets)...)
	errs = append(errs, override(v, prefixes["trace"], &st.trace, "Headers", "Service")...)
	st.trace.Headers, errs = headerList(v, secrets.Headers, errs)
	st.trace.Service = appName(v)

	return st, errors.Join(errs...)
}

// Trace sends the traces to e, the app's own exporter, in place of
// TraceEndpoint, by the Send, Slow and Rate the Trace fields set. It turns
// tracing on without an endpoint, and Close sends what waits. A failed
// Export is not tried again: its traces count as not sent. Call it before
// Run; it panics when e is nil or the app is closed.
func (a *App) Trace(e trace.Exporter) {
	if e == nil {
		panic("velocity: Trace with a nil exporter")
	}

	// A closed app takes no tracer.
	a.mu.Lock()
	closed := a.closing
	a.mu.Unlock()
	if closed {
		panic("velocity: Trace on a closed app")
	}

	// Start the tracer on e. New checked the settings, so it cannot fail.
	t, _ := trace.New(a.trace, e)

	// Replace the endpoint's tracer, which has nothing to send before Run.
	if old := a.tracer; old != nil {
		_ = old.Close()
	}

	a.tracer = t
	a.Web.Trace(t)
}

// closeTracer closes the tracer, which sends what waits. Traces it could
// not send are a warning line, not an error, so a collector that is down
// does not fail the app's shutdown.
func (a *App) closeTracer() error {
	if e, ok := errors.AsType[*trace.ExportError](a.tracer.Close()); ok {
		a.Log.Warn(context.Background(), "trace: traces not sent", "count", e.Traces, "error", e.Err)
	}

	return nil
}

// OnServe adds f, such as reading the asset manifest, to the setup Serve
// runs once before it listens, in the order added; the first error stops
// Serve. A setup may add another, which runs after the rest. It panics when
// f is nil.
func (a *App) OnServe(f func(ctx context.Context) error) {
	if f == nil {
		panic("velocity: OnServe with a nil func")
	}

	a.onServe = append(a.onServe, f)
}

// Serve checks the tables of the packages the app opened, runs the setup
// OnServe added, then listens on the Web Addr and answers requests with Web
// until ctx is done, then shuts down. A missing table is an error that names
// the command to run. If ctx is done before Serve starts, it returns its
// cause and does not listen.
func (a *App) Serve(ctx context.Context) error {
	// Do not set up or listen for a context that is already done.
	if ctx.Err() != nil {
		return context.Cause(ctx)
	}

	// Check the tables before any setup, so no worker starts without its
	// table; an Open in the setup checks its own.
	a.start()
	if err := a.checkTables(ctx); err != nil {
		return err
	}

	// Run the setup, what it adds too, stopping at the first error.
	for i := 0; i < len(a.onServe); i++ {
		if err := a.onServe[i](ctx); err != nil {
			return err
		}
	}

	// Listen on the Web Addr.
	ln, err := net.Listen("tcp", a.web.Addr)
	if err != nil {
		return err
	}

	// Say where it listens: Addr may name port 0.
	a.Log.Info(ctx, "listening", "addr", ln.Addr().String())

	return web.Serve(ctx, ln, a.Web, a.web)
}

// start marks the app as started: from now on an Open checks its tables at
// once.
func (a *App) start() {
	a.mu.Lock()
	defer a.mu.Unlock()

	a.started = true
}

// checkTables runs the kept checks and returns their errors joined, so one
// start names every table that is missing.
func (a *App) checkTables(ctx context.Context) error {
	a.mu.Lock()
	checks := a.tables
	a.mu.Unlock()

	var errs []error
	for _, check := range checks {
		errs = append(errs, check(ctx))
	}

	return errors.Join(errs...)
}

// OnClose adds f to the funcs Close runs before the core services close.
// Once Close has started, OnClose runs f at once and drops its error. It
// panics when f is nil.
func (a *App) OnClose(f func() error) {
	if f == nil {
		panic("velocity: OnClose with a nil func")
	}

	// Keep f for Close, unless Close has started.
	a.mu.Lock()
	closed := a.closing
	if !closed {
		a.onClose = append(a.onClose, f)
	}
	a.mu.Unlock()

	// The app is closed: close f's resource now.
	if closed {
		_ = f()
	}
}

// Close runs the OnClose funcs, the last added first, then closes DB, the
// tracer and the other core services, the logger last, and returns every
// error joined. A later Close returns nil;
// a panic in a func goes up once everything has closed.
func (a *App) Close() error {
	// A later Close does nothing.
	a.mu.Lock()
	if a.closing {
		a.mu.Unlock()
		return nil
	}

	a.closing = true
	done := a.doneChan()
	funcs := a.onClose
	a.onClose = nil
	a.mu.Unlock()
	defer close(done)

	// Close each step even if one before it panics.
	var errs []error
	closeAll(a.closeSteps(funcs), &errs)

	return errors.Join(errs...)
}

// closeSteps returns what Close closes, in order:
//
//  1. the OnClose funcs, the last added first, so the app's workers and
//     handlers stop while every core service still runs;
//  2. DB, after them, so their last queries still run;
//  3. the tracer, which sends what waits, the last queries' spans too;
//  4. the other core services, the last started first: sessions, rate
//     limits, files, the HTTP client, the cache, and the logger last, so
//     every step before it can still write a line.
func (a *App) closeSteps(funcs []func() error) []func() error {
	steps := make([]func() error, 0, len(funcs)+len(a.closers)+2)
	for _, f := range slices.Backward(funcs) {
		steps = append(steps, f)
	}

	if a.DB != nil {
		steps = append(steps, a.DB.Close)
	}

	if a.tracer != nil {
		steps = append(steps, a.closeTracer)
	}

	for _, c := range slices.Backward(a.closers) {
		steps = append(steps, c.Close)
	}

	return steps
}

// Done is closed when the first Close has finished, on a zero App too.
func (a *App) Done() <-chan struct{} {
	a.mu.Lock()
	defer a.mu.Unlock()

	return a.doneChan()
}

// doneChan returns done, making it on first use. a.mu must be held.
func (a *App) doneChan() chan struct{} {
	if a.done == nil {
		a.done = make(chan struct{})
	}

	return a.done
}

// closeAll runs each step in order and adds its error to errs. The rest run
// in a defer, so a panicking step stops none of them and its panic goes up
// after them with its own stack.
func closeAll(steps []func() error, errs *[]error) {
	if len(steps) == 0 {
		return
	}

	defer closeAll(steps[1:], errs)
	*errs = append(*errs, steps[0]())
}

// override sets each exported field of the struct dst points to, but those
// named in skip, from the app's field named prefix plus the field's name,
// and returns the app fields it refuses.
func override(app reflect.Value, prefix string, dst any, skip ...string) []error {
	settings := reflect.ValueOf(dst).Elem()
	var errs []error
	for i := range settings.NumField() {
		dst := settings.Field(i)
		name := prefix + settings.Type().Field(i).Name
		f, ok := app.Type().FieldByName(name)
		switch {
		case !ok, !settings.Type().Field(i).IsExported(), slices.Contains(skip, settings.Type().Field(i).Name):
		case len(f.Index) > 1:
			errs = append(errs, &config.Error{Err: fmt.Errorf("%w: promoted field", config.ErrDeclaration), Field: name})
		case f.Type != dst.Type():
			errs = append(errs, &config.Error{Err: fmt.Errorf("%w: type %s, want %s", config.ErrDeclaration, f.Type, dst.Type()), Field: name})
		default:
			dst.Set(app.Field(f.Index[0]))
		}
	}

	return errs
}

// appName returns the app's Name field, or "" when it has none.
func appName(app reflect.Value) string {
	f, ok := app.Type().FieldByName("Name")
	if !ok || len(f.Index) != 1 || f.Type != reflect.TypeFor[string]() {
		return ""
	}

	return app.Field(f.Index[0]).String()
}

// openCache opens the cache from cfg. When cfg has no prefix it uses the
// app's own Name, unless the cache cannot use it as a prefix; then the
// cache's default.
func openCache(ctx context.Context, app reflect.Value, cfg cache.Config) (*cache.Cache, error) {
	// An unset prefix is the app's Name, else the cache's default.
	fromName := false
	if name := appName(app); cfg.Prefix == "" && name != "" {
		cfg.Prefix, fromName = name, true
	}

	cfg.Prefix = cmp.Or(cfg.Prefix, cache.DefaultConfig().Prefix)

	// A Name the cache refuses falls back to its default prefix.
	c, err := cache.New(ctx, cfg)
	if se, ok := errors.AsType[*config.SettingError](err); ok && fromName && se.Field == "Prefix" {
		cfg.Prefix = cache.DefaultConfig().Prefix
		c, err = cache.New(ctx, cfg)
	}

	if err != nil {
		return nil, noDriver(app, err, "CacheDriver", cfg.Driver, cache.ErrNoDriver)
	}

	return c, nil
}

// drivers are the config fields that name a service's driver, and the keys
// they are read from. New builds a service only when the app declares its
// field. settings is the service's config: a field for one of its settings
// needs the driver field too.
var drivers = []struct {
	field, key, prefix string
	settings           reflect.Type
}{
	{"CacheDriver", "CACHE_DRIVER", "Cache", reflect.TypeFor[cache.Config]()},
	{"StorageDriver", "STORAGE_DRIVER", "Storage", reflect.TypeFor[storage.Config]()},
	{"SessionDriver", "SESSION_DRIVER", "Session", reflect.TypeFor[session.Config]()},
	{"RateLimitDriver", "RATELIMIT_DRIVER", "RateLimit", reflect.TypeFor[ratelimit.StoreConfig]()},
}

// checkDrivers refuses a config with a setting of a service but no driver
// field for it, or with an empty driver field: the app names every driver it
// uses.
func checkDrivers(app reflect.Value) error {
	var missing, empty []error
	for _, d := range drivers {
		if !declares(app, d.field) {
			if name := settingOf(app, d.prefix, d.settings); name != "" {
				missing = append(missing, &config.Error{Err: fmt.Errorf("%w: %s is set up but no driver is named: add %s string `env:%q`", config.ErrDeclaration, name, d.field, d.key), Field: d.field})
			}

			continue
		}

		f, _ := app.Type().FieldByName(d.field)
		if v := app.Field(f.Index[0]); v.Kind() == reflect.String && v.String() == "" {
			empty = append(empty, &config.Error{Err: fmt.Errorf("%w: set %s (see .env.example)", config.ErrRequired, envKey(app, d.field, d.key)), Field: d.field})
		}
	}

	return errors.Join(append(missing, empty...)...)
}

// settingOf returns the first field of the app that is a setting of the
// service whose config is settings, or "" when it has none.
func settingOf(app reflect.Value, prefix string, settings reflect.Type) string {
	for f := range settings.Fields() {
		if declares(app, prefix+f.Name) {
			return prefix + f.Name
		}
	}

	return ""
}

// declares reports whether the app's config declares field itself, not
// promoted from an embedded struct.
func declares(app reflect.Value, field string) bool {
	f, ok := app.Type().FieldByName(field)

	return ok && len(f.Index) == 1
}

// envKey returns the key the app's field is loaded from, its env tag, else
// key.
func envKey(app reflect.Value, field, key string) string {
	f, _ := app.Type().FieldByName(field)

	return cmp.Or(f.Tag.Get("env"), key)
}

// noDriver returns err as an error on the app's field when it wraps
// errNoDriver, a driver name no driver is registered for; else as appError
// does.
func noDriver(app reflect.Value, err error, field, name string, errNoDriver error) error {
	if errors.Is(err, errNoDriver) {
		return fieldError(app, err, field, name)
	}

	return appError(app, err)
}

// fieldError returns err as an invalid value of the app's field, holding
// value. When the app loads the field from a key, its env tag, the error
// names the key and the field's value as the key holds it, so the message
// says what to set.
func fieldError(app reflect.Value, err error, field, value string) error {
	e := &config.Error{Err: fmt.Errorf("%w: %w", config.ErrValue, err), Field: field, Value: value}
	if f, ok := app.Type().FieldByName(field); ok && len(f.Index) == 1 && f.Tag.Get("env") != "" {
		e.Key, e.Value = f.Tag.Get("env"), envValue(app.Field(f.Index[0]))
	}

	return e
}

// envValue returns v as its key holds it: a list joined by commas, and a
// Secret, unless empty, as [secret].
func envValue(v reflect.Value) string {
	switch {
	case v.Kind() == reflect.Slice:
		items := make([]string, v.Len())
		for i := range items {
			items[i] = envValue(v.Index(i))
		}

		return strings.Join(items, ",")
	case v.IsZero() && (v.Kind() == reflect.String || v.Type() == reflect.TypeFor[config.Secret]()):
		return ""
	}

	return fmt.Sprint(v.Interface())
}

// rangeList parses each range of a list setting, such as HTTPClientAllow,
// and appends an error naming pkg's field for each it cannot use: one that
// does not parse, or an IPv4-mapped one.
func rangeList(app reflect.Value, pkg, field string, ranges []string, errs []error) ([]netip.Prefix, []error) {
	var list []netip.Prefix
	for _, r := range ranges {
		p, err := netip.ParsePrefix(r)
		switch {
		case err != nil:
			errs = append(errs, appError(app, config.Invalid(pkg, field, r, "is not a range such as 10.20.0.0/16")))
		case p.Addr().Is4In6():
			errs = append(errs, appError(app, config.Invalid(pkg, field, r, "is IPv4-mapped; write it as IPv4")))
		default:
			list = append(list, p)
		}
	}

	return list, errs
}

// headerList parses TraceHeaders, key=value pairs split by commas, and
// appends an error when a pair has no = or no key. The error shows the
// value as [secret].
func headerList(app reflect.Value, s config.Secret, errs []error) (map[string]string, []error) {
	if strings.TrimSpace(s.Reveal()) == "" {
		return nil, errs
	}

	h := map[string]string{}
	for pair := range strings.SplitSeq(s.Reveal(), ",") {
		k, val, ok := strings.Cut(pair, "=")
		k = strings.TrimSpace(k)
		if !ok || k == "" {
			return nil, append(errs, appError(app, config.Invalid("trace", "Headers", s, "is not key=value pairs split by commas")))
		}

		h[k] = strings.TrimSpace(val)
	}

	return h, errs
}

// prefixes are the app field prefixes of the packages whose settings come
// from the app's fields, by package: those New sets, then those that read
// their own through package appconfig.
var prefixes = map[string]string{"log": "Log", "web": "Web", "cache": "Cache", "httpclient": "HTTPClient", "storage": "Storage", "session": "Session", "ratelimit": "RateLimit", "crypt": "App", "trace": "Trace", "db": "DB", "queue": "Queue", "ai": "AI", "mail": "Mail", "apikey": "APIKey", "sse": "SSE", "websocket": "WS", "oauth": "OAuth", "mcp": "MCP", "mcpclient": "MCPClient"}

// appError names the app field each setting error in err is about, such as
// CacheMaxBytes for MaxBytes of cache, and the key it is loaded from. Any
// other error stays as it is.
func appError(app reflect.Value, err error) error {
	// Map each error of a joined one.
	if j, ok := err.(interface{ Unwrap() []error }); ok {
		var errs []error
		for _, e := range j.Unwrap() {
			errs = append(errs, appError(app, e))
		}

		return errors.Join(errs...)
	}

	// Name the app field: the prefix, then the field without an index.
	se, ok := errors.AsType[*config.SettingError](err)
	if !ok {
		return err
	}

	// The message quotes the value, so take a quoted one as written.
	field, _, _ := strings.Cut(se.Field, "[")
	value, uerr := strconv.Unquote(se.Value)
	if uerr != nil {
		value = se.Value
	}

	return fieldError(app, err, prefixes[se.Package]+field, value)
}
