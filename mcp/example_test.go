package mcp_test

// A shop's MCP server and client, section by section. Three Example functions
// run in memory; the rest, which needs a database, a model or a remote
// server, compiles here and is not called.

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"testing"

	"go.vel.build/velocity"
	"go.vel.build/velocity/ai"
	"go.vel.build/velocity/auth"
	"go.vel.build/velocity/auth/apikey"
	_ "go.vel.build/velocity/cache/memory"
	"go.vel.build/velocity/config"
	"go.vel.build/velocity/crypt"
	"go.vel.build/velocity/db"
	"go.vel.build/velocity/mcp"
	"go.vel.build/velocity/oauth"
	"go.vel.build/velocity/problem"
	_ "go.vel.build/velocity/ratelimit/memory"
	_ "go.vel.build/velocity/storage/local"
	"go.vel.build/velocity/web"
)

// ---- Worked example: a shop's MCP server ----

type OrderRow struct {
	ID     string `db:"id" json:"id"`
	Item   string `db:"item" json:"item"`
	Status string `db:"status" json:"status"`
}

// Orders is list_orders's result: structured content is an object, never a bare list.
type Orders struct {
	Orders []OrderRow `json:"orders"`
}

type NoInput struct{}

type OrderIn struct {
	Order string `json:"order" doc:"The order's id, from list_orders." schema:"minlen=1,maxlen=64"`
}

type Refunded struct {
	Order  string `json:"order"`
	Refund string `json:"refund"`
}

// payments is the outside service that pays the money back.
type payments interface {
	Refund(ctx context.Context, order, key string) (string, error)
}

// shop is the app the sections are methods of.
type shop struct {
	db       *db.DB
	payments payments
}

// errNoOrder answers another shop's order as a missing one.
var errNoOrder = problem.New(problem.NotFound, "no such order")

// owned returns order when the request's user may change it.
func (s *shop) owned(ctx context.Context, order string) (OrderRow, error) {
	uid, _ := auth.UserOf(ctx)
	rows, err := db.Query[OrderRow](ctx, s.db, `SELECT o.id, o.item, o.status FROM orders o
		JOIN members m ON m.shop_id = o.shop_id AND m.role IN ('owner', 'clerk')
		WHERE o.id = $1 AND m.user_id = $2`, order, uid)
	if err != nil {
		return OrderRow{}, err
	}

	if len(rows) == 0 {
		return OrderRow{}, errNoOrder
	}

	return rows[0], nil
}

func (s *shop) tools() []mcp.Tool {
	list := mcp.Func("list_orders", "List the orders of your shops.",
		func(ctx context.Context, _ NoInput) (Orders, error) {
			uid, _ := auth.UserOf(ctx)
			rows, err := db.Query[OrderRow](ctx, s.db, `SELECT o.id, o.item, o.status FROM orders o
				JOIN members m ON m.shop_id = o.shop_id WHERE m.user_id = $1 ORDER BY o.id`, uid)

			return Orders{Orders: rows}, err
		})
	list.Title, list.ReadOnly, list.Closed = "List orders", true, true
	list.Scopes = []string{"orders:read"}

	refund := mcp.Func("refund_order", "Refund one of your orders. A person approves it first.",
		func(ctx context.Context, in OrderIn) (Refunded, error) {
			o, err := s.owned(ctx, in.Order)
			if err != nil {
				return Refunded{}, err
			}

			// One call ID per approval: the service pays back once.
			call, _ := ai.CallOf(ctx)
			id, err := s.payments.Refund(ctx, o.ID, call.ID)

			return Refunded{Order: o.ID, Refund: id}, err
		})
	refund.Title, refund.Idempotent = "Refund order", true
	refund.Scopes = []string{"orders:write"}
	refund.Approval = ai.Always
	refund.Authorize = func(ctx context.Context, call ai.ToolCall) error {
		var in OrderIn
		if err := call.Decode(&in); err != nil {
			return err
		}

		_, err := s.owned(ctx, in.Order)

		return err
	}

	return []mcp.Tool{list, refund}
}

