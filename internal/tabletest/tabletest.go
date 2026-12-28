// Package tabletest is the suite every package with an Open passes on an
// empty database: the app's commands run, the server refuses to start with
// the message that names the fix, and it serves once the tables are made.
// Only the drivers' tests import it.
package tabletest

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"

	velocity "go.vel.build/velocity"
	"go.vel.build/velocity/ai"
	_ "go.vel.build/velocity/ai/script"
	"go.vel.build/velocity/auth/apikey"
	"go.vel.build/velocity/config"
	"go.vel.build/velocity/db"
	"go.vel.build/velocity/event"
	"go.vel.build/velocity/internal/apptest"
	"go.vel.build/velocity/log"
	"go.vel.build/velocity/mail"
	_ "go.vel.build/velocity/mail/log"
	"go.vel.build/velocity/mcp"
	"go.vel.build/velocity/oauth"
	"go.vel.build/velocity/queue"
	_ "go.vel.build/velocity/ratelimit/memory"
	"go.vel.build/velocity/sse"
	"go.vel.build/velocity/websocket"
)

// Open returns the URL of a new, empty database for one test.
type Open func(t testing.TB) string

// opened is what a package's Open gives the app: the commands it adds, and
// a use of its table, nil when it has none.
type opened struct {
	commands []velocity.Command
	use      func(ctx context.Context) error
}

// pkg is one package with an Open.
type pkg struct {
	// path is its folder in the module.
	path string
	// fields are the config fields it needs.
	fields map[string]any
	// open opens it as an app does; its workers start when the app serves,
	// or at once when serving is true.
	open func(ctx context.Context, app *velocity.App, serving bool) (opened, error)
	// tables are the commands that write its migration files.
	tables [][]string
	// hints are the parts of the message that names the fix, one for each
	// check; none for a package without a table.
	hints []string
	// late is why the server starts without its table: the use then fails
	// with the hint. Empty for a package whose table a server needs.
	late string
}

// welcome is a queue job.
type welcome struct{}

// JobName names it.
func (welcome) JobName() string { return "welcome" }

// packages returns every package of the module with an Open.
func packages() []pkg {
	return []pkg{
		{path: "ai", fields: map[string]any{"AIDriver": "script", "AIModel": "m"}, open: openAI,
			tables: [][]string{{"ai", "table"}}, hints: []string{"ai: table ai_pauses is missing or lacks a column; run ./app ai table, then ./app db migrate"},
			late: "only a turn with a tool that waits for approval needs the table, and Open sees no tools"},
		{path: "auth/apikey", fields: map[string]any{"APIKeyPrefix": "shop"}, open: openKeys,
			tables: [][]string{{"apikey", "table"}}, hints: []string{"apikey: table api_keys is missing or lacks a column; run ./app apikey table, then ./app db migrate"}},
		{path: "mail", fields: map[string]any{"MailDriver": "log", "MailFrom": "Shop <a@shop.test>"}, open: openMail},
		{path: "mcp", fields: map[string]any{"RateLimitDriver": "memory", "LogStack": []string{"stderr"}}, open: openMCP,
			tables: [][]string{{"mcp", "table"}}, hints: []string{"mcp: table mcp_approvals is missing or lacks a column; run ./app mcp table, then ./app db migrate"}},
		{path: "oauth", fields: map[string]any{
			"Name": "Shop", "AppKey": config.NewSecret("MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY="), "RateLimitDriver": "memory",
			"OAuthIssuerURL": "https://shop.test", "OAuthIssuerResources": []string{"https://shop.test/mcp"}, "OAuthIssuerScopes": []string{"orders:read"},
			"OAuthIssuerKeys":           []config.Secret{config.NewSecret("MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY=")},
			"OAuthConnectorRedirectURL": "https://shop.test/connect",
		}, open: openOAuth,
			tables: [][]string{{"oauth", "issuer-table"}, {"oauth", "connector-table"}},
			hints: []string{
				"oauth: table oauth_clients or oauth_grants is missing or lacks a column; run ./app oauth issuer-table, then ./app db migrate",
				"oauth: table oauth_tokens or oauth_registrations is missing or lacks a column; run ./app oauth connector-table, then ./app db migrate",
			}},
		{path: "queue", open: openQueue,
			tables: [][]string{{"queue", "table"}}, hints: []string{"queue: driver database: table jobs is missing or lacks a column; run ./app queue table, then ./app db migrate"}},
		{path: "sse", fields: map[string]any{"SSEDriver": "database"}, open: openSSE,
			tables: [][]string{{"sse", "table"}}, hints: []string{"sse: driver database: table sse_events is missing or lacks a column; run ./app sse table, then ./app db migrate"}},
		{path: "websocket", fields: map[string]any{"SSEDriver": "memory"}, open: openWebsocket},
	}
}

