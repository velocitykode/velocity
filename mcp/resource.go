package mcp

import (
	"cmp"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"
)

// Resource is data at a fixed URI that a client reads into its model's
// context.
type Resource struct {
	URI                            string
	Name, Title, Description, MIME string
	// Scopes must all be held, through auth.Need.
	Scopes []string
	// TTL is how long a client may keep what it read; 0 is not at all.
	TTL  time.Duration
	Read func(ctx context.Context, uri string) ([]Contents, error)
}

// Template is a family of resources whose URIs fit one template, such as
// shop://orders/{order}/history.
type Template struct {
	// URI is literal text, {name} for one segment, {+name} for the rest.
	URI                            string
	Name, Title, Description, MIME string
	Scopes                         []string
	TTL                            time.Duration
	// Can returns nil when the request may read uri, whose variables are
	// vars. The server calls it before each Read, for each URI a listen
	// asks for, and before Complete with only the variables the client
	// named, the others left as written in uri. A template without Can
	// serves reads, which must then check access themselves, and refuses
	// every listen on its URIs.
	Can  func(ctx context.Context, uri string, vars map[string]string) error
	Read func(ctx context.Context, uri string, vars map[string]string) ([]Contents, error)
	// List returns the family's members for resources/list; nil lists
	// none.
	List func(ctx context.Context) ([]Resource, error)
	// Complete returns values for variable arg starting with value. known
	// holds only the template's variables the client named, which Can
	// passed; without Can, Complete must check access itself.
	Complete func(ctx context.Context, arg, value string, known map[string]string) ([]string, error)
}

// Contents is what reading a resource returns: Text, or Blob sent base64.
type Contents struct {
	URI  string `json:"uri"`
	MIME string `json:"mimeType,omitzero"`
	Text string `json:"text,omitzero"`
	Blob []byte `json:"blob,omitzero"`
}

// MarshalJSON writes c with its text always unless it is a blob, "" too,
// as the specification requires of text contents.
func (c Contents) MarshalJSON() ([]byte, error) {
	type plain Contents
	w := struct {
		plain
		Text *string `json:"text,omitzero"`
	}{plain: plain(c)}
	if c.Blob == nil || c.Text != "" {
		w.Text = &c.Text
	}

	return json.Marshal(w)
}

// resource is a Resource as the server keeps it.
type resource struct {
	Resource
	pos  uint64
	wire jsontext.Value
}

// template is a Template as the server keeps it, with its matcher.
type template struct {
	Template
	pos  uint64
	wire jsontext.Value
	// re matches the URIs of the family; vars are its variables in order.
	re   *regexp.Regexp
	vars []string
}

// resourceWire is a resource in resources/list.
type resourceWire struct {
	URI         string `json:"uri"`
	Name        string `json:"name"`
	Title       string `json:"title,omitzero"`
	Description string `json:"description,omitzero"`
	MIME        string `json:"mimeType,omitzero"`
}

// wireOfResource returns r's list entry; a resource with no Name is named
// by its URI.
func wireOfResource(r Resource) jsontext.Value {
	b, _ := json.Marshal(resourceWire{URI: r.URI, Name: cmp.Or(r.Name, r.URI), Title: r.Title, Description: r.Description, MIME: r.MIME})

	return b
}

// templateWire is a template in resources/templates/list.
type templateWire struct {
	URITemplate string `json:"uriTemplate"`
	Name        string `json:"name"`
	Title       string `json:"title,omitzero"`
	Description string `json:"description,omitzero"`
	MIME        string `json:"mimeType,omitzero"`
}

