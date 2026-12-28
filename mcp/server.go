package mcp

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go.vel.build/velocity"
	"go.vel.build/velocity/config"
	"go.vel.build/velocity/crypt"
	"go.vel.build/velocity/db"
	"go.vel.build/velocity/internal/appconfig"
	"go.vel.build/velocity/internal/mcphook"
	"go.vel.build/velocity/internal/originhook"
	"go.vel.build/velocity/internal/probe"
	"go.vel.build/velocity/internal/tablefile"
	"go.vel.build/velocity/log"
	"go.vel.build/velocity/ratelimit"
	"go.vel.build/velocity/sse"
)

// init lets the approvals suite reach the table's files and the server.
func init() {
	mcphook.Table = table
	mcphook.Serve = func(ctx context.Context, srv any, b []byte) []byte { return srv.(*Server).serveOne(ctx, b) }
}

// Server is the app's MCP server. Many goroutines may use one at once.
type Server struct {
	// cfg is the server's settings, and name its serverInfo name.
	cfg  Config
	name string
	// d serves the requests, whatever carries them.
	d *dispatcher
	// db keeps approvals; nil allows no gated tool.
	db *db.DB
	// check has the approvals table checked at the server's start; Tools
	// calls it for a tool that waits for approval.
	check func() error
	// keys seals request state; nil leaves input required unavailable.
	keys *crypt.Keyring
	// log takes the errors a client may not read.
	log *log.Logger
	// rate limits each caller's tool calls; nil when Rate is 0.
	rate *ratelimit.Limiter
	// allow, lives and hub are what the Options set.
	allow func(ctx context.Context) (func(Feature) bool, error)
	lives map[string]func(ctx context.Context, id string) (bool, error)
	hub   *sse.Hub

	// mu serialises changes to cat, which readers load without a lock;
	// next is the position the next feature added gets.
	mu   sync.Mutex
	cat  atomic.Pointer[catalog]
	next uint64

	// watches are the open listens; done closes when the server does.
	watches watches
	done    chan struct{}
	close   func()
	// trimmed is when this process last trimmed lapsed approvals, in Unix
	// milliseconds.
	trimmed atomic.Int64

	// origins are the origins the app's router trusts, which an Origin
	// header must name; src starts stdio's roots, nil when tracing is off.
	origins []string
	src     *probe.Source
	// fmu guards the HTTP counts: open requests and listens by caller, and
	// listens on this process.
	fmu      sync.Mutex
	flight   map[string]int
	listens  map[string]int
	nStreams int
}

// Option changes how Open opens the server.
type Option func(*options)

// options are what the Options set.
type options struct {
	hub   *sse.Hub
	allow func(ctx context.Context) (func(Feature) bool, error)
	lives map[string]func(ctx context.Context, id string) (bool, error)
	// errs are the Options' own mistakes, which Open returns.
	errs []error
}

