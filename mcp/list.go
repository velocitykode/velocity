package mcp

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"time"
)

// listParams are the params of a list method.
type listParams struct {
	Cursor string `json:"cursor"`
}

// cursorOf returns the cursor of a list request's params.
func cursorOf(params jsontext.Value) (string, error) {
	var p listParams
	if params != nil {
		if err := json.Unmarshal(params, &p); err != nil {
			return "", invalid("invalid params")
		}
	}

	return p.Cursor, nil
}

// listed is one item of a list, as JSON, at its position.
type listed struct {
	pos  uint64
	wire jsontext.Value
}

// listPage returns one page of items, the request's cursor taken from
// params, as the result of a list whose member is key, with the cache
// hint of lists; varies marks content that may differ between callers.
func (s *Server) listPage(params jsontext.Value, key string, items []listed, varies bool) (any, error) {
	cursor, err := cursorOf(params)
	if err != nil {
		return nil, err
	}

	if !s.made(cursor, key == "resources") {
		return nil, errCursor
	}

	got, next, err := page(items, func(l listed) uint64 { return l.pos }, cursor, s.cfg.PageSize)
	if err != nil {
		return nil, err
	}

	wires := make([]jsontext.Value, len(got))
	for i, l := range got {
		wires[i] = l.wire
	}

	out := map[string]any{key: wires, "ttlMs": ttlMs(s.cfg.ListTTL), "cacheScope": s.cacheScope(varies)}
	if next != "" {
		out["nextCursor"] = next
	}

	return out, nil
}

// made reports whether cursor names a position this server could have
// given: a feature's, or with members a template member's. A cursor that
// does not decode is page's to refuse.
func (s *Server) made(cursor string, members bool) bool {
	b, err := base64.RawURLEncoding.DecodeString(cursor)
	if cursor == "" || err != nil || len(b) != 8 {
		return true
	}

	s.mu.Lock()
	n := s.next
	s.mu.Unlock()

	p := binary.BigEndian.Uint64(b)

	return p <= n || members && p > memberBase && p < memberBase+(n+1)<<memberShift
}

// listTools serves tools/list: the tools Allow passes, in the order added.
func (s *Server) listTools(ctx context.Context, params jsontext.Value) (any, error) {
	allow, err := s.allowOf(ctx)
	if err != nil {
		return nil, err
	}

	// A tool whose scopes the credential lacks is not listed, so a list
	// with scoped tools differs between callers.
	var items []listed
	varies := false
	for _, t := range s.cat.Load().toolList {
		varies = varies || len(t.Scopes) > 0
		if allow(Feature{Kind: KindTool, Name: t.Name}) && holds(ctx, t.Scopes) {
			items = append(items, listed{t.pos, t.wire})
		}
	}

	return s.listPage(params, "tools", items, varies)
}

// The positions of the resources a template lists: after every fixed
// resource, by the template's position, then by place in its list.
const (
	memberBase  = 1 << 62
	memberShift = 32
)

// listResources serves resources/list: the fixed resources Allow passes,
// then the members each template it passes lists.
func (s *Server) listResources(ctx context.Context, params jsontext.Value) (any, error) {
	allow, err := s.allowOf(ctx)
	if err != nil {
		return nil, err
	}

	// The fixed resources first, those whose scopes the credential holds.
	c := s.cat.Load()
	var items []listed
	varies := false
	for _, r := range c.resourceList {
		varies = varies || len(r.Scopes) > 0
		if allow(Feature{Kind: KindResource, Name: r.URI}) && holds(ctx, r.Scopes) {
			items = append(items, listed{r.pos, r.wire})
		}
	}

	// Then the members each template's List gives, in its order: only for
	// a credential with the template's scopes, and each member only when a
	// read of it resolves to this template and Can passes it; a member a
	// fixed resource or an earlier template serves lists under that one. A List may answer each caller
	// its own, so the list is private.
	for _, t := range c.templateList {
		varies = varies || t.List != nil || len(t.Scopes) > 0
		if t.List == nil || !allow(Feature{Kind: KindTemplate, Name: t.URI}) || !holds(ctx, t.Scopes) {
			continue
		}

		members, err := t.List(ctx)
		if err != nil {
			return nil, err
		}

		for i, r := range members {
			got, ok := resolve(c, allow, r.URI)
			if ok && got.tpl == t && (t.Can == nil || t.Can(ctx, r.URI, got.vars) == nil) {
				items = append(items, listed{memberBase + t.pos<<memberShift + uint64(i) + 1, wireOfResource(r)})
			}
		}
	}

	return s.listPage(params, "resources", items, varies)
}

// listTemplates serves resources/templates/list.
func (s *Server) listTemplates(ctx context.Context, params jsontext.Value) (any, error) {
	allow, err := s.allowOf(ctx)
	if err != nil {
		return nil, err
	}

	var items []listed
	varies := false
	for _, t := range s.cat.Load().templateList {
		varies = varies || len(t.Scopes) > 0
		if allow(Feature{Kind: KindTemplate, Name: t.URI}) && holds(ctx, t.Scopes) {
			items = append(items, listed{t.pos, t.wire})
		}
	}

	return s.listPage(params, "resourceTemplates", items, varies)
}

// listPrompts serves prompts/list.
func (s *Server) listPrompts(ctx context.Context, params jsontext.Value) (any, error) {
	allow, err := s.allowOf(ctx)
	if err != nil {
		return nil, err
	}

	var items []listed
	varies := false
	for _, p := range s.cat.Load().promptList {
		varies = varies || len(p.Scopes) > 0
		if allow(Feature{Kind: KindPrompt, Name: p.Name}) && holds(ctx, p.Scopes) {
			items = append(items, listed{p.pos, p.wire})
		}
	}

	return s.listPage(params, "prompts", items, varies)
}

// ttlMs returns d as the milliseconds of a cache hint.
func ttlMs(d time.Duration) int64 { return d.Milliseconds() }
