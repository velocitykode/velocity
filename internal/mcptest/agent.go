package mcptest

import (
	"context"
	"errors"
	"io"
	"maps"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"go.vel.build/velocity"
	"go.vel.build/velocity/ai"
	"go.vel.build/velocity/ai/script"
	"go.vel.build/velocity/auth"
	"go.vel.build/velocity/auth/apikey"
	"go.vel.build/velocity/auth/token"
	"go.vel.build/velocity/config"
	"go.vel.build/velocity/crypt"
	"go.vel.build/velocity/db"
	"go.vel.build/velocity/internal/apptest"
	"go.vel.build/velocity/internal/mcphook"
	"go.vel.build/velocity/internal/testkit"
	"go.vel.build/velocity/log"
	"go.vel.build/velocity/mcp"
	"go.vel.build/velocity/oauth"
	"go.vel.build/velocity/web"
)

// tablesDir returns a folder with the migrations of the ai_pauses,
// api_keys and mcp tables, written by their commands, numbered in turn.
func tablesDir(t testing.TB) string {
	t.Helper()
	dir := t.TempDir()
	for _, cmds := range [][]velocity.Command{ai.Commands(), apikey.Commands()} {
		app := apptest.New(t, quiet(t))
		app.Commands(cmds...)
		old := os.Args
		os.Args = []string{"app", cmds[0].Group, "table", "--dir", dir}
		err := app.Run(t.Context())
		os.Args = old
		if err != nil {
			t.Fatal(err)
		}
	}

	if _, err := mcphook.Table(t.Context(), nil, dir); err != nil {
		t.Fatal(err)
	}

	return dir
}

// quiet returns a logger that drops every line.
func quiet(t testing.TB) *log.Logger {
	t.Helper()

	// A fixed, valid config cannot fail here.
	lg, _ := log.NewWriter(log.Config{Format: "text", Level: "error"}, io.Discard)

	return lg
}

// appOn returns an app on a new database with every table, with fields.
func (s *suite) appOn(t testing.TB, fields map[string]any) *velocity.App {
	t.Helper()
	all := map[string]any{"Name": "shop", "AppKey": config.NewSecret(crypt.NewKey()), "RateLimitDriver": "memory", "DBURL": config.NewSecret(s.open(t))}
	maps.Copy(all, fields)

	app := apptest.New(t, quiet(t), all)
	if _, err := db.Migrate(t.Context(), app.DB, os.DirFS(tablesDir(t))); err != nil {
		t.Fatal(err)
	}

	return app
}

// digestCount returns how many digests d keeps.
func digestCount(t testing.TB, d *db.DB) int {
	t.Helper()
	rows, err := db.Query[struct {
		ID string `db:"call_id"`
	}](t.Context(), d, `SELECT call_id FROM mcp_agent_digests`)
	if err != nil {
		t.Fatal(err)
	}

	return len(rows)
}

// testNoDigests checks AgentTools without the table its tools' approvals
// need fails before any turn, naming the commands to run, and passes once
// the table is there.
func (s *suite) testNoDigests(t testing.TB) {
	// A remote server with one tool. Its fixed settings cannot fail here.
	remote := apptest.New(t, quiet(t), map[string]any{"Name": "remote", "MCPRate": 0})
	srv, _ := mcp.Open(t.Context(), remote)
	t.Cleanup(func() { srv.Close() })
	_ = srv.Tools(mcp.Func("echo", "Echo.", func(_ context.Context, in appIn) (appIn, error) { return in, nil }))
	r, _ := web.New(web.DefaultConfig(), quiet(t))
	r.Handle("POST /mcp", srv.Handler(), auth.Middleware(token.New(config.NewSecret("tok-0123456789abcdef0123456789abcdef"), "u1")), auth.Required)

	// The app's client of it, on an empty database.
	app := apptest.New(t, quiet(t), map[string]any{"DBURL": config.NewSecret(s.open(t))})
	const url = "https://remote.test/mcp"
	c, _ := mcp.Connect(t.Context(), app, url, mcp.Over(mcp.Handler(r)), mcp.Token(oauth.Static(url, config.NewSecret("tok-0123456789abcdef0123456789abcdef"))))
	t.Cleanup(func() { c.Close() })

	const hint = "mcp: table mcp_agent_digests is missing or lacks a column; run ./app mcp table, then ./app db migrate"
	if _, err := c.AgentTools(t.Context(), mcp.Expose{}); err == nil || !strings.Contains(err.Error(), hint) {
		t.Fatalf("AgentTools without the table = %v", err)
	}

	// The next listing finds it.
	if _, err := db.Migrate(t.Context(), app.DB, os.DirFS(tablesDir(t))); err != nil {
		t.Fatal(err)
	}

	if tools, err := c.AgentTools(t.Context(), mcp.Expose{}); err != nil || len(tools) != 1 {
		t.Fatalf("AgentTools with the table = %d, %v", len(tools), err)
	}
}

