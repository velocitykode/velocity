// Package mcptest is the suite mcp's approvals pass on both db engines.
// Only the drivers' tests import it.
package mcptest

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.vel.build/velocity/ai"
	"go.vel.build/velocity/auth"
	_ "go.vel.build/velocity/cache/memory"
	"go.vel.build/velocity/config"
	"go.vel.build/velocity/crypt"
	"go.vel.build/velocity/db"
	"go.vel.build/velocity/event"
	"go.vel.build/velocity/internal/apptest"
	"go.vel.build/velocity/internal/authctx"
	"go.vel.build/velocity/internal/dbhook"
	"go.vel.build/velocity/internal/mcphook"
	"go.vel.build/velocity/internal/testkit"
	"go.vel.build/velocity/log"
	"go.vel.build/velocity/mcp"
	"go.vel.build/velocity/problem"
	_ "go.vel.build/velocity/storage/local"
)

// Open returns the URL of a new, empty database for one test.
type Open func(t testing.TB) string

// Run runs the suite, each test as a subtest, on the databases open names.
// Its tests listen to events and move the approvals' clock, so none runs
// in parallel.
func Run(t *testing.T, open Open) {
	s := start(t, open)
	for name, test := range s.tests() {
		t.Run(name, func(t *testing.T) { test(t) })
	}
}

// start writes the table's migration files for the suite's databases.
func start(t testing.TB, open Open) *suite {
	t.Helper()
	s := &suite{open: open, dir: t.TempDir()}
	if _, err := mcphook.Table(t.Context(), nil, s.dir); err != nil {
		t.Fatal(err)
	}

	return s
}

// tests returns the suite's tests by name.
func (s *suite) tests() map[string]func(t testing.TB) {
	return map[string]func(t testing.TB){
		"Table":      s.testTable,
		"Ask":        s.testAsk,
		"Cap":        s.testCap,
		"CapRace":    s.testCapRace,
		"URL":        s.testURL,
		"Keyed":      s.testKeyed,
		"Unkeyed":    s.testUnkeyed,
		"Live":       s.testLive,
		"Authorize":  s.testAuthorize,
		"Deny":       s.testDeny,
		"Races":      s.testRaces,
		"InDoubt":    s.testInDoubt,
		"Expiry":     s.testExpiry,
		"Elsewhere":  s.testElsewhere,
		"DBErrors":   s.testDBErrors,
		"Changed":    s.testChanged,
		"Gate":       s.testGate,
		"Credential": s.testCredential,
		"Unknown":    s.testUnknown,
		"Lapse":      s.testLapse,
		"Stored":     s.testStored,
		"Agent":      s.testAgentDigests,
		"NoDigests":  s.testNoDigests,
		"Restart":    s.testRestartWaits,
		"Resume":     s.testResumeStuck,
	}
}

// suite holds what each test opens its database with.
type suite struct {
	open Open
	// dir holds the table's migration files.
	dir string
}

// env is one test's database, server and tools.
type env struct {
	d     *db.DB
	srv   *mcp.Server
	clock *testkit.Clock
	// ran counts the runs of restart; last is its last run's answer.
	ran  atomic.Int32
	mu   sync.Mutex
	last restarted
	// refuse makes Authorize refuse.
	refuse atomic.Bool
	// lives counts the Live checks.
	lives atomic.Int32
	// hide makes Allow refuse restart, and allowErr makes it fail; extra
	// are scopes restart needs beyond apps:write on servers opened after.
	hide, allowErr atomic.Bool
	extra          []string
	// hangup, when set, is called by restart of app hangup: the approver
	// leaving mid-run.
	hangup func()
}

// appIn and restarted are restart's input and output.
type appIn struct {
	App string `json:"app"`
}

type restarted struct {
	App    string   `json:"app"`
	Call   string   `json:"call"`
	User   string   `json:"user"`
	Via    string   `json:"via"`
	Scopes []string `json:"scopes"`
}

// approveURL is the approval page of the suite's apps.
const approveURL = "https://app.example.com/approvals/"

// migrated returns a new database with the table, closed when t ends.
func (s *suite) migrated(t testing.TB) *db.DB {
	t.Helper()
	d := s.openDB(t, s.open(t))
	if _, err := db.Migrate(t.Context(), d, os.DirFS(s.dir)); err != nil {
		t.Fatal(err)
	}

	return d
}

// openDB opens url, closed when t ends.
func (s *suite) openDB(t testing.TB, url string) *db.DB {
	t.Helper()
	dbs := db.DefaultConfig()
	dbs.URL = config.NewSecret(url)
	d, err := dbhook.Open.(func(context.Context, db.Config) (*db.DB, error))(t.Context(), dbs)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { d.Close() })

	return d
}

// setup opens a new database with the table and a server on it, with
// restart (gated, apps:write), quick (gated, a 1s Timeout, fails for app
// boom) and Live checks for apikey (ids ok, no and err) and oauth.
func (s *suite) setup(t testing.TB, fields map[string]any) *env {
	t.Helper()
	e := &env{d: s.migrated(t)}
	e.clock = testkit.FakeClock(t, &mcphook.Now)
	e.srv = e.open(t, fields, true)

	return e
}

