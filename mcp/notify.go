package mcp

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	"go.vel.build/velocity/auth"
	"go.vel.build/velocity/db"
	"go.vel.build/velocity/internal/authctx"
	"go.vel.build/velocity/internal/sessionhook"
	"go.vel.build/velocity/sse"
)

// Change is one change a listen passes on, and one a client's Listen
// yields.
type Change struct {
	Kind Kind
	URI  string
}

// hubChannel is the sse channel change notices cross processes on.
const hubChannel = "mcp"

// errBehind ends a listen that fell Buffer notices behind.
var errBehind = errors.New("mcp: listen fell behind")

// watcher is what subscriptions/listen serves: agree says which notices a
// listen gets, watch passes them on until it ends.
type watcher interface {
	// agree returns f without the URIs the caller may not read.
	agree(ctx context.Context, f Filter) Filter
	// watch calls emit with each change f lets through until ctx ends,
	// emit fails, the server closes (errShutdown) or the listen falls
	// Buffer notices behind (errBehind). It never makes a sender wait.
	watch(ctx context.Context, f Filter, emit func(Change) error) error
}

// The server is the watcher of its listens.
var _ watcher = (*Server)(nil)

// watches are a server's open listens.
type watches struct {
	mu  sync.Mutex
	set map[*watch]struct{}
}

// watch is one open listen.
type watch struct {
	f  Filter
	ch chan Change
	// behind closes once ch was full when a change came; over says so.
	behind chan struct{}
	over   bool
}

// wants reports whether w's filter lets c through: a list change of a kind
// it asked for, or an update of a URI it watches.
func (w *watch) wants(c Change) bool {
	switch {
	case c.Kind == KindTool:
		return w.f.Tools
	case c.Kind == KindPrompt:
		return w.f.Prompts
	case c.URI == "":
		return w.f.Resources
	}

	return slices.Contains(w.f.URIs, c.URI)
}

// Changed tells listening clients, on every process when the server has a
// Hub, that the lists of kinds changed. Like sse's Publish it takes the
// app's transaction: the notice goes out when tx commits.
func (s *Server) Changed(ctx context.Context, tx db.Querier, kinds ...Kind) error {
	// A template's family is part of the resource list.
	var changes []Change
	for _, k := range kinds {
		switch k {
		case KindTool, KindPrompt, KindResource:
		case KindTemplate:
			k = KindResource
		default:
			return fmt.Errorf("mcp: Changed with kind %q", k)
		}

		changes = append(changes, Change{Kind: k})
	}

	for _, c := range changes {
		if err := s.send(ctx, tx, c); err != nil {
			return err
		}
	}

	return nil
}

// Updated tells clients that listen to uri that it changed.
func (s *Server) Updated(ctx context.Context, tx db.Querier, uri string) error {
	if uri == "" {
		return errors.New("mcp: Updated with no URI")
	}

	return s.send(ctx, tx, Change{Kind: KindResource, URI: uri})
}

// hubChange is a change as the hub carries it, naming its server.
type hubChange struct {
	Server string `json:"s"`
	Kind   Kind   `json:"k"`
	URI    string `json:"u,omitzero"`
}

// send passes c on: through the hub, which keeps it to tx's commit, or to
// this process's listens when tx, a *db.Tx, commits, and at once without
// one.
func (s *Server) send(ctx context.Context, tx db.Querier, c Change) error {
	if s.hub != nil {
		data, _ := json.Marshal(hubChange{Server: s.name, Kind: c.Kind, URI: c.URI})

		return s.hub.Publish(ctx, tx, hubChannel, sse.Event{Name: "change", Data: string(data)})
	}

	if t, ok := tx.(*db.Tx); ok && t != nil {
		t.AfterCommit(func() { s.deliver(c) })

		return nil
	}

	s.deliver(c)

	return nil
}

// fromHub passes on a change the hub carried from any process, when it is
// this server's.
func (s *Server) fromHub(m sse.Message) {
	var c hubChange
	if m.Channel != hubChannel || json.Unmarshal([]byte(m.Data), &c) != nil || c.Server != s.name {
		return
	}

	s.deliver(Change{Kind: c.Kind, URI: c.URI})
}

// deliver gives c to every listen that wants it, never waiting: a listen
// whose buffer is full falls behind and ends.
func (s *Server) deliver(c Change) {
	s.watches.mu.Lock()
	defer s.watches.mu.Unlock()

	for w := range s.watches.set {
		if !w.wants(c) {
			continue
		}

		select {
		case w.ch <- c:
		default:
			if !w.over {
				w.over = true
				close(w.behind)
			}
		}
	}
}

