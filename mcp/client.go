package mcp

import (
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"iter"
	"maps"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go.vel.build/velocity"
	"go.vel.build/velocity/ai"
	"go.vel.build/velocity/config"
	"go.vel.build/velocity/internal/appconfig"
	"go.vel.build/velocity/internal/hostclient"
	"go.vel.build/velocity/internal/probe"
	"go.vel.build/velocity/log"
	"go.vel.build/velocity/oauth"
	"go.vel.build/velocity/problem"
)

// Client talks to one MCP server. Many goroutines may use one at once.
type Client struct {
	// sh is what every copy shares; src gives this copy's token, nil for
	// none; scope names its credential for legacy sessions.
	sh    *clientShared
	src   oauth.Source
	scope string
	// marks are this copy's x-mcp-header marks.
	marks *markSet
	// own is true for the client Connect made, whose Close closes.
	own bool
}

// markSet is a copy's x-mcp-header marks by tool name: only tools that
// have marks, the whole set replaced on each list.
type markSet struct {
	mu sync.Mutex
	by map[string][]mark
}

// clientShared is what a client and its copies share.
type clientShared struct {
	cfg ClientConfig
	// url is the server's URL in canonical form, "" for one Over reaches
	// without; host is what an Input names; local is true for a server on
	// this machine.
	url   string
	host  string
	local bool
	// private is true for a URL whose host and port MCPClientPrivate
	// names.
	private bool
	t       Transport
	log     *log.Logger
	info    Info
	// answer answers input requests; nil declares none.
	answer      func(ctx context.Context, in Input) (Reply, error)
	sharePublic bool

	// era is 0 until probed, then eraModern or eraLegacy; probing is
	// closed when the running probe ends, nil when none runs. Each
	// credential's server/discover answer is kept in cache.
	era     atomic.Int32
	probeMu sync.Mutex
	probing chan struct{}

	cache    *listCache
	sessions *sessions

	// app is the app Connect got: its database keeps the tool digests of
	// agent calls waiting for approval; pruned is when they were last
	// pruned, in Unix milliseconds.
	app    *velocity.App
	pruned atomic.Int64
	// digests is set once the table of those digests was read.
	digests atomic.Bool

	// schemas are the input schemas agents hold, shared by every turn.
	schemas schemaTable
}

// The eras a server speaks.
const (
	eraModern = 1
	eraLegacy = 2
)

// ConnectOption changes how Connect opens a client.
type ConnectOption func(*connectOptions)

// connectOptions are what the ConnectOptions set.
type connectOptions struct {
	t           Transport
	configure   []func(*ClientConfig)
	src         oauth.Source
	sharePublic bool
	answer      func(ctx context.Context, in Input) (Reply, error)
}

// Over makes the client use t, such as a spawned server's stdio or an
// app's router in memory, in place of HTTP to the URL.
func Over(t Transport) ConnectOption { return func(o *connectOptions) { o.t = t } }

// Configure edits the settings before they are checked.
func Configure(f func(*ClientConfig)) ConnectOption {
	return func(o *connectOptions) { o.configure = append(o.configure, f) }
}

// Token makes every call send src's token; on a 401 or 403 the client
// tells src and retries once. Connect fails with oauth.ErrAudience when
// src is for another server.
func Token(src oauth.Source) ConnectOption { return func(o *connectOptions) { o.src = src } }

// SharePublic shares the lists a server marks public across every token of
// the client. Use it only for a server that serves every user the same
// lists.
func SharePublic() ConnectOption { return func(o *connectOptions) { o.sharePublic = true } }

// Answer makes f answer the server's input requests, and declares that the
// client can. Without it a server may not ask. f must never fill a form
// from stored secrets.
func Answer(f func(ctx context.Context, in Input) (Reply, error)) ConnectOption {
	return func(o *connectOptions) { o.answer = f }
}

