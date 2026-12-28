// Package redis is the redis driver for sse. Importing this package
// registers the redis driver; Config.Driver redis selects it.
//
// It keeps the events in one Redis stream, the key Config.Prefix:events,
// on a Redis OSS 6.2+ or Valkey server at Config.URL, shared by every
// process. Each process holds one connection in XREAD BLOCK for the new
// events; a stream that reconnects reads what it missed with XRANGE. Each
// XADD trims the events older than Config.Replay, at least a minute, by
// the publishing server's clock. It does not follow a cluster's MOVED and
// ASK redirects. Keep the stream on a server with maxmemory-policy
// noeviction, or a full server can evict it.
package redis

import (
	"cmp"
	"context"
	"crypto/tls"
	"errors"
	"net"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.vel.build/velocity/config"
	"go.vel.build/velocity/internal/resp"
	"go.vel.build/velocity/sse"
)

func init() { sse.Register(driver{}) }

// The driver's limits.
const (
	// conns bounds the open connections per hub: one listens, the rest
	// publish and replay.
	conns = 16
	// timeout bounds a dial and a call when ctx has no earlier deadline;
	// it is above block.
	timeout = 10 * time.Second
	// block is how long one XREAD waits for a new event.
	block = "5000"
	// count is the most events one XREAD or XRANGE returns.
	count = 500
	// maxScan is the most events one replay reads, on every channel, before
	// it gives up and the stream gets a reset.
	maxScan = 4 * count
	// maxBulk is the longest bulk string a reply may hold: an event's data,
	// with room to spare.
	maxBulk = 1 << 20
	// maxArray is the most elements a reply may hold.
	maxArray = 1 << 16
	// maxDepth is how deep an XREAD reply nests: streams, stream, entries,
	// entry, fields.
	maxDepth = 5
	// minKeep is the least time an event is kept, so every process reads
	// it before it goes.
	minKeep = time.Minute
)

// driver opens a pool of connections to Config.URL; closing the hub closes
// the pool.
type driver struct{}

// Name returns redis.
func (driver) Name() string { return "redis" }

// Open returns a store for the server cfg.URL names, under cfg.Prefix. It
// dials nothing yet, and fails when the URL or the prefix is not one it can
// use.
func (driver) Open(_ context.Context, cfg sse.Config) (sse.Store, error) {
	opts, err := options(cfg.URL.Reveal())
	if err != nil {
		e := config.Invalid("sse", "URL", cfg.URL, "is not redis:// or rediss://, [user:password@]host[:port][/db], nothing more")
		e.Err = err

		return nil, e
	}

	if cfg.Prefix == "" || strings.ContainsFunc(cfg.Prefix, func(r rune) bool { return r <= ' ' || r == ':' || r == 0x7f }) {
		return nil, config.Invalid("sse", "Prefix", cfg.Prefix, "must be a name with no space, colon or control character")
	}

	return &store{pool: resp.NewPool(opts), key: cfg.Prefix + ":events", keep: max(cfg.Replay, minKeep)}, nil
}

// errURL is the error for a URL the driver cannot use. It never quotes the
// URL, which can hold a password.
var errURL = errors.New("sse: bad URL")

// errReply is the error for a reply of the wrong shape.
var errReply = errors.New("sse: redis: unexpected reply")

// options parses a redis:// or rediss:// URL into pool options.
func options(raw string) (resp.Options, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Opaque != "" || u.RawQuery != "" || u.Fragment != "" || u.Hostname() == "" {
		return resp.Options{}, errURL
	}

	// Pick TLS by the scheme, and add the default port. TLS 1.2 is the
	// floor queue/redis uses too.
	opts := resp.Options{MaxConns: conns, Timeout: timeout, MaxBulk: maxBulk, MaxArray: maxArray, MaxDepth: maxDepth}
	switch u.Scheme {
	case "redis":
	case "rediss":
		opts.TLS = &tls.Config{ServerName: u.Hostname(), MinVersion: tls.VersionTLS12}
	default:
		return resp.Options{}, errURL
	}

	opts.Addr = net.JoinHostPort(u.Hostname(), cmp.Or(u.Port(), "6379"))

	// Take the login, which needs a password, and the database number.
	if u.User != nil {
		opts.User = u.User.Username()
		password, _ := u.User.Password()
		opts.Password = config.NewSecret(password)
		if password == "" {
			return resp.Options{}, errURL
		}
	}

	if p := strings.TrimPrefix(u.Path, "/"); p != "" {
		n, err := strconv.Atoi(p)
		if err != nil || strings.Trim(p, "0123456789") != "" {
			return resp.Options{}, errURL
		}

		opts.DB = n
	}

	return opts, nil
}