// watch calls emit with each change f lets through; see watcher.
func (s *Server) watch(ctx context.Context, f Filter, emit func(Change) error) error {
	// Join the listens, unless the server closed.
	w := &watch{f: f, ch: make(chan Change, s.cfg.Buffer), behind: make(chan struct{})}
	s.watches.mu.Lock()
	select {
	case <-s.done:
		s.watches.mu.Unlock()

		return errShutdown
	default:
	}

	if s.watches.set == nil {
		s.watches.set = map[*watch]struct{}{}
	}

	s.watches.set[w] = struct{}{}
	s.watches.mu.Unlock()

	defer func() {
		s.watches.mu.Lock()
		delete(s.watches.set, w)
		s.watches.mu.Unlock()
	}()

	// Pass changes on until something ends the listen.
	for {
		select {
		case c := <-w.ch:
			if err := emit(c); err != nil {
				return err
			}
		case <-w.behind:
			return errBehind
		case <-s.done:
			return errShutdown
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// agree returns f without the URIs the caller may not read: a fixed
// resource Allow passes, whose scopes the credential holds, or a member of
// a template with Can that Allow passes, whose scopes the credential holds
// and whose Can passes. A template without Can refuses every listen.
func (s *Server) agree(ctx context.Context, f Filter) Filter {
	out := Filter{Tools: f.Tools, Prompts: f.Prompts, Resources: f.Resources}
	allow, err := s.allowOf(ctx)
	if err != nil {
		return out
	}

	c := s.cat.Load()
	for _, uri := range f.URIs {
		if !slices.Contains(out.URIs, uri) && s.mayWatch(ctx, c, allow, uri) {
			out.URIs = append(out.URIs, uri)
		}
	}

	return out
}

// mayWatch reports whether the caller may listen to uri: the target a
// read would resolve to, whose scopes the credential holds; a template's
// member needs its Can, and passing it.
func (s *Server) mayWatch(ctx context.Context, c *catalog, allow func(Feature) bool, uri string) bool {
	t, ok := resolve(c, allow, uri)
	switch {
	case !ok:
		return false
	case t.res != nil:
		return holds(ctx, t.res.Scopes)
	}

	return t.tpl.Can != nil && holds(ctx, t.tpl.Scopes) && t.tpl.Can(ctx, uri, t.vars) == nil
}

// maxURIs is the most resources one listen may watch.
const maxURIs = 256

// The reasons a listen the server ends gives in notifications/cancelled.
const (
	reasonShutdown = "server shutting down"
	reasonBehind   = "listen fell too far behind"
	reasonAge      = "listen reached its age limit"
	reasonDead     = "the credential is no longer live"
)

// liveEvery is how often an open listen's credential is checked again.
const liveEvery = time.Minute

// liveWait is how long one check may take: a check still running then
// ends the listen, as a no does.
const liveWait = 10 * time.Second

// errDead ends a listen whose credential a Live check no longer passes.
var errDead = errors.New("mcp: the listen's credential is no longer live")

// errAge ends a listen that reached ListenAge.
var errAge = errors.New("mcp: listen reached its age limit")

// filterWire is a Filter as subscriptions/listen and its acknowledgement
// write it.
type filterWire struct {
	Tools     bool     `json:"toolsListChanged,omitzero"`
	Prompts   bool     `json:"promptsListChanged,omitzero"`
	Resources bool     `json:"resourcesListChanged,omitzero"`
	URIs      []string `json:"resourceSubscriptions,omitzero"`
}

// noticeMethods are the notices of each kind of change.
var noticeMethods = map[Kind]string{KindTool: "notifications/tools/list_changed", KindPrompt: "notifications/prompts/list_changed", KindResource: "notifications/resources/list_changed"}

// listen serves subscriptions/listen: it acknowledges the notices it
// agrees to send, then passes each change on, tagged with the listen's id,
// until the client cancels it. Shutdown, ListenAge and falling Buffer
// notices behind end it with notifications/cancelled and no reply.
func (s *Server) listen(ctx context.Context, params jsontext.Value) (any, error) {
	// Read the filter; a 2025 client has no listens.
	x := exchangeOf(ctx)
	if x.req.Legacy {
		return nil, ErrNoMethod
	}

	var p struct {
		Filter filterWire `json:"notifications"`
	}
	if err := json.Unmarshal(params, &p); err != nil {
		return nil, invalid("invalid params")
	}

	if len(p.Filter.URIs) > maxURIs {
		return nil, invalid(fmt.Sprintf("a listen watches at most %d URIs", maxURIs))
	}

	// Each notice names the listen by its id.
	meta := fmt.Appendf(nil, `"_meta":{"io.modelcontextprotocol/subscriptionId":%s}`, x.req.ID)
	emit := func(method string, rest []byte) error {
		b := fmt.Appendf(nil, `{"jsonrpc":"2.0","method":%q,"params":{%s%s}}`, method, meta, rest)

		return x.out.send(ctx, b)
	}

	// Acknowledge what the caller may have.
	f := Filter{Tools: p.Filter.Tools, Prompts: p.Filter.Prompts, Resources: p.Filter.Resources, URIs: p.Filter.URIs}
	agreed := s.agree(ctx, f)
	ack, _ := json.Marshal(filterWire{Tools: agreed.Tools, Prompts: agreed.Prompts, Resources: agreed.Resources, URIs: agreed.URIs})
	if err := emit("notifications/subscriptions/acknowledged", append([]byte(`,"notifications":`), ack...)); err != nil {
		return nil, errNoReply
	}

	// Pass changes on until it ends: at ListenAge at the latest, or at the
	// credential's expiry when that comes first.
	actx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)

	limit := s.cfg.ListenAge
	if exp := expiryOf(ctx); !exp.IsZero() {
		limit = max(min(limit, time.Until(exp)), 0)
	}

	age := time.AfterFunc(limit, func() { cancel(errAge) })
	defer age.Stop()

	// A credential that can be checked is checked again each minute; one
	// no longer live ends the listen.
	if live, id := s.listenCheck(ctx); live != nil {
		defer recheck(actx, cancel, live, id)()
	}

	err := s.watch(actx, agreed, func(c Change) error {
		if c.URI != "" {
			u, _ := json.Marshal(c.URI)

			return emit("notifications/resources/updated", append([]byte(`,"uri":`), u...))
		}

		return emit(noticeMethods[c.Kind], nil)
	})

	// The server's own ends say why; the client's, or a failed write, end
	// it silently, with no reply.
	switch {
	case errors.Is(err, errShutdown):
		return nil, endRequest(ctx, reasonShutdown)
	case errors.Is(err, errBehind):
		return nil, endRequest(ctx, reasonBehind)
	case errors.Is(context.Cause(actx), errAge) && ctx.Err() == nil:
		return nil, endRequest(ctx, reasonAge)
	case errors.Is(context.Cause(actx), errDead) && ctx.Err() == nil:
		return nil, endRequest(ctx, reasonDead)
	}

	return nil, errNoReply
}

// expiryOf returns when the credential of ctx stops working, or zero when
// not known: the Expires or ExpiresAt time of its auth identity's Detail,
// such as an oauth.Access or an apikey.Key, else the expiry its driver
// recorded, such as a JWT's exp.
func expiryOf(ctx context.Context) time.Time {
	v := reflect.ValueOf(auth.Detail((&http.Request{}).WithContext(ctx)))
	if v.Kind() == reflect.Pointer && !v.IsNil() {
		v = v.Elem()
	}

	if v.Kind() != reflect.Struct {
		return authctx.Expiry(ctx)
	}

	for _, name := range []string{"Expires", "ExpiresAt"} {
		if f := v.FieldByName(name); f.IsValid() {
			if t, ok := reflect.TypeAssert[time.Time](f); ok {
				return t
			}
		}
	}

	return authctx.Expiry(ctx)
}

// listenCheck returns the check an open listen's credential gets again,
// and the id it checks: the Live check of its scheme when it names an id;
// for a session sign-in, the app's Live check of "session", else a lookup
// that the session still holds its user. Any other credential, such as a
// token of another issuer, has none: ListenAge and its expiry bound it.
func (s *Server) listenCheck(ctx context.Context) (func(context.Context, string) (bool, error), string) {
	c, _ := authctx.Caller(ctx).(auth.Caller)
	scheme, id, _ := strings.Cut(c.Via, ":")
	switch {
	case id != "" && s.lives[scheme] != nil:
		return s.lives[scheme], id
	case scheme != "session":
		return nil, ""
	case s.lives[scheme] != nil:
		return s.lives[scheme], ""
	}

	user, _ := auth.UserOf(ctx)
	check := sessionhook.Live(ctx, user)
	if check == nil {
		return nil, ""
	}

	return func(ctx context.Context, _ string) (bool, error) { return check(ctx) }, ""
}

// recheck runs live on id each liveEvery, with no goroutine waiting
// between runs, until the returned stop; a no, an error, a panic or a
// check still running after liveWait cancels ctx with errDead.
func recheck(ctx context.Context, cancel context.CancelCauseFunc, live func(context.Context, string) (bool, error), id string) (stop func()) {
	var mu sync.Mutex
	stopped := false
	var t *time.Timer
	check := func() {
		// A check that hangs ends the listen at liveWait, even one that
		// ignores its ctx.
		late := time.AfterFunc(liveWait, func() { cancel(errDead) })
		defer late.Stop()

		lctx, done := context.WithTimeout(ctx, liveWait)
		defer done()

		ok, err := false, error(nil)
		func() {
			defer func() {
				if p := recover(); p != nil {
					err = fmt.Errorf("mcp: Live check panicked: %v", p)
				}
			}()

			ok, err = live(lctx, id)
		}()

		if err != nil || !ok {
			cancel(errDead)

			return
		}

		mu.Lock()
		defer mu.Unlock()

		if !stopped {
			t.Reset(liveEvery)
		}
	}

	mu.Lock()
	t = time.AfterFunc(liveEvery, check)
	mu.Unlock()

	return func() {
		mu.Lock()
		defer mu.Unlock()

		stopped = true
		t.Stop()
	}
}