// Connect returns a client of the MCP server at url, an https endpoint,
// with the app's MCPClient settings. It sends nothing; the first call
// probes the server's era with server/discover.
func Connect(ctx context.Context, app *velocity.App, url string, opts ...ConnectOption) (*Client, error) {
	if app == nil {
		return nil, errors.New("mcp: Connect with a nil app")
	}

	// Read the settings, then the options' edits.
	cfg := DefaultClientConfig()
	if err := appconfig.Read(app, "MCPClient", &cfg); err != nil {
		return nil, err
	}

	var o connectOptions
	for _, opt := range opts {
		if opt != nil {
			opt(&o)
		}
	}

	for _, f := range o.configure {
		f(&cfg)
	}

	if err := checkClient(cfg); err != nil {
		return nil, appconfig.Err(app, err)
	}

	// Name the server: its URL, or the transport it is reached over.
	sh := &clientShared{app: app, cfg: cfg, log: app.Log, answer: o.answer, sharePublic: o.sharePublic, info: clientInfo(app), cache: newListCache(cfg.MaxCache), sessions: newSessions(cfg.MaxSessions)}
	switch {
	case url == "" && o.t == nil:
		return nil, ErrNoServer
	case url != "":
		u, err := serverURL(url, cfg.Private)
		if err != nil {
			return nil, err
		}

		sh.url, sh.host, sh.local, sh.private = u.String(), u.Host, loopback(u.Hostname()), private(cfg.Private, u)
	default:
		sh.host, sh.local = "local", true
	}

	// The token must be for this server, checked before anything opens.
	if o.src != nil && (sh.url == "" || o.src.Resource() != sh.url) {
		return nil, oauth.ErrAudience
	}

	// Reach it over t, or over HTTP through the app's client, or a client
	// of its own for a private host.
	sh.t = o.t
	if sh.t == nil {
		hc, release := app.HTTPClient, func() error { return nil }
		if sh.private {
			var err error
			if hc, release, err = hostclient.New(ctx, app, sh.url); err != nil {
				return nil, err
			}
		}

		sh.t = &httpTransport{client: hc, url: sh.url, release: release}
	}

	if b, ok := sh.t.(binder); ok {
		b.bind(binding{url: sh.url, cfg: cfg, log: app.Log})
	}

	return &Client{sh: sh, src: o.src, own: true, scope: rand.Text(), marks: &markSet{}}, nil
}

// clientInfo is the clientInfo the client sends: the app's Name, else
// velocity.
func clientInfo(app *velocity.App) Info {
	var own struct{ Name string }
	_ = appconfig.Read(app, "", &own)

	return Info{Name: cmp.Or(own.Name, "velocity"), Version: velocity.Version}
}

// private reports whether u's host and port are one of the
// MCPClientPrivate hosts: an entry host:port names that port alone, and
// one without a port the scheme's default port alone.
func private(hosts []string, u *url.URL) bool {
	def := map[string]string{"https": "443", "http": "80"}[u.Scheme]
	port := cmp.Or(u.Port(), def)
	host := strings.ToLower(u.Hostname())

	return slices.ContainsFunc(hosts, func(h string) bool {
		h = strings.ToLower(h)

		return h == net.JoinHostPort(host, port) || port == def && h == host
	})
}

// serverURL returns raw parsed and in canonical form: https, or http to a
// private host and port; no user, query or fragment; a lower-case host
// without the default port; no trailing slash.
func serverURL(raw string, hosts []string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return nil, fmt.Errorf("mcp: server URL %s must be absolute, with no user, query or fragment", quote(raw))
	}

	u.Host = strings.ToLower(u.Host)
	u.Path = strings.TrimSuffix(u.Path, "/")
	switch {
	case u.Scheme == "https":
		u.Host = strings.TrimSuffix(u.Host, ":443")
	case u.Scheme == "http" && private(hosts, u):
		u.Host = strings.TrimSuffix(u.Host, ":80")
	default:
		return nil, fmt.Errorf("mcp: server URL %s must be https, or http to a host in MCPClientPrivate", quote(raw))
	}

	return u, nil
}

// audience refuses src unless its tokens are for this client's server.
func (c *Client) audience(src oauth.Source) error {
	if c.sh.url == "" || src.Resource() != c.sh.url {
		return oauth.ErrAudience
	}

	return nil
}

// WithToken returns a copy of c that sends src's token, such as one user's.
// The copy shares c's transport and cache; Close on it closes nothing. It
// fails with oauth.ErrAudience when src is for another server.
func (c *Client) WithToken(src oauth.Source) (*Client, error) {
	if err := c.audience(src); err != nil {
		return nil, err
	}

	return &Client{sh: c.sh, src: src, scope: rand.Text(), marks: &markSet{}}, nil
}

// Close releases the transport Connect opened; a copy closes nothing.
func (c *Client) Close() error {
	if !c.own {
		return nil
	}

	// Close the transport, then end the list fetches and wait for them.
	err := c.sh.t.Close()
	c.sh.cache.close()

	return err
}

// caps returns the capabilities the client declares: both elicitation
// modes with Answer, else none.
func (c *Client) caps() ClientCaps {
	if c.sh.answer == nil {
		return ClientCaps{}
	}

	return ClientCaps{Form: true, URL: true}
}

// meta is the _meta every modern request carries: the client's name.
func (c *Client) meta() map[string]any {
	return map[string]any{"io.modelcontextprotocol/clientInfo": wireOf(c.sh.info)}
}

// token returns the token to send now, "" without a source.
func (c *Client) token(ctx context.Context) (config.Secret, error) {
	if c.src == nil {
		return config.Secret{}, nil
	}

	return c.src.Token(ctx)
}

// tokenKey names the credential of tok in the cache without holding it.
func tokenKey(tok config.Secret) string {
	if tok == (config.Secret{}) {
		return "anonymous"
	}

	sum := sha256.Sum256([]byte(tok.Reveal()))

	return hex.EncodeToString(sum[:])
}

// notices are what one call does with what comes before its responses:
// progress goes to progress; asked counts the server's requests the call
// answered and budget the bytes it may still take, each nil for a count
// of the request's own; meta are extra _meta entries of its requests.
type notices struct {
	progress func(ProgressNote)
	asked    *int
	budget   *int
	meta     map[string]any
}