// openAI opens the AI client; its use is a turn with a gated tool.
func openAI(ctx context.Context, app *velocity.App, _ bool) (opened, error) {
	c, err := ai.Open(ctx, app)
	if err != nil {
		return opened{}, err
	}

	app.OnClose(c.Close)
	pay := ai.Tool{Name: "pay", Approval: ai.Always, Run: func(context.Context, ai.ToolCall) (any, error) { return 1, nil }}

	return opened{ai.Commands(), func(ctx context.Context) error {
		_, err := ai.Run[string](ctx, c, ai.Agent{Owner: "u", Tools: []ai.Tool{pay}}, ai.User("x"))
		return err
	}}, nil
}

// openKeys opens the API keys; its use lists a user's.
func openKeys(ctx context.Context, app *velocity.App, _ bool) (opened, error) {
	keys, err := apikey.Open(ctx, app)

	return opened{apikey.Commands(), func(ctx context.Context) error {
		_, err := keys.List(ctx, "u")
		return err
	}}, err
}

// openMail opens the mailer.
func openMail(ctx context.Context, app *velocity.App, _ bool) (opened, error) {
	m, err := mail.Open(ctx, app)
	if err == nil {
		app.OnClose(m.Close)
	}

	return opened{}, err
}

// openMCP opens a server with a tool that waits for approval; its use lists
// the approvals that wait.
func openMCP(ctx context.Context, app *velocity.App, _ bool) (opened, error) {
	s, err := mcp.Open(ctx, app, mcp.Live("apikey", func(context.Context, string) (bool, error) { return true, nil }))
	if err != nil {
		return opened{}, err
	}

	app.OnClose(s.Close)
	pay := mcp.Func("pay", "Pay.", func(context.Context, struct{}) (string, error) { return "paid", nil })
	pay.Approval = ai.Always

	return opened{s.Commands(), func(ctx context.Context) error {
		_, err := s.Pending(ctx, "u")
		return err
	}}, s.Tools(pay)
}

// openOAuth opens the Issuer and the Connector; its use lists a user's
// grants.
func openOAuth(ctx context.Context, app *velocity.App, _ bool) (opened, error) {
	o, err := oauth.Open(ctx, app)

	return opened{oauth.Commands(), func(ctx context.Context) error {
		_, err := o.Issuer.Grants(ctx, "u")
		return err
	}}, err
}

// openQueue opens the queue and starts its workers when the app serves; its
// use pushes a job.
func openQueue(ctx context.Context, app *velocity.App, serving bool) (opened, error) {
	handle := func(w *queue.Workers) { queue.Handle(w, func(context.Context, welcome) error { return nil }) }
	q, err := queue.Open(ctx, app)
	if err != nil {
		return opened{}, err
	}

	app.OnClose(q.Close)
	handle(q.Workers())
	start := func(ctx context.Context) error {
		q.Workers().Start(ctx)
		return nil
	}

	if serving {
		_ = start(ctx)
	} else {
		app.OnServe(start)
	}

	return opened{queue.Commands(func(w *queue.Workers, _ *db.DB) { handle(w) }), func(ctx context.Context) error { return q.Push(ctx, nil, welcome{}) }}, nil
}

