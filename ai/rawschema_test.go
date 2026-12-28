package ai

import (
	"context"
	"errors"
	"strings"
	"testing"

	"go.vel.build/velocity/internal/aihook"
	"go.vel.build/velocity/internal/jsonschema"
)

// pydantic is a tool input schema as a Python server writes it: an
// optional field, a nested model in $defs, a Literal and a labelled choice.
const pydantic = `{"type":"object","title":"Args","properties":{` +
	`"name":{"type":"string","title":"Name"},` +
	`"nick":{"anyOf":[{"type":"string"},{"type":"null"}],"default":null,"title":"Nick"},` +
	`"kind":{"const":"person","title":"Kind"},` +
	`"color":{"type":"string","oneOf":[{"const":"r","title":"Red"},{"const":"g","title":"Green"}]},` +
	`"home":{"$ref":"#/$defs/Address"}},` +
	`"required":["name","kind","color","home"],` +
	`"$defs":{"Address":{"type":"object","title":"Address","properties":{"city":{"type":"string","title":"City"}},"required":["city"],"x-py":"Address"}}}`

// TestRawSchemaRemote checks a Pydantic-style schema end to end: read,
// told to a provider and checked in a turn.
func TestRawSchemaRemote(t *testing.T) {
	s := RawSchema([]byte(pydantic))
	if err := s.Err(); err != nil {
		t.Fatal(err)
	}

	// The provider is told every value and label; the full JSON matches.
	const want = `{"type":"object","properties":{` +
		`"color":{"type":"string","enum":["r","g"],"description":"Values: \"r\" is \"Red\"; \"g\" is \"Green\"."},` +
		`"home":{"type":"object","properties":{"city":{"type":"string"}},"required":["city"],"additionalProperties":false},` +
		`"kind":{"type":"string","enum":["person"]},` +
		`"name":{"type":"string"},` +
		`"nick":{"anyOf":[{"type":"string"},{"type":"null"}]}},` +
		`"required":["color","home","kind","name"],"additionalProperties":false}`
	full, err := s.MarshalJSON()
	if err != nil || string(full) != want || string(s.JSON(Dialect{})) != want {
		t.Fatalf("got  %s %v\nwant %s", full, err, want)
	}

	// Check takes a good value and names each broken rule.
	if err := s.Check([]byte(`{"name":"Ada","nick":null,"kind":"person","color":"r","home":{"city":"Paris"}}`)); err != nil {
		t.Fatal(err)
	}

	err = s.Check([]byte(`{"name":"Ada","nick":1,"kind":"Person","color":"Red","home":{}}`))
	for _, rule := range []string{"nick: Must be text.", "kind: Choose one of the listed values.", "color: Choose one of the listed values.", "home.city: This field is required."} {
		if err == nil || !strings.Contains(err.Error(), rule) {
			t.Fatalf("got %v, want %s", err, rule)
		}
	}

	// In a turn, a bad call is the model's to fix; the tool runs only with
	// a value that fits.
	var ran []string
	tl := Tool{Name: "lookup", Input: s, Run: func(_ context.Context, c ToolCall) (any, error) {
		ran = append(ran, string(c.Input))
		return "found", nil
	}}
	r := newRig(t, nil, calls("lookup", `{"name":"Ada","kind":"human","color":"r","home":{"city":"P"}}`),
		calls("lookup", `{"name":"Ada","kind":"person","color":"g","home":{"city":"P"}}`), text("ok"))
	res, err := Run[string](t.Context(), r.c, Agent{Tools: []Tool{tl}}, User("find Ada"))
	if err != nil || res.Output != "ok" {
		t.Fatalf("run = %+v %v", res, err)
	}

	if len(ran) != 1 || ran[0] != `{"name":"Ada","kind":"person","color":"g","home":{"city":"P"}}` {
		t.Fatalf("ran = %q", ran)
	}

	if bad := res.Messages[2].Results[0]; !bad.Error || !strings.Contains(bad.Content, "kind: Choose one of the listed values.") {
		t.Fatalf("bad call result = %+v", bad)
	}
}

// lease lends s, counts its holds, and refuses with err when it is set.
type lease struct {
	s            *jsonschema.Schema
	holds, asked int
	err          error
}

func (l *lease) Hold(_ context.Context, all []aihook.Lease) (func(), error) {
	if l.err != nil {
		return nil, l.err
	}

	l.holds += len(all)

	return func() { l.holds -= len(all) }, nil
}

func (l *lease) Schema() (*jsonschema.Schema, jsonschema.Patterns) {
	l.asked++

	return l.s, nil
}

func TestLeasedSchema(t *testing.T) {
	// A turn holds a leased schema while it runs, and checks with it.
	s, err := jsonschema.Read([]byte(pydantic))
	if err != nil {
		t.Fatal(err)
	}

	l := &lease{s: s}
	in := aihook.LeasedSchema(l).(Schema)
	if err := in.Check([]byte(`{}`)); err == nil || l.asked != 1 {
		t.Fatalf("check = %v, asked %d", err, l.asked)
	}

	release, err := hold(t.Context(), []Tool{{Name: "plain"}, {Name: "leased", Input: in}, {Name: "too", Input: in}})
	if err != nil || l.holds != 2 {
		t.Fatalf("holds = %d, %v", l.holds, err)
	}

	if release(); l.holds != 0 {
		t.Fatalf("after release = %d", l.holds)
	}

	// With no room the turn fails before its first model call.
	full := errors.New("full")
	none := aihook.LeasedSchema(&lease{s: s, err: full}).(Schema)
	r := newRig(t, nil)
	_, err = Run[string](t.Context(), r.c, Agent{Tools: []Tool{{Name: "b", Input: none}}}, User("go"))
	if !errors.Is(err, full) || len(r.f.requests()) != 0 {
		t.Fatalf("no room = %v", err)
	}

	// Once let go it says so, and checks nothing.
	l.s = nil
	if _, err := in.MarshalJSON(); !errors.Is(err, errLetGo) || !errors.Is(in.Err(), errLetGo) || !errors.Is(in.Check([]byte(`{}`)), errLetGo) || in.JSON(Dialect{}) != nil {
		t.Fatalf("let go = %v", err)
	}
}