// withCounts returns n with asked and budget set, fresh where nil.
func (c *Client) withCounts(n notices) notices {
	if n.asked == nil {
		n.asked = new(0)
	}

	if n.budget == nil {
		n.budget = new(2 * c.sh.cfg.MaxResult)
	}

	return n
}

// send sends o with the token and handles what comes back, returning the
// response and the session it named. A 401 or 403 is told to the source,
// which may let it resend once with a fresh token; a second is told too,
// and ends with the source's error, else the HTTPError.
func (c *Client) send(ctx context.Context, o Outgoing, n notices) (jsontext.Value, string, error) {
	res, session, _, err := c.sendTok(ctx, o, n)

	return res, session, err
}

// sendTok is send that also returns the token the answer came with.
func (c *Client) sendTok(ctx context.Context, o Outgoing, n notices) (jsontext.Value, string, config.Secret, error) {
	for try := 0; ; try++ {
		tok, err := c.token(ctx)
		if err != nil {
			return nil, "", config.Secret{}, err
		}

		o.Token = tok
		res, session, err := c.once(ctx, o, n)
		he, ok := errors.AsType[*HTTPError](err)
		if !ok || c.src == nil || !isRefusal(he) {
			return res, session, tok, err
		}

		if rerr := c.src.Refused(ctx, tok, he.Response); rerr != nil {
			return nil, "", config.Secret{}, rerr
		}

		if try > 0 {
			return res, session, tok, err
		}
	}
}

// isRefusal reports whether he is a 401 or a 403, which the token's source
// is told.
func isRefusal(he *HTTPError) bool {
	return he.Response.StatusCode == http.StatusUnauthorized || he.Response.StatusCode == http.StatusForbidden
}

// sentKey is the context key of the slot a transport writes the id of
// the request it sends into, for the request's span.
type sentKey struct{}

// startCall opens the MCPCall span of o, a request the client sends, and
// returns ctx inside it and the func that ends it. A notification has no
// span. The span names the method and its target and never holds the
// arguments or the token.
func startCall(ctx context.Context, o Outgoing) (context.Context, func(error)) {
	if notification(o.Method) {
		return ctx, func(error) {}
	}

	// Name it as the server names the one it serves.
	name, args := o.Method, []any{"mcp.method.name", o.Method, "mcp.protocol.version", cmp.Or(o.legacy, Latest)}
	if t := spanTarget(o.Method, o.Name); t != "" {
		name += " " + t
	}

	if o.Method == "tools/call" && o.Name != "" {
		args = append(args, "gen_ai.tool.name", spanText(o.Name))
	}

	// The transport fills in the id it sent.
	op := probe.Start(ctx, probe.MCPCall, name, "", args)
	id := new(string)
	ctx = context.WithValue(op.Inside(ctx), sentKey{}, id)

	return ctx, func(err error) {
		var end []any
		if *id != "" {
			end = []any{"jsonrpc.request.id", *id}
		}

		op.End(0, err, end...)
	}
}

// noteID writes id, the JSON-RPC id of the request a transport sends, into
// the slot startCall put in ctx, if any.
func noteID(ctx context.Context, id jsontext.Value) {
	if p, ok := ctx.Value(sentKey{}).(*string); ok {
		*p = spanText(idText(string(id)))
	}
}

// once sends o one time and handles what comes back until the response,
// inside o's span.
func (c *Client) once(ctx context.Context, o Outgoing, n notices) (res jsontext.Value, session string, err error) {
	ctx, end := startCall(ctx, o)
	defer func() { end(err) }()

	n = c.withCounts(n)

	var th throttle
	for in, err := range c.sh.t.Send(ctx, o) {
		if err == nil {
			*n.budget -= len(in.Params) + len(in.Result)
		}

		switch {
		case err != nil:
			return nil, "", err
		case *n.budget < 0:
			return nil, "", fmt.Errorf("mcp: the replies of one call are over %d bytes", 2*c.sh.cfg.MaxResult)
		case in.Answer != nil:
			if err := c.answerLegacy(ctx, in, o.legacy != "", n); err != nil {
				return nil, "", err
			}
		case in.Method == "notifications/progress":
			if n.progress != nil {
				th.pass(in.Params, n.progress)
			}
		case in.Method != "":
		case in.Err != nil:
			return nil, in.Session, cleanErr(in.Err)
		default:
			return in.Result, in.Session, nil
		}
	}

	// A notification has no response.
	return nil, "", nil
}

// cleanErr returns a server's error with its message cut to 256 bytes and
// Go-escaped, and its data kept only when it is short, valid JSON and its
// decoded strings and keys are plain.
func cleanErr(e *Error) *Error {
	q := quote(e.Message)
	out := &Error{Code: e.Code, Message: q[1 : len(q)-1]}
	if len(e.Data) <= maxQuoted && e.Data.IsValid() && plain(e.Data) {
		out.Data = e.Data
	}

	return out
}

