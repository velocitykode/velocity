package mcp

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"go.vel.build/velocity/problem"
)

// org returns the org a user belongs to in the tenancy tests.
func org(ctx context.Context) string { return strings.TrimPrefix(userOf(ctx), "user-") }

// logsTemplate is a family of logs: each org reads only its own.
func logsTemplate() Template {
	return Template{
		URI: "app://orgs/{org}/logs/{+path}", Name: "Logs", MIME: "text/plain", TTL: time.Minute,
		Can: func(ctx context.Context, _ string, vars map[string]string) error {
			if vars["org"] != org(ctx) {
				return problem.New(problem.Forbidden, "not yours")
			}

			return nil
		},
		Read: func(_ context.Context, uri string, vars map[string]string) ([]Contents, error) {
			if vars["path"] == "gone" {
				return nil, problem.New(problem.NotFound, "no such log")
			}

			return []Contents{{Text: vars["org"] + ":" + vars["path"]}, {URI: "app://other", MIME: "text/x", Blob: []byte{1}}}, nil
		},
		List: func(ctx context.Context) ([]Resource, error) {
			if org(ctx) == "bad" {
				return nil, errors.New("list failed")
			}

			return []Resource{{URI: "app://orgs/" + org(ctx) + "/logs/today"}}, nil
		},
		Complete: func(_ context.Context, arg, value string, known map[string]string) ([]string, error) {
			if value == "err" {
				return nil, problem.New(problem.Invalid, "bad value")
			}

			var out []string
			for i := range 150 {
				out = append(out, fmt.Sprintf("%s-%s-%d-%d", arg, value, len(known), i))
			}

			return out, nil
		},
	}
}

func TestParseTemplate(t *testing.T) {
	for _, c := range []struct {
		uri, match string
		vars       map[string]string
		err        string
	}{
		{"app://a/{x}/b/{+rest}", "app://a/1/b/c/d", map[string]string{"x": "1", "rest": "c/d"}, ""},
		{"app://a/{x}", "app://a/1/2", nil, ""},
		{"app://fixed", "app://fixed", map[string]string{}, ""},
		{"", "", nil, "is empty"},
		{"app://}", "", nil, "} with no {"},
		{"app://{+a}/b", "", nil, "text after {+name}"},
		{"app://{a", "", nil, "{ with no }"},
		{"app://{a-b}", "", nil, "letters, digits and _"},
		{"app://{}", "", nil, "letters, digits and _"},
		{"app://{+a}{b}", "", nil, "after {+name}"},
		{"app://{a}{b}", "", nil, "no text between"},
		{"app://{a}/{a}", "", nil, "names a twice"},
	} {
		re, vars, err := parseTemplate(c.uri)
		if c.err != "" {
			if err == nil || !strings.Contains(err.Error(), c.err) {
				t.Errorf("parseTemplate(%q) = %v, want %q", c.uri, err, c.err)
			}

			continue
		}

		tp := &template{re: re, vars: vars}
		got, ok := tp.match(c.match)
		if ok != (c.vars != nil) || fmt.Sprint(got) != fmt.Sprint(c.vars) {
			t.Errorf("%q matching %q = %v %v", c.uri, c.match, got, ok)
		}
	}
}

func TestResourcesRefused(t *testing.T) {
	s, _ := newServer(t, nil)
	if err := s.Resources(Resource{URI: "app://a", Read: readText("a")}); err != nil {
		t.Fatal(err)
	}

	tpl := logsTemplate()
	if err := s.Templates(tpl); err != nil {
		t.Fatal(err)
	}

	for _, c := range []struct {
		err  error
		want string
	}{
		{s.Resources(Resource{URI: "relative", Read: readText("")}), "absolute URI"},
		{s.Resources(Resource{URI: "app://a", Read: readText("")}), "added twice"},
		{s.Resources(Resource{URI: "app://b"}), "no Read"},
		{s.Resources(Resource{URI: "app://c", Read: readText(""), Scopes: []string{""}}), "scope"},
		{s.Templates(Template{URI: "app://{"}), "no }"},
		{s.Templates(tpl), "added twice"},
		{s.Templates(Template{URI: "app://t/{x}"}), "no Read"},
		{s.Templates(Template{URI: "app://u/{x}", Read: tpl.Read, Scopes: []string{"a\"b"}}), "scope"},
	} {
		if c.err == nil || !strings.Contains(c.err.Error(), c.want) {
			t.Errorf("err = %v, want %q", c.err, c.want)
		}
	}
}