// routes.go: set WebTrustedOrigins (or app.Web.Origins) before this runs.
func (s *shop) routes(ctx context.Context, app *velocity.App, login web.Middleware) error {
	o, err := oauth.Open(ctx, app, oauth.Implies(map[string][]string{"orders:write": {"orders:read"}}))
	if err != nil {
		return err
	}

	keys, err := apikey.Open(ctx, app)
	if err != nil {
		return err
	}

	srv, err := mcp.Open(ctx, app,
		mcp.Live("apikey", keys.Live),
		mcp.Live("oauth", o.Issuer.Live),
	)
	if err != nil {
		return err
	}

	app.OnClose(srv.Close)
	if err := srv.Tools(s.tools()...); err != nil {
		return err
	}

	// Sign-in for the consent and approval pages is the app's session.
	signedIn := []web.Middleware{app.Sessions.Middleware, login}
	o.Issuer.Mount(app.Web, consentPage, signedIn...)
	app.Web.Handle("POST /oauth/consent", answerConsent(o.Issuer), signedIn...)
	o.Resource.Mount(app.Web)

	mw := []web.Middleware{auth.Middleware(auth.First(o.Resource, keys)), auth.Required}
	app.Web.Handle("POST /mcp", srv.Handler(), mw...)
	app.Commands(srv.Commands(mw...)...)
	app.Commands(oauth.Commands()...)

	app.Web.Handle("GET /approvals/{id}", s.showApproval(srv), signedIn...)
	app.Web.Handle("POST /approvals/{id}", s.decideApproval(srv), signedIn...)

	return nil
}

// ---- Serve over HTTP ----

// serveOverHTTP is the section's setup; o and keys come from "Protect it
// with OAuth".
func serveOverHTTP(ctx context.Context, app *velocity.App, s *shop, o *oauth.Service, keys *apikey.Keys) error {
	srv, err := mcp.Open(ctx, app)
	if err != nil {
		return err
	}

	app.OnClose(srv.Close)
	if err := srv.Tools(s.tools()...); err != nil {
		return err
	}

	mw := []web.Middleware{auth.Middleware(auth.First(o.Resource, keys)), auth.Required}
	app.Web.Handle("POST /mcp", srv.Handler(), mw...)

	return nil
}

// ---- Tools ----

// toolsSection holds the section's list-only tools, beside the worked
// example's.
type toolsSection struct{ shop }

func (s *toolsSection) tools() []mcp.Tool {
	list := mcp.Func("list_orders", "List the orders of your shops.",
		func(ctx context.Context, _ NoInput) (Orders, error) {
			uid, _ := auth.UserOf(ctx)
			rows, err := db.Query[OrderRow](ctx, s.db, `SELECT o.id, o.item, o.status FROM orders o
				JOIN members m ON m.shop_id = o.shop_id WHERE m.user_id = $1 ORDER BY o.id`, uid)

			return Orders{Orders: rows}, err
		})
	list.Title, list.ReadOnly, list.Closed = "List orders", true, true
	list.Scopes = []string{"orders:read"}

	return []mcp.Tool{list}
}

// toolsSectionNotes compiles the names the section's notes use.
func toolsSectionNotes(ctx context.Context, b []byte) (mcp.Result, mcp.Option, error) {
	res := mcp.Result{Content: []mcp.Content{mcp.Image("image/png", b)}}
	allow := mcp.Allow(func(ctx context.Context) (func(mcp.Feature) bool, error) {
		return func(f mcp.Feature) bool { return f.Kind != mcp.KindTool || f.Name != "refund_order" }, nil
	})

	call, _ := ai.CallOf(ctx)
	_ = call.ID

	return res, allow, auth.Need(ctx, "orders:write")
}

// ---- Ask the person mid-call ----

type Size struct {
	Size string `json:"size" schema:"oneof=s|m|l"`
}

// AddIn is add_to_cart's input.
type AddIn struct {
	Item string `json:"item" schema:"minlen=1,maxlen=64"`
}

// Added is add_to_cart's result.
type Added struct {
	ID   string `json:"id"`
	Size string `json:"size"`
}

func (s *shop) addToCart(ctx context.Context, in AddIn) (Added, error) {
	size, err := mcp.Elicit[Size](ctx, "size", "Which size do you want?")
	if err != nil {
		return Added{}, err // mcp.ErrDeclined when the person said no
	}

	uid, _ := auth.UserOf(ctx)

	return s.add(ctx, uid, in, size.Size)
}

// add stands in for the shop's own code that fills the cart.
func (s *shop) add(_ context.Context, uid string, in AddIn, size string) (Added, error) {
	return Added{ID: uid + "/" + in.Item, Size: size}, nil
}

// ---- Progress ----

// step is one step of packing an order.
type step struct{ Name string }

