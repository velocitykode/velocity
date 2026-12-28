// Package redis is the redis driver for cache. Importing this package
// registers the redis driver; Config.Driver redis selects it, which
// velocity.New sets from the app's CacheDriver field.
//
// It speaks the Redis protocol to a Redis OSS or Valkey server at
// Config.URL, shared by every instance; it does not follow a cluster's
// MOVED and ASK redirects. Keep counts on a server with maxmemory-policy
// noeviction, or a full server can evict a live count, which resets it.
package redis

import (
	"cmp"
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"net/url"
	"strconv"
	"strings"
	"syscall"
	"time"

	"go.vel.build/velocity/cache"
	"go.vel.build/velocity/config"
	"go.vel.build/velocity/internal/resp"
)

func init() { cache.Register(driver{}) }

// driver opens a pool of connections to Config.URL; Close on the cache
// closes the pool.
type driver struct{}

// Name returns redis.
func (driver) Name() string { return "redis" }

// Open returns a store for the server cfg.URL names. It dials nothing
// yet, and fails when the URL is not one it can use.
func (driver) Open(_ context.Context, cfg cache.Config) (cache.Store, error) {
	s, err := newStore(cfg.URL)
	if err != nil {
		return nil, err
	}

	return s, nil
}

// The redis driver's limits.
const (
	// redisConns bounds the open connections per Cache.
	redisConns = 16
	// redisTimeout bounds a dial and a call when ctx has no earlier deadline.
	redisTimeout = 5 * time.Second
)

// errURL is the error for a URL the redis driver cannot use. It never
// quotes the URL, which can hold a password.
var errURL = errors.New("cache: bad URL")

// errReply is the error for a reply of the wrong type.
var errReply = errors.New("cache: redis: unexpected reply")

// store is the redis driver's store: RESP over a pool of connections.
type store struct {
	// pool runs the commands.
	pool *resp.Pool
}

// newStore returns a store for the server url names.
func newStore(url config.Secret) (*store, error) {
	opts, err := redisOptions(url.Reveal())
	if err != nil {
		e := config.Invalid("cache", "URL", url, "is not redis:// or rediss://, [user:password@]host[:port][/db], nothing more")
		e.Err = err

		return nil, e
	}

	return &store{pool: resp.NewPool(opts)}, nil
}

// redisOptions parses a redis:// or rediss:// URL into pool options.
func redisOptions(raw string) (resp.Options, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Opaque != "" || u.RawQuery != "" || u.Fragment != "" || u.Hostname() == "" {
		return resp.Options{}, errURL
	}

	// Pick TLS by the scheme, and add the default port.
	opts := resp.Options{MaxConns: redisConns, Timeout: redisTimeout, MaxBulk: cache.MaxValue}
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
		db, err := strconv.Atoi(p)
		if err != nil || strings.Trim(p, "0123456789") != "" {
			return resp.Options{}, errURL
		}

		opts.DB = db
	}

	return opts, nil
}

// Get returns the value for key and whether it was there.
func (r *store) Get(ctx context.Context, key string) ([]byte, bool, error) {
	rep, err := r.do(ctx, resp.AppendCommand(cmdBuf(len(key)), "GET", key), 1)
	switch {
	case err != nil:
		return nil, false, err
	case rep[0].Kind == '$' && rep[0].Null:
		return nil, false, nil
	case rep[0].Kind == '$':
		return rep[0].Str, true, nil
	}

	return nil, false, errReply
}

// Set writes value for key until ttl passes, in whole milliseconds, at
// least one.
func (r *store) Set(ctx context.Context, key string, value []byte, ttl time.Duration) error {
	cmd := resp.AppendArray(cmdBuf(len(key)+len(value)), 5)
	cmd = resp.AppendBulk(cmd, "SET")
	cmd = resp.AppendBulk(cmd, key)
	cmd = resp.AppendBulk(cmd, value)
	cmd = resp.AppendBulk(cmd, "PX")
	cmd = resp.AppendBulk(cmd, millis(ttl))

	// Run it, and want +OK back.
	rep, err := r.do(ctx, cmd, 1)
	if err == nil && (rep[0].Kind != '+' || string(rep[0].Str) != "OK") {
		err = errReply
	}

	return err
}