// openSSE opens the hub; its use publishes an event.
func openSSE(ctx context.Context, app *velocity.App, _ bool) (opened, error) {
	h, err := sse.Open(ctx, app)
	if err != nil {
		return opened{}, err
	}

	app.OnClose(h.Close)

	return opened{sse.Commands(), func(ctx context.Context) error { return h.Publish(ctx, nil, "c", sse.Event{Data: "x"}) }}, nil
}

// openWebsocket opens the websocket hub on an sse hub in memory.
func openWebsocket(ctx context.Context, app *velocity.App, _ bool) (opened, error) {
	h, err := sse.Open(ctx, app)
	if err != nil {
		return opened{}, err
	}

	app.OnClose(h.Close)
	w, err := websocket.Open(ctx, app, h)
	if err == nil {
		app.OnClose(w.Close)
	}

	return opened{}, err
}

// buffer is a log destination many goroutines write to.
type buffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

// Write adds p.
func (b *buffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.b.Write(p)
}

// String returns what was written.
func (b *buffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.b.String()
}

// env is one database and its migrations folder.
type env struct {
	url, dir string
	// down closes the database before the app runs.
	down bool
	// readOnly adds a listener that refuses every SQL write.
	readOnly bool
}

// when is where the app opens the package.
type when bool

const (
	// before opens it before Run, as main does.
	before when = false
	// inside opens it in OnServe.
	inside when = true
)

// result is how one run of the app ended.
type result struct {
	// err is what Run returned.
	err error
	// served is true once the app's last setup ran, just before it listens,
	// and use is what the package's use returned there.
	served bool
	use    error
	// logs are the app's log lines.
	logs string
}