// Packed is pack's result.
type Packed struct {
	Steps int `json:"steps"`
}

// run stands in for one step's work.
func (s *shop) run(context.Context, step) error { return nil }

// pack reports each step it has done.
func (s *shop) pack(ctx context.Context, _ NoInput) (Packed, error) {
	steps := []step{{"pick"}, {"wrap"}, {"label"}}
	for i, st := range steps {
		if err := s.run(ctx, st); err != nil {
			return Packed{}, err
		}

		mcp.Progress(ctx, float64(i+1), float64(len(steps)), st.Name)
	}

	return Packed{Steps: len(steps)}, nil
}

// ---- Approval of dangerous actions ----

// refund is refund_order's Run.
func (s *shop) refund(ctx context.Context, in OrderIn) (Refunded, error) {
	o, err := s.owned(ctx, in.Order)
	if err != nil {
		return Refunded{}, err
	}

	call, _ := ai.CallOf(ctx)
	id, err := s.payments.Refund(ctx, o.ID, call.ID)

	return Refunded{Order: o.ID, Refund: id}, err
}

// mayRefund is refund_order's Authorize.
func (s *shop) mayRefund(ctx context.Context, call ai.ToolCall) error {
	var in OrderIn
	if err := call.Decode(&in); err != nil {
		return err
	}

	_, err := s.owned(ctx, in.Order)

	return err
}

// approvalTool is the section's gated tool.
func approvalTool(s *shop) mcp.Tool {
	refund := mcp.Func("refund_order", "Refund one of your orders. A person approves it first.", s.refund)
	refund.Scopes = []string{"orders:write"}
	refund.Approval = ai.Always // or func(ctx context.Context, call ai.ToolCall) (bool, error)
	refund.Authorize = s.mayRefund

	return refund
}

// approvalOpen opens the server with the section's live checks.
func approvalOpen(ctx context.Context, app *velocity.App, o *oauth.Service, keys *apikey.Keys) (*mcp.Server, error) {
	srv, err := mcp.Open(ctx, app,
		mcp.Live("apikey", keys.Live),    // API keys: not revoked, not expired
		mcp.Live("oauth", o.Issuer.Live), // your Issuer's tokens: grant not revoked
	)

	return srv, err
}

// approvalNotes compiles the names the section's steps use.
func approvalNotes(ctx context.Context, srv *mcp.Server, uid string) error {
	_ = mcp.ApprovalAsked{}

	list, err := srv.Pending(ctx, uid)
	if err != nil || len(list) == 0 {
		return err
	}

	a := list[0]
	if err := srv.Decide(ctx, a.ID, a.Owner, ai.Decision{Approved: true}); errors.Is(err, mcp.ErrNotLive) {
		return err
	}

	return srv.Settle(ctx, a.ID, a.Owner, false)
}

func (s *shop) showApproval(srv *mcp.Server) web.Handler {
	return func(w http.ResponseWriter, r *http.Request) error {
		uid, _ := auth.User(r)
		a, err := srv.Approval(r.Context(), r.PathValue("id"), uid)
		if err != nil {
			return err // mcp.ErrNoApproval: 404, also for another user's ID
		}

		var in OrderIn
		if err := json.Unmarshal([]byte(a.Input), &in); err != nil {
			return err
		}

		// Show the order from your database, not the text in the arguments.
		target, err := s.owned(r.Context(), in.Order)
		if err != nil {
			return err
		}

		return web.JSON(w, map[string]any{"approval": a, "order": target})
	}
}

func (s *shop) decideApproval(srv *mcp.Server) web.Handler {
	return func(w http.ResponseWriter, r *http.Request) error {
		uid, _ := auth.User(r)
		d := ai.Decision{Approved: r.FormValue("ok") == "1", Reason: r.FormValue("reason")}

		return srv.Decide(r.Context(), r.PathValue("id"), uid, d) // mcp.ErrDecided: 409
	}
}

// ---- Listen streams ----

// listenStreams compiles the section's calls.
func listenStreams(ctx context.Context, srv *mcp.Server, tx db.Querier) []mcp.Option {
	_ = srv.Changed(ctx, tx, mcp.KindTool)
	_ = srv.Updated(ctx, tx, "shop://orders/o1/history")

	return []mcp.Option{mcp.Hub(nil)}
}

// ---- Protect it with OAuth ----

