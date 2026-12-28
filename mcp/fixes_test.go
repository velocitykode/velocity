package mcp

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/base64"
	"encoding/binary"
	"encoding/json/v2"
	"errors"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"go.vel.build/velocity/ai"
	"go.vel.build/velocity/config"
	"go.vel.build/velocity/db"
	"go.vel.build/velocity/internal/apptest"
	"go.vel.build/velocity/log"
)

func TestStructured(t *testing.T) {
	s, logs := newServer(t, nil)
	plain := func(name string, out any) Tool {
		return Tool{Name: name, Run: func(context.Context, ai.ToolCall) (any, error) { return out, nil }}
	}

	list := plain("list", Result{Content: []Content{Text("")}, Structured: []int{1, 2}})
	nilOut := plain("nilout", nil)
	nilOut.Output = ai.SchemaOf[echoOut]()
	open := Func("open", "", echo)
	open.Scopes = []string{}
	if err := s.Tools(list, nilOut, open); err != nil {
		t.Fatal(err)
	}

	// Structured content that is not an object is the tool's mistake.
	if r := callTool(t, t.Context(), s, "list", `{}`); !r.IsError || r.text() != "tool failed" || !strings.Contains(logs.String(), "not an object") {
		t.Fatalf("list = %+v", r)
	}

	// A nil value with Output sends no structured content, not null.
	r := ok(t, t.Context(), s, "tools/call", `"name":"nilout"`)
	if _, has := r["structuredContent"]; has || string(r["content"]) != `[{"type":"text","text":"null"}]` {
		t.Fatalf("nilout = %v", r)
	}

	// Empty Scopes check nothing, as nil does.
	if r := callTool(t, t.Context(), s, "open", `{"text":"a"}`); r.IsError {
		t.Fatalf("open = %+v", r)
	}
}

func TestEmptyText(t *testing.T) {
	// Text is sent for a text block and text contents, "" too; never for an
	// image or a blob.
	for _, c := range []struct {
		v    any
		want string
	}{
		{Text(""), `{"type":"text","text":""}`},
		{Image("image/png", []byte{1}), `{"type":"image","mimeType":"image/png","data":"AQ=="}`},
		{Contents{URI: "app://a"}, `{"uri":"app://a","text":""}`},
		{Contents{URI: "a", Blob: []byte{1}}, `{"uri":"a","blob":"AQ=="}`},
	} {
		v, want := c.v, c.want
		b, err := json.Marshal(v)
		if err != nil || string(b) != want {
			t.Errorf("%+v = %s %v, want %s", v, b, err, want)
		}
	}
}

func TestForgedCursor(t *testing.T) {
	s, _ := newServer(t, map[string]any{"MCPPageSize": 1})
	if err := s.Tools(Func("a", "", echo), Func("b", "", echo)); err != nil {
		t.Fatal(err)
	}

	forged := func(p uint64) string {
		return `"cursor":"` + base64.RawURLEncoding.EncodeToString(binary.BigEndian.AppendUint64(nil, p)) + `"`
	}

	for _, method := range []string{"tools/list", "resources/list", "prompts/list", "resources/templates/list"} {
		fails(t, t.Context(), s, method, forged(1<<60), -32602, "invalid cursor")
	}

	fails(t, t.Context(), s, "resources/list", forged(memberBase+1<<40), -32602, "invalid cursor")
	if r := ok(t, t.Context(), s, "tools/list", forged(1)); !strings.Contains(string(r["tools"]), `"b"`) {
		t.Fatalf("page = %s", r["tools"])
	}

	if r := ok(t, t.Context(), s, "resources/list", forged(memberBase+1<<memberShift+1)); string(r["resources"]) != "[]" {
		t.Fatalf("member page = %s", r["resources"])
	}
}

// optionalForm has a required field, an omitzero one and a pointer.
type optionalForm struct {
	Name string  `json:"name"`
	N    int     `json:"n,omitzero"`
	Note *string `json:"note" doc:"Anything else."`
}