// run builds an app with ps, opens each of them at w, and runs it with args
// as main does; with none it serves until its last setup has run. The
// command use runs each package's use.
func (e env) run(t *testing.T, w when, ps []pkg, args ...string) result {
	t.Helper()

	// Set the program's arguments, and build the app on the database.
	old := os.Args
	os.Args = append([]string{"app"}, args...)
	defer func() { os.Args = old }()

	fields := []map[string]any{{"DBURL": config.NewSecret(e.url), "DBMigrations": e.dir, "WebAddr": "127.0.0.1:0"}}
	fields = append(fields, fieldsOf(ps)...)

	logs := &buffer{}
	logger, err := log.NewWriter(log.DefaultConfig(), logs)
	if err != nil {
		t.Fatal(err)
	}

	app := apptest.New(t, logger, fields...)
	if e.readOnly {
		app.Events(event.Before(func(_ context.Context, s db.Statement) error {
			if s.Writes {
				return errors.New("read-only: " + s.SQL)
			}

			return nil
		}))
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	// Open the packages, and keep what each gave.
	var res result
	var uses []func(ctx context.Context) error
	open := func(ctx context.Context, serving bool) error {
		for _, p := range ps {
			o, err := p.open(ctx, app, serving)
			if err != nil {
				return err
			}

			if !serving {
				app.Commands(o.commands...)
			}

			if o.use != nil {
				uses = append(uses, o.use)
			}
		}

		return nil
	}

	use := func(ctx context.Context) error {
		var errs []error
		for _, f := range uses {
			errs = append(errs, f(ctx))
		}

		return errors.Join(errs...)
	}

	if w == inside {
		app.OnServe(func(ctx context.Context) error { return open(ctx, true) })
	} else if err := open(ctx, false); err != nil {
		t.Fatalf("Open before Run = %v", err)
	}

	// The last setup ends the server once it would listen.
	app.OnServe(func(ctx context.Context) error {
		res.served, res.use = true, use(ctx)
		cancel()

		return nil
	})

	if e.down {
		app.DB.Close()
	}

	app.Commands(velocity.Command{Name: "use", Help: "Use the tables.", Run: func(ctx context.Context, _ *velocity.App, _ velocity.Input) error { return use(ctx) }})
	res.err, res.logs = app.Run(ctx), logs.String()

	return res
}

// Run runs the suite on the databases open names, each package alone, then
// all of them in one app. It changes os.Args, so no test runs in parallel.
func Run(t *testing.T, open Open) {
	ps := packages()
	t.Run("Listed", func(t *testing.T) { testListed(t, ps) })
	for _, p := range ps {
		t.Run(strings.ReplaceAll(p.path, "/", "-"), func(t *testing.T) { testPackage(t, open, []pkg{p}) })
	}

	t.Run("Down", func(t *testing.T) { testDown(t, open, ps) })
	t.Run("Commands", func(t *testing.T) { testCommands(t, open, ps) })
	t.Run("OldTable", func(t *testing.T) { testOldTable(t, open, ps) })
	t.Run("Pauses", func(t *testing.T) { testPauses(t, open) })
	t.Run("All", func(t *testing.T) {
		testPackage(t, open, together(ps))
	})
}

// together returns the packages of ps one app can open at once: websocket's
// sse driver would take the place of sse's.
func together(ps []pkg) []pkg {
	return slices.DeleteFunc(slices.Clone(ps), func(p pkg) bool { return p.path == "websocket" })
}

// serving are the commands that keep running and do the app's work, each
// with the arguments the suite runs it with: they check every table before
// they start, as the server does.
var serving = map[string][]string{
	"mcp stdio":  {"mcp", "stdio"},
	"queue work": {"queue", "work"},
}

// oneOff are the commands that do one thing and end. They run without the
// tables they do not use: db migrate makes the tables.
var oneOff = []string{
	"ai table", "apikey table", "db migrate", "db seed", "db status", "key generate", "mcp table",
	"oauth connector-table", "oauth issuer-table", "queue drop", "queue retry", "queue status", "queue table",
	"schedule", "sse table",
}

// builtin finds a command package velocity declares: its group, or none, and
// its name.
var builtin = regexp.MustCompile(`(?m)^\s+(?:\{?Group: "([^"]+)", )?Name: "([^"]+)", Help: `)

// testCommands checks that every command of the framework is in serving or
// in oneOff, so a new one cannot be forgotten, and that each in serving
// refuses to start on an empty database with the message of every table the
// app needs.
func testCommands(t *testing.T, open Open, ps []pkg) {
	// Collect the packages' commands.
	ps = together(ps)
	e := env{url: open(t), dir: t.TempDir()}
	var start, found []string
	app := apptest.New(t, nil, append([]map[string]any{{"DBURL": config.NewSecret(e.url)}}, fieldsOf(ps)...)...)
	for _, p := range ps {
		o, err := p.open(t.Context(), app, false)
		if err != nil {
			t.Fatal(err)
		}

		for _, c := range o.commands {
			found = append(found, strings.TrimSpace(c.Group+" "+c.Name))
		}

		if p.late == "" {
			start = append(start, p.hints...)
		}
	}

	// Add the ones package velocity declares.
	files, err := filepath.Glob("../../*.go")
	if err != nil {
		t.Fatal(err)
	}

	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}

		if strings.HasSuffix(f, "_test.go") {
			continue
		}

		for _, m := range builtin.FindAllSubmatch(b, -1) {
			found = append(found, strings.TrimSpace(string(m[1])+" "+string(m[2])))
		}
	}

	// Each is in one of the lists, and the lists hold no other.
	slices.Sort(found)
	want := slices.Sorted(maps.Keys(serving))
	want = append(want, oneOff...)
	slices.Sort(want)
	for _, c := range found {
		if !slices.Contains(want, c) {
			t.Errorf("command %s is new: add it to serving when it keeps running and does the app's work, else to oneOff", c)
		}
	}

	for _, c := range want {
		if !slices.Contains(found, c) {
			t.Errorf("command %s is listed but the framework has none", c)
		}
	}

	// A command that serves does not start without the tables.
	for name, args := range serving {
		wantHints(t, name, e.run(t, before, ps, args...).err, start)
	}
}