// protectWithOAuth is the section's setup.
func protectWithOAuth(ctx context.Context, app *velocity.App, srv *mcp.Server) error {
	o, err := oauth.Open(ctx, app, oauth.Implies(map[string][]string{"orders:write": {"orders:read"}}))
	if err != nil {
		return err
	}

	keys, err := apikey.Open(ctx, app) // optional: your customers' API keys as Bearer tokens too
	if err != nil {
		return err
	}

	o.Resource.Mount(app.Web) // GET /.well-known/oauth-protected-resource/mcp, no auth
	app.Web.Handle("POST /mcp", srv.Handler(), auth.Middleware(auth.First(o.Resource, keys)), auth.Required)

	return nil
}

// ---- Be the authorization server ----

// beTheAuthorizationServer is the section's setup.
func beTheAuthorizationServer(app *velocity.App, o *oauth.Service, login web.Middleware) {
	signedIn := []web.Middleware{app.Sessions.Middleware, login}
	o.Issuer.Mount(app.Web, consentPage, signedIn...)
	app.Web.Handle("POST /oauth/consent", answerConsent(o.Issuer), signedIn...)
	app.Commands(oauth.Commands()...) // ./app oauth issuer-table, then ./app db migrate

	_ = oauth.FormField
}

func consentPage(w http.ResponseWriter, r *http.Request) error {
	c, _ := oauth.ConsentOf(r)

	return web.JSON(w, c) // your page: show c.Client.Name beside c.ClientHost, and c.RedirectHost
}

func answerConsent(iss *oauth.Issuer) web.Handler {
	return func(w http.ResponseWriter, r *http.Request) error {
		if r.FormValue("answer") != "allow" {
			return iss.Deny(w, r)
		}

		return iss.Approve(w, r, r.Form["scope"])
	}
}

// ---- Serve over stdio ----

// serveOverStdio is the section's line.
func serveOverStdio(app *velocity.App, srv *mcp.Server, mw []web.Middleware) {
	app.Commands(srv.Commands(mw...)...) // ./app mcp stdio, ./app mcp table
}

// ---- Call other MCP servers ----

// appConfig holds the settings the client snippets read.
type appConfig struct {
	ShopMCPURL       string
	ShopClientID     string
	ShopClientSecret config.Secret
}

// callBoot is the section's boot step.
func callBoot(ctx context.Context, app *velocity.App, cfg appConfig) error {
	// Boot.
	remote, err := mcp.Connect(ctx, app, cfg.ShopMCPURL)
	if err != nil {
		return err
	}

	app.OnClose(remote.Close)

	return nil
}

// runner runs turns of an ai agent on a remote server's tools.
type runner struct {
	shop *mcp.Client
	conn *oauth.Connector
	ai   *ai.Client
	url  string
}

// One turn for user uid: their connection, their tools.
func (r *runner) ask(ctx context.Context, uid, q string) (*ai.Result[string], error) {
	remote, err := r.shop.WithToken(r.conn.Source(uid, r.url))
	if err != nil {
		return nil, err
	}

	tools, err := remote.AgentTools(ctx, mcp.Expose{Prefix: "shop"})
	if need, ok := errors.AsType[*oauth.ConsentNeeded](err); ok {
		return nil, fmt.Errorf("connect %s again: %w", need.Resource, err)
	}

	if err != nil {
		return nil, err
	}

	return ai.Run[string](ctx, r.ai, ai.Agent{Name: "helper", Instructions: "Help with the user's orders.", Tools: tools, Owner: uid}, ai.User(q))
}

func (r *runner) approve(ctx context.Context, uid, pause string, ok bool) (*ai.Result[string], error) {
	p, err := r.ai.Pause(ctx, pause)
	if err != nil {
		return nil, err
	}

	if p.Owner != uid {
		return nil, ai.ErrNoPause
	}

	tools, err := r.tools(ctx, uid) // WithToken, then AgentTools, as in ask
	if err != nil {
		return nil, err
	}

	d := ai.Decision{Approved: ok}
	if !ok {
		d.Reason = "Not now."
	}

	ds := map[string]ai.Decision{}
	for _, c := range p.Calls {
		ds[c.ID] = d
	}

	return ai.Resume[string](ctx, r.ai, ai.Agent{Name: "helper", Instructions: "Help with the user's orders.", Tools: tools, Owner: uid}, pause, ds)
}

// tools returns uid's remote tools, as ask gets them.
func (r *runner) tools(ctx context.Context, uid string) ([]ai.Tool, error) {
	remote, err := r.shop.WithToken(r.conn.Source(uid, r.url))
	if err != nil {
		return nil, err
	}

	return remote.AgentTools(ctx, mcp.Expose{Prefix: "shop"})
}

