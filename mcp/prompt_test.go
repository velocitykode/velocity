package mcp

import (
	"context"
	"errors"
	"maps"
	"strings"
	"testing"

	"go.vel.build/velocity/ai"
)

// review is a prompt with one required and one optional argument.
func review() Prompt {
	return Prompt{
		Name: "review", Title: "Review", Description: "Review code.",
		Args: []Arg{{Name: "file", Title: "File"}, {Name: "focus", Optional: true}},
		Get: func(_ context.Context, args map[string]string) ([]ai.Message, error) {
			switch args["file"] {
			case "tool":
				return []ai.Message{{Role: ai.RoleTool, Text: "x"}}, nil
			case "calls":
				return []ai.Message{{Role: ai.RoleAssistant, Calls: []ai.ToolCall{{Name: "x"}}}}, nil
			case "fail":
				return nil, errors.New("get failed")
			}

			return []ai.Message{
				ai.User("Review "+args["file"]+" for "+args["focus"], ai.File{Type: "image/png", Data: []byte{1}}, ai.File{Type: "application/pdf", Data: []byte{2}}),
				{Role: ai.RoleAssistant, Text: "Sure."},
			}, nil
		},
		Complete: logsTemplate().Complete,
	}
}

func TestPromptsRefused(t *testing.T) {
	s, _ := newServer(t, nil)
	if err := s.Prompts(review()); err != nil {
		t.Fatal(err)
	}

	for _, c := range []struct {
		p    Prompt
		want string
	}{
		{Prompt{Name: "a b", Get: noMessages}, "bad prompt name"},
		{review(), "added twice"},
		{Prompt{Name: "x"}, "no Get"},
		{Prompt{Name: "x", Get: noMessages, Scopes: []string{" "}}, "scope"},
		{Prompt{Name: "x", Get: noMessages, Args: []Arg{{Name: "a"}, {Name: "a"}}}, "named twice"},
		{Prompt{Name: "x", Get: noMessages, Args: []Arg{{}}}, "empty"},
	} {
		if err := s.Prompts(c.p); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("Prompts(%s) = %v, want %q", c.p.Name, err, c.want)
		}
	}
}

func TestPrompts(t *testing.T) {
	s, _ := newServer(t, nil, Allow(hideTools))
	scoped := Prompt{Name: "scoped", Get: noMessages, Scopes: []string{"p:read"}}
	if err := s.Prompts(review(), scoped, Prompt{Name: "hidden", Get: noMessages}); err != nil {
		t.Fatal(err)
	}

	ctx := as(t.Context(), "u1")

	// The list.
	r := ok(t, ctx, s, "prompts/list", "")
	if !strings.HasPrefix(string(r["prompts"]), `[{"name":"review","title":"Review","description":"Review code.","arguments":[{"name":"file","title":"File","required":true},{"name":"focus","required":false}]}`) || strings.Contains(string(r["prompts"]), "hidden") {
		t.Fatalf("list = %s", r["prompts"])
	}

	// Get: text, an image, an embedded blob, an assistant line.
	r = ok(t, ctx, s, "prompts/get", `"name":"review","arguments":{"file":"a.go","focus":"bugs"}`)
	want := `[{"role":"user","content":{"type":"text","text":"Review a.go for bugs"}},{"role":"user","content":{"type":"image","mimeType":"image/png","data":"AQ=="}},{"role":"user","content":{"type":"resource","resource":{"uri":"prompt://review/0/1","mimeType":"application/pdf","blob":"Ag=="}}},{"role":"assistant","content":{"type":"text","text":"Sure."}}]`
	if string(r["messages"]) != want || string(r["description"]) != `"Review code."` {
		t.Fatalf("get = %s", r["messages"])
	}

	// No messages at all is an empty list.
	if r := ok(t, as(t.Context(), "u1", "p:read"), s, "prompts/get", `"name":"scoped"`); string(r["messages"]) != "[]" {
		t.Fatalf("get = %s", r["messages"])
	}

	// The refusals.
	fails(t, ctx, s, "prompts/get", `"name":"review"`, -32602, "missing argument: file")
	fails(t, ctx, s, "prompts/get", `"name":"hidden"`, -32602, "unknown prompt: hidden")
	fails(t, ctx, s, "prompts/get", `"name":"scoped"`, -32603, "insufficient scope")
	fails(t, ctx, s, "prompts/get", `"name":"review","arguments":{"file":1}`, -32602, "invalid params")
	fails(t, ctx, s, "prompts/get", `"name":"review","arguments":{"file":"tool"}`, -32603, "internal error")
	fails(t, ctx, s, "prompts/get", `"name":"review","arguments":{"file":"calls"}`, -32603, "internal error")
	fails(t, ctx, s, "prompts/get", `"name":"review","arguments":{"file":"fail"}`, -32603, "internal error")
	fails(t, as(t.Context(), "broken"), s, "prompts/get", `"name":"review"`, -32603, "internal error")
	fails(t, as(t.Context(), "broken"), s, "prompts/list", "", -32603, "internal error")
}