// request sends method to the server in its era: a modern request, or a
// legacy one on the credential's session, initialized first. A legacy
// session the server forgot is opened again once.
func (c *Client) request(ctx context.Context, method, name string, params any, headers map[string]string, n notices) (jsontext.Value, error) {
	legacy, err := c.isLegacy(ctx)
	if err != nil {
		return nil, err
	}

	meta := c.meta()
	maps.Copy(meta, n.meta)
	o := Outgoing{Method: method, Name: name, Params: params, Caps: c.caps(), Headers: headers, Meta: meta}
	if !legacy {
		res, _, err := c.send(ctx, o, n)

		return res, err
	}

	for try := 0; ; try++ {
		s, err := c.session(ctx)
		if err != nil {
			return nil, err
		}

		o.Session, o.legacy, o.Meta, o.Headers = s.id, s.version, n.meta, nil
		res, _, err := c.send(ctx, o, n)
		if he, ok := errors.AsType[*HTTPError](err); ok && he.Response.StatusCode == http.StatusNotFound && try == 0 {
			c.sh.sessions.drop(c.scope, s)

			continue
		}

		return res, err
	}
}

// ServerInfo is what server/discover, or a legacy initialize, returned.
type ServerInfo struct {
	// Version is the version the client speaks with the server; Versions
	// are every one the server named.
	Version  string
	Versions []string
	Server   Info
	Caps     ServerCaps
	// Instructions is the server's text for a model, cleaned and cut to
	// MaxText.
	Instructions string
}

// isLegacy reports whether the server speaks a legacy version, probing
// it first.
func (c *Client) isLegacy(ctx context.Context) (bool, error) {
	legacy, _, err := c.probe(ctx)

	return legacy, err
}

// probe probes the server's era once for every copy: one caller probes,
// the others wait with their own ctx and look again when it ends. res is
// the discover answer when this call probed.
func (c *Client) probe(ctx context.Context) (legacy bool, res jsontext.Value, err error) {
	for {
		if e := c.sh.era.Load(); e != 0 {
			return e == eraLegacy, nil, nil
		}

		// Wait for a probe already running, or run one.
		c.sh.probeMu.Lock()
		wait := c.sh.probing
		if wait == nil {
			c.sh.probing = make(chan struct{})
		}
		c.sh.probeMu.Unlock()

		if wait == nil {
			return c.probeOnce(ctx)
		}

		select {
		case <-wait:
		case <-ctx.Done():
			return false, nil, ctx.Err()
		}
	}
}

// probeOnce sends server/discover within Timeout: answered is modern;
// -32601, or a 400, 404 or 405 refusal, is legacy. It ends the running
// probe, whatever happens.
func (c *Client) probeOnce(ctx context.Context) (legacy bool, res jsontext.Value, err error) {
	defer func() {
		c.sh.probeMu.Lock()
		close(c.sh.probing)
		c.sh.probing = nil
		c.sh.probeMu.Unlock()
	}()

	res, err = c.discoverOnce(ctx)
	if err != nil {
		he, isHTTP := errors.AsType[*HTTPError](err)
		if errors.Is(err, ErrNoMethod) || isHTTP && slices.Contains([]int{http.StatusBadRequest, http.StatusNotFound, http.StatusMethodNotAllowed}, he.Response.StatusCode) {
			c.sh.era.Store(eraLegacy)

			return true, nil, nil
		}

		return false, nil, err
	}

	c.sh.era.Store(eraModern)

	return false, res, nil
}

// discoverOnce sends server/discover within Timeout and keeps the answer
// under the key of the token it was answered for, as long as the server
// says, at most MaxTTL; a public one is shared with SharePublic.
func (c *Client) discoverOnce(ctx context.Context) (jsontext.Value, error) {
	ctx, cancel := context.WithTimeout(ctx, c.sh.cfg.Timeout)
	defer cancel()

	res, _, tok, err := c.sendTok(ctx, Outgoing{Method: "server/discover", Caps: c.caps(), Meta: c.meta()}, notices{})
	if err != nil {
		return nil, err
	}

	// Keep it as fresh as the server says.
	var w struct {
		TTL   int64  `json:"ttlMs"`
		Scope string `json:"cacheScope"`
	}
	_ = json.Unmarshal(res, &w)
	c.keep(tokenKey(tok)+"\x00server/discover", "server/discover", []jsontext.Value{res}, w.TTL, w.Scope)

	return res, nil
}

// keep puts items under key for ttl milliseconds, at most MaxTTL, and
// under the public key too when the server marks them public and the
// client shares public lists.
func (c *Client) keep(key, method string, items []jsontext.Value, ttl int64, scope string) {
	keep := min(time.Duration(ttl)*time.Millisecond, c.sh.cfg.MaxTTL)
	if keep <= 0 {
		return
	}

	expires := time.Now().Add(keep)
	c.sh.cache.put(key, items, expires)
	if scope == "public" && c.sh.sharePublic {
		c.sh.cache.put("public\x00"+method, items, expires)
	}
}