// open opens a server named shop on e's database; with tools, it has
// restart and quick.
func (e *env) open(t testing.TB, fields map[string]any, tools bool) *mcp.Server {
	t.Helper()
	all := map[string]any{"Name": "shop", "MCPRate": 0, "AppKey": config.NewSecret(crypt.NewKey()), "MCPApproveURL": approveURL, "MCPMaxWaiting": 3, "MCPMaxResult": 400}
	maps.Copy(all, fields)

	// A fixed, valid config cannot fail here.
	lg, _ := log.NewWriter(log.Config{Format: "text", Level: "debug"}, io.Discard)

	app := apptest.New(t, lg, all)
	app.DB = e.d
	live := func(_ context.Context, id string) (bool, error) {
		e.lives.Add(1)
		switch id {
		case "ok":
			return true, nil
		case "err":
			return false, errors.New("key store down")
		case "slow":
			e.clock.Add(25 * time.Hour)

			return true, nil
		}

		return false, nil
	}

	allow := func(context.Context) (func(mcp.Feature) bool, error) {
		if e.allowErr.Load() {
			return nil, errors.New("allow down")
		}

		return func(f mcp.Feature) bool { return !e.hide.Load() || f.Name != "restart" }, nil
	}

	srv, err := mcp.Open(t.Context(), app, mcp.Live("apikey", live), mcp.Live("oauth", live), mcp.Allow(allow))
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { srv.Close() })
	if !tools {
		return srv
	}

	run := func(ctx context.Context, in appIn) (restarted, error) {
		e.ran.Add(1)
		if in.App == "boom" {
			return restarted{}, problem.New(problem.Unavailable, "platform down")
		}

		if in.App == "hangup" {
			e.hangup()
		}

		c, _ := ai.CallOf(ctx)
		u, _ := auth.UserOf(ctx)
		cl, _ := authctx.Caller(ctx).(auth.Caller)
		r := restarted{App: in.App, Call: c.ID, User: u, Via: cl.Via}
		r.Scopes, _ = auth.Scopes((&http.Request{}).WithContext(ctx))
		e.mu.Lock()
		e.last = r
		e.mu.Unlock()

		return r, nil
	}

	restart := mcp.Func("restart", "Restart an app.", run)
	restart.Approval, restart.Scopes = ai.Always, append([]string{"apps:write"}, e.extra...)
	restart.Authorize = func(context.Context, ai.ToolCall) error {
		if e.refuse.Load() {
			return problem.New(problem.Forbidden, "not your app")
		}

		return nil
	}

	quick := mcp.Func("quick", "", run)
	quick.Approval, quick.Timeout = ai.Always, time.Second
	hang := mcp.Func("hang", "", func(ctx context.Context, in appIn) (restarted, error) {
		e.ran.Add(1)
		if in.App == "panic" {
			panic("acted, then fell over")
		}

		<-ctx.Done()

		return restarted{}, ctx.Err()
	})
	hang.Approval, hang.Timeout = ai.Always, 10*time.Millisecond
	if err := srv.Tools(restart, quick, hang); err != nil {
		t.Fatal(err)
	}

	return srv
}

// agent returns ctx serving user through an agent whose credential is via.
func agent(ctx context.Context, user, via string) context.Context {
	return authctx.With(ctx, user, auth.Caller{Kind: auth.KindAgent, ID: "bot", For: user, Via: via}, []string{"apps:write"})
}

// result is a tools/call reply as the suite reads it.
type result struct {
	Type     string         `json:"resultType"`
	Requests jsontext.Value `json:"inputRequests"`
	State    string         `json:"requestState"`
	Content  []mcp.Content  `json:"content"`
	IsError  bool           `json:"isError"`
	Struct   jsontext.Value `json:"structuredContent"`
	Err      *mcp.Error     `json:"-"`
}

// text returns the result's first text.
func (r result) text() string {
	if len(r.Content) == 0 {
		return ""
	}

	return r.Content[0].Text
}

