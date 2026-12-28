// Package redis is the redis driver for queue. Importing this package
// registers the redis driver; Config.Driver redis selects it.
//
// It keeps the jobs on a Redis OSS or Valkey server at Config.URL, shared
// by every process, under keys that start with Config.Prefix: a hash per
// job, and sorted sets of each name's due, running and failed jobs scored
// by the server's clock. Each change is one Lua script, so a claim is
// atomic and no two processes take one job within its lease. It does not
// follow a cluster's MOVED and ASK redirects. It cannot join the app's
// transaction: Queue.Push sends a job once the transaction commits, and a
// crash between the two loses it. Keep the jobs on a server with
// maxmemory-policy noeviction, or a full server can evict them.
package redis

import (
	"cmp"
	"context"
	"crypto/tls"
	"errors"
	"maps"
	"net"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.vel.build/velocity/config"
	"go.vel.build/velocity/internal/resp"
	"go.vel.build/velocity/queue"
)

func init() { queue.Register(driver{}) }

// driver opens a pool of connections to Config.URL; closing the queue
// closes the pool.
type driver struct{}

// Name returns redis.
func (driver) Name() string { return "redis" }

// Open returns a store for the server cfg.URL names, under cfg.Prefix. It
// dials nothing yet, and fails when the URL or the prefix is not one it can
// use.
func (driver) Open(_ context.Context, cfg queue.Config) (queue.Store, error) {
	opts, err := options(cfg.URL.Reveal())
	if err != nil {
		e := config.Invalid("queue", "URL", cfg.URL, "is not redis:// or rediss://, [user:password@]host[:port][/db], nothing more")
		e.Err = err

		return nil, e
	}

	if cfg.Prefix == "" || strings.ContainsFunc(cfg.Prefix, func(r rune) bool { return r <= ' ' || r == ':' || r == 0x7f }) {
		return nil, config.Invalid("queue", "Prefix", cfg.Prefix, "must be a name with no space, colon or control character")
	}

	return &store{pool: resp.NewPool(opts), prefix: cfg.Prefix}, nil
}

// The driver's limits.
const (
	// conns bounds the open connections per queue.
	conns = 16
	// timeout bounds a dial and a call when ctx has no earlier deadline.
	timeout = 5 * time.Second
	// maxBulk is the longest bulk string a reply may hold: a payload, with
	// room to spare.
	maxBulk = 1 << 20
	// maxArray is the most elements a reply may hold: six per job of a
	// claim of up to 10,922 jobs.
	maxArray = 1 << 16
)

// errURL is the error for a URL the driver cannot use. It never quotes the
// URL, which can hold a password.
var errURL = errors.New("queue: bad URL")

// errReply is the error for a reply of the wrong shape.
var errReply = errors.New("queue: redis: unexpected reply")