// testAgentDigests checks an agent's remote call runs after Resume only
// with the tool definition the person was asked about: the digest is kept
// at the pause, read and deleted at the run, and old digests are pruned.
func (s *suite) testAgentDigests(t testing.TB) {
	clock := testkit.FakeClock(t, &mcphook.Now)

	// A remote server, its echo tool counting runs, behind a token. Its
	// fixed settings and tool cannot fail here.
	remote := apptest.New(t, quiet(t), map[string]any{"Name": "remote", "MCPRate": 0, "AppKey": config.NewSecret(crypt.NewKey())})
	srv, _ := mcp.Open(t.Context(), remote)
	t.Cleanup(func() { srv.Close() })
	var ran atomic.Int32
	_ = srv.Tools(mcp.Func("echo", "Echo.", func(_ context.Context, in appIn) (appIn, error) {
		ran.Add(1)

		return in, nil
	}))
	r, _ := web.New(web.DefaultConfig(), quiet(t))

	r.Handle("POST /mcp", srv.Handler(), auth.Middleware(token.New(config.NewSecret("tok-0123456789abcdef0123456789abcdef"), "u1")), auth.Required)

	// The app: its client of the remote server and its agent's ai client,
	// whose fixed settings cannot fail here.
	app := s.appOn(t, nil)
	const url = "https://remote.test/mcp"
	c, _ := mcp.Connect(t.Context(), app, url, mcp.Over(mcp.Handler(r)), mcp.Token(oauth.Static(url, config.NewSecret("tok-0123456789abcdef0123456789abcdef"))))
	t.Cleanup(func() { c.Close() })
	model := script.New(script.Call("r_echo", `{"app":"a1"}`), script.Text("done"), script.Call("r_echo", `{"app":"a2"}`), script.Text("refused"), script.Call("r_echo", `{"app":"a3"}`))
	aic, _ := ai.NewClient(app, model)

	agent := func() ai.Agent {
		tools, err := c.AgentTools(t.Context(), mcp.Expose{Prefix: "r"})
		if err != nil || len(tools) != 1 {
			t.Fatalf("tools = %v %v", tools, err)
		}

		return ai.Agent{Owner: "u1", Tools: tools}
	}

	pause := func() *ai.Pause {
		t.Helper()
		res, err := ai.Run[string](t.Context(), aic, agent(), ai.User("go"))
		if err != nil || res.Pause == nil || len(res.Pause.Calls) != 1 {
			t.Fatalf("run = %+v %v", res, err)
		}

		return res.Pause
	}

	resume := func(p *ai.Pause) *ai.Result[string] {
		t.Helper()
		res, err := ai.Resume[string](t.Context(), aic, agent(), p.ID, map[string]ai.Decision{p.Calls[0].ID: {Approved: true}})
		if err != nil {
			t.Fatalf("resume = %v", err)
		}

		return res
	}

	// The pause keeps the digest; the approved resume runs the call once
	// and deletes it.
	p := pause()
	if digestCount(t, app.DB) != 1 || ran.Load() != 0 {
		t.Fatalf("at the pause: %d digests, %d runs", digestCount(t, app.DB), ran.Load())
	}

	if res := resume(p); res.Text != "done" || ran.Load() != 1 || digestCount(t, app.DB) != 0 {
		t.Fatalf("resumed = %q, %d runs, %d digests", res.Text, ran.Load(), digestCount(t, app.DB))
	}

	// A definition other than the one shown runs nothing; the model reads
	// "tool changed" and the digest is gone.
	p = pause()
	if _, err := db.Exec(t.Context(), app.DB, `UPDATE mcp_agent_digests SET digest = 'old'`); err != nil {
		t.Fatal(err)
	}

	res := resume(p)
	told := slices.ContainsFunc(res.Messages, func(m ai.Message) bool {
		return slices.ContainsFunc(m.Results, func(r ai.ToolResult) bool { return r.Error && strings.Contains(r.Content, "tool changed") })
	})
	if ran.Load() != 1 || digestCount(t, app.DB) != 0 || !told {
		t.Fatalf("changed: %d runs, %d digests, %+v", ran.Load(), digestCount(t, app.DB), res.Messages)
	}

	// A digest past the pause lifetime goes at the next ask, a minute on.
	if _, err := db.Exec(t.Context(), app.DB, `INSERT INTO mcp_agent_digests (pause_id, call_id, digest, created_at) VALUES ('old', 'stale', 'x', 1)`); err != nil {
		t.Fatal(err)
	}

	clock.Add(2 * time.Minute)
	pause()
	if n := digestCount(t, app.DB); n != 1 {
		t.Fatalf("after the prune: %d digests", n)
	}

	// A reply with two remote calls keeps a digest for each, and an
	// approved resume runs both.
	two, _ := ai.NewClient(app, script.New(script.Calls(script.Call("r_echo", `{"app":"b1"}`), script.Call("r_echo", `{"app":"b2"}`)), script.Text("both")))

	res2, err := ai.Run[string](t.Context(), two, agent(), ai.User("go"))
	if err != nil || res2.Pause == nil || len(res2.Pause.Calls) != 2 || digestCount(t, app.DB) != 3 {
		t.Fatalf("two calls: %+v %v, %d digests", res2, err, digestCount(t, app.DB))
	}

	decisions := map[string]ai.Decision{}
	for _, c := range res2.Pause.Calls {
		decisions[c.ID] = ai.Decision{Approved: true}
	}

	before := ran.Load()
	done, err := ai.Resume[string](t.Context(), two, agent(), res2.Pause.ID, decisions)
	if err != nil || done.Text != "both" || ran.Load() != before+2 || digestCount(t, app.DB) != 1 {
		t.Fatalf("two resumed: %+v %v, %d runs, %d digests", done, err, ran.Load()-before, digestCount(t, app.DB))
	}

	// A retried turn makes the same call again under a new pause: each
	// pause keeps its own digest, so the older one's cannot win. The older
	// pause, whose definition changed, runs nothing; the newer one runs.
	retry, _ := ai.NewClient(app, script.New(script.Call("r_echo", `{"app":"c1"}`), script.Call("r_echo", `{"app":"c1"}`), script.Text("refused"), script.Text("ran")))

	first, err := ai.Run[string](t.Context(), retry, agent(), ai.User("again"))
	if err != nil || first.Pause == nil {
		t.Fatal(first, err)
	}

	second, err := ai.Run[string](t.Context(), retry, agent(), ai.User("again"))
	if err != nil || second.Pause == nil || second.Pause.Calls[0].ID != first.Pause.Calls[0].ID || digestCount(t, app.DB) != 3 {
		t.Fatalf("retried: %+v %v, %d digests", second, err, digestCount(t, app.DB))
	}

	if _, err := db.Exec(t.Context(), app.DB, `UPDATE mcp_agent_digests SET digest = 'old' WHERE pause_id = $1`, first.Pause.ID); err != nil {
		t.Fatal(err)
	}

	before = ran.Load()
	call := first.Pause.Calls[0].ID
	if _, err := ai.Resume[string](t.Context(), retry, agent(), first.Pause.ID, map[string]ai.Decision{call: {Approved: true}}); err != nil || ran.Load() != before {
		t.Fatalf("older pause: %v, %d runs", err, ran.Load()-before)
	}

	if res, err := ai.Resume[string](t.Context(), retry, agent(), second.Pause.ID, map[string]ai.Decision{call: {Approved: true}}); err != nil || res.Text != "ran" || ran.Load() != before+1 || digestCount(t, app.DB) != 1 {
		t.Fatalf("newer pause: %+v %v, %d runs, %d digests", res, err, ran.Load()-before, digestCount(t, app.DB))
	}
}

