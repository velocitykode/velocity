// Package ai runs language models for the app: a prompt, an agent with Go
// tools, a typed answer, and a stream of the reply as it comes.
//
// Open opens the client the app's AIDriver names, with the settings of the
// app's AI fields, such as AIKey, AIModel or AIMaxSteps; a setting without
// a field keeps its default. AIDriver and AIModel have none. A driver
// registers when the app imports its package, in drivers.go; ai/script is
// the scripted model for tests.
//
//	c, err := ai.Open(ctx, app)
//	app.OnClose(c.Close)
//
// Every turn ends when ctx is done, so open the client with the context
// the server's setup gets: the turns end at the first SIGTERM with
// ErrShutdown. Named opens a second client from its own fields, such as
// AISearchDriver for Named("Search").
//
// Run sends an agent's turn and returns its answer: the text for string,
// else a struct the model fills, checked against its json, doc and schema
// tags and its Validate method before the app sees it. A reply that breaks
// them goes back to the model once, with what it broke.
//
//	res, err := ai.Run[Triage](ctx, c, triager, ai.User(ticket.Body))
//
// An agent's tools are Go funcs. The calls of one reply run beside each
// other, AIToolParallel at once, and their results go back in the order
// the model asked; a reply that calls a Serial tool runs its calls one at
// a time. A tool's error reaches the model as the own text of its first
// problem.New error, a class name or a field list; any other error, or a
// panic, is logged and the model reads "tool failed". A tool passes
// CallOf(ctx).ID on as an idempotency key: a retried turn that asks for the
// same call gets the same ID.
//
// The app keeps the conversation: Result.Messages marshals to JSON, and
// Trim cuts it to a byte budget for the next turn. On an error after a
// model call, Run returns the result so far with the error, so the app
// saves what ran.
//
// A tool's Approval rule pauses the turn before a call it gates runs: the
// turn is stored in the ai_pauses table, which ./app ai table writes the
// migration files of, and Result.Pause holds the calls that wait. Resume
// goes on with a person's decisions, minutes or days later; an approved
// call runs at most once.
//
// Every model call, tool call and turn is a span, an event and, when it
// fails, a log line. None carries the prompt, the reply, a tool's
// arguments or result, or an error's text, and no error ai returns holds
// them.
package ai

import (
	"context"
	"errors"
	"fmt"
	"time"

	velocity "go.vel.build/velocity"
	"go.vel.build/velocity/config"
	"go.vel.build/velocity/db"
	"go.vel.build/velocity/internal/aihook"
	"go.vel.build/velocity/internal/appconfig"
	"go.vel.build/velocity/internal/registry"
)

// Client sends the app's model calls through one provider. Many goroutines
// can use one at once.
type Client struct {
	// p is the provider; cfg its settings.
	p   Provider
	cfg Config
	// ctx ends every turn when it is done.
	ctx context.Context
	// obs observes the work.
	obs *observer
	// store keeps the pauses; nil without app.DB.
	store *store
}

// Config is the client's settings, which Open reads from the app's AI
// fields.
type Config struct {
	// Driver names the provider: anthropic, openai or script. No default.
	Driver string
	// Key is the provider's API key.
	Key config.Secret
	// URL is the provider's base URL; empty is the driver's own.
	URL string
	// Model is the model an agent without a Model uses. No default.
	Model string
	// EmbedModel is the model Embed uses; empty means no embeddings.
	EmbedModel string
	// EmbedDims is the vector length Embed asks for and checks; 0 takes
	// the model's own.
	EmbedDims int
	// MaxTokens bounds the reply of one model call.
	MaxTokens int
	// MaxSteps bounds the model calls of one turn, nested runs included.
	MaxSteps int
	// Timeout bounds one turn, every step and tool included.
	Timeout time.Duration
	// Idle bounds a provider call's wait for headers and between two
	// events that move the reply on, and the whole of a call that does not
	// stream.
	Idle time.Duration
	// Heartbeat is the wait between comment lines Serve sends while the
	// turn is quiet.
	Heartbeat time.Duration
	// ToolParallel is the most tool calls of one reply run at once.
	ToolParallel int
	// EmbedParallel is the most embedding requests of one Embed at once.
	EmbedParallel int
	// MaxToolCalls is the most tool calls of one reply that run.
	MaxToolCalls int
	// MaxInFlight is the most provider calls the client has open at once;
	// one more fails at once with ErrBusy.
	MaxInFlight int
	// MaxResult bounds a tool result's JSON, in bytes.
	MaxResult int
	// MaxFile bounds one file, in bytes.
	MaxFile int
	// MaxInput bounds one request's messages as sent, and the text of one
	// Embed call, in bytes.
	MaxInput int
	// PauseTTL is how long a pause waits for decisions.
	PauseTTL time.Duration
}

// DefaultConfig returns no driver and no model, 4096 tokens a reply, 10
// steps, a 5m turn, a 60s idle wait, a 15s heartbeat, 4 tools and 4
// embedding requests at once, 16 tool calls a reply, 64 calls in flight,
// 64 KiB results, 10 MiB files, 16 MiB requests and a 168h pause, which
// may be 1m to 720h. Raise AITimeout with AIMaxTokens or AIMaxSteps.
func DefaultConfig() Config {
	return Config{
		MaxTokens: 4096, MaxSteps: 10, Timeout: 5 * time.Minute, Idle: time.Minute, Heartbeat: 15 * time.Second, ToolParallel: 4, EmbedParallel: 4, MaxToolCalls: 16, MaxInFlight: 64,
		MaxResult: 64 << 10, MaxFile: 10 << 20, MaxInput: 16 << 20, PauseTTL: 168 * time.Hour,
	}
}