// discoverWire is a server/discover result as the client reads it.
type discoverWire struct {
	Versions     []string            `json:"supportedVersions"`
	Caps         jsontext.Value      `json:"capabilities"`
	Instructions string              `json:"instructions"`
	Meta         map[string]infoWire `json:"_meta"`
}

// discoverInfo reads a server/discover result; what does not read stays
// zero.
func discoverInfo(res jsontext.Value) ServerInfo {
	var w discoverWire
	_ = json.Unmarshal(res, &w)
	si := w.Meta["io.modelcontextprotocol/serverInfo"]

	return ServerInfo{Version: Latest, Versions: w.Versions, Server: cleanInfo(si.info()), Caps: capsFrom(w.Caps), Instructions: clean(w.Instructions, MaxText)}
}

// cleanInfo returns i with its texts cleaned and cut.
func cleanInfo(i Info) Info {
	return Info{Name: clean(i.Name, maxQuoted), Title: clean(i.Title, maxQuoted), Version: clean(i.Version, maxQuoted), Description: clean(i.Description, MaxDescription), Website: clean(i.Website, maxQuoted)}
}

// capsFrom reads a server's capabilities.
func capsFrom(raw jsontext.Value) ServerCaps {
	var w struct {
		Tools       *listOut  `json:"tools"`
		Prompts     *listOut  `json:"prompts"`
		Resources   *resOut   `json:"resources"`
		Completions *struct{} `json:"completions"`
	}
	_ = json.Unmarshal(raw, &w)

	c := ServerCaps{Completions: w.Completions != nil}
	if w.Tools != nil {
		c.Tools = &ListCaps{ListChanged: w.Tools.ListChanged}
	}

	if w.Prompts != nil {
		c.Prompts = &ListCaps{ListChanged: w.Prompts.ListChanged}
	}

	if w.Resources != nil {
		c.Resources = &ResourceCaps{Subscribe: w.Resources.Subscribe, ListChanged: w.Resources.ListChanged}
	}

	return c
}

// Discover returns the server's versions, capabilities and instructions.
func (c *Client) Discover(ctx context.Context) (ServerInfo, error) {
	legacy, res, err := c.probe(ctx)
	switch {
	case err != nil:
		return ServerInfo{}, err
	case !legacy && res != nil:
		return discoverInfo(res), nil
	case !legacy:
		items, err := c.cached(ctx, "server/discover", func(ctx context.Context, _ string) ([]jsontext.Value, error) {
			res, err := c.discoverOnce(ctx)

			return []jsontext.Value{res}, err
		})
		if err != nil {
			return ServerInfo{}, err
		}

		return discoverInfo(items[0]), nil
	}

	s, err := c.session(ctx)
	if err != nil {
		return ServerInfo{}, err
	}

	return s.info, nil
}

// ToolInfo is one tool a server lists. Every text in it is the server's
// and untrusted.
type ToolInfo struct {
	Name, Title, Description string
	// Input and Output are the schemas as sent.
	Input, Output jsontext.Value
	// Hints are the annotations; untrusted.
	Hints map[string]jsontext.Value
}

// Digest returns a hash of the tool's whole definition as sent: name,
// title, description, both schemas in RFC 8785 form and the annotations.
// A changed Digest tells the app the definition changed; it never skips an
// approval.
func (t ToolInfo) Digest() string {
	hints, _ := json.Marshal(t.Hints, json.Deterministic(true))

	return hashID(t.Name, t.Title, t.Description, canonical(t.Input), canonical(t.Output), canonical(hints))
}

// canonical returns v in RFC 8785 form, integers exact, or as it is when
// it does not parse.
func canonical(v jsontext.Value) string {
	c := v.Clone()
	if c.Canonicalize(jsontext.CanonicalizeRawInts(false)) != nil {
		return string(v)
	}

	return string(c)
}

// toolWireIn is a tool as tools/list sends it.
type toolWireIn struct {
	Name        string                    `json:"name"`
	Title       string                    `json:"title"`
	Description string                    `json:"description"`
	Input       jsontext.Value            `json:"inputSchema"`
	Output      jsontext.Value            `json:"outputSchema"`
	Annotations map[string]jsontext.Value `json:"annotations"`
}

// Tools returns the server's tools, every page, kept as long as the server
// marks them fresh. Every text in them is the server's and untrusted. A
// tool whose x-mcp-header marks break the spec is left out and logged.
func (c *Client) Tools(ctx context.Context) ([]ToolInfo, error) {
	items, err := c.list(ctx, "tools/list", "tools")
	if err != nil {
		return nil, err
	}

	return c.readTools(ctx, items), nil
}

// relist lists the tools again within the call's ctx and the byte budget
// of its notices n, past the cache, and keeps what a modern server marks
// fresh under key, the credential's own list key.
func (c *Client) relist(ctx context.Context, n notices, key string) ([]ToolInfo, error) {
	items, ttl, scope, err := c.fetch(ctx, "tools/list", "tools", notices{budget: n.budget})
	if err != nil {
		return nil, err
	}

	if c.sh.era.Load() != eraLegacy {
		c.keep(key, "tools/list", items, ttl, scope)
	}

	return c.readTools(ctx, items), nil
}