// testResumeStuck checks a resume that must list its tools again on a
// server that does not answer ends with the turn's time, its caller or the
// app's shutdown: no model call, no run, and the pause still waits, so the
// same resume runs once the server answers.
func (s *suite) testResumeStuck(t testing.TB) {
	// A remote server that answers nothing while stuck. Its fixed settings
	// and tool cannot fail here.
	remote := apptest.New(t, quiet(t), map[string]any{"Name": "remote", "MCPRate": 0, "AppKey": config.NewSecret(crypt.NewKey())})
	srv, _ := mcp.Open(t.Context(), remote)
	t.Cleanup(func() { srv.Close() })
	var ran atomic.Int32
	_ = srv.Tools(mcp.Func("echo", "Echo.", func(_ context.Context, in appIn) (appIn, error) {
		ran.Add(1)

		return in, nil
	}))
	r, _ := web.New(web.DefaultConfig(), quiet(t))
	r.Handle("POST /mcp", srv.Handler(), auth.Middleware(token.New(config.NewSecret("tok-0123456789abcdef0123456789abcdef"), "u1")), auth.Required)

	// asked hears of each request that finds it stuck.
	var stuck atomic.Bool
	asked := make(chan struct{}, 16)
	gate := http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if stuck.Load() {
			asked <- struct{}{}
			<-req.Context().Done()

			return
		}

		r.ServeHTTP(w, req)
	})

	// The app. used returns an agent whose tools, from a client of their
	// own that keeps no list, ended a turn: the next must list them again.
	app := s.appOn(t, nil)
	const url = "https://remote.test/mcp"
	used := func(m *script.Model) (ai.Agent, *ai.Client, *ai.Result[string]) {
		c, _ := mcp.Connect(t.Context(), app, url, mcp.Over(mcp.Handler(gate)), mcp.Token(oauth.Static(url, config.NewSecret("tok-0123456789abcdef0123456789abcdef"))),
			mcp.Configure(func(cfg *mcp.ClientConfig) { cfg.MaxTTL = 0 }))
		t.Cleanup(func() { c.Close() })
		tools, err := c.AgentTools(t.Context(), mcp.Expose{Prefix: "r"})
		if err != nil {
			t.Fatal(err)
		}

		agent := ai.Agent{Owner: "u1", Tools: tools}
		aic, _ := ai.NewClient(app, m)
		res, err := ai.Run[string](t.Context(), aic, agent, ai.User("go"))
		if err != nil {
			t.Fatal(err)
		}

		return agent, aic, res
	}

	// One turn pauses.
	agent, aic, res := used(script.New(script.Call("r_echo", `{"app":"a1"}`), script.Text("done")))
	if res.Pause == nil {
		t.Fatalf("run = %+v", res)
	}

	id := res.Pause.ID
	yes := map[string]ai.Decision{res.Pause.Calls[0].ID: {Approved: true}}
	for _, tc := range []struct {
		name    string
		timeout time.Duration
		stop    func(shut, cancel func())
		want    error
	}{
		{"timeout", 200 * time.Millisecond, func(_, _ func()) {}, context.DeadlineExceeded},
		{"shutdown", time.Minute, func(shut, _ func()) { shut() }, ai.ErrShutdown},
		{"caller", time.Minute, func(_, cancel func()) { cancel() }, context.Canceled},
	} {
		other, _, _ := used(script.New(script.Text("ok")))
		stuck.Store(true)
		up, shut := context.WithCancel(t.Context())
		ctx, cancel := context.WithCancel(t.Context())
		timed := apptest.New(t, quiet(t), map[string]any{"AIDriver": "script", "AIModel": "m", "AITimeout": tc.timeout})
		timed.DB = app.DB
		short, err := ai.Open(up, timed)
		if err != nil {
			t.Fatal(err)
		}

		done := make(chan error, 1)
		go func() {
			_, err := ai.Resume[string](ctx, short, other, id, yes)
			done <- err
		}()

		// Stop it once it waits on the server; one that ended before that
		// fails below.
		select {
		case <-asked:
			tc.stop(shut, cancel)
			err = <-done
		case err = <-done:
		}

		shut()
		cancel()
		stuck.Store(false)
		p, perr := aic.Pause(t.Context(), id)
		if !errors.Is(err, tc.want) || perr != nil || p.State != ai.Waiting || ran.Load() != 0 {
			t.Fatalf("%s = %v, pause %s %v, %d runs", tc.name, err, p.State, perr, ran.Load())
		}
	}

	// The server answers again: the same resume runs the call once.
	if res, err := ai.Resume[string](t.Context(), aic, agent, id, yes); err != nil || res.Text != "done" || ran.Load() != 1 {
		t.Fatalf("resumed = %+v %v, %d runs", res, err, ran.Load())
	}
}