// Delete removes key.
func (r *store) Delete(ctx context.Context, key string) error {
	rep, err := r.do(ctx, resp.AppendCommand(cmdBuf(len(key)), "DEL", key), 1)
	if err == nil && rep[0].Kind != ':' {
		err = errReply
	}

	return err
}

// Incr adds one to key and returns the new count, in one transaction: SET
// NX starts the window with its expiry only if the key is missing, then INCR
// counts, so no key outlives its window.
func (r *store) Incr(ctx context.Context, key string, window time.Duration) (int64, error) {
	cmd := resp.AppendCommand(cmdBuf(2*len(key)), "MULTI")
	cmd = resp.AppendCommand(cmd, "SET", key, "0", "NX", "PX", millis(window))
	cmd = resp.AppendCommand(cmd, "INCR", key)
	cmd = resp.AppendCommand(cmd, "EXEC")
	rep, err := r.do(ctx, cmd, 4)
	if err != nil {
		return 0, err
	}

	// EXEC answers with the SET reply and the count.
	exec := rep[3]
	if exec.Kind != '*' || len(exec.Array) != 2 {
		return 0, errReply
	}

	n := exec.Array[1]
	if err := n.Err(); err != nil {
		return 0, quiet(err)
	}

	if n.Kind != ':' {
		return 0, errReply
	}

	return n.Int, nil
}

// Close closes the connections.
func (r *store) Close() error { return r.pool.Close() }

// do runs cmd, reads n replies, and turns the first error reply into an
// error.
func (r *store) do(ctx context.Context, cmd []byte, n int) ([]resp.Reply, error) {
	rep, err := r.pool.Do(ctx, cmd, n)
	if err == nil {
		err = resp.Check(rep)
	}

	if err != nil {
		return nil, quiet(err)
	}

	return rep, nil
}

// quietError is an error whose message names its kind only, while errors.Is
// and errors.As still see the cause.
type quietError struct {
	msg string
	err error
}

func (e *quietError) Error() string { return e.msg }
func (e *quietError) Unwrap() error { return e.err }

// quiet returns err as a cache error whose message names its kind only:
// a network or TLS error can quote the server's host.
func quiet(err error) error {
	kind := "connection failed"
	re, isReply := errors.AsType[resp.Error](err)
	ne, isNet := errors.AsType[net.Error](err)
	_, isDNS := errors.AsType[*net.DNSError](err)
	errno, isErrno := errors.AsType[syscall.Errno](err)
	switch {
	case isReply:
		kind = re.Error()
	case errors.Is(err, context.Canceled):
		kind = context.Canceled.Error()
	case errors.Is(err, context.DeadlineExceeded):
		kind = context.DeadlineExceeded.Error()
	case errors.Is(err, resp.ErrProtocol):
		kind = resp.ErrProtocol.Error()
	case errors.Is(err, resp.ErrClosed):
		kind = resp.ErrClosed.Error()
	case errors.Is(err, io.ErrUnexpectedEOF):
		kind = io.ErrUnexpectedEOF.Error()
	case isDNS:
		kind = "host not found"
	case isNet && ne.Timeout():
		kind = "timeout"
	case isErrno:
		kind = errno.Error()
	case isTLSError(err):
		kind = "TLS handshake failed"
	}

	return &quietError{msg: "cache: redis: " + kind, err: err}
}

// isTLSError reports whether err comes from the TLS handshake or the
// certificate check.
func isTLSError(err error) bool {
	_, rec := errors.AsType[tls.RecordHeaderError](err)
	_, alert := errors.AsType[tls.AlertError](err)
	_, cert := errors.AsType[*tls.CertificateVerificationError](err)

	return rec || alert || cert
}

// cmdBuf returns an empty buffer that holds a command with n bytes of
// arguments plus its framing.
func cmdBuf(n int) []byte { return make([]byte, 0, n+96) }

// millis returns d in whole milliseconds, at least one, as decimal text.
func millis(d time.Duration) string { return strconv.FormatInt(max(d.Milliseconds(), 1), 10) }