// Open returns the app's server, with the settings of its MCP fields. It
// fails when Rate is on and the app has no RateLimits. Once ctx ends, as
// the app's does at shutdown, the listens end as Close ends them. It
// takes the origins the app's router trusts once, here: set them, with
// WebTrustedOrigins or app.Web.Origins, before Open; a later change is not
// seen.
func Open(ctx context.Context, app *velocity.App, opts ...Option) (*Server, error) {
	if app == nil {
		return nil, errors.New("mcp: Open with a nil app")
	}

	// Read the settings from the app's MCP fields.
	cfg := DefaultConfig()
	if err := appconfig.Read(app, "MCP", &cfg); err != nil {
		return nil, err
	}

	// Collect the options.
	o := options{lives: map[string]func(context.Context, string) (bool, error){}}
	for _, opt := range opts {
		if opt != nil {
			opt(&o)
		}
	}

	// Check the settings and the options.
	errs := append(slices.Clone(o.errs), check(cfg), checkApproveURL(cfg.ApproveURL))
	if cfg.Rate > 0 && app.RateLimits == nil {
		errs = append(errs, config.Invalid("mcp", "Rate", cfg.Rate, "needs the app's RateLimits: declare RateLimitDriver, or set MCP_RATE=0"))
	}

	if err := errors.Join(errs...); err != nil {
		return nil, appconfig.Err(app, err)
	}

	// Name the server: its own Name, else the app's.
	s := &Server{cfg: cfg, name: cfg.Name, db: app.DB, keys: app.Keys, log: app.Log, allow: o.allow, lives: o.lives, hub: o.hub, done: make(chan struct{})}
	if s.name == "" {
		var own struct{ Name string }
		_ = appconfig.Read(app, "", &own)
		s.name = cmp.Or(own.Name, "mcp")
	}

	// Check the approvals table when the server starts, once a tool needs it.
	s.check = func() error {
		return tablefile.AtStart(ctx, app, func(ctx context.Context) error { return checkApprovals(ctx, s.db) })
	}

	// Limit tool calls: Rate a minute, a tenth of it at once. A valid Rate
	// and a store cannot fail here.
	if cfg.Rate > 0 {
		s.rate, _ = ratelimit.New(ratelimit.Config{Name: "mcp", Rate: cfg.Rate, Per: time.Minute, Burst: max(1, cfg.Rate/10)}, app.RateLimits)
	}

	// Take the origins the router trusts, and the tracer stdio's roots
	// report to.
	s.origins, s.flight, s.listens = originhook.Trusted(app.Web), map[string]int{}, map[string]int{}
	s.src = probe.AppSource(app)

	// Serve the features, and take change notices from every process.
	s.cat.Store(&catalog{tools: map[string]*tool{}, resources: map[string]*resource{}, templates: map[string]*template{}, prompts: map[string]*prompt{}})
	s.d = newDispatcher(cfg, Info{Name: s.name, Version: cfg.Version}, s.caps, s.routes(), app.Keys, app.Log)
	stop := func() {}
	if s.hub != nil {
		stop = s.hub.Watch(s.fromHub)
	}

	// The app's shutdown, which ends ctx, ends the listens as Close does.
	var unhook func() bool
	s.close = sync.OnceFunc(func() {
		close(s.done)
		stop()
		unhook()
	})
	unhook = context.AfterFunc(ctx, s.close)

	return s, nil
}

// checkApproveURL refuses an ApproveURL that is not an absolute https URL,
// or http on a loopback host, without a query, a fragment or a user.
func checkApproveURL(raw string) error {
	if raw == "" {
		return nil
	}

	u, err := url.Parse(raw)
	switch {
	case err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "":
		return config.Invalid("mcp", "ApproveURL", raw, "must be an absolute URL with no user, query or fragment")
	case u.Scheme == "https", u.Scheme == "http" && loopback(u.Hostname()):
		return nil
	}

	return config.Invalid("mcp", "ApproveURL", raw, "must be https, or http on a loopback host")
}

// loopback reports whether host is localhost or a loopback address.
func loopback(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}

	ip := net.ParseIP(host)

	return ip != nil && ip.IsLoopback()
}

// Close ends the server's listen streams; app.OnClose(srv.Close).
func (s *Server) Close() error {
	s.close()

	return nil
}

// Hub carries change notices to the listen streams of every process, on
// channel mcp. Without one they reach this process's streams.
func Hub(h *sse.Hub) Option {
	return func(o *options) {
		if h == nil {
			o.errs = append(o.errs, errors.New("mcp: Hub with a nil hub"))
		}

		o.hub = h
	}
}

// Allow filters what each request sees and may call. f runs once per
// request and returns the test for each feature; tools, resources and
// prompts it refuses are not listed and answer as unknown.
func Allow(f func(ctx context.Context) (func(Feature) bool, error)) Option {
	return func(o *options) {
		if f == nil {
			o.errs = append(o.errs, errors.New("mcp: Allow with a nil func"))
		}

		o.allow = f
	}
}

// Live adds the check Decide runs on a stored credential whose auth.Caller
// Via is via:id, such as apikey:3QZP7TJ4WLMR5XNV. f gets the id, on
// Decide's ctx, and must return true only when the credential still works.
// A credential whose scheme has no check, whose id is empty, or whose
// check returns false is refused. A check that returns an error leaves the
// approval waiting and Decide returns that error, so a person may retry;
// nothing runs.
func Live(via string, f func(ctx context.Context, id string) (bool, error)) Option {
	return func(o *options) {
		switch {
		case via == "" || strings.Contains(via, ":"):
			o.errs = append(o.errs, fmt.Errorf("mcp: Live scheme %q must be set and hold no colon", via))
		case f == nil:
			o.errs = append(o.errs, fmt.Errorf("mcp: Live %s with a nil func", via))
		case o.lives[via] != nil:
			o.errs = append(o.errs, fmt.Errorf("mcp: two Live checks for %s", via))
		default:
			o.lives[via] = f
		}
	}
}