// testRestartWaits checks that the real client, in memory on the app's
// router and with a user's API key, gets the approval answer of a gated tool.
func (s *suite) testRestartWaits(t testing.TB) {
	// The setup: the app's database with its migrations, the memory rate
	// limiter, one user with an API key.
	app := s.appOn(t, map[string]any{"APIKeyPrefix": "sk"})
	keys, err := apikey.Open(t.Context(), app)
	if err != nil {
		t.Fatal(err)
	}

	_, key, err := keys.Create(t.Context(), app.DB, "u1", apikey.Options{Name: "test", Scopes: []string{"apps:write"}})
	if err != nil {
		t.Fatal(err)
	}

	// The server: restart_app waits for a person, revoked keys are not
	// live. Its fixed settings and tool cannot fail here.
	srv, _ := mcp.Open(t.Context(), app, mcp.Live("apikey", alive))
	t.Cleanup(func() { srv.Close() })
	restart := mcp.Func("restart_app", "Restart an app.", echo)
	restart.Approval, restart.Scopes = ai.Always, []string{"apps:write"}
	_ = srv.Tools(restart)

	app.Web.Handle("POST /mcp", srv.Handler(), auth.Middleware(keys), auth.Required)

	// The client calls it.
	const url = "https://example.test/mcp"
	c, _ := mcp.Connect(t.Context(), app, url, mcp.Over(mcp.Handler(app.Web)),
		mcp.Token(oauth.Static(url, config.NewSecret(key))))

	res, err := c.Call(t.Context(), "restart_app", map[string]any{"app": "a1"})
	if err != nil {
		t.Fatal(err)
	}

	// A client without URL input gets a tool error naming the approval.
	if !res.IsError || !strings.Contains(res.Content[0].Text, "approval") {
		t.Fatalf("restart: want the approval answer, got %+v", res)
	}
}

// alive is a Live check that finds every credential live.
func alive(context.Context, string) (bool, error) { return true, nil }

// echo is a tool's run that returns its input.
func echo(_ context.Context, in appIn) (appIn, error) { return in, nil }