func TestResourcesRead(t *testing.T) {
	s, _ := newServer(t, map[string]any{"MCPPageSize": 1}, Allow(hideTools))
	secret := Resource{URI: "app://secret", Read: readText("s"), Scopes: []string{"secret:read"}, TTL: time.Hour, MIME: "text/plain", Name: "Secret"}
	failing := Resource{URI: "app://failing", Read: func(context.Context, string) ([]Contents, error) { return nil, errors.New("disk on fire") }}
	if err := s.Resources(secret, failing, Resource{URI: "app://hidden", Read: readText("h")}); err != nil {
		t.Fatal(err)
	}

	noCan := Template{URI: "app://open/{x}", Read: func(_ context.Context, _ string, v map[string]string) ([]Contents, error) {
		return []Contents{{Text: v["x"]}}, nil
	}}
	scoped := Template{URI: "app://scoped/{x}", Scopes: []string{"scoped:read"}, Read: noCan.Read, Can: func(context.Context, string, map[string]string) error { return nil }}
	hidden := Template{URI: "app://orgs/{org}/logs/hidden", Read: noCan.Read}
	if err := s.Templates(hidden, logsTemplate(), noCan, scoped); err != nil {
		t.Fatal(err)
	}

	ctx := as(t.Context(), "user-acme", "secret:read")

	// A fixed resource, with its TTL and MIME type filled in.
	r := ok(t, ctx, s, "resources/read", `"uri":"app://secret"`)
	if string(r["contents"]) != `[{"uri":"app://secret","mimeType":"text/plain","text":"s"}]` || string(r["ttlMs"]) != "3600000" || string(r["cacheScope"]) != `"private"` {
		t.Fatalf("read = %s %s %s", r["contents"], r["ttlMs"], r["cacheScope"])
	}

	// A template's member: its variables, and each part's own URI kept.
	r = ok(t, ctx, s, "resources/read", `"uri":"app://orgs/acme/logs/a/b"`)
	if string(r["contents"]) != `[{"uri":"app://orgs/acme/logs/a/b","mimeType":"text/plain","text":"acme:a/b"},{"uri":"app://other","mimeType":"text/x","blob":"AQ=="}]` {
		t.Fatalf("read = %s", r["contents"])
	}

	// Missing, refused by Allow, and another org's (Can) read the same.
	for _, uri := range []string{"app://nope", "app://hidden", "app://orgs/other/logs/x"} {
		fails(t, ctx, s, "resources/read", `"uri":"`+uri+`"`, -32602, "resource not found")
	}

	// A fixed resource Allow refuses is refused: the template it also fits
	// does not serve it.
	if err := s.Resources(Resource{URI: "app://cfg/hidden", Read: readText("secret")}); err != nil {
		t.Fatal(err)
	}

	if err := s.Templates(Template{URI: "app://cfg/{name}", Read: noCan.Read}); err != nil {
		t.Fatal(err)
	}

	fails(t, ctx, s, "resources/read", `"uri":"app://cfg/hidden"`, -32602, "resource not found")
	if r := ok(t, ctx, s, "resources/read", `"uri":"app://cfg/other"`); !strings.Contains(string(r["contents"]), "other") {
		t.Fatalf("read = %s", r["contents"])
	}

	// A template that Allow refuses gives way to the next that fits.
	if r := ok(t, ctx, s, "resources/read", `"uri":"app://orgs/acme/logs/hidden"`); !strings.Contains(string(r["contents"]), "acme:hidden") {
		t.Fatalf("read = %s", r["contents"])
	}

	// Missing scopes are a 403; Read's problem keeps its text; any other
	// error is internal; bad params are refused; no Can reads anyway.
	fails(t, as(t.Context(), "user-acme"), s, "resources/read", `"uri":"app://secret"`, -32603, "insufficient scope")
	fails(t, ctx, s, "resources/read", `"uri":"app://scoped/1"`, -32603, "insufficient scope")
	fails(t, ctx, s, "resources/read", `"uri":"app://orgs/acme/logs/gone"`, -32602, "no such log")
	fails(t, ctx, s, "resources/read", `"uri":"app://failing"`, -32603, "internal error")
	fails(t, ctx, s, "resources/read", `"uri":1`, -32602, "invalid params")
	fails(t, as(t.Context(), "broken"), s, "resources/read", `"uri":"app://secret"`, -32603, "internal error")
	if r := ok(t, ctx, s, "resources/read", `"uri":"app://open/7"`); !strings.Contains(string(r["contents"]), `"text":"7"`) {
		t.Fatalf("read = %s", r["contents"])
	}
}

func TestResourcesList(t *testing.T) {
	s, _ := newServer(t, map[string]any{"MCPPageSize": 2})
	if err := s.Resources(Resource{URI: "app://a", Read: readText("a")}, Resource{URI: "app://b", Name: "B", Read: readText("b")}); err != nil {
		t.Fatal(err)
	}

	// Without a template List the list is the same for everyone.
	r := ok(t, t.Context(), s, "resources/list", "")
	if string(r["cacheScope"]) != `"public"` || string(r["resources"]) != `[{"uri":"app://a","name":"app://a"},{"uri":"app://b","name":"B"}]` {
		t.Fatalf("list = %s %s", r["resources"], r["cacheScope"])
	}

	// A template List makes it the caller's own, after the fixed ones,
	// across pages.
	if err := s.Templates(logsTemplate(), Template{URI: "app://x/{y}", Read: logsTemplate().Read}); err != nil {
		t.Fatal(err)
	}

	ctx := as(t.Context(), "user-acme")
	r = ok(t, ctx, s, "resources/list", "")
	if string(r["cacheScope"]) != `"private"` || r["nextCursor"] == nil {
		t.Fatalf("list = %s", r["cacheScope"])
	}

	r = ok(t, ctx, s, "resources/list", `"cursor":`+string(r["nextCursor"]))
	if string(r["resources"]) != `[{"uri":"app://orgs/acme/logs/today","name":"app://orgs/acme/logs/today"}]` || r["nextCursor"] != nil {
		t.Fatalf("second page = %s", r["resources"])
	}

	// Templates list, and the failures.
	r = ok(t, ctx, s, "resources/templates/list", "")
	if !strings.Contains(string(r["resourceTemplates"]), `{"uriTemplate":"app://orgs/{org}/logs/{+path}","name":"Logs","mimeType":"text/plain"}`) {
		t.Fatalf("templates = %s", r["resourceTemplates"])
	}

	fails(t, as(t.Context(), "user-bad"), s, "resources/list", "", -32603, "internal error")
	fails(t, ctx, s, "resources/list", `"cursor":"!"`, -32602, "invalid cursor")
	s.allow = hideTools
	fails(t, as(t.Context(), "broken"), s, "resources/list", "", -32603, "internal error")
	fails(t, as(t.Context(), "broken"), s, "resources/templates/list", "", -32603, "internal error")
}