// fieldsOf returns the config fields of each of ps.
func fieldsOf(ps []pkg) []map[string]any {
	fields := make([]map[string]any, len(ps))
	for i, p := range ps {
		fields[i] = p.fields
	}

	return fields
}

// testPackage checks ps on an empty database, then on one with their tables.
func testPackage(t *testing.T, open Open, ps []pkg) {
	e := env{url: open(t), dir: t.TempDir()}

	// The hints a refused start and a use must hold.
	var hints, start []string
	for _, p := range ps {
		hints = append(hints, p.hints...)
		if p.late == "" {
			start = append(start, p.hints...)
		}
	}

	// On an empty database the package opens and its table commands run, as
	// db status and db migrate do.
	for _, p := range ps {
		for _, args := range p.tables {
			if r := e.run(t, before, ps, append(args, "--dir", e.dir)...); r.err != nil {
				t.Fatalf("%s = %v", args, r.err)
			}
		}
	}

	if r := e.run(t, before, ps, "db", "status"); r.err != nil {
		t.Fatalf("db status = %v", r.err)
	}

	// The server refuses to start without a table it needs, wherever it is
	// opened, with the message that names the fix, before a worker or a
	// listener has written a line.
	for _, w := range []when{before, inside} {
		r := e.run(t, w, ps)
		if len(start) == 0 {
			if r.err != nil || !r.served {
				t.Errorf("serve, opened inside %v = %v, served %v", w, r.err, r.served)
			}

			if len(hints) > 0 {
				wantHints(t, "use while serving", r.use, hints)
			}

			continue
		}

		// Opened inside, the first package missing its table stops the setup.
		want := start
		if w == inside {
			want = start[:1]
		}

		wantHints(t, "serve", r.err, want)
		if r.served || strings.Contains(r.logs, "level=WARN") || strings.Contains(r.logs, "level=ERROR") {
			t.Errorf("opened inside %v: served %v, logs %s", w, r.served, r.logs)
		}
	}

	// A command that uses a table it does not find names the fix too.
	if len(hints) > 0 {
		wantHints(t, "app use", e.run(t, before, ps, "use").err, hints[:1])
	}

	// After db migrate it serves, and its table works.
	if r := e.run(t, before, ps, "db", "migrate"); r.err != nil || strings.Contains(r.logs, "level=WARN") {
		t.Fatalf("db migrate = %v, logs %s", r.err, r.logs)
	}

	if slices.ContainsFunc(ps, func(p pkg) bool { return p.path == "queue" }) {
		if r := e.run(t, before, ps, "queue", "work", "--once"); r.err != nil {
			t.Errorf("after db migrate, queue work = %v", r.err)
		}
	}

	for _, w := range []when{before, inside} {
		r := e.run(t, w, ps)
		if r.err != nil || !r.served {
			t.Errorf("after db migrate, opened inside %v = %v, served %v", w, r.err, r.served)
		}

		if r.use != nil && !slices.ContainsFunc(ps, func(p pkg) bool { return p.late != "" }) {
			t.Errorf("after db migrate, use = %v", r.use)
		}

		if r.use != nil && strings.Contains(r.use.Error(), "db migrate") {
			t.Errorf("after db migrate, use = %v", r.use)
		}
	}

	// An app that refuses writes for a while still starts.
	e.readOnly = true
	if r := e.run(t, before, ps); r.err != nil || !r.served {
		t.Errorf("read-only, serve = %v, served %v", r.err, r.served)
	}
}

// testDown checks that a server whose database does not answer refuses to
// start with the database's error, and is not told to make its tables.
func testDown(t *testing.T, open Open, ps []pkg) {
	for _, p := range ps {
		if len(p.hints) == 0 || p.late != "" {
			continue
		}

		r := env{url: open(t), dir: t.TempDir(), down: true}.run(t, before, []pkg{p})
		if r.err == nil || r.served || !strings.Contains(r.err.Error(), "check the tables: ") || strings.Contains(r.err.Error(), "db migrate") {
			t.Errorf("%s on a database that is down = %v, served %v", p.path, r.err, r.served)
		}
	}
}