// call calls tool with args on srv as ctx serves, declaring caps, with
// callID as build.vel/callId when set and extra params.
func call(t testing.TB, ctx context.Context, srv *mcp.Server, caps, tool, args, callID, extra string) result {
	t.Helper()
	meta := `"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientCapabilities":` + caps
	if callID != "" {
		meta += `,"build.vel/callId":"` + callID + `"`
	}

	b := mcphook.Serve(ctx, srv, fmt.Appendf(nil, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"_meta":{%s},"name":%q,"arguments":%s%s}}`, meta, tool, args, extra))
	var w struct {
		Result result     `json:"result"`
		Error  *mcp.Error `json:"error"`
	}
	if err := json.Unmarshal(b, &w); err != nil {
		t.Fatalf("reply %s: %v", b, err)
	}

	w.Result.Err = w.Error

	return w.Result
}

// ask calls restart for user u1 through API key ok, headless.
func (e *env) ask(t testing.TB, app, callID string) result {
	t.Helper()

	return call(t, agent(t.Context(), "u1", "apikey:ok"), e.srv, `{}`, "restart", `{"app":"`+app+`"}`, callID, "")
}

// idOf returns the approval ID a waiting answer names.
func idOf(t testing.TB, r result) string {
	t.Helper()
	_, rest, ok := strings.Cut(r.text(), "(approval ")
	id, _, _ := strings.Cut(rest, ")")
	if !ok || !r.IsError || len(id) != 26 || strings.Contains(r.text(), "http") {
		t.Fatalf("not a waiting answer: %+v %v", r, r.Err)
	}

	return id
}

// state returns approval id's state as Approval reads it.
func (e *env) state(t testing.TB, id string) ai.State {
	t.Helper()
	a, err := e.srv.Approval(t.Context(), id, "u1")
	if err != nil {
		t.Fatal(err)
	}

	return a.State
}

func (s *suite) testTable(t testing.TB) {
	// Written once; a second time writes nothing; a missing folder fails.
	dir := t.TempDir()
	wrote, err := mcphook.Table(t.Context(), nil, dir)
	if err != nil || len(wrote) != 4 || !strings.HasSuffix(wrote[0], "_mcp_approvals_1.postgres.sql") || !strings.HasSuffix(wrote[2], "_mcp_approvals_2.postgres.sql") {
		t.Fatalf("Table = %v %v", wrote, err)
	}

	if wrote, err := mcphook.Table(t.Context(), nil, dir); err != nil || len(wrote) != 0 {
		t.Fatalf("Table again = %v %v", wrote, err)
	}

	if _, err := mcphook.Table(t.Context(), nil, filepath.Join(dir, "none")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("Table into no folder = %v", err)
	}

	// A database with the table mcp made passes; one with no table too.
	if _, err := mcphook.Table(t.Context(), s.migrated(t), t.TempDir()); err != nil {
		t.Fatal(err)
	}

	empty := s.openDB(t, s.open(t))
	if _, err := mcphook.Table(t.Context(), empty, t.TempDir()); err != nil {
		t.Fatal(err)
	}

	// A table of the app's own is refused, nothing written.
	if _, err := db.Exec(t.Context(), empty, `CREATE TABLE mcp_approvals (id text PRIMARY KEY)`); err != nil {
		t.Fatal(err)
	}

	out := t.TempDir()
	if _, err := mcphook.Table(t.Context(), empty, out); err == nil || !strings.HasPrefix(err.Error(), "mcp table: this database already has") {
		t.Fatalf("Table on a clash = %v", err)
	}

	if names, _ := os.ReadDir(out); len(names) != 0 {
		t.Fatalf("wrote %d files", len(names))
	}
}

func (s *suite) testAsk(t testing.TB) {
	var asked testkit.Got[mcp.ApprovalAsked]
	stop := testkit.Events(t, asked.Listener())
	e := s.setup(t, nil)

	// The first try stores the call and answers with its ID, no URL; the
	// tool has not run. The same call finds the same row.
	r := e.ask(t, "x\u202e\u0430\u200b", "")
	id := idOf(t, r)
	if again := idOf(t, e.ask(t, "x\u202e\u0430\u200b", "")); again != id || e.ran.Load() != 0 {
		t.Fatalf("second try = %s, ran %d", again, e.ran.Load())
	}

	// A second call of the same owner waits too, but asks no one again.
	e.clock.Add(time.Second)
	id2 := idOf(t, e.ask(t, "b", ""))

	// The approval shows the call, hidden runes escaped.
	a, err := e.srv.Approval(t.Context(), id, "u1")
	if err != nil {
		t.Fatal(err)
	}

	if a.Input != `{"app":"x\u202e\u0430\u200b"}` || a.Tool != "restart" || a.Owner != "u1" || a.State != ai.Waiting || a.Caller.Via != "apikey:ok" || a.Caller.Kind != "agent" || !a.Expires.Equal(e.clock.T.Add(-time.Second).Add(24*time.Hour)) {
		t.Fatalf("approval = %+v", a)
	}

	// Pending, newest first; another owner sees none and finds none.
	p, err := e.srv.Pending(t.Context(), "u1")
	if err != nil || len(p) != 2 || p[0].ID != id2 || p[1].ID != id {
		t.Fatalf("pending = %+v %v", p, err)
	}

	if p, _ := e.srv.Pending(t.Context(), "u2"); len(p) != 0 {
		t.Fatalf("u2 pending = %+v", p)
	}

	if _, err := e.srv.Approval(t.Context(), id, "u2"); !errors.Is(err, mcp.ErrNoApproval) {
		t.Fatalf("u2 approval = %v", err)
	}

	if err := e.srv.Decide(t.Context(), id, "u2", ai.Decision{Approved: true}); !errors.Is(err, mcp.ErrNoApproval) {
		t.Fatalf("u2 decide = %v", err)
	}

	// Another user's same call is another approval, and asks them.
	other := call(t, agent(t.Context(), "u2", "apikey:ok"), e.srv, `{}`, "restart", `{"app":"b"}`, "", "")
	if idOf(t, other) == id2 {
		t.Fatal("two owners share an approval")
	}

	stop()
	got := asked.List()
	if len(got) != 2 || got[0] != (mcp.ApprovalAsked{Server: "shop", Owner: "u1", Tool: "restart", ID: id}) || got[1].Owner != "u2" {
		t.Fatalf("asked = %+v", got)
	}
}

func (s *suite) testCap(t testing.TB) {
	e := s.setup(t, nil)
	for i := range 3 {
		idOf(t, e.ask(t, fmt.Sprint(i), ""))
	}

	// At MaxWaiting a new call is refused and stored nowhere.
	if r := e.ask(t, "more", ""); !r.IsError || !strings.Contains(r.text(), "3 calls waiting") {
		t.Fatalf("over the cap = %+v", r)
	}

	if p, _ := e.srv.Pending(t.Context(), "u1"); len(p) != 3 {
		t.Fatalf("pending = %d", len(p))
	}

	// Arguments over MaxResult are refused the same way.
	if r := e.ask(t, strings.Repeat("a", 500), ""); !r.IsError || !strings.Contains(r.text(), "takes at most 400") {
		t.Fatalf("oversize = %+v", r)
	}
}

// testCapRace checks that a call sent while another call of the same owner
// is between its count and its insert never passes MaxWaiting, and that two
// first calls ask the owner once.
func (s *suite) testCapRace(t testing.TB) {
	var g guard
	var asked testkit.Got[mcp.ApprovalAsked]
	stop := testkit.Events(t, g.listener(), asked.Listener())
	e := s.setup(t, nil)

	// race pauses the next insert while second runs whole, or waits on
	// the paused call where the engine needs it to.
	// When first fails before its insert, the pause never comes: second then
	// runs after it, so race never waits on a call that did not start.
	race := func(first, second func()) {
		done := make(chan struct{})
		var paused atomic.Bool
		g.once("INSERT INTO mcp_approvals", func() {
			paused.Store(true)
			go func() {
				defer close(done)
				second()
			}()

			select {
			case <-done:
			case <-time.After(300 * time.Millisecond):
			}
		})
		first()
		if !paused.Load() {
			second()
			return
		}

		<-done
	}

	// Two first calls of u2: the owner is asked once.
	u2 := func(app string) func() {
		return func() {
			call(t, agent(t.Context(), "u2", "apikey:ok"), e.srv, `{}`, "restart", `{"app":"`+app+`"}`, "", "")
		}
	}

	race(u2("a"), u2("b"))

	// Two first tries of one unkeyed call of u3: one approval, which both
	// name.
	tries := make([]result, 2)
	u3 := func(i int) func() {
		return func() {
			tries[i] = call(t, agent(t.Context(), "u3", "apikey:ok"), e.srv, `{}`, "restart", `{"app":"same"}`, "", "")
		}
	}

	race(u3(0), u3(1))
	ids := []string{idOf(t, tries[0]), idOf(t, tries[1])}
	if p, _ := e.srv.Pending(t.Context(), "u3"); ids[0] != ids[1] || len(p) != 1 || p[0].ID != ids[0] {
		t.Fatalf("two tries of one call = %v, pending %+v", ids, p)
	}

	// u1 at two waiting calls sends two more at once: one is refused.
	idOf(t, e.ask(t, "a", ""))
	idOf(t, e.ask(t, "b", ""))
	race(func() { e.ask(t, "c", "") }, func() { e.ask(t, "d", "") })
	stop()

	n, err := db.Query[int64](t.Context(), e.d, `SELECT COUNT(*) FROM mcp_approvals WHERE owner = 'u1' AND state = 'waiting'`)
	if err != nil || n[0] != 3 {
		t.Fatalf("u1 waiting rows = %v %v, want MaxWaiting 3", n, err)
	}

	u2asks := 0
	for _, a := range asked.List() {
		if a.Owner == "u2" {
			u2asks++
		}
	}

	if u2asks != 1 {
		t.Fatalf("u2 asked %d times", u2asks)
	}
}

func (s *suite) testURL(t testing.TB) {
	e := s.setup(t, nil)
	ctx := agent(t.Context(), "u1", "apikey:ok")

	// A client with URL input gets the approval page to open.
	r := call(t, ctx, e.srv, `{"elicitation":{"url":{}}}`, "restart", `{"app":"a"}`, "", "")
	var reqs map[string]struct {
		Params struct {
			Mode          string `json:"mode"`
			URL           string `json:"url"`
			ElicitationID string `json:"elicitationId"`
		} `json:"params"`
	}
	_ = json.Unmarshal(r.Requests, &reqs)
	p := reqs["approval"].Params
	if r.Type != "input_required" || p.Mode != "url" || p.URL != approveURL+p.ElicitationID || len(p.ElicitationID) != 26 {
		t.Fatalf("url answer = %+v %s", r, r.Requests)
	}

	// Its retry, still waiting, gets the headless answer, not the page again.
	retry := call(t, ctx, e.srv, `{"elicitation":{"url":{}}}`, "restart", `{"app":"a"}`, "", `,"requestState":"`+r.State+`","inputResponses":{"approval":{"action":"accept"}}`)
	if idOf(t, retry) != p.ElicitationID {
		t.Fatalf("retry = %+v", retry)
	}

	// No ApproveURL: headless.
	plain := e.open(t, map[string]any{"MCPApproveURL": "", "MCPName": "plain"}, true)
	idOf(t, call(t, ctx, plain, `{"elicitation":{"url":{}}}`, "restart", `{"app":"a"}`, "", ""))
}

func (s *suite) testKeyed(t testing.TB) {
	e := s.setup(t, nil)
	id := idOf(t, e.ask(t, "a", "c1"))

	// A retry with the call ID, while it waits, names the same approval.
	if again := idOf(t, e.ask(t, "a", "c1")); again != id {
		t.Fatalf("keyed retry = %s, want %s", again, id)
	}

	// Approving runs the call once, as the caller that asked, under the
	// approval's ID.
	if err := e.srv.Decide(t.Context(), id, "u1", ai.Decision{Approved: true}); err != nil {
		t.Fatal(err)
	}

	if e.ran.Load() != 1 || e.last.Call != id || e.last.User != "u1" || e.last.Via != "apikey:ok" || fmt.Sprint(e.last.Scopes) != "[apps:write]" || e.state(t, id) != ai.Done {
		t.Fatalf("run = %d %+v", e.ran.Load(), e.last)
	}

	// Every retry with the call ID gets the result; nothing runs again.
	for range 2 {
		if r := e.ask(t, "a", "c1"); r.IsError || !strings.Contains(r.text(), `"call":"`+id+`"`) {
			t.Fatalf("retry = %+v", r)
		}
	}

	if e.ran.Load() != 1 {
		t.Fatalf("ran %d", e.ran.Load())
	}

	// A second answer is refused, by the owner too.
	if err := e.srv.Decide(t.Context(), id, "u1", ai.Decision{Approved: true}); !errors.Is(err, mcp.ErrDecided) {
		t.Fatalf("second Decide = %v", err)
	}

	// The tool's own Timeout bounds a quick tool; its error is the
	// client's to read.
	q := idOf(t, call(t, agent(t.Context(), "u1", "apikey:ok"), e.srv, `{}`, "quick", `{"app":"boom"}`, "c2", ""))
	if err := e.srv.Decide(t.Context(), q, "u1", ai.Decision{Approved: true}); err != nil {
		t.Fatal(err)
	}

	if r := call(t, agent(t.Context(), "u1", "apikey:ok"), e.srv, `{}`, "quick", `{"app":"boom"}`, "c2", ""); !r.IsError || r.text() != "platform down" {
		t.Fatalf("quick = %+v", r)
	}
}

func (s *suite) testUnkeyed(t testing.TB) {
	e := s.setup(t, nil)
	id := idOf(t, e.ask(t, "a", ""))
	if err := e.srv.Decide(t.Context(), id, "u1", ai.Decision{Approved: true}); err != nil {
		t.Fatal(err)
	}

	// The run has a fresh ID; one try gets the result, the next starts a
	// new approval, and the tool never runs twice.
	if e.last.Call == id || len(e.last.Call) != 26 {
		t.Fatalf("run ID = %s", e.last.Call)
	}

	if r := e.ask(t, "a", ""); r.IsError {
		t.Fatalf("first retry = %+v", r)
	}

	again := idOf(t, e.ask(t, "a", ""))
	if again == id || e.ran.Load() != 1 || e.state(t, again) != ai.Waiting {
		t.Fatalf("second retry = %s, ran %d", again, e.ran.Load())
	}

	// The new approval has its own ID: the old one, its result taken, is
	// unknown to every reader and never opens the new one.
	if a, err := e.srv.Approval(t.Context(), id, "u1"); !errors.Is(err, mcp.ErrNoApproval) {
		t.Fatalf("old Approval = %+v %v", a, err)
	}

	if err := e.srv.Decide(t.Context(), id, "u1", ai.Decision{Approved: true}); !errors.Is(err, mcp.ErrNoApproval) || e.ran.Load() != 1 || e.state(t, again) != ai.Waiting {
		t.Fatalf("old Decide = %v, ran %d", err, e.ran.Load())
	}

	if p, _ := e.srv.Pending(t.Context(), "u1"); len(p) != 1 || p[0].ID != again {
		t.Fatalf("pending = %+v", p)
	}

	// Its retries while it waits find it under the same ID.
	if r := e.ask(t, "a", ""); idOf(t, r) != again {
		t.Fatalf("retry of the new approval = %+v", r)
	}
}

func (s *suite) testLive(t testing.TB) {
	e := s.setup(t, nil)
	for _, c := range []struct{ name, via string }{
		{"session with no check", "session"},
		{"federated token", "oauth"},
		{"empty id", "apikey:"},
		{"revoked key", "apikey:no"},
		{"revoked grant", "oauth:revoked"},
		{"unscoped session", "session:u1"},
	} {
		r := call(t, agent(t.Context(), "u1", c.via), e.srv, `{}`, "restart", `{"app":"`+c.name+`"}`, "", "")
		id := idOf(t, r)
		if err := e.srv.Decide(t.Context(), id, "u1", ai.Decision{Approved: true}); !errors.Is(err, mcp.ErrNotLive) {
			t.Fatalf("%s: Decide = %v", c.name, err)
		}

		if e.state(t, id) != ai.Failed || e.ran.Load() != 0 {
			t.Fatalf("%s: state %s, ran %d", c.name, e.state(t, id), e.ran.Load())
		}

		// The client's next try reads the refusal.
		if r := call(t, agent(t.Context(), "u1", c.via), e.srv, `{}`, "restart", `{"app":"`+c.name+`"}`, "", ""); !strings.Contains(r.text(), "no longer known to be live") {
			t.Fatalf("%s: retry = %+v", c.name, r)
		}
	}

	// A check that errs leaves the approval waiting, nothing run; a later
	// Decide may still answer it.
	r := call(t, agent(t.Context(), "u1", "apikey:err"), e.srv, `{}`, "restart", `{"app":"e"}`, "", "")
	id := idOf(t, r)
	if err := e.srv.Decide(t.Context(), id, "u1", ai.Decision{Approved: true}); err == nil || !strings.Contains(err.Error(), "key store down") || errors.Is(err, mcp.ErrNotLive) {
		t.Fatalf("Decide = %v", err)
	}

	if e.state(t, id) != ai.Waiting || e.ran.Load() != 0 {
		t.Fatalf("state %s, ran %d", e.state(t, id), e.ran.Load())
	}

	if err := e.srv.Decide(t.Context(), id, "u1", ai.Decision{}); err != nil {
		t.Fatal(err)
	}
}

func (s *suite) testAuthorize(t testing.TB) {
	e := s.setup(t, nil)

	// A call Authorize refuses stores nothing.
	e.refuse.Store(true)
	if r := e.ask(t, "a", ""); !r.IsError || r.text() != "not your app" {
		t.Fatalf("refused = %+v", r)
	}

	if p, _ := e.srv.Pending(t.Context(), "u1"); len(p) != 0 {
		t.Fatalf("pending = %+v", p)
	}

	// Authorize runs again at Decide, on today's data: refused, nothing
	// runs and the client reads why.
	e.refuse.Store(false)
	id := idOf(t, e.ask(t, "a", "c1"))
	e.refuse.Store(true)
	if err := e.srv.Decide(t.Context(), id, "u1", ai.Decision{Approved: true}); !errors.Is(err, problem.Forbidden) {
		t.Fatalf("Decide = %v", err)
	}

	e.refuse.Store(false)
	if r := e.ask(t, "a", "c1"); e.ran.Load() != 0 || r.text() != "not your app" || e.state(t, id) != ai.Failed {
		t.Fatalf("retry = %+v, ran %d", r, e.ran.Load())
	}
}

func (s *suite) testDeny(t testing.TB) {
	e := s.setup(t, nil)
	id := idOf(t, e.ask(t, "a", "c1"))
	if err := e.srv.Decide(t.Context(), id, "u1", ai.Decision{Reason: "not today"}); err != nil {
		t.Fatal(err)
	}

	if r := e.ask(t, "a", "c1"); !r.IsError || r.text() != "The user denied this call. Their reason: not today" || e.ran.Load() != 0 {
		t.Fatalf("denied = %+v", r)
	}

	// Without a reason; and the owner signed in may answer, another user
	// or an agent may not.
	id2 := idOf(t, e.ask(t, "b", ""))
	session := func(user string) context.Context {
		return authctx.With(t.Context(), user, auth.Caller{Kind: auth.KindUser, ID: user, Via: "session"}, nil)
	}

	if err := e.srv.Decide(session("u2"), id2, "u1", ai.Decision{}); !errors.Is(err, problem.Forbidden) {
		t.Fatalf("Decide by u2 = %v", err)
	}

	if err := e.srv.Decide(agent(t.Context(), "u1", "apikey:ok"), id2, "u1", ai.Decision{}); !errors.Is(err, problem.Forbidden) {
		t.Fatalf("Decide by an agent = %v", err)
	}

	if err := e.srv.Decide(session("u1"), id2, "u1", ai.Decision{}); err != nil {
		t.Fatal(err)
	}

	if r := e.ask(t, "b", ""); r.text() != "The user denied this call." {
		t.Fatalf("denied = %+v", r)
	}
}

// guard refuses, or runs a func before, the statements holding a text.
type guard struct {
	mu     sync.Mutex
	refuse []string
	before map[string]func()
}

// set refuses statements holding any of texts; none refuses none.
func (g *guard) set(texts ...string) {
	g.mu.Lock()
	defer g.mu.Unlock()

	g.refuse = texts
}

// once runs f once, before the next statement holding text.
func (g *guard) once(text string, f func()) {
	g.mu.Lock()
	defer g.mu.Unlock()

	if g.before == nil {
		g.before = map[string]func(){}
	}

	g.before[text] = f
}

// listener returns the Before listener of g.
func (g *guard) listener() event.Event {
	return event.Before(func(_ context.Context, st db.Statement) error {
		g.mu.Lock()
		var run func()
		for text, f := range g.before {
			if strings.Contains(st.SQL, text) {
				run = f
				delete(g.before, text)
			}
		}

		refuse := false
		for _, text := range g.refuse {
			refuse = refuse || strings.Contains(st.SQL, text)
		}

		g.mu.Unlock()
		if run != nil {
			run()
		}

		if refuse {
			return errors.New("guard: refused")
		}

		return nil
	})
}

// must returns the func that fails t on a statement's error.
func must(t testing.TB) func(int64, error) {
	return func(_ int64, err error) {
		if err != nil {
			t.Fatal(err)
		}
	}
}

func (s *suite) testRaces(t testing.TB) {
	var g guard
	testkit.Events(t, g.listener())
	e := s.setup(t, nil)

	// Two Decides at once: one runs the call, the other is refused.
	id := idOf(t, e.ask(t, "a", "c1"))
	errs := make([]error, 2)
	var wg sync.WaitGroup
	for i := range errs {
		wg.Go(func() { errs[i] = e.srv.Decide(t.Context(), id, "u1", ai.Decision{Approved: true}) })
	}

	wg.Wait()
	refused := 0
	for _, err := range errs {
		if errors.Is(err, mcp.ErrDecided) || errors.Is(err, mcp.ErrInDoubt) {
			refused++
		}
	}

	if e.ran.Load() != 1 || refused != 1 {
		t.Fatalf("Decides = %v, ran %d", errs, e.ran.Load())
	}

	// A claim another answer beat; a denial another answer beat.
	id2 := idOf(t, e.ask(t, "b", "c2"))
	g.once("SET state = 'running'", func() {
		must(t)(db.Exec(t.Context(), e.d, `UPDATE mcp_approvals SET state = 'failed' WHERE id = $1`, id2))
	})
	if err := e.srv.Decide(t.Context(), id2, "u1", ai.Decision{Approved: true}); !errors.Is(err, mcp.ErrDecided) {
		t.Fatalf("lost claim = %v", err)
	}

	id3 := idOf(t, e.ask(t, "c", "c3"))
	g.once("SET state = 'failed'", func() {
		must(t)(db.Exec(t.Context(), e.d, `UPDATE mcp_approvals SET state = 'done' WHERE id = $1`, id3))
	})
	if err := e.srv.Decide(t.Context(), id3, "u1", ai.Decision{}); !errors.Is(err, mcp.ErrDecided) {
		t.Fatalf("lost denial = %v", err)
	}

	// An unkeyed result another try took: this try asks again, under a
	// new ID.
	id4 := idOf(t, e.ask(t, "d", ""))
	if err := e.srv.Decide(t.Context(), id4, "u1", ai.Decision{Approved: true}); err != nil {
		t.Fatal(err)
	}

	g.once("AND created_at = $4", func() { must(t)(db.Exec(t.Context(), e.d, `DELETE FROM mcp_approvals WHERE id = $1`, id4)) })
	if again := idOf(t, e.ask(t, "d", "")); again == id4 {
		t.Fatalf("lost take = %s, the taken approval's ID", again)
	}
}

func (s *suite) testInDoubt(t testing.TB) {
	var g guard
	testkit.Events(t, g.listener())
	e := s.setup(t, nil)

	// A run whose process died: claimed, never finished.
	id := idOf(t, e.ask(t, "a", "c1"))
	must(t)(db.Exec(t.Context(), e.d, `UPDATE mcp_approvals SET state = 'running', run_id = $1, claimed_at = $2 WHERE id = $3`, id, e.clock.T.UnixMilli(), id))
	if r := e.ask(t, "a", "c1"); !r.IsError || !strings.Contains(r.text(), "did not finish") {
		t.Fatalf("in doubt = %+v", r)
	}

	if err := e.srv.Decide(t.Context(), id, "u1", ai.Decision{Approved: true}); !errors.Is(err, mcp.ErrInDoubt) {
		t.Fatalf("Decide = %v", err)
	}

	// Settle waits past the tool's time and a minute; a running row never
	// lapses.
	if err := e.srv.Settle(t.Context(), id, "u1", true); !errors.Is(err, mcp.ErrInDoubt) {
		t.Fatalf("early Settle = %v", err)
	}

	e.clock.Add(30 * time.Hour)
	g.once("AND owner = $6 AND state = 'running'", func() {
		must(t)(db.Exec(t.Context(), e.d, `UPDATE mcp_approvals SET claimed_at = 1 WHERE id = $1`, id))
	})
	if err := e.srv.Settle(t.Context(), id, "u1", true); !errors.Is(err, mcp.ErrDecided) {
		t.Fatalf("lost Settle = %v", err)
	}

	if err := e.srv.Settle(t.Context(), id, "u1", true); err != nil {
		t.Fatal(err)
	}

	if r := e.ask(t, "a", "c1"); !strings.Contains(r.text(), "it ran") || e.state(t, id) != ai.Done {
		t.Fatalf("settled = %+v", r)
	}

	if err := e.srv.Settle(t.Context(), id, "u1", false); !errors.Is(err, mcp.ErrDecided) {
		t.Fatalf("second Settle = %v", err)
	}

	// A quick tool's own Timeout; settled as not run.
	q := idOf(t, call(t, agent(t.Context(), "u1", "apikey:ok"), e.srv, `{}`, "quick", `{"app":"q"}`, "c9", ""))
	must(t)(db.Exec(t.Context(), e.d, `UPDATE mcp_approvals SET state = 'running', run_id = $1, claimed_at = $2 WHERE id = $3`, q, e.clock.T.UnixMilli(), q))
	e.clock.Add(time.Minute + 2*time.Second)
	if err := e.srv.Settle(t.Context(), q, "u1", false); err != nil {
		t.Fatal(err)
	}

	if a, _ := e.srv.Approval(t.Context(), q, "u1"); a.State != ai.Failed {
		t.Fatalf("state = %s", a.State)
	}

	// Waiting and missing approvals are not in doubt.
	w := idOf(t, e.ask(t, "w", ""))
	if err := e.srv.Settle(t.Context(), w, "u1", true); !errors.Is(err, problem.Conflict) || errors.Is(err, mcp.ErrDecided) {
		t.Fatalf("Settle waiting = %v", err)
	}

	if err := e.srv.Settle(t.Context(), "nope", "u1", true); !errors.Is(err, mcp.ErrNoApproval) {
		t.Fatalf("Settle missing = %v", err)
	}
}

func (s *suite) testExpiry(t testing.TB) {
	var asked testkit.Got[mcp.ApprovalAsked]
	stop := testkit.Events(t, asked.Listener())
	e := s.setup(t, nil)
	id := idOf(t, e.ask(t, "a", ""))
	idOf(t, e.ask(t, "b", ""))

	// Past ApproveTTL it is gone to every reader.
	e.clock.Add(25 * time.Hour)
	if _, err := e.srv.Approval(t.Context(), id, "u1"); !errors.Is(err, mcp.ErrNoApproval) {
		t.Fatalf("Approval = %v", err)
	}

	if err := e.srv.Decide(t.Context(), id, "u1", ai.Decision{Approved: true}); !errors.Is(err, mcp.ErrNoApproval) {
		t.Fatalf("Decide = %v", err)
	}

	if err := e.srv.Settle(t.Context(), id, "u1", true); !errors.Is(err, mcp.ErrNoApproval) {
		t.Fatalf("Settle = %v", err)
	}

	if p, _ := e.srv.Pending(t.Context(), "u1"); len(p) != 0 {
		t.Fatalf("pending = %+v", p)
	}

	// The same call starts over under a new ID, and asks again; the trim
	// takes the other lapsed row.
	again := idOf(t, e.ask(t, "a", ""))
	if again == id {
		t.Fatalf("again = %s, the lapsed approval's ID", again)
	}

	rows, err := db.Query[string](t.Context(), e.d, `SELECT id FROM mcp_approvals`)
	if err != nil || len(rows) != 1 || rows[0] != again {
		t.Fatalf("rows = %v %v", rows, err)
	}

	stop()
	if len(asked.List()) != 2 {
		t.Fatalf("asked = %+v", asked.List())
	}
}

func (s *suite) testElsewhere(t testing.TB) {
	e := s.setup(t, nil)
	id := idOf(t, e.ask(t, "a", "c1"))

	// A server without the tool leaves it waiting for one that has it.
	bare := e.open(t, nil, false)
	if err := bare.Decide(t.Context(), id, "u1", ai.Decision{Approved: true}); err == nil || !strings.Contains(err.Error(), "does not have") {
		t.Fatalf("Decide = %v", err)
	}

	if e.state(t, id) != ai.Waiting {
		t.Fatal("not waiting")
	}

	// Its Settle uses the server's own Timeout.
	must(t)(db.Exec(t.Context(), e.d, `UPDATE mcp_approvals SET state = 'running', run_id = $1, claimed_at = $2 WHERE id = $3`, id, e.clock.T.UnixMilli(), id))
	e.clock.Add(5 * time.Minute)
	if err := bare.Settle(t.Context(), id, "u1", true); !errors.Is(err, mcp.ErrInDoubt) {
		t.Fatalf("Settle = %v", err)
	}

	e.clock.Add(time.Minute + time.Second)
	if err := bare.Settle(t.Context(), id, "u1", true); err != nil {
		t.Fatal(err)
	}

	// A server of another name sees none of shop's.
	if _, err := e.open(t, map[string]any{"MCPName": "other"}, false).Approval(t.Context(), id, "u1"); !errors.Is(err, mcp.ErrNoApproval) {
		t.Fatalf("other server = %v", err)
	}
}

func (s *suite) testDBErrors(t testing.TB) {
	var g guard
	testkit.Events(t, g.listener())
	e := s.setup(t, nil)
	waiting := idOf(t, e.ask(t, "a", "c1"))

	// Each statement that fails fails its call.
	for _, c := range []struct {
		sql string
		do  func() error
	}{
		{"SELECT id, owner", func() error { _, err := e.srv.Approval(t.Context(), waiting, "u1"); return err }},
		{"SELECT id, owner", func() error { _, err := e.srv.Pending(t.Context(), "u1"); return err }},
		{"SELECT id, owner", func() error { return e.srv.Decide(t.Context(), waiting, "u1", ai.Decision{}) }},
		{"SELECT id, owner", func() error { return e.srv.Settle(t.Context(), waiting, "u1", true) }},
		{"SET state = 'failed'", func() error { return e.srv.Decide(t.Context(), waiting, "u1", ai.Decision{}) }},
		{"SET state = 'running'", func() error { return e.srv.Decide(t.Context(), waiting, "u1", ai.Decision{Approved: true}) }},
		{"AND run_id = $6", func() error { return e.srv.Decide(t.Context(), waiting, "u1", ai.Decision{Approved: true}) }},
		{"AND owner = $6 AND state = 'running'", func() error { e.clock.Add(time.Hour); return e.srv.Settle(t.Context(), waiting, "u1", true) }},
	} {
		g.set(c.sql)
		if err := c.do(); err == nil || !strings.Contains(err.Error(), "guard: refused") {
			t.Errorf("%s: err = %v", c.sql, err)
		}

		g.set()
	}

	// A tools/call whose statements fail is a server error.
	done := idOf(t, e.ask(t, "d", ""))
	if err := e.srv.Decide(t.Context(), done, "u1", ai.Decision{Approved: true}); err != nil {
		t.Fatal(err)
	}

	fresh := func() { e.clock.Add(2 * time.Minute) }
	sqls := []string{"SELECT id, owner", "AND created_at = $4", "state <> 'running' AND expires_at <= $3", "WHERE id IN (SELECT", "SELECT COUNT(*)", "INSERT INTO mcp_approvals"}
	if e.d.Engine() == db.Postgres {
		sqls = append(sqls, "pg_advisory_xact_lock")
	}

	for _, sql := range sqls {
		fresh()
		g.set(sql)
		r := e.ask(t, "z"+sql, "")
		if sql == "AND created_at = $4" {
			r = e.ask(t, "d", "")
		}

		if r.Err == nil || r.Err.Code != -32603 {
			t.Errorf("%s: call = %+v", sql, r)
		}

		g.set()
	}
}

func (s *suite) testChanged(t testing.TB) {
	e := s.setup(t, nil)

	// A change in a transaction goes out once it commits.
	err := e.d.Tx(t.Context(), func(tx *db.Tx) error { return e.srv.Changed(t.Context(), tx, mcp.KindTool) })
	if err != nil {
		t.Fatal(err)
	}
}

func (s *suite) testGate(t testing.TB) {
	e := s.setup(t, nil)

	// Allow no longer passing the tool for the caller that asked: the
	// approval fails, nothing runs, and the client reads why.
	id := idOf(t, e.ask(t, "a", "c1"))
	e.hide.Store(true)
	if err := e.srv.Decide(t.Context(), id, "u1", ai.Decision{Approved: true}); !errors.Is(err, problem.Forbidden) {
		t.Fatalf("Decide with Allow refusing = %v", err)
	}

	if e.state(t, id) != ai.Failed || e.ran.Load() != 0 {
		t.Fatalf("state %s, ran %d", e.state(t, id), e.ran.Load())
	}

	e.hide.Store(false)
	if r := e.ask(t, "a", "c1"); !strings.Contains(r.text(), "may no longer call this tool") {
		t.Fatalf("retry = %+v", r)
	}

	// An Allow that fails leaves it waiting.
	id2 := idOf(t, e.ask(t, "b", ""))
	e.allowErr.Store(true)
	if err := e.srv.Decide(t.Context(), id2, "u1", ai.Decision{Approved: true}); err == nil || !strings.Contains(err.Error(), "allow down") {
		t.Fatalf("Decide with Allow failing = %v", err)
	}

	e.allowErr.Store(false)
	if e.state(t, id2) != ai.Waiting || e.ran.Load() != 0 {
		t.Fatalf("state %s, ran %d", e.state(t, id2), e.ran.Load())
	}

	// The stored scopes no longer enough for the tool: refused the same.
	e.extra = []string{"apps:admin"}
	stricter := e.open(t, nil, true)
	if err := stricter.Decide(t.Context(), id2, "u1", ai.Decision{Approved: true}); !errors.Is(err, problem.Forbidden) {
		t.Fatalf("Decide without the scopes = %v", err)
	}

	if e.state(t, id2) != ai.Failed || e.ran.Load() != 0 {
		t.Fatalf("state %s, ran %d", e.state(t, id2), e.ran.Load())
	}

	if r := e.ask(t, "b", ""); !strings.Contains(r.text(), "insufficient scope") {
		t.Fatalf("retry = %+v", r)
	}
}

// asAgent returns ctx serving user through agent id whose credential is via.
func asAgent(ctx context.Context, user, id, via string) context.Context {
	return authctx.With(ctx, user, auth.Caller{Kind: auth.KindAgent, ID: id, For: user, Via: via}, []string{"apps:write"})
}

func (s *suite) testCredential(t testing.TB) {
	e := s.setup(t, map[string]any{"MCPMaxWaiting": 20})
	ctx := t.Context()
	a := asAgent(ctx, "u1", "bot", "apikey:ok")
	b := asAgent(ctx, "u1", "evilclient", "oauth:revoked")
	ask := func(who context.Context, app, callID string) result {
		return call(t, who, e.srv, `{}`, "restart", `{"app":"`+app+`"}`, callID, "")
	}

	// One user's same call through two credentials is two approvals; the
	// second never reads the first's state or takes its result.
	for _, callID := range []string{"", "c1"} {
		ida, idb := idOf(t, ask(a, "x"+callID, callID)), idOf(t, ask(b, "x"+callID, callID))
		if ida == idb {
			t.Fatalf("callId %q: two credentials share an approval", callID)
		}

		if ap, _ := e.srv.Approval(ctx, ida, "u1"); ap.Caller.ID != "bot" {
			t.Fatalf("approver sees %+v", ap.Caller)
		}

		if err := e.srv.Decide(ctx, ida, "u1", ai.Decision{Approved: true}); err != nil {
			t.Fatal(err)
		}

		if r := ask(b, "x"+callID, callID); idOf(t, r) != idb {
			t.Fatalf("callId %q: second credential = %+v", callID, r)
		}

		if r := ask(a, "x"+callID, callID); r.IsError || !strings.Contains(r.text(), `"via":"apikey:ok"`) {
			t.Fatalf("callId %q: first credential = %+v", callID, r)
		}
	}

	// The other way round: the second credential asks first; the first's
	// call is its own approval, which runs as the first.
	idb := idOf(t, ask(b, "y", ""))
	ida := idOf(t, ask(a, "y", ""))
	if ida == idb {
		t.Fatal("two credentials share an approval")
	}

	if err := e.srv.Decide(ctx, ida, "u1", ai.Decision{Approved: true}); err != nil || e.last.Via != "apikey:ok" {
		t.Fatalf("Decide = %v, ran as %+v", err, e.last)
	}

	if err := e.srv.Decide(ctx, idb, "u1", ai.Decision{Approved: true}); !errors.Is(err, mcp.ErrNotLive) {
		t.Fatalf("Decide of the revoked credential = %v", err)
	}
}

func (s *suite) testUnknown(t testing.TB) {
	e := s.setup(t, nil)

	// A run that timed out or panicked may have acted: it stays running,
	// in doubt, for a person to Settle; the client reads that, and nothing
	// runs again.
	for _, app := range []string{"slow", "panic"} {
		id := idOf(t, call(t, agent(t.Context(), "u1", "apikey:ok"), e.srv, `{}`, "hang", `{"app":"`+app+`"}`, "k"+app, ""))
		if err := e.srv.Decide(t.Context(), id, "u1", ai.Decision{Approved: true}); !errors.Is(err, mcp.ErrInDoubt) {
			t.Fatalf("%s: Decide = %v", app, err)
		}

		if e.state(t, id) != ai.Running {
			t.Fatalf("%s: state %s", app, e.state(t, id))
		}

		if r := call(t, agent(t.Context(), "u1", "apikey:ok"), e.srv, `{}`, "hang", `{"app":"`+app+`"}`, "k"+app, ""); !strings.Contains(r.text(), "did not finish") {
			t.Fatalf("%s: retry = %+v", app, r)
		}

		e.clock.Add(time.Minute + time.Second)
		if err := e.srv.Settle(t.Context(), id, "u1", true); err != nil {
			t.Fatalf("%s: Settle = %v", app, err)
		}
	}

	if e.ran.Load() != 2 {
		t.Fatalf("ran %d", e.ran.Load())
	}
}

func (s *suite) testLapse(t testing.TB) {
	e := s.setup(t, nil)

	// A row that lapses while the Live check is slow does not run.
	id := idOf(t, call(t, agent(t.Context(), "u1", "apikey:slow"), e.srv, `{}`, "restart", `{"app":"a"}`, "", ""))
	if err := e.srv.Decide(t.Context(), id, "u1", ai.Decision{Approved: true}); !errors.Is(err, mcp.ErrNoApproval) || e.ran.Load() != 0 {
		t.Fatalf("Decide = %v, ran %d", err, e.ran.Load())
	}

	// MaxResult bounds the stored, escaped arguments: 70 Cyrillic letters
	// are 140 bytes as sent and 420 escaped.
	if r := e.ask(t, strings.Repeat("\u0430", 70), ""); !r.IsError || !strings.Contains(r.text(), "takes at most 400") {
		t.Fatalf("escaped size = %+v", r)
	}
}

func (s *suite) testStored(t testing.TB) {
	var g guard
	testkit.Events(t, g.listener())
	e := s.setup(t, nil)

	// Input is RFC 8785 canonical: keys sorted, escapes undone, integers
	// exact, then hidden runes escaped.
	r := call(t, agent(t.Context(), "u1", "apikey:ok"), e.srv, `{}`, "restart", `{"app":"\u0061b\u202e"}`, "c1", "")
	id := idOf(t, r)
	if a, _ := e.srv.Approval(t.Context(), id, "u1"); a.Input != `{"app":"ab\u202e"}` {
		t.Fatalf("input = %s", a.Input)
	}

	// An approver who leaves mid-run loses nothing: the result is saved.
	id2 := idOf(t, e.ask(t, "hangup", "c2"))
	ctx, cancel := context.WithCancel(t.Context())
	e.hangup = cancel
	if err := e.srv.Decide(ctx, id2, "u1", ai.Decision{Approved: true}); err != nil {
		t.Fatalf("Decide = %v", err)
	}

	if e.state(t, id2) != ai.Done {
		t.Fatalf("state %s", e.state(t, id2))
	}

	// A row replaced under the same id since Decide read it is not claimed.
	id3 := idOf(t, e.ask(t, "c", "c3"))
	g.once("SET state = 'running'", func() {
		must(t)(db.Exec(t.Context(), e.d, `UPDATE mcp_approvals SET created_at = created_at + 1 WHERE id = $1`, id3))
	})
	ran := e.ran.Load()
	if err := e.srv.Decide(t.Context(), id3, "u1", ai.Decision{Approved: true}); !errors.Is(err, mcp.ErrDecided) || e.ran.Load() != ran {
		t.Fatalf("Decide on a replaced row = %v", err)
	}
}