// store runs the stream's commands over a pool of connections.
type store struct {
	// pool runs the commands.
	pool *resp.Pool
	// key is the stream; keep is how long its events stay.
	key  string
	keep time.Duration
	// cursor is the id of the last event Listen read, "" before the first
	// Listen.
	cursor string
}

// do runs one command and returns its reply, or its error reply as an
// error.
func (s *store) do(ctx context.Context, args ...string) (resp.Reply, error) {
	reps, err := s.pool.Do(ctx, resp.AppendCommand(nil, args...), 1)
	if err == nil {
		err = resp.Check(reps)
	}

	if err != nil {
		return resp.Reply{}, err
	}

	return reps[0], nil
}

// Publish adds m to the stream, trimming the events past their time.
func (s *store) Publish(ctx context.Context, m sse.Message) error {
	minID := strconv.FormatInt(time.Now().Add(-s.keep).UnixMilli(), 10)
	_, err := s.do(ctx, "XADD", s.key, "MINID", "~", minID, "*", "c", m.Channel, "n", m.Name, "d", m.Data)

	return err
}

// Listen hands fn each new event until ctx is done. The first Listen
// starts after the events already there.
func (s *store) Listen(ctx context.Context, fn func(sse.Message)) error {
	if s.cursor == "" {
		rep, err := s.do(ctx, "XREVRANGE", s.key, "+", "-", "COUNT", "1")
		if err != nil {
			return err
		}

		msgs, err := entries(rep)
		if err != nil {
			return err
		}

		s.cursor = "0-0"
		if len(msgs) == 1 {
			s.cursor = msgs[0].ID
		}
	}

	for {
		rep, err := s.do(ctx, "XREAD", "COUNT", strconv.Itoa(count), "BLOCK", block, "STREAMS", s.key, s.cursor)
		switch {
		case ctx.Err() != nil:
			return nil
		case err != nil:
			return err
		case rep.Null:
			continue
		case rep.Kind != '*' || len(rep.Array) != 1 || len(rep.Array[0].Array) != 2:
			return errReply
		}

		msgs, err := entries(rep.Array[0].Array[1])
		if err != nil {
			return err
		}

		for _, m := range msgs {
			fn(m)
			s.cursor = m.ID
		}
	}
}

// Since returns up to n events on channels after the one with id, or
// sse.ErrGone when the stream no longer holds it or more than 10,000
// events of every channel came after it.
func (s *store) Since(ctx context.Context, id string, channels []string, n int) ([]sse.Message, error) {
	if !streamID(id) {
		return nil, sse.ErrGone
	}

	// The event must still be there.
	rep, err := s.do(ctx, "XRANGE", s.key, id, id)
	if err != nil {
		return nil, err
	}

	if rep.Kind != '*' || len(rep.Array) == 0 {
		return nil, sse.ErrGone
	}

	// Read what came after it, a page at a time, keeping the channels'.
	var out []sse.Message
	for from, scanned := id, 0; len(out) < n; scanned += count {
		if scanned >= maxScan {
			return nil, sse.ErrGone
		}

		rep, err := s.do(ctx, "XRANGE", s.key, "("+from, "+", "COUNT", strconv.Itoa(count))
		if err != nil {
			return nil, err
		}

		msgs, err := entries(rep)
		if err != nil {
			return nil, err
		}

		for _, m := range msgs {
			if slices.Contains(channels, m.Channel) && len(out) < n {
				out = append(out, m)
			}
		}

		if len(msgs) < count {
			break
		}

		from = msgs[len(msgs)-1].ID
	}

	return out, nil
}

// Close closes the pool.
func (s *store) Close() error { return s.pool.Close() }

// entries returns the events of an XRANGE reply, or of one stream of an
// XREAD reply: each an id and its field-value pairs.
func entries(rep resp.Reply) ([]sse.Message, error) {
	if rep.Kind != '*' {
		return nil, errReply
	}

	msgs := make([]sse.Message, 0, len(rep.Array))
	for _, e := range rep.Array {
		if len(e.Array) != 2 || len(e.Array[1].Array)%2 != 0 {
			return nil, errReply
		}

		m := sse.Message{ID: string(e.Array[0].Str)}
		f := e.Array[1].Array
		for i := 0; i < len(f); i += 2 {
			switch string(f[i].Str) {
			case "c":
				m.Channel = string(f[i+1].Str)
			case "n":
				m.Name = string(f[i+1].Str)
			case "d":
				m.Data = string(f[i+1].Str)
			}
		}

		msgs = append(msgs, m)
	}

	return msgs, nil
}

// streamID reports whether id is a stream id, ms-seq.
func streamID(id string) bool {
	ms, seq, ok := strings.Cut(id, "-")
	_, e1 := strconv.ParseUint(ms, 10, 64)
	_, e2 := strconv.ParseUint(seq, 10, 64)

	return ok && e1 == nil && e2 == nil
}