func TestElicitOptional(t *testing.T) {
	f, err := formSchema(reflect.TypeFor[optionalForm](), ai.SchemaOf[optionalForm]())
	if err != nil || string(f) != `{"type":"object","properties":{"name":{"type":"string"},"n":{"type":"integer","minimum":-9223372036854775808,"maximum":9223372036854775807},"note":{"type":"string","description":"Anything else."}},"required":["name"]}` {
		t.Fatalf("form = %s %v", f, err)
	}

	// An answer without the optional fields reads; one with them too.
	s, _ := newServer(t, nil)
	var got optionalForm
	ask := Tool{Name: "ask", Run: func(ctx context.Context, _ ai.ToolCall) (any, error) {
		v, err := Elicit[optionalForm](ctx, "f", "?")
		got = v

		return "ok", err
	}}
	if err := s.Tools(ask); err != nil {
		t.Fatal(err)
	}

	state := string(round(t, s, "ask", "", "")["requestState"])
	for answer, want := range map[string]string{`{"name":"a"}`: "a 0 <nil>", `{"name":"b","n":2,"note":"x"}`: "b 2 x"} {
		r := round(t, s, "ask", state, `{"f":{"action":"accept","content":`+answer+`}}`)
		note := "<nil>"
		if got.Note != nil {
			note = *got.Note
		}

		if string(r["isError"]) == "true" || got.Name+" "+strconv.Itoa(got.N)+" "+note != want {
			t.Fatalf("%s = %s, %+v", answer, r["content"], got)
		}
	}
}

func TestCopyOnWrite(t *testing.T) {
	s, _ := newServer(t, nil)

	// A request already serving reads the catalog it started with: a
	// resource added while it runs shows in the next request only.
	tpl := Template{URI: "app://t/{x}", Read: logsTemplate().Read, List: func(context.Context) ([]Resource, error) {
		return nil, s.Resources(Resource{URI: "app://added", Read: readText("a")})
	}}
	if err := s.Templates(tpl); err != nil {
		t.Fatal(err)
	}

	if r := ok(t, t.Context(), s, "resources/list", ""); string(r["resources"]) != "[]" {
		t.Fatalf("during = %s", r["resources"])
	}

	tpl2 := s.cat.Load().templates["app://t/{x}"]
	tpl2.List = nil
	if r := ok(t, t.Context(), s, "resources/list", ""); !strings.Contains(string(r["resources"]), "app://added") {
		t.Fatalf("after = %s", r["resources"])
	}
}

// fakeSQL is a database/sql driver whose transactions commit and roll back
// doing nothing, for the after-commit tests.
type fakeSQL struct{}

func (fakeSQL) Open(string) (driver.Conn, error)             { return fakeConn{}, nil }
func (fakeSQL) Schemes() []string                            { return []string{"test-mcp"} }
func (fakeSQL) Engine() db.Engine                            { return db.SQLite }
func (fakeSQL) Kind(error) error                             { return nil }
func (fakeSQL) Connect(context.Context) (driver.Conn, error) { return fakeConn{}, nil }
func (fakeSQL) Driver() driver.Driver                        { return fakeSQL{} }

// openPool opens the pool of a fake database.
func (f fakeSQL) openPool(context.Context, string) (*sql.DB, func() error, error) {
	return sql.OpenDB(f), nil, nil
}

// fakeDB is fakeSQL as a db.Driver.
type fakeDB struct{ fakeSQL }

func (f fakeDB) Open(ctx context.Context, url string) (*sql.DB, func() error, error) {
	return f.openPool(ctx, url)
}

type fakeConn struct{}

func (fakeConn) Prepare(string) (driver.Stmt, error) { return nil, errors.New("no statements") }
func (fakeConn) Close() error                        { return nil }
func (fakeConn) Begin() (driver.Tx, error)           { return fakeConn{}, nil }
func (fakeConn) Commit() error                       { return nil }
func (fakeConn) Rollback() error                     { return nil }

func init() { db.Register(fakeDB{}) }

func TestAfterCommit(t *testing.T) {
	s, _ := newServer(t, nil)
	lg, _ := log.NewWriter(log.Config{Format: "text", Level: "debug"}, &lines{})
	d := apptest.New(t, lg, map[string]any{"DBURL": config.NewSecret("test-mcp://x")}).DB
	got, _ := listen(t, t.Context(), s, Filter{Tools: true, Prompts: true})
	waitWatches(s, 1)

	// A rolled-back transaction sends nothing; a committed one sends its
	// change once it commits.
	errRollback := errors.New("roll back")
	if err := d.Tx(t.Context(), func(tx *db.Tx) error {
		if err := s.Changed(t.Context(), tx, KindTool); err != nil {
			return err
		}

		return errRollback
	}); !errors.Is(err, errRollback) {
		t.Fatal(err)
	}

	if err := d.Tx(t.Context(), func(tx *db.Tx) error {
		if err := s.Changed(t.Context(), tx, KindPrompt); err != nil {
			return err
		}

		if len(got) != 0 {
			t.Error("sent before the commit")
		}

		return nil
	}); err != nil {
		t.Fatal(err)
	}

	if c := <-got; c != (Change{Kind: KindPrompt}) || len(got) != 0 {
		t.Fatalf("change = %+v", c)
	}
}

// bounded is a form with constraints the answer must keep.
type bounded struct {
	Code string `json:"code" schema:"minlen=2,maxlen=4"`
	N    int    `json:"n" schema:"min=1,max=9"`
	Pick string `json:"pick" schema:"oneof=a|b"`
}

