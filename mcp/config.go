package mcp

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"go.vel.build/velocity/config"
)

// Config is the server's settings, which Open reads from the app's MCP
// fields, such as MCPTimeout for Timeout.
type Config struct {
	// Name is the serverInfo name; "" is the app's Name. Free text.
	Name string
	// Version is the serverInfo version.
	Version string
	// Instructions is what server/discover tells the client's model.
	Instructions string
	// Legacy serves 2025-11-25 and 2025-06-18 clients without a session;
	// false refuses them with -32022.
	Legacy bool

	// MaxMessage is the largest message a client may send, in bytes.
	MaxMessage int
	// MaxInFlight is the most requests one stdio connection, or one
	// caller on one process over HTTP, runs at once, listens aside.
	MaxInFlight int
	// MaxListens is the most open listens per stdio connection.
	MaxListens int
	// Timeout bounds each request a server serves, listens aside.
	Timeout time.Duration
	// Rate is how many tool calls one caller may start a minute, through
	// app.RateLimits; 0 turns the limit off.
	Rate int

	// PageSize is the most items in one list page, 1 to 1000.
	PageSize int
	// ListTTL is the ttlMs of list results.
	ListTTL time.Duration
	// MaxResult bounds one tool result as JSON, and a gated call's
	// arguments, in bytes.
	MaxResult int
	// StateTTL is the life of a requestState the server sealed, 1m to 1h.
	StateTTL time.Duration

	// ApproveURL is the app's approval page; the approval ID is added as
	// the last segment. "" answers gated calls with a tool error only.
	ApproveURL string
	// ApproveTTL is how long a gated call waits for a person, 1m to 720h.
	ApproveTTL time.Duration
	// MaxWaiting is the most calls one user may have waiting for
	// approval, 1 to 1000.
	MaxWaiting int

	// Heartbeat is the comment-line gap on a quiet response stream.
	Heartbeat time.Duration
	// Write bounds one write to a client.
	Write time.Duration
	// MaxStreams is the most listen streams on this process over HTTP.
	MaxStreams int
	// MaxPerUser is the most listen streams of one caller over HTTP.
	MaxPerUser int
	// ListenAge ends a listen stream once it is this old, or at its
	// credential's expiry when that comes first.
	ListenAge time.Duration
	// Buffer is how many notices a listen stream may fall behind by.
	Buffer int
	// Grace is how long running stdio requests get after stdin ends.
	Grace time.Duration
	// Token is the Bearer credential each stdio message runs through the
	// middleware with.
	Token config.Secret
}

// DefaultConfig returns legacy on, 1 MiB messages, 64 requests and 16
// listens in flight, 5m requests, 600 tool calls a minute, 100-item pages,
// 5m list hints, 64 KiB results, 10m request state, 24h and 20 approvals,
// a 15s heartbeat, 10s writes, 5000 and 10 listen streams of at most 15m
// and 64 notices behind, and a 5s stdio grace.
func DefaultConfig() Config {
	return Config{
		Legacy: true, MaxMessage: 1 << 20, MaxInFlight: 64, MaxListens: 16, Timeout: 5 * time.Minute, Rate: 600,
		PageSize: 100, ListTTL: 5 * time.Minute, MaxResult: 64 << 10, StateTTL: 10 * time.Minute,
		ApproveTTL: 24 * time.Hour, MaxWaiting: 20,
		Heartbeat: 15 * time.Second, Write: 10 * time.Second, MaxStreams: 5000, MaxPerUser: 10, ListenAge: 15 * time.Minute, Buffer: 64, Grace: 5 * time.Second,
	}
}