// options parses a redis:// or rediss:// URL into pool options.
func options(raw string) (resp.Options, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Opaque != "" || u.RawQuery != "" || u.Fragment != "" || u.Hostname() == "" {
		return resp.Options{}, errURL
	}

	// Pick TLS by the scheme, and add the default port.
	// TLS 1.2 is the floor cache/redis uses too: managed servers still
	// offer it, and Go picks 1.3 when the server has it.
	opts := resp.Options{MaxConns: conns, Timeout: timeout, MaxBulk: maxBulk, MaxArray: maxArray}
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

// store runs the queue's scripts over a pool of connections.
type store struct {
	// pool runs the commands.
	pool *resp.Pool
	// prefix starts every key.
	prefix string
}

// eval runs script, one of this file's fixed scripts, with args after the
// prefix, and returns its reply. Values travel only as arguments, never in
// the script's text.
func (s *store) eval(ctx context.Context, script string, args ...string) (resp.Reply, error) {
	cmd := resp.AppendCommand(nil, append([]string{"EVAL", script, "0", s.prefix}, args...)...)
	reps, err := s.pool.Do(ctx, cmd, 1)
	if err != nil {
		return resp.Reply{}, err
	}

	return reps[0], reps[0].Err()
}

// ms returns d in whole milliseconds, as text.
func ms(d time.Duration) string { return strconv.FormatInt(d.Milliseconds(), 10) }

// Push adds jobs, each due after its Delay on the server's clock.
func (s *store) Push(ctx context.Context, recs ...queue.Record) error {
	args := make([]string, 0, 6*len(recs))
	for _, r := range recs {
		args = append(args, r.Queue, r.Name, r.Payload, ms(r.Delay), r.Traceparent, r.Tracestate)
	}

	_, err := s.eval(ctx, pushScript, args...)

	return err
}

// Claim marks up to n due jobs on the queues, of the names in leases, as
// running, oldest due first.
func (s *store) Claim(ctx context.Context, queues []string, leases map[string]time.Duration, n int) ([]queue.Record, error) {
	args := []string{strconv.Itoa(n)}
	names := slices.Sorted(maps.Keys(leases))
	for _, q := range queues {
		for _, name := range names {
			args = append(args, q, name, ms(leases[name]))
		}
	}

	rep, err := s.eval(ctx, claimScript, args...)
	if err != nil {
		return nil, err
	}

	// Seven values per job: id, queue, name, payload, attempts,
	// traceparent, tracestate.
	if rep.Kind != '*' || len(rep.Array)%7 != 0 {
		return nil, errReply
	}

	recs := make([]queue.Record, 0, len(rep.Array)/7)
	for v := range slices.Chunk(rep.Array, 7) {
		recs = append(recs, queue.Record{ID: v[0].Int, Queue: string(v[1].Str), Name: string(v[2].Str), Payload: string(v[3].Str), Attempts: int(v[4].Int), Traceparent: string(v[5].Str), Tracestate: string(v[6].Str)})
	}

	return recs, nil
}

// fenced runs one of the scripts that end a claim, and reports whether the
// claim still held.
func (s *store) fenced(ctx context.Context, script string, r queue.Record, args ...string) (bool, error) {
	rep, err := s.eval(ctx, script, append([]string{strconv.FormatInt(r.ID, 10), strconv.Itoa(r.Attempts), r.Queue + ":" + r.Name}, args...)...)

	return rep.Int == 1, err
}

// Done removes a job that succeeded.
func (s *store) Done(ctx context.Context, r queue.Record) (bool, error) {
	return s.fenced(ctx, doneScript, r)
}

// Retry sets a job due again after wait, keeping msg.
func (s *store) Retry(ctx context.Context, r queue.Record, wait time.Duration, msg string) (bool, error) {
	return s.fenced(ctx, retryScript, r, ms(wait), msg)
}

// Fail keeps a job as failed, with msg.
func (s *store) Fail(ctx context.Context, r queue.Record, msg string) (bool, error) {
	return s.fenced(ctx, failScript, r, msg)
}

// PutBack sets a job due now, its claim not counted.
func (s *store) PutBack(ctx context.Context, r queue.Record) (bool, error) {
	return s.fenced(ctx, putBackScript, r)
}

// Counts returns the jobs by queue and name, sorted by both.
func (s *store) Counts(ctx context.Context) ([]queue.Count, error) {
	rep, err := s.eval(ctx, countsScript)
	if err != nil {
		return nil, err
	}

	if rep.Kind != '*' || len(rep.Array)%4 != 0 {
		return nil, errReply
	}

	var out []queue.Count
	for v := range slices.Chunk(rep.Array, 4) {
		q, name, _ := strings.Cut(string(v[0].Str), ":")
		out = append(out, queue.Count{Queue: q, Name: name, Ready: v[1].Int, Running: v[2].Int, Failed: v[3].Int})
	}

	slices.SortFunc(out, func(a, b queue.Count) int { return cmp.Or(cmp.Compare(a.Queue, b.Queue), cmp.Compare(a.Name, b.Name)) })

	return out, nil
}

// Failed returns the n jobs that failed last, newest first.
func (s *store) Failed(ctx context.Context, n int) ([]queue.Record, error) {
	rep, err := s.eval(ctx, failedScript, strconv.Itoa(n))
	if err != nil {
		return nil, err
	}

	if rep.Kind != '*' || len(rep.Array)%5 != 0 {
		return nil, errReply
	}

	recs := make([]queue.Record, 0, len(rep.Array)/5)
	for v := range slices.Chunk(rep.Array, 5) {
		recs = append(recs, queue.Record{ID: v[0].Int, Queue: string(v[1].Str), Name: string(v[2].Str), Attempts: int(v[3].Int), LastError: string(v[4].Str)})
	}

	return recs, nil
}

// Revive sets failed jobs due now, their attempts reset.
func (s *store) Revive(ctx context.Context, id int64, name string) (int64, error) {
	rep, err := s.eval(ctx, reviveScript, strconv.FormatInt(id, 10), name)

	return rep.Int, err
}

// Drop deletes the failed job with id.
func (s *store) Drop(ctx context.Context, id int64) (bool, error) {
	rep, err := s.eval(ctx, dropScript, strconv.FormatInt(id, 10))

	return rep.Int == 1, err
}

// Close closes the pool.
func (s *store) Close() error { return s.pool.Close() }