// Resources adds fixed resources.
func (s *Server) Resources(rs ...Resource) error {
	err := s.change(func(c *catalog) error {
		for _, r := range rs {
			// Check the resource.
			u, err := url.Parse(r.URI)
			switch {
			case err != nil || u.Scheme == "":
				return fmt.Errorf("mcp: resource URI %q must be an absolute URI", r.URI)
			case c.resources[r.URI] != nil:
				return fmt.Errorf("mcp: resource %s is added twice", r.URI)
			case r.Read == nil:
				return fmt.Errorf("mcp: resource %s has no Read", r.URI)
			}

			if err := checkScopes("resource "+r.URI, r.Scopes); err != nil {
				return err
			}

			// Keep it with its list entry.
			r.Scopes = cloneScopes(r.Scopes)
			rs := &resource{Resource: r, pos: s.pos(), wire: wireOfResource(r)}
			c.resourceList = append(c.resourceList, rs)
			c.resources[r.URI] = rs
			c.subscribe = true
		}

		return nil
	})
	if err != nil {
		return err
	}

	s.deliver(Change{Kind: KindResource})

	return nil
}

// Templates adds resource templates.
func (s *Server) Templates(ts ...Template) error {
	err := s.change(func(c *catalog) error {
		for _, t := range ts {
			// Check the template.
			re, vars, err := parseTemplate(t.URI)
			switch {
			case err != nil:
				return err
			case c.templates[t.URI] != nil:
				return fmt.Errorf("mcp: template %s is added twice", t.URI)
			case t.Read == nil:
				return fmt.Errorf("mcp: template %s has no Read", t.URI)
			}

			if err := checkScopes("template "+t.URI, t.Scopes); err != nil {
				return err
			}

			// Keep it with its matcher and list entry.
			t.Scopes = cloneScopes(t.Scopes)
			w, _ := json.Marshal(templateWire{URITemplate: t.URI, Name: cmp.Or(t.Name, t.URI), Title: t.Title, Description: t.Description, MIME: t.MIME})
			tp := &template{Template: t, pos: s.pos(), wire: w, re: re, vars: vars}
			c.templateList = append(c.templateList, tp)
			c.templates[t.URI] = tp
			c.subscribe = c.subscribe || t.Can != nil
			c.completes = c.completes || t.Complete != nil
		}

		return nil
	})
	if err != nil {
		return err
	}

	s.deliver(Change{Kind: KindResource})

	return nil
}

// parseTemplate returns the matcher of uri, a URI template of literal text,
// {name} for one segment and {+name} for the rest, and its variables. A
// variable must have a name of letters, digits and _, appear once, not
// follow another directly, and {+name} must come last.
func parseTemplate(uri string) (*regexp.Regexp, []string, error) {
	bad := func(why string) error { return fmt.Errorf("mcp: template %q: %s", uri, why) }
	if uri == "" {
		return nil, nil, bad("is empty")
	}

	var pat strings.Builder
	pat.WriteString("^")
	var vars []string
	rest, plusSeen := uri, false
	for rest != "" {
		// Literal text up to the next variable.
		lit, after, found := strings.Cut(rest, "{")
		switch {
		case strings.Contains(lit, "}"):
			return nil, nil, bad("has a } with no {")
		case lit != "" && plusSeen:
			return nil, nil, bad("has text after {+name}")
		}

		pat.WriteString(regexp.QuoteMeta(lit))
		if !found {
			break
		}

		// The variable.
		name, tail, closed := strings.Cut(after, "}")
		bare, plus := strings.CutPrefix(name, "+")
		switch {
		case !closed:
			return nil, nil, bad("has a { with no }")
		case !validName(bare, 64, false) || strings.Contains(bare, "-"):
			return nil, nil, bad(fmt.Sprintf("variable %q must be letters, digits and _", name))
		case plusSeen:
			return nil, nil, bad("has a variable after {+name}")
		case len(vars) > 0 && lit == "":
			return nil, nil, bad("has two variables with no text between")
		case slices.Contains(vars, bare):
			return nil, nil, bad("names " + bare + " twice")
		}

		if plus {
			pat.WriteString("(.+)")
		} else {
			pat.WriteString("([^/]+)")
		}

		vars, rest, plusSeen = append(vars, bare), tail, plus
	}

	pat.WriteString("$")

	return regexp.MustCompile(pat.String()), vars, nil
}