func TestComplete(t *testing.T) {
	s, _ := newServer(t, nil, Allow(hideTools))
	if err := s.Prompts(review(), Prompt{Name: "plain", Get: noMessages}); err != nil {
		t.Fatal(err)
	}

	scoped := logsTemplate()
	scoped.URI, scoped.Scopes = "app://s/{x}", []string{"s:read"}
	if err := s.Templates(logsTemplate(), scoped, Template{URI: "app://hidden/{x}", Read: scoped.Read}); err != nil {
		t.Fatal(err)
	}

	ctx := as(t.Context(), "u1")

	// The first 100 values, the total and that more were cut.
	r := ok(t, ctx, s, "completion/complete", `"ref":{"type":"ref/prompt","name":"review"},"argument":{"name":"file","value":"a"},"context":{"arguments":{"focus":"x"}}`)
	var c struct {
		Values  []string `json:"values"`
		Total   int      `json:"total"`
		HasMore bool     `json:"hasMore"`
	}
	decodeTo(t, r["completion"], &c)
	if len(c.Values) != 100 || c.Total != 150 || !c.HasMore || c.Values[0] != "file-a-1-0" {
		t.Fatalf("completion = %+v", c)
	}

	r = ok(t, ctx, s, "completion/complete", `"ref":{"type":"ref/resource","uri":"app://orgs/{org}/logs/{+path}"},"argument":{"name":"org","value":"b"}`)
	decodeTo(t, r["completion"], &c)
	if c.Values[0] != "org-b-0-0" {
		t.Fatalf("completion = %+v", c)
	}

	// A prompt with no Complete has no values.
	r = ok(t, ctx, s, "completion/complete", `"ref":{"type":"ref/prompt","name":"plain"},"argument":{"name":"x","value":""}`)
	if string(r["completion"]) != `{"values":[],"total":0,"hasMore":false}` {
		t.Fatalf("completion = %s", r["completion"])
	}

	// The refusals.
	fails(t, ctx, s, "completion/complete", `"ref":{"type":"ref/x"}`, -32602, "ref type")
	fails(t, ctx, s, "completion/complete", `"ref":1`, -32602, "invalid params")
	fails(t, ctx, s, "completion/complete", `"ref":{"type":"ref/prompt","name":"nope"}`, -32602, "unknown prompt")
	fails(t, ctx, s, "completion/complete", `"ref":{"type":"ref/resource","uri":"app://nope"}`, -32602, "resource not found")
	fails(t, ctx, s, "completion/complete", `"ref":{"type":"ref/resource","uri":"app://hidden/{x}"}`, -32602, "resource not found")
	fails(t, ctx, s, "completion/complete", `"ref":{"type":"ref/resource","uri":"app://s/{x}"}`, -32603, "insufficient scope")
	fails(t, ctx, s, "completion/complete", `"ref":{"type":"ref/prompt","name":"review"},"argument":{"name":"f","value":"err"}`, -32602, "bad value")
	fails(t, as(t.Context(), "broken"), s, "completion/complete", `"ref":{"type":"ref/resource","uri":"app://s/{x}"}`, -32603, "internal error")
}

func TestCompleteKnown(t *testing.T) {
	s, _ := newServer(t, nil)
	var saw map[string]string
	tpl := logsTemplate()
	tpl.Complete = func(_ context.Context, _, _ string, known map[string]string) ([]string, error) {
		saw = known

		return []string{known["org"] + "-app"}, nil
	}

	open := tpl
	open.URI, open.Can = "app://open/{org}/{+path}", nil
	if err := s.Templates(tpl, open); err != nil {
		t.Fatal(err)
	}

	ctx := as(t.Context(), "user-acme")
	complete := func(uri, known string) string {
		return `"ref":{"type":"ref/resource","uri":"` + uri + `"},"argument":{"name":"path","value":""},"context":{"arguments":` + known + `}`
	}

	// Another org, or a value that does not fit its variable, is not found,
	// as a read of it is.
	for _, known := range []string{`{"org":"victim"}`, `{"org":"acme/x"}`, `{"org":""}`} {
		fails(t, ctx, s, "completion/complete", complete("app://orgs/{org}/logs/{+path}", known), -32602, "resource not found")
	}

	// Its own org passes Can; arguments that are not variables are dropped.
	r := ok(t, ctx, s, "completion/complete", complete("app://orgs/{org}/logs/{+path}", `{"org":"acme","x":"y","path":"a"}`))
	if !strings.Contains(string(r["completion"]), `"acme-app"`) || !maps.Equal(saw, map[string]string{"org": "acme", "path": "a"}) {
		t.Fatalf("own org = %s, known %v", r["completion"], saw)
	}

	// No variable named: Can is not asked, Complete sees none.
	if r := ok(t, ctx, s, "completion/complete", complete("app://orgs/{org}/logs/{+path}", `{"x":"y"}`)); len(saw) != 0 {
		t.Fatalf("no variables = %s, known %v", r["completion"], saw)
	}

	// A template without Can hands the variables to Complete to check.
	ok(t, ctx, s, "completion/complete", complete("app://open/{org}/{+path}", `{"org":"victim","x":"y"}`))
	if !maps.Equal(saw, map[string]string{"org": "victim"}) {
		t.Fatalf("no Can known = %v", saw)
	}
}