// callNotes compiles the names the section's notes use.
func callNotes(ctx context.Context, app *velocity.App, remote *mcp.Client, res *ai.Result[string], dir string) error {
	_ = res.Pause != nil && res.Stop == ai.StopPaused

	x := mcp.Expose{Only: []string{"list_orders"}, Pinned: map[string]string{}, Skipped: func(name, why string) {}}
	_ = x

	infos, err := remote.Tools(ctx)
	if err != nil {
		return err
	}

	_ = infos[0].Digest()
	if _, err := remote.Call(ctx, "list_orders", map[string]any{}); err != nil {
		return err
	}

	if _, err := remote.Read(ctx, "shop://orders/o1/history"); errors.Is(err, oauth.ErrAudience) || errors.Is(err, mcp.ErrInput) || errors.Is(err, mcp.ErrLegacy) {
		return err
	}

	local, err := mcp.Connect(ctx, app, "", mcp.Over(mcp.Stdio("mcp-server-files", []string{"--root", dir})))
	if err != nil {
		return err
	}

	return local.Close()
}

// ---- Connect a user to another app's OAuth ----

// connectAUser is the section's setup.
func connectAUser(ctx context.Context, app *velocity.App, cfg appConfig, signedIn []web.Middleware) error {
	// OAUTH_CONNECTOR_REDIRECT_URL (https://example.com/oauth/callback) turns the Connector on.
	o, err := oauth.Open(ctx, app,
		oauth.Pair("https://mcp.shop.example/mcp", "https://shop.example"),
		oauth.Registered("https://shop.example", cfg.ShopClientID, cfg.ShopClientSecret))
	if err != nil {
		return err
	}

	o.Connector.Mount(app.Web) // your client ID metadata document, when OAUTH_CONNECTOR_METADATA_URL is set
	app.Web.Handle("GET /connect/shop", func(w http.ResponseWriter, r *http.Request) error {
		uid, _ := auth.User(r)

		return o.Connector.Start(w, r, uid, oauth.Challenge{Resource: "https://mcp.shop.example/mcp"})
	}, signedIn...)

	// The callback and one segment below it: an issuer no Pair names, and a
	// paired one on your client ID metadata document, call back at their own
	// path under the redirect URL; only a paired issuer with a Registered
	// client uses the redirect URL itself.
	finish := func(w http.ResponseWriter, r *http.Request) error {
		uid, _ := auth.User(r)
		if _, err := o.Connector.Finish(w, r, uid); err != nil {
			return err
		}

		http.Redirect(w, r, "/settings/connections", http.StatusSeeOther)

		return nil
	}
	app.Web.Handle("GET /oauth/callback", finish, signedIn...)
	app.Web.Handle("GET /oauth/callback/{issuer}", finish, signedIn...)

	var unconfirmed *oauth.IssuerUnconfirmed
	_ = unconfirmed

	return nil
}

// ---- Tests ----

// refundWaits is a test of a gated tool. Your setup gives it app and key:
// dbtest.New with your migrations, RateLimitDriver=memory and one user with
// an API key.
func refundWaits(t *testing.T, app *velocity.App, key string) {
	const url = "https://example.test/mcp"
	c, err := mcp.Connect(t.Context(), app, url, mcp.Over(mcp.Handler(app.Web)),
		mcp.Token(oauth.Static(url, config.NewSecret(key))))
	if err != nil {
		t.Fatal(err)
	}

	res, err := c.Call(t.Context(), "refund_order", map[string]any{"order": "o1"})
	if err != nil {
		t.Fatal(err)
	}

	// A client without URL input gets a tool error naming the approval.
	if !res.IsError || !strings.Contains(res.Content[0].Text, "approval") {
		t.Fatalf("refund: want the approval answer, got %+v", res)
	}
}

// ---- Runnable, in memory ----

// demoKey lets in one Bearer key as user u1 with scopes, as an apikey key
// does, so the examples need no database.
type demoKey struct {
	key    string
	scopes []string
}

func (demoKey) Challenge() string { return "Bearer" }

func (k demoKey) Authenticate(r *http.Request) (string, error) {
	id, err := k.Identify(r)

	return id.User, err
}