// readTools reads listed tools and keeps their marks as this copy's; a
// tool that does not read or whose x-mcp-header marks break the spec is
// left out and logged.
func (c *Client) readTools(ctx context.Context, items []jsontext.Value) []ToolInfo {
	// Read each tool, keeping its marks; a bad one is left out. A legacy
	// server marks nothing.
	legacy := c.sh.era.Load() == eraLegacy
	out := make([]ToolInfo, 0, len(items))
	marks := map[string][]mark{}
	for _, raw := range items {
		var w toolWireIn
		if json.Unmarshal(raw, &w) != nil || w.Name == "" {
			c.sh.log.Warn(ctx, "mcp: a tool the server listed does not read; left out", "server", c.sh.host)

			continue
		}

		if !legacy {
			m, err := mirrorsOf(w.Input)
			if err != nil {
				c.sh.log.Warn(ctx, "mcp: a tool's x-mcp-header marks break the spec; left out", "server", c.sh.host, "tool", quote(w.Name), "error", err.Error())

				continue
			}

			if len(m) > 0 {
				marks[w.Name] = m
			}
		}

		out = append(out, ToolInfo{Name: w.Name, Title: w.Title, Description: w.Description, Input: w.Input, Output: w.Output, Hints: w.Annotations})
	}

	// The new set replaces the old.
	c.marks.mu.Lock()
	c.marks.by = marks
	c.marks.mu.Unlock()

	return out
}

// marksOf returns the marks of tool name for this copy.
func (c *Client) marksOf(name string) []mark {
	c.marks.mu.Lock()
	defer c.marks.mu.Unlock()

	return c.marks.by[name]
}

// CallOption changes one call.
type CallOption func(*callOptions)

// callOptions are what the CallOptions set: progress, extra _meta entries
// such as build.vel/callId, and the Digest the tool must still have when a
// header mismatch lists the tools again.
type callOptions struct {
	progress func(ProgressNote)
	meta     map[string]any
	digest   string
}

// withMeta makes a call send meta's entries in its _meta.
func withMeta(meta map[string]any) CallOption {
	return func(o *callOptions) { o.meta = meta }
}

// withDigest makes a call whose tools are listed again on a header
// mismatch send no more unless the tool's Digest is still digest.
func withDigest(digest string) CallOption {
	return func(o *callOptions) { o.digest = digest }
}

// toolChanged is the error of a call whose tool changed since the agent
// got it.
func toolChanged() error {
	return problem.New(problem.Conflict, "tool changed; list the tools again")
}

// OnProgress makes f get the call's progress reports, at most one per
// 100ms; each restarts the idle wait, never the call's Timeout.
func OnProgress(f func(ProgressNote)) CallOption {
	return func(o *callOptions) { o.progress = f }
}

// ProgressNote is one progress report of a call. Message is the server's
// text, cleaned and cut to 256 bytes.
type ProgressNote struct {
	Done, Total float64
	Message     string
}

// CallResult is a tool's answer. Every text in it is the server's and
// untrusted.
type CallResult struct {
	Content []Content
	// Structured is the structuredContent.
	Structured jsontext.Value
	// IsError marks a failure the model may fix.
	IsError bool
}

// Call calls tool name with args, answering the server's input requests
// with the Answer option, up to MaxRounds times.
func (c *Client) Call(ctx context.Context, name string, args any, opts ...CallOption) (*CallResult, error) {
	ctx, cancel := context.WithTimeout(ctx, c.sh.cfg.Timeout)
	defer cancel()

	var o callOptions
	for _, opt := range opts {
		if opt != nil {
			opt(&o)
		}
	}

	argsJSON := jsontext.Value("{}")
	if args != nil {
		b, err := json.Marshal(args, json.Deterministic(true))
		if err != nil {
			return nil, err
		}

		argsJSON = b
	}

	// Send it with its marked headers; a header mismatch lists the tools
	// again, the shared public list dropped too, within the call's time
	// and byte budget, and sends it once more, unless the tool changed.
	params := map[string]any{"name": name, "arguments": argsJSON}
	n := c.withCounts(notices{progress: o.progress, meta: o.meta})
	res, err := c.rounds(ctx, "tools/call", name, params, headersOf(c.marksOf(name), argsJSON), n)
	if errors.Is(err, ErrHeaderMismatch) {
		key, kerr := c.listKey(ctx, "tools/list")
		if kerr != nil {
			return nil, kerr
		}

		c.sh.cache.drop(key)
		c.sh.cache.drop("public\x00tools/list")
		tools, lerr := c.relist(ctx, n, key)
		if lerr != nil {
			return nil, lerr
		}

		if i := slices.IndexFunc(tools, func(t ToolInfo) bool { return t.Name == name }); o.digest != "" && (i < 0 || tools[i].Digest() != o.digest) {
			return nil, toolChanged()
		}

		res, err = c.rounds(ctx, "tools/call", name, params, headersOf(c.marksOf(name), argsJSON), n)
	}

	if err != nil {
		return nil, err
	}

	var r struct {
		Content    []Content      `json:"content"`
		Structured jsontext.Value `json:"structuredContent"`
		IsError    bool           `json:"isError"`
	}
	if err := json.Unmarshal(res, &r); err != nil {
		return nil, fmt.Errorf("mcp: tool %s result does not read: %w", quote(name), err)
	}

	return &CallResult{Content: r.Content, Structured: r.Structured, IsError: r.IsError}, nil
}