// check returns a SettingError for each value of cfg the server cannot use.
func check(cfg Config) error {
	var errs []error

	// Counts and sizes must be at least 1; Rate may be 0, which turns it off.
	for _, n := range []struct {
		field string
		v     int
	}{{"MaxMessage", cfg.MaxMessage}, {"MaxInFlight", cfg.MaxInFlight}, {"MaxListens", cfg.MaxListens}, {"MaxResult", cfg.MaxResult}, {"MaxStreams", cfg.MaxStreams}, {"MaxPerUser", cfg.MaxPerUser}, {"Buffer", cfg.Buffer}} {
		if n.v < 1 {
			errs = append(errs, config.Invalid("mcp", n.field, n.v, "must be at least 1"))
		}
	}

	if cfg.Rate < 0 {
		errs = append(errs, config.Invalid("mcp", "Rate", cfg.Rate, "must be 0 or more"))
	}

	// Bounded counts.
	for _, n := range []struct {
		field string
		v     int
	}{{"PageSize", cfg.PageSize}, {"MaxWaiting", cfg.MaxWaiting}} {
		if n.v < 1 || n.v > 1000 {
			errs = append(errs, config.Invalid("mcp", n.field, n.v, "must be 1 to 1000"))
		}
	}

	// Bounded durations.
	if cfg.StateTTL < time.Minute || cfg.StateTTL > time.Hour {
		errs = append(errs, config.Invalid("mcp", "StateTTL", cfg.StateTTL, "must be 1m to 1h"))
	}

	if cfg.ApproveTTL < time.Minute || cfg.ApproveTTL > 720*time.Hour {
		errs = append(errs, config.Invalid("mcp", "ApproveTTL", cfg.ApproveTTL, "must be 1m to 720h"))
	}

	// Other durations must be above zero; ListTTL and Grace may be zero.
	for _, d := range []struct {
		field string
		v     time.Duration
	}{{"Timeout", cfg.Timeout}, {"Heartbeat", cfg.Heartbeat}, {"Write", cfg.Write}, {"ListenAge", cfg.ListenAge}} {
		if d.v <= 0 {
			errs = append(errs, config.Invalid("mcp", d.field, d.v, "must be above zero"))
		}
	}

	for _, d := range []struct {
		field string
		v     time.Duration
	}{{"ListTTL", cfg.ListTTL}, {"Grace", cfg.Grace}} {
		if d.v < 0 {
			errs = append(errs, config.Invalid("mcp", d.field, d.v, "must be 0 or more"))
		}
	}

	return errors.Join(errs...)
}

// ClientConfig is the settings every client of the app shares, which
// Connect reads from the app's MCPClient fields.
type ClientConfig struct {
	// Timeout bounds one call, every input round included.
	Timeout time.Duration
	// Idle bounds the wait for the server's next message on a call.
	Idle time.Duration
	// MaxRounds bounds the input rounds of one call.
	MaxRounds int
	// MaxResult bounds, in bytes, one message of a reply and a whole list,
	// its items and cursors over every page; every reply of one call, its
	// input rounds and notices included, may hold twice it in all.
	MaxResult int
	// MaxItems bounds the items of one list, every page included.
	MaxItems int
	// MaxTTL bounds how long a list the server marks fresh is kept.
	MaxTTL time.Duration
	// MaxCache bounds the bytes of lists kept; 0 keeps none.
	MaxCache int
	// MaxSessions bounds the sessions kept with legacy servers, one per
	// token.
	MaxSessions int
	// Grace is the wait after closing a spawned server's stdin, and again
	// after SIGTERM.
	Grace time.Duration
	// Private names hosts on private or loopback addresses a client may
	// reach; each gets a client of its own that reaches that host alone.
	Private []string
}

// checkClient returns a SettingError, named for MCPClient, for each value
// of cfg a client cannot use.
func checkClient(cfg ClientConfig) error {
	var errs []error
	for _, d := range []struct {
		field string
		v     time.Duration
	}{{"Timeout", cfg.Timeout}, {"Idle", cfg.Idle}} {
		if d.v <= 0 {
			errs = append(errs, config.Invalid("mcpclient", d.field, d.v, "must be above zero"))
		}
	}

	for _, d := range []struct {
		field string
		v     time.Duration
	}{{"MaxTTL", cfg.MaxTTL}, {"Grace", cfg.Grace}} {
		if d.v < 0 {
			errs = append(errs, config.Invalid("mcpclient", d.field, d.v, "must be 0 or more"))
		}
	}

	for _, n := range []struct {
		field string
		v     int
	}{{"MaxRounds", cfg.MaxRounds}, {"MaxResult", cfg.MaxResult}, {"MaxItems", cfg.MaxItems}, {"MaxSessions", cfg.MaxSessions}} {
		if n.v < 1 {
			errs = append(errs, config.Invalid("mcpclient", n.field, n.v, "must be at least 1"))
		}
	}

	if cfg.MaxCache < 0 {
		errs = append(errs, config.Invalid("mcpclient", "MaxCache", cfg.MaxCache, "must be 0 or more"))
	}

	for i, h := range cfg.Private {
		if h == "" || strings.ContainsAny(h, "/@?# ") {
			errs = append(errs, config.Invalid("mcpclient", fmt.Sprintf("Private[%d]", i), h, "must be a host name, with a port or not"))
		}
	}

	return errors.Join(errs...)
}

// DefaultClientConfig returns a 5m call, a 60s idle wait, 8 input rounds,
// MaxReply responses, 1000 items a list, lists kept at most 1h and 32 MiB
// of them, 256 legacy sessions, a 5s grace and no private hosts.
func DefaultClientConfig() ClientConfig {
	return ClientConfig{
		Timeout: 5 * time.Minute, Idle: time.Minute, MaxRounds: 8, MaxResult: MaxReply, MaxItems: 1000,
		MaxTTL: time.Hour, MaxCache: 32 << 20, MaxSessions: 256, Grace: 5 * time.Second,
	}
}