// patterned has a constraint a form cannot carry.
type patterned struct {
	Code string `json:"code" schema:"pattern=^[a-z]+$"`
}

// stubborn is a string that never decodes.
type stubborn string

// UnmarshalJSON refuses every value.
func (*stubborn) UnmarshalJSON([]byte) error { return errors.New("stubborn") }

// unreadable has a field that never decodes.
type unreadable struct {
	S stubborn `json:"s"`
}

func TestElicitConstraints(t *testing.T) {
	// A pattern cannot ride in a form, so the type is refused.
	if _, err := formSchema(reflect.TypeFor[patterned](), ai.SchemaOf[patterned]()); err == nil || !strings.Contains(err.Error(), "pattern") {
		t.Fatalf("pattern = %v", err)
	}

	// Every bound, length and enum of T is checked on the answer.
	s, _ := newServer(t, nil)
	var errs []error
	ask := func(name string, run func(ctx context.Context) error) Tool {
		return Tool{Name: name, Run: func(ctx context.Context, _ ai.ToolCall) (any, error) {
			err := run(ctx)
			errs = append(errs, err)

			return "ok", err
		}}
	}

	b := ask("bounded", func(ctx context.Context) error { _, err := Elicit[bounded](ctx, "f", "?"); return err })
	u := ask("unreadable", func(ctx context.Context) error { _, err := Elicit[unreadable](ctx, "f", "?"); return err })
	if err := s.Tools(b, u); err != nil {
		t.Fatal(err)
	}

	state := string(round(t, s, "bounded", "", "")["requestState"])
	for _, answer := range []string{`{"code":"a","n":1,"pick":"a"}`, `{"code":"abcde","n":1,"pick":"a"}`, `{"code":"ab","n":10,"pick":"a"}`, `{"code":"ab","n":1,"pick":"c"}`} {
		if r := round(t, s, "bounded", state, `{"f":{"action":"accept","content":`+answer+`}}`); string(r["isError"]) != "true" {
			t.Errorf("%s accepted", answer)
		}
	}

	if r := round(t, s, "bounded", state, `{"f":{"action":"accept","content":{"code":"ab","n":9,"pick":"b"}}}`); string(r["isError"]) == "true" {
		t.Fatalf("good answer = %s", r["content"])
	}

	// An answer that does not decode into T is refused, not dropped.
	state = string(round(t, s, "unreadable", "", "")["requestState"])
	round(t, s, "unreadable", state, `{"f":{"action":"accept","content":{"s":"x"}}}`)
	if err := errs[len(errs)-1]; err == nil || !strings.Contains(err.Error(), "does not fit the form") {
		t.Fatalf("unreadable = %v", err)
	}
}

func TestListMembersResolve(t *testing.T) {
	s, _ := newServer(t, nil)

	// A member a read would serve from a fixed resource or an earlier
	// template is not listed under this one.
	if err := s.Resources(Resource{URI: "app://m/f/g", Read: readText("f")}); err != nil {
		t.Fatal(err)
	}

	narrow := Template{URI: "app://m/{x}", Read: logsTemplate().Read}
	wide := Template{URI: "app://m/{+rest}", Read: logsTemplate().Read, List: func(context.Context) ([]Resource, error) {
		return []Resource{{URI: "app://m/a"}, {URI: "app://m/a/b"}, {URI: "app://m/f/g"}}, nil
	}}
	if err := s.Templates(narrow, wide); err != nil {
		t.Fatal(err)
	}

	r := ok(t, t.Context(), s, "resources/list", "")
	if string(r["resources"]) != `[{"uri":"app://m/f/g","name":"app://m/f/g"},{"uri":"app://m/a/b","name":"app://m/a/b"}]` {
		t.Fatalf("list = %s", r["resources"])
	}
}

// picked has an enum the answer may write in another case.
type picked struct {
	Pick string `json:"pick" schema:"oneof=a|b"`
}

func TestElicitChecked(t *testing.T) {
	s, _ := newServer(t, nil)
	var got picked
	ask := Tool{Name: "pick", Run: func(ctx context.Context, _ ai.ToolCall) (any, error) {
		v, err := Elicit[picked](ctx, "f", "?")
		got = v

		return "ok", err
	}}
	if err := s.Tools(ask); err != nil {
		t.Fatal(err)
	}

	// The tool gets the value as checked, as the form writes it.
	state := string(round(t, s, "pick", "", "")["requestState"])
	r := round(t, s, "pick", state, `{"f":{"action":"accept","content":{"pick":"A"}}}`)
	if string(r["isError"]) == "true" || got.Pick != "a" {
		t.Fatalf("pick A = %s, got %+v", r["content"], got)
	}
}