// ResourceInfo is one fixed resource a server lists.
type ResourceInfo struct{ URI, Name, Title, Description, MIME string }

// TemplateInfo is one resource template a server lists.
type TemplateInfo struct{ URI, Name, Title, Description, MIME string }

// PromptInfo is one prompt a server lists.
type PromptInfo struct {
	Name, Title, Description string
	Args                     []Arg
}

// Resources returns the server's fixed resources.
func (c *Client) Resources(ctx context.Context) ([]ResourceInfo, error) {
	items, err := c.list(ctx, "resources/list", "resources")
	if err != nil {
		return nil, err
	}

	return readItems(items, func(w resourceWire) ResourceInfo {
		return ResourceInfo{URI: w.URI, Name: w.Name, Title: w.Title, Description: w.Description, MIME: w.MIME}
	}), nil
}

// Templates returns the server's resource templates.
func (c *Client) Templates(ctx context.Context) ([]TemplateInfo, error) {
	items, err := c.list(ctx, "resources/templates/list", "resourceTemplates")
	if err != nil {
		return nil, err
	}

	return readItems(items, func(w templateWire) TemplateInfo {
		return TemplateInfo{URI: w.URITemplate, Name: w.Name, Title: w.Title, Description: w.Description, MIME: w.MIME}
	}), nil
}

// Prompts returns the server's prompts.
func (c *Client) Prompts(ctx context.Context) ([]PromptInfo, error) {
	items, err := c.list(ctx, "prompts/list", "prompts")
	if err != nil {
		return nil, err
	}

	return readItems(items, func(w promptWire) PromptInfo {
		p := PromptInfo{Name: w.Name, Title: w.Title, Description: w.Description}
		for _, a := range w.Args {
			p.Args = append(p.Args, Arg{Name: a.Name, Title: a.Title, Description: a.Description, Optional: !a.Required})
		}

		return p
	}), nil
}

// readItems decodes each item as W and maps it; one that does not decode
// is left out.
func readItems[W, T any](items []jsontext.Value, f func(W) T) []T {
	out := make([]T, 0, len(items))
	for _, raw := range items {
		var w W
		if json.Unmarshal(raw, &w) == nil {
			out = append(out, f(w))
		}
	}

	return out
}

// Read returns resource uri's contents, answering input requests as Call
// does. It is never cached.
func (c *Client) Read(ctx context.Context, uri string) ([]Contents, error) {
	res, err := c.rounds(ctx, "resources/read", uri, map[string]any{"uri": uri}, nil, notices{})
	if err != nil {
		return nil, err
	}

	var r struct {
		Contents []Contents `json:"contents"`
	}
	if err := json.Unmarshal(res, &r); err != nil {
		return nil, fmt.Errorf("mcp: resource %s does not read: %w", quote(uri), err)
	}

	return r.Contents, nil
}