// check returns a SettingError for each value of cfg Open cannot use.
func check(cfg Config) error {
	var errs []error
	for _, n := range []struct {
		field string
		v     int
	}{{"MaxTokens", cfg.MaxTokens}, {"MaxSteps", cfg.MaxSteps}, {"ToolParallel", cfg.ToolParallel}, {"EmbedParallel", cfg.EmbedParallel}, {"MaxToolCalls", cfg.MaxToolCalls}, {"MaxInFlight", cfg.MaxInFlight}, {"MaxResult", cfg.MaxResult}, {"MaxFile", cfg.MaxFile}, {"MaxInput", cfg.MaxInput}} {
		if n.v < 1 {
			errs = append(errs, config.Invalid("ai", n.field, n.v, "must be at least 1"))
		}
	}

	if cfg.EmbedDims < 0 || cfg.EmbedDims > db.MaxDims {
		errs = append(errs, config.Invalid("ai", "EmbedDims", cfg.EmbedDims, fmt.Sprintf("must be 0 to %d", db.MaxDims)))
	}

	if cfg.PauseTTL < time.Minute || cfg.PauseTTL > 720*time.Hour {
		errs = append(errs, config.Invalid("ai", "PauseTTL", cfg.PauseTTL, "must be 1m to 720h"))
	}

	for _, d := range []struct {
		field string
		v     time.Duration
	}{{"Timeout", cfg.Timeout}, {"Idle", cfg.Idle}, {"Heartbeat", cfg.Heartbeat}} {
		if d.v <= 0 {
			errs = append(errs, config.Invalid("ai", d.field, d.v, "must be above zero"))
		}
	}

	return errors.Join(errs...)
}

// Option changes how Open reads the settings.
type Option func(*options)

// options are Open's choices.
type options struct{ name string }

// Named reads the fields of prefix AI plus name, such as AISearchDriver for
// Named("Search"), in place of the AI fields.
func Named(name string) Option { return func(o *options) { o.name = name } }

// Open returns the client the app's AIDriver names; every turn on it ends
// when ctx is done. It fails on a setting it cannot use, or no such driver.
func Open(ctx context.Context, app *velocity.App, opts ...Option) (*Client, error) {
	// Read the settings by prefix, then apply the options.
	var o options
	for _, opt := range opts {
		opt(&o)
	}

	cfg := DefaultConfig()
	if err := appconfig.Read(app, "AI"+o.name, &cfg); err != nil {
		return nil, err
	}

	if err := check(cfg); err != nil {
		return nil, appconfig.Err(app, named(err, o.name))
	}

	// Find the driver and open its provider.
	d, err := drivers.Find(cfg.Driver, ErrNoDriver)
	if err != nil {
		return nil, appconfig.Err(app, named(err, o.name))
	}

	p, err := d.Open(ctx, app, cfg)
	if err != nil {
		return nil, appconfig.Err(app, named(drivers.OpenError(cfg.Driver, err), o.name))
	}

	return newClient(ctx, app, p, cfg), nil
}

// NewClient returns a client on p, such as a script.Model in a test, with
// the settings of the app's AI fields but Driver. Its turns end only by
// their own context.
func NewClient(app *velocity.App, p Provider) (*Client, error) {
	// Read the settings, as Open does.
	cfg := DefaultConfig()
	if err := appconfig.Read(app, "AI", &cfg); err != nil {
		return nil, err
	}

	if err := check(cfg); err != nil {
		return nil, appconfig.Err(app, err)
	}

	return newClient(context.Background(), app, p, cfg), nil
}

// newClient returns the client of p and cfg, its turns ending with ctx.
func newClient(ctx context.Context, app *velocity.App, p Provider, cfg Config) *Client {
	c := &Client{p: p, cfg: cfg, ctx: ctx, obs: &observer{log: app.Log, app: app, provider: cfg.Driver}}
	if app.DB != nil {
		c.store = &store{d: app.DB, ttl: cfg.PauseTTL, now: func() time.Time { return aihook.Now() }}
	}

	return c
}

// WithKey returns a copy of c that sends key, such as a tenant's own.
func (c *Client) WithKey(key config.Secret) *Client {
	cp := *c
	cp.cfg.Key = key

	return &cp
}

// Close releases what the provider holds.
func (c *Client) Close() error { return c.p.Close() }

// ErrNoDriver means no driver is registered under AIDriver.
var ErrNoDriver = errors.New("ai: no driver")

// drivers are the drivers Register keeps.
var drivers = registry.New[Driver]("ai", "anthropic", "openai", "script")

// Register makes d available to Open under its name; a driver package calls
// it in init.
func Register(d Driver) { drivers.Add(d.Name(), d) }

// named puts name before the field of each setting error in err, so a
// Named client's error names its own app field: MaxTokens of Named("Search")
// becomes SearchMaxTokens, which the app declares as AISearchMaxTokens.
func named(err error, name string) error {
	if name == "" {
		return err
	}

	// Rename each error of a joined one.
	if j, ok := err.(interface{ Unwrap() []error }); ok {
		var errs []error
		for _, e := range j.Unwrap() {
			errs = append(errs, named(e, name))
		}

		return errors.Join(errs...)
	}

	se, ok := errors.AsType[*config.SettingError](err)
	if !ok {
		return err
	}

	cp := *se
	cp.Field = name + se.Field

	return &cp
}