func (k demoKey) Identify(r *http.Request) (auth.Identity, error) {
	if r.Header.Get("Authorization") != "Bearer "+k.key {
		return auth.Identity{}, auth.ErrNoUser
	}

	return auth.Identity{User: "u1", Caller: auth.Caller{Kind: auth.KindUser, ID: "u1", Via: "apikey:K1"}, Scopes: k.scopes}, nil
}

// demoApp returns an app with the memory cache and rate-limit store,
// local storage and an app key, logging errors to stderr.
func demoApp(ctx context.Context) (*velocity.App, error) {
	return velocity.New(ctx, struct {
		Name            string
		AppKey          config.Secret
		CacheDriver     string
		StorageDriver   string
		StorageDir      string
		RateLimitDriver string
		LogStack        []string
		LogLevel        string
	}{"shop", config.NewSecret(crypt.NewKey()), "memory", "local", os.TempDir(), "memory", []string{"stderr"}, "error"})
}

// demoServer opens the app's server with tools, on POST /mcp behind
// demoKey with scopes, and connects a client to it in memory, the way the
// Tests section does. The caller closes the app.
func demoServer(ctx context.Context, scopes []string, tools ...mcp.Tool) (*velocity.App, *mcp.Client, error) {
	app, err := demoApp(ctx)
	if err != nil {
		return nil, nil, err
	}

	srv, err := mcp.Open(ctx, app)
	if err != nil {
		return app, nil, err
	}

	app.OnClose(srv.Close)
	if err := srv.Tools(tools...); err != nil {
		return app, nil, err
	}

	mw := []web.Middleware{auth.Middleware(demoKey{"k1", scopes}), auth.Required}
	app.Web.Handle("POST /mcp", srv.Handler(), mw...)

	const url = "https://example.test/mcp"
	c, err := mcp.Connect(ctx, app, url, mcp.Over(mcp.Handler(app.Web)),
		mcp.Token(oauth.Static(url, config.NewSecret("k1"))),
		mcp.Answer(func(ctx context.Context, in mcp.Input) (mcp.Reply, error) {
			return mcp.Reply{Action: mcp.Accept, Content: jsontext.Value(`{"size":"m"}`)}, nil
		}))

	if err == nil {
		app.OnClose(c.Close)
	}

	return app, c, err
}

// The Tests section's wiring: one https URL for Connect and oauth.Static,
// Over supplies the transport, and a tool's Scopes are checked.
func Example_tests() {
	ctx := context.Background()
	list := mcp.Func("list_orders", "List the orders of your shops.",
		func(ctx context.Context, _ NoInput) (Orders, error) {
			uid, _ := auth.UserOf(ctx)

			return Orders{Orders: []OrderRow{{ID: "o1", Item: "shirt for " + uid, Status: "paid"}}}, nil
		})
	list.Title, list.ReadOnly, list.Closed = "List orders", true, true
	list.Scopes = []string{"orders:read"}

	app, c, err := demoServer(ctx, []string{"orders:read"}, list)
	if app != nil {
		defer app.Close()
	}

	if err != nil {
		fmt.Println(err)

		return
	}

	res, err := c.Call(ctx, "list_orders", map[string]any{})
	if err != nil {
		fmt.Println(err)

		return
	}

	fmt.Println(string(res.Structured))
	// Output:
	// {"orders":[{"id":"o1","item":"shirt for u1","status":"paid"}]}
}

// The Ask the person mid-call section: addToCart asks, the client's Answer
// replies, and the call runs again from the top with the answer.
func Example_askThePersonMidCall() {
	ctx := context.Background()
	s := &shop{}
	app, c, err := demoServer(ctx, nil, mcp.Func("add_to_cart", "Put an item in the cart.", s.addToCart))
	if app != nil {
		defer app.Close()
	}

	if err != nil {
		fmt.Println(err)

		return
	}

	res, err := c.Call(ctx, "add_to_cart", map[string]any{"item": "shirt"})
	if err != nil {
		fmt.Println(err)

		return
	}

	fmt.Println(string(res.Structured))
	// Output:
	// {"id":"u1/shirt","size":"m"}
}

// The Approval section: srv.Tools refuses a gated tool without a database
// or any mcp.Live.
func Example_approvalOfDangerousActions() {
	ctx := context.Background()
	app, _, err := demoServer(ctx, nil, approvalTool(&shop{}))
	if app != nil {
		defer app.Close()
	}

	fmt.Println(err)
	// Output:
	// mcp: tool refund_order waits for approval, which needs the app's database
}