// Prompt returns prompt name filled with args, as messages an ai turn
// takes, their text cleaned, answering input requests as Call does.
func (c *Client) Prompt(ctx context.Context, name string, args map[string]string) ([]ai.Message, error) {
	params := map[string]any{"name": name}
	if args != nil {
		params["arguments"] = args
	}

	res, err := c.rounds(ctx, "prompts/get", name, params, nil, notices{})
	if err != nil {
		return nil, err
	}

	var r struct {
		Messages []struct {
			Role    ai.Role `json:"role"`
			Content Content `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(res, &r); err != nil {
		return nil, fmt.Errorf("mcp: prompt %s does not read: %w", quote(name), err)
	}

	// Each message of user or assistant: text cleaned, images, audio and
	// blobs as files; any other role or content is left out.
	out := []ai.Message{}
	for _, m := range r.Messages {
		if m.Role != ai.RoleUser && m.Role != ai.RoleAssistant {
			continue
		}

		msg := ai.Message{Role: m.Role}
		switch ct := m.Content; {
		case ct.Type == "text":
			msg.Text = clean(ct.Text, MaxReply)
		case ct.Type == "image" || ct.Type == "audio":
			msg.Files = []ai.File{{Type: ct.MIME, Data: ct.Data}}
		case ct.Type == "resource" && ct.Resource != nil && ct.Resource.Blob != nil:
			msg.Files = []ai.File{{Type: ct.Resource.MIME, Data: ct.Resource.Blob}}
		case ct.Type == "resource" && ct.Resource != nil:
			msg.Text = clean(ct.Resource.Text, MaxReply)
		default:
			continue
		}

		out = append(out, msg)
	}

	return out, nil
}

// Ref names what a completion is for: a prompt by name, or a template by
// URI template.
type Ref struct{ Prompt, Template string }

// Complete returns the server's completions for argument arg of ref, given
// value so far.
func (c *Client) Complete(ctx context.Context, ref Ref, arg, value string) ([]string, error) {
	var r map[string]string
	switch {
	case ref.Prompt != "" && ref.Template == "":
		r = map[string]string{"type": "ref/prompt", "name": ref.Prompt}
	case ref.Template != "" && ref.Prompt == "":
		r = map[string]string{"type": "ref/resource", "uri": ref.Template}
	default:
		return nil, errors.New("mcp: Complete needs a Ref of one prompt or one template")
	}

	ctx, cancel := context.WithTimeout(ctx, c.sh.cfg.Timeout)
	defer cancel()

	res, err := c.request(ctx, "completion/complete", "", map[string]any{"ref": r, "argument": map[string]string{"name": arg, "value": value}}, nil, notices{})
	if err != nil {
		return nil, err
	}

	var w struct {
		Completion struct {
			Values []string `json:"values"`
		} `json:"completion"`
	}
	if err := json.Unmarshal(res, &w); err != nil {
		return nil, fmt.Errorf("mcp: completion does not read: %w", err)
	}

	return w.Completion.Values[:min(len(w.Completion.Values), maxCompletions)], nil
}

// Listen yields the changes f asks for until ctx ends, the loop is left, or
// the server ends the stream. It starts no goroutine. A legacy server gives
// ErrLegacy. Once it ends, every list and URI it watched is stale.
func (c *Client) Listen(ctx context.Context, f Filter) iter.Seq2[Change, error] {
	return func(yield func(Change, error) bool) {
		legacy, err := c.isLegacy(ctx)
		switch {
		case err != nil:
			yield(Change{}, err)

			return
		case legacy:
			yield(Change{}, ErrLegacy)

			return
		}

		// Listen, and on a 401 or 403 before anything came, tell the source
		// and listen once more with a fresh token, as a call does.
		if c.listenOnce(ctx, f, true, yield) {
			c.listenOnce(ctx, f, false, yield)
		}
	}
}

// listenOnce runs one listen with a fresh token, yielding its changes. It
// reports true for a refusal the source took before anything came, when
// first: the caller then listens once more.
func (c *Client) listenOnce(ctx context.Context, f Filter, first bool, yield func(Change, error) bool) bool {
	tok, err := c.token(ctx)
	if err != nil {
		yield(Change{}, err)

		return false
	}

	// The lists it watched are stale once it ends.
	defer c.sh.cache.dropToken(tokenKey(tok))

	o := Outgoing{Method: "subscriptions/listen", Token: tok, Caps: c.caps(), Meta: c.meta(), Params: map[string]any{"notifications": filterWire{Tools: f.Tools, Prompts: f.Prompts, Resources: f.Resources, URIs: f.URIs}}}
	ctx, end := startCall(ctx, o)
	var failed error
	defer func() { end(failed) }()

	seen := false
	for in, err := range c.sh.t.Send(ctx, o) {
		var ch Change
		switch {
		case err != nil:
			// A refusal before anything came is told to the source, and
			// the first may be resent once.
			if he, ok := errors.AsType[*HTTPError](err); ok && !seen && c.src != nil && isRefusal(he) {
				rerr := c.src.Refused(ctx, tok, he.Response)
				if rerr == nil && first {
					return true
				}

				err = cmp.Or(rerr, err)
			}

			failed = err
			yield(Change{}, err)

			return false
		case in.Method == "notifications/tools/list_changed":
			ch = Change{Kind: KindTool}
			c.stale(tok, "tools/list")
		case in.Method == "notifications/prompts/list_changed":
			ch = Change{Kind: KindPrompt}
			c.stale(tok, "prompts/list")
		case in.Method == "notifications/resources/list_changed":
			ch = Change{Kind: KindResource}
			c.stale(tok, "resources/list", "resources/templates/list")
		case in.Method == "notifications/resources/updated":
			var p struct {
				URI string `json:"uri"`
			}
			_ = json.Unmarshal(in.Params, &p)
			ch = Change{Kind: KindResource, URI: p.URI}
		case in.Method == "notifications/cancelled":
			// The server ended it.
			return false
		case in.Method == "":
			if in.Err != nil {
				failed = cleanErr(in.Err)
				yield(Change{}, failed)
			}

			return false
		default:
			continue
		}

		seen = true
		if !yield(ch, nil) {
			return false
		}
	}

	return false
}

// stale drops the lists of methods kept for tok, and the shared public
// ones, which a change notice made stale.
func (c *Client) stale(tok config.Secret, methods ...string) {
	for _, m := range methods {
		c.sh.cache.drop(tokenKey(tok) + "\x00" + m)
		c.sh.cache.drop("public\x00" + m)
	}
}
