package mcp

import (
	"context"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"go.vel.build/velocity/ai"
)

// region and size are the forms of the asking tool.
type region struct {
	Region string `json:"region" schema:"oneof=us|eu" doc:"Where it runs."`
}

type size struct {
	N    int     `json:"n" schema:"min=1"`
	Fast bool    `json:"fast,omitzero"`
	Rate float64 `json:"rate,omitzero"`
}

// askTool asks for a region, then a size, then answers both.
var askTool = Tool{Name: "ask", Run: func(ctx context.Context, _ ai.ToolCall) (any, error) {
	r, err := Elicit[region](ctx, "region", "Which region?")
	if err != nil {
		return nil, err
	}

	n, err := Elicit[size](ctx, "size", "How big?")
	if err != nil {
		return nil, err
	}

	return fmt.Sprintf("%s/%d/%v", r.Region, n.N, n.Fast), nil
}}

// openTool asks the user to open a page.
var openTool = Tool{Name: "open", Run: func(ctx context.Context, _ ai.ToolCall) (any, error) {
	if err := ElicitURL(ctx, "page", "Open the page.", "https://app.example.com/x"); err != nil {
		return nil, err
	}

	return "opened", nil
}}

// formCaps declares both elicitation modes.
const formCaps = `{"elicitation":{"form":{},"url":{}}}`

// round calls tool name with the state and answers of a round, and returns
// the result.
func round(t *testing.T, s *Server, name, state, answers string) map[string]jsontext.Value {
	t.Helper()
	fields := `"name":"` + name + `"`
	if state != "" {
		fields += `,"requestState":` + state + `,"inputResponses":` + answers
	}

	r, e := rpc(t, as(t.Context(), "u1"), s, formCaps, "tools/call", fields)
	if e != nil {
		t.Fatalf("round %s: %v", answers, e)
	}

	return r
}

func TestElicit(t *testing.T) {
	s, _ := newServer(t, nil)
	if err := s.Tools(askTool, openTool); err != nil {
		t.Fatal(err)
	}

	// The first try asks for the region, with a flat form schema.
	r := round(t, s, "ask", "", "")
	want := `{"region":{"method":"elicitation/create","params":{"mode":"form","message":"Which region?","requestedSchema":{"type":"object","properties":{"region":{"type":"string","description":"Where it runs.","enum":["us","eu"]}},"required":["region"]}}}}`
	if string(r["resultType"]) != `"input_required"` || string(r["inputRequests"]) != want {
		t.Fatalf("first = %s %s", r["resultType"], r["inputRequests"])
	}

	// The answer brings the second question; the first answer rides along.
	r = round(t, s, "ask", string(r["requestState"]), `{"region":{"action":"accept","content":{"region":"eu"}}}`)
	if !strings.Contains(string(r["inputRequests"]), `"size"`) || !strings.Contains(string(r["inputRequests"]), `"n":{"type":"integer","minimum":1,`) {
		t.Fatalf("second = %s", r["inputRequests"])
	}

	state := string(r["requestState"])
	r = round(t, s, "ask", state, `{"size":{"action":"accept","content":{"n":3,"fast":true,"rate":0.5}}}`)
	if !strings.Contains(string(r["content"]), `eu/3/true`) {
		t.Fatalf("third = %s", r["content"])
	}

	// A declined, a wrong and a malformed answer.
	for _, c := range []struct{ answers, text string }{
		{`{"size":{"action":"decline"}}`, "tool failed"},
		{`{"size":{"action":"accept","content":{"n":0,"fast":true,"rate":1}}}`, "n"},
		{`{"size":{"action":"accept"}}`, "n"},
		{`{"size":5}`, "tool failed"},
	} {
		r = round(t, s, "ask", state, c.answers)
		if string(r["isError"]) != "true" || !strings.Contains(string(r["content"]), c.text) {
			t.Errorf("%s = %s", c.answers, r["content"])
		}
	}

	// URL mode: asked, then accepted or declined.
	r = round(t, s, "open", "", "")
	if !strings.Contains(string(r["inputRequests"]), `"mode":"url","message":"Open the page.","url":"https://app.example.com/x","elicitationId":"`) {
		t.Fatalf("url = %s", r["inputRequests"])
	}

	state = string(r["requestState"])
	if r := round(t, s, "open", state, `{"page":{"action":"accept"}}`); !strings.Contains(string(r["content"]), "opened") {
		t.Fatalf("accepted = %s", r["content"])
	}

	if r := round(t, s, "open", state, `{"page":{"action":"cancel"}}`); string(r["isError"]) != "true" {
		t.Fatalf("cancelled = %s", r["content"])
	}

	if r := round(t, s, "open", state, `{"page":"x"}`); string(r["isError"]) != "true" {
		t.Fatalf("malformed = %s", r["content"])
	}

	// A client that cannot show a form gets -32021.
	if _, e := rpc(t, t.Context(), s, `{}`, "tools/call", `"name":"ask"`); e == nil || e.Code != -32021 {
		t.Fatalf("no capability = %v", e)
	}
}