// match returns the variables of uri when it fits t.
func (t *template) match(uri string) (map[string]string, bool) {
	m := t.re.FindStringSubmatch(uri)
	if m == nil {
		return nil, false
	}

	vars := make(map[string]string, len(t.vars))
	for i, v := range t.vars {
		vars[v] = m[i+1]
	}

	return vars, true
}

// errNotFound is the answer to a resource that is not there, that Allow or
// Can refuses: the same for each, so URIs cannot be probed.
var errNotFound = invalid("resource not found")

// readKey is the context key of the resource the resources/read gate found.
type readKey struct{}

// readTarget is what a resources/read reads: a fixed resource, or a
// template's member with its variables.
type readTarget struct {
	uri  string
	res  *resource
	tpl  *template
	vars map[string]string
}

// readGate finds the resource of the request's URI: a fixed one, else the
// first template it fits that Allow passes; then the scopes, then the
// template's Can.
func (s *Server) readGate(ctx context.Context, params jsontext.Value) (context.Context, error) {
	// The core read uri as a string already, so this cannot fail.
	var p struct {
		URI string `json:"uri"`
	}
	_ = json.Unmarshal(params, &p)

	t, err := s.find(ctx, p.URI)
	if err != nil {
		return ctx, err
	}

	return context.WithValue(ctx, readKey{}, t), nil
}

// resolve returns the target of uri: its fixed resource when Allow passes
// it, none when Allow refuses it, else the first template it fits that
// Allow passes, which alone decides
// with its scopes and Can. Reads and listens both resolve through it.
func resolve(c *catalog, allow func(Feature) bool, uri string) (readTarget, bool) {
	if r := c.resources[uri]; r != nil {
		// A fixed resource Allow refuses is refused: no template serves it.
		return readTarget{uri: uri, res: r}, allow(Feature{Kind: KindResource, Name: uri})
	}

	for _, t := range c.templateList {
		if vars, ok := t.match(uri); ok && allow(Feature{Kind: KindTemplate, Name: t.URI}) {
			return readTarget{uri: uri, tpl: t, vars: vars}, true
		}
	}

	return readTarget{}, false
}

// find returns the target of uri for a read, with its scopes and Can
// checked.
func (s *Server) find(ctx context.Context, uri string) (readTarget, error) {
	allow, err := s.allowOf(ctx)
	if err != nil {
		return readTarget{}, err
	}

	t, ok := resolve(s.cat.Load(), allow, uri)
	switch {
	case !ok:
		return readTarget{}, errNotFound
	case t.res != nil:
		return t, need(ctx, t.res.Scopes)
	}

	if err := need(ctx, t.tpl.Scopes); err != nil {
		return readTarget{}, err
	}

	if t.tpl.Can != nil && t.tpl.Can(ctx, uri, t.vars) != nil {
		return readTarget{}, errNotFound
	}

	return t, nil
}

// readResult is a resources/read result.
type readResult struct {
	Contents []Contents `json:"contents"`
	TTL      int64      `json:"ttlMs"`
	Scope    string     `json:"cacheScope"`
}

// read serves resources/read after its gate: it reads the target, each
// part's URI and MIME type filled from the request when unset.
func (s *Server) read(ctx context.Context, _ jsontext.Value) (any, error) {
	t := ctx.Value(readKey{}).(readTarget)

	// Read it.
	var cs []Contents
	var err error
	var mime string
	var ttl time.Duration
	if t.res != nil {
		cs, err = t.res.Read(ctx, t.uri)
		mime, ttl = t.res.MIME, t.res.TTL
	} else {
		cs, err = t.tpl.Read(ctx, t.uri, t.vars)
		mime, ttl = t.tpl.MIME, t.tpl.TTL
	}

	if err != nil {
		return nil, err
	}

	// Fill what each part left out.
	out := make([]Contents, len(cs))
	for i, c := range cs {
		c.URI, c.MIME = cmp.Or(c.URI, t.uri), cmp.Or(c.MIME, mime)
		out[i] = c
	}

	return readResult{Contents: out, TTL: ttlMs(ttl), Scope: "private"}, nil
}