// testOldTable checks that a table that lacks a column is refused at the
// start and named by a command that uses it.
func testOldTable(t *testing.T, open Open, ps []pkg) {
	// Make the API keys' table, then take a column away.
	i := slices.IndexFunc(ps, func(p pkg) bool { return p.path == "auth/apikey" })
	keys := ps[i : i+1]
	e := env{url: open(t), dir: t.TempDir()}
	for _, args := range [][]string{{"apikey", "table", "--dir", e.dir}, {"db", "migrate"}} {
		if r := e.run(t, before, keys, args...); r.err != nil {
			t.Fatalf("%s = %v", args, r.err)
		}
	}

	app := apptest.New(t, nil, map[string]any{"DBURL": config.NewSecret(e.url)})
	if _, err := db.Exec(t.Context(), app.DB, `ALTER TABLE api_keys DROP COLUMN expires_at`); err != nil {
		t.Fatal(err)
	}

	wantHints(t, "serve on an old table", e.run(t, before, keys).err, keys[0].hints)
	wantHints(t, "app use on an old table", e.run(t, before, keys, "use").err, keys[0].hints)
}

// testPauses checks that reading, resuming and settling a pause name the fix
// without ai's table, as a turn does.
func testPauses(t *testing.T, open Open) {
	p := packages()[0]
	app := apptest.New(t, nil, map[string]any{"DBURL": config.NewSecret(open(t))}, p.fields)
	c, err := ai.Open(t.Context(), app)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	_, err = c.Pause(t.Context(), "id")
	wantHints(t, "Pause", err, p.hints)
	wantHints(t, "Settle", c.Settle(t.Context(), "id", nil), p.hints)
	_, err = ai.Resume[string](t.Context(), c, ai.Agent{Owner: "u"}, "id", nil)
	wantHints(t, "Resume", err, p.hints)
}

// wantHints fails t unless err holds each of hints.
func wantHints(t *testing.T, what string, err error, hints []string) {
	t.Helper()

	for _, h := range hints {
		if err == nil || !strings.Contains(err.Error(), h) {
			t.Errorf("%s on an empty database = %v, want %q", what, err, h)
		}
	}
}

// opens finds an Open that takes the app, owns a package that writes the
// migration files of a table, and gives one with commands.
var (
	gives = regexp.MustCompile(`(?m)^func .*\bCommands\(.*\[\]velocity\.Command \{`)
	opens = regexp.MustCompile(`(?m)^func Open\(\w+ context\.Context, \w+ \*velocity\.App`)
	owns  = regexp.MustCompile(`tablefile\.Write\(`)
)

// testListed fails when a package of the module has an Open that takes the
// app, a table of its own or commands, and is not in ps, so a new one cannot be left
// out of the suite.
func testListed(t *testing.T, ps []pkg) {
	// Find the module's folder above the driver's.
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}

	// Collect each folder with an Open or a table.
	found := map[string]bool{}
	err = fs.WalkDir(os.DirFS(root), ".", func(path string, d fs.DirEntry, err error) error {
		switch {
		case err != nil:
			return err
		case d.IsDir() && (path == "internal" || path != "." && strings.HasPrefix(d.Name(), ".")):
			return fs.SkipDir
		case d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go"):
			return nil
		}

		b, err := os.ReadFile(filepath.Join(root, path))
		if opens.Match(b) || owns.Match(b) || gives.Match(b) {
			found[filepath.ToSlash(filepath.Dir(path))] = true
		}

		return err
	})
	if err != nil || len(found) == 0 {
		t.Fatalf("found %v, %v", found, err)
	}

	// Compare them with the list.
	for _, p := range ps {
		if !found[p.path] {
			t.Errorf("package %s is listed but has no Open", p.path)
		}

		delete(found, p.path)
	}

	for path := range found {
		t.Errorf("package %s has an Open, a table or commands and is not in tabletest's list: add it", path)
	}
}