// Kind is a kind of feature.
type Kind string

// The kinds of features.
const (
	KindTool     Kind = "tool"
	KindResource Kind = "resource"
	KindTemplate Kind = "template"
	KindPrompt   Kind = "prompt"
)

// Feature is one tool, resource, template or prompt, as Allow sees it.
type Feature struct {
	Kind Kind
	// Name is a tool's or prompt's name, a resource's URI, a template's
	// URI template.
	Name string
}

// catalog is the features a server serves. A change makes a new one, so
// a request reads one catalog throughout without a lock.
type catalog struct {
	// Each kind in the order added, and by name, URI or URI template.
	toolList     []*tool
	tools        map[string]*tool
	resourceList []*resource
	resources    map[string]*resource
	templateList []*template
	templates    map[string]*template
	promptList   []*prompt
	prompts      map[string]*prompt
	// subscribe is true once a resource, or a template with Can, exists;
	// completes once a feature has Complete.
	subscribe, completes bool
}

// clone returns a copy of c that a change may edit.
func (c *catalog) clone() *catalog {
	n := *c
	n.toolList, n.tools = slices.Clone(c.toolList), maps.Clone(c.tools)
	n.resourceList, n.resources = slices.Clone(c.resourceList), maps.Clone(c.resources)
	n.templateList, n.templates = slices.Clone(c.templateList), maps.Clone(c.templates)
	n.promptList, n.prompts = slices.Clone(c.promptList), maps.Clone(c.prompts)

	return &n
}

// change runs edit on a copy of the catalog and serves the copy, unless
// edit fails; then nothing changes.
func (s *Server) change(edit func(c *catalog) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	c := s.cat.Load().clone()
	if err := edit(c); err != nil {
		return err
	}

	s.cat.Store(c)

	return nil
}

// pos returns the next feature's position; the caller holds mu.
func (s *Server) pos() uint64 {
	s.next++

	return s.next
}

// caps returns the capabilities the server declares now.
func (s *Server) caps() ServerCaps {
	c := s.cat.Load()

	return ServerCaps{
		Tools:       &ListCaps{ListChanged: true},
		Prompts:     &ListCaps{ListChanged: true},
		Resources:   &ResourceCaps{Subscribe: c.subscribe, ListChanged: true},
		Completions: c.completes,
	}
}

// routes returns the methods the features serve.
func (s *Server) routes() map[string]route {
	return map[string]route{
		"tools/list":               {run: s.listTools},
		"tools/call":               {gate: s.toolGate, run: s.callTool, input: true},
		"resources/list":           {run: s.listResources},
		"resources/templates/list": {run: s.listTemplates},
		"resources/read":           {gate: s.readGate, run: s.read, input: true},
		"prompts/list":             {run: s.listPrompts},
		"prompts/get":              {gate: s.promptGate, run: s.getPrompt, input: true},
		"completion/complete":      {gate: s.completeGate, run: s.complete},
		"subscriptions/listen":     {run: s.listen, listen: true},
	}
}

// allowOf returns the test of each feature for the request of ctx: Allow's,
// or one that passes all. Allow returning no test refuses everything.
func (s *Server) allowOf(ctx context.Context) (func(Feature) bool, error) {
	if s.allow == nil {
		return func(Feature) bool { return true }, nil
	}

	f, err := s.allow(ctx)
	if err != nil {
		return nil, fmt.Errorf("mcp: Allow: %w", err)
	}

	if f == nil {
		return func(Feature) bool { return false }, nil
	}

	return f, nil
}

// cacheScope is the cacheScope of a list result: private when its content
// may differ between callers, by Allow or by varies, else public.
func (s *Server) cacheScope(varies bool) string {
	if s.allow != nil || varies {
		return "private"
	}

	return "public"
}

// nopSender is a sender that drops every notice.
type nopSender struct{}

func (nopSender) start()                             {}
func (nopSender) send(context.Context, []byte) error { return nil }

// serveOne answers b, one message, as a stream would, notices dropped; nil
// for no reply.
func (s *Server) serveOne(ctx context.Context, b []byte) []byte {
	m, bad := decode(b)
	if bad != nil {
		if m.ID == nil && m.Method != "" {
			return nil
		}

		return encode(errReply(m.ID, bad))
	}

	reply, _, ok := s.d.serve(ctx, m, "", nopSender{})
	if !ok {
		return nil
	}

	return encode(reply)
}