func TestElicitOutside(t *testing.T) {
	if _, err := Elicit[region](t.Context(), "k", "m"); !errors.Is(err, errNoRequest) {
		t.Fatalf("Elicit outside = %v", err)
	}

	if err := ElicitURL(t.Context(), "k", "m", "u"); !errors.Is(err, errNoRequest) {
		t.Fatalf("ElicitURL outside = %v", err)
	}

	// A type that is not a flat form.
	type nested struct {
		In region `json:"in"`
	}

	if _, err := Elicit[nested](t.Context(), "k", "m"); err == nil || !strings.Contains(err.Error(), "field in is not") {
		t.Fatalf("nested = %v", err)
	}

	if _, err := Elicit[map[string]string](t.Context(), "k", "m"); err == nil {
		t.Fatal("a map makes a form")
	}

	// A form with nothing required still lists none.
	if f, _ := formSchema(reflect.TypeFor[struct{}](), ai.SchemaOf[struct{}]()); string(f) != `{"type":"object","properties":{},"required":[]}` {
		t.Fatalf("empty form = %s", f)
	}
}

// picks has optional fields whose zero value does or does not fit.
type picks struct {
	Plan  string `json:"plan,omitzero" schema:"oneof=pro|team"`
	Seats int    `json:"seats,omitzero" schema:"min=1"`
	Spare int    `json:"spare,omitzero" schema:"min=0"`
	Note  string `json:"note,omitempty"`
	Fast  bool   `json:"fast,omitzero"`
	Max   *int   `json:"max" schema:"min=1"`
}

func TestElicitOptionalZero(t *testing.T) {
	// An omitted field whose zero value breaks its constraints is required.
	form, err := formSchema(reflect.TypeFor[picks](), ai.SchemaOf[picks]())
	if err != nil || !strings.HasSuffix(string(form), `"required":["plan","seats"]}`) {
		t.Fatalf("form = %s, %v", form, err)
	}

	s, _ := newServer(t, nil)
	var got picks
	tool := Tool{Name: "pick", Run: func(ctx context.Context, _ ai.ToolCall) (any, error) {
		p, err := Elicit[picks](ctx, "plan", "Which plan?")
		got = p

		return "ok", err
	}}
	if err := s.Tools(tool); err != nil {
		t.Fatal(err)
	}

	// An empty answer is refused; the required fields alone pass.
	state := string(round(t, s, "pick", "", "")["requestState"])
	if r := round(t, s, "pick", state, `{"plan":{"action":"accept","content":{}}}`); string(r["isError"]) != "true" || !strings.Contains(string(r["content"]), "plan") {
		t.Fatalf("empty = %s", r["content"])
	}

	if r := round(t, s, "pick", state, `{"plan":{"action":"accept","content":{"plan":"team","seats":2}}}`); string(r["isError"]) == "true" || got.Plan != "team" || got.Seats != 2 || got.Max != nil {
		t.Fatalf("answer = %s, got %+v", r["content"], got)
	}
}
