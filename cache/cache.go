// Package cache keeps values for a while, and counts things in a window.
//
// New opens the cache Config.Driver names, from the drivers the program
// imports; there is no default driver. Space gives each feature its own
// keys:
//
//	import _ "go.vel.build/velocity/cache/memory"
//
//	cfg := cache.DefaultConfig()
//	cfg.Driver = "memory"
//	c, err := cache.New(ctx, cfg)
//	reports := c.Space("reports")
//	err = reports.Set(ctx, "daily", data, 10*time.Minute)
//	data, ok, err := reports.Get(ctx, "daily")
//
// Two drivers come with the package: cache/memory keeps values in the
// process, bounded by MaxBytes, and cache/redis speaks the Redis protocol to
// a server every instance shares. Each package doc says how its counts hold
// up under a flood. Another driver plugs in through Register, or a Store
// through NewStore.
//
// Keys and values never appear in an error, and the package writes no logs.
package cache

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"strconv"
	"time"

	"go.vel.build/velocity/config"
	"go.vel.build/velocity/internal/probe"
	"go.vel.build/velocity/internal/registry"
	"go.vel.build/velocity/problem"
)

// Config is the cache's settings. New refuses a zero field it needs.
type Config struct {
	// Driver names the driver New opens, such as memory or redis.
	Driver string
	// URL is the shared server, such as rediss://user:password@host:6379/0,
	// for the redis driver. It can hold a password, so it prints as [secret].
	URL config.Secret
	// Prefix starts every key. Two apps on one server each set their own.
	Prefix string
	// TTL is how long a value lives when the caller passes 0.
	TTL time.Duration
	// MaxBytes bounds the memory driver: keys, values, counts and a fixed
	// cost per entry. Counts get an eighth of it, values the rest. The
	// memory driver needs at least 4256, room for one entry and one count
	// of a one-byte prefix, space and key; longer keys need more.
	MaxBytes int64
}

// DefaultConfig returns prefix cache, a 1h TTL and 64 MiB. It names no
// driver: the app sets Driver.
func DefaultConfig() Config {
	return Config{Prefix: "cache", TTL: time.Hour, MaxBytes: 64 << 20}
}

// Store is a driver: where the bytes live. Every key it sees already has
// the prefix and the space name.
type Store interface {
	// Get returns the value for key and whether it was there.
	Get(ctx context.Context, key string) ([]byte, bool, error)
	// Set writes value for key until ttl passes.
	Set(ctx context.Context, key string, value []byte, ttl time.Duration) error
	// Delete removes key. Deleting a missing key is not an error.
	Delete(ctx context.Context, key string) error
	// Incr adds one to key and returns the new count. The first Incr
	// starts the window; the key ends when the window does.
	Incr(ctx context.Context, key string, window time.Duration) (int64, error)
}

// Cache is the app's cache, one Store and its settings, made by New or
// NewStore. It is safe for many goroutines. On a nil Cache, an app without a
// CacheDriver, every call on a Space fails with ErrNoDriver.
type Cache struct {
	// store holds the bytes.
	store Store
	// prefix starts every key.
	prefix string
	// ttl is the default time to live.
	ttl time.Duration
	// flight shares one run of a Remember fn per key.
	flight flightGroup
	// closer is the store New opened, when it is an io.Closer, for Close.
	closer io.Closer
}

// Space is one feature's part of the cache. Its keys never meet another
// space's keys.
type Space struct {
	// c is the cache it belongs to.
	c *Cache
	// name is the space name.
	name string
	// prefix is the cache prefix, the space name and a colon after each.
	prefix string
	// err is why the name is refused, if it is.
	err error
}

// Codec turns a T into bytes and back, without reflection.
type Codec[T any] struct {
	// Encode returns the bytes for v.
	Encode func(v T) ([]byte, error)
	// Decode returns the T in b. Each call gets its own b.
	Decode func(b []byte) (T, error)
}

// String stores a string as its bytes.
var String = Codec[string]{
	Encode: func(v string) ([]byte, error) { return []byte(v), nil },
	Decode: func(b []byte) (string, error) { return string(b), nil },
}

// Int64 stores a whole number as decimal text.
var Int64 = Codec[int64]{
	Encode: func(v int64) ([]byte, error) { return strconv.AppendInt(nil, v, 10), nil },
	Decode: func(b []byte) (int64, error) {
		n, err := strconv.ParseInt(string(b), 10, 64)
		if err != nil {
			return 0, errInt64
		}

		return n, nil
	},
}

// errInt64 is Int64's error for bytes that are not a decimal int64. It does
// not quote them.
var errInt64 = errors.New("cache: not a decimal int64")

// MaxValue is the largest value Set accepts.
const MaxValue = 1 << 20

// maxKey is the longest key, and the longest space name or prefix.
const maxKey = 250

// ErrTooLarge is the TooLarge error for a value over MaxValue, or a memory
// entry whose full key and value plus 224 bytes pass seven eighths of MaxBytes.
var ErrTooLarge = problem.New(problem.TooLarge, "cache: value too large")

// ErrKey is the Invalid error for a key that is empty, over 250 bytes or holds
// a control byte, and for such a space name or prefix or one with a colon.
var ErrKey = problem.New(problem.Invalid, "cache: bad key")

// ErrCountsFull is the memory driver's Unavailable error for a new count when
// the count budget, or the space's share, is full; it never evicts a count.
// A full redis server answers with its own error.
var ErrCountsFull = problem.New(problem.Unavailable, "cache: the count budget is full")

// ErrTTL is the error for a negative ttl or a window not above zero.
var ErrTTL = errors.New("cache: ttl below zero or window not above zero")

// Driver opens a store for New, such as the memory driver.
type Driver interface {
	// Name returns the name Config.Driver picks it by, such as memory.
	Name() string
	// Open returns the store for cfg. ctx bounds any work it does to open.
	Open(ctx context.Context, cfg Config) (Store, error)
}

// ErrNoDriver means no driver is registered under Config.Driver, or the app
// has no cache.
var ErrNoDriver = errors.New("cache: no driver")

// errNoCache is the ErrNoDriver of a nil Cache, an app without a CacheDriver.
var errNoCache = fmt.Errorf("%w: add CacheDriver to the config, set CACHE_DRIVER and import the driver's package", ErrNoDriver)

// drivers is the drivers Register keeps.
var drivers = registry.New[Driver]("cache", "memory", "redis")

// Register makes d available to New under its name; a driver package calls
// it in init. It panics when another driver has the name.
func Register(d Driver) { drivers.Add(d.Name(), d) }

// New returns the cache cfg.Driver names, opened by the driver registered
// under that name. It fails with ErrNoDriver when there is none.
func New(ctx context.Context, cfg Config) (*Cache, error) {
	// Check the settings first, so a bad prefix does not leave a pool.
	if err := check(cfg); err != nil {
		return nil, err
	}

	// Find the driver Config.Driver names, and open its store.
	d, err := drivers.Find(cfg.Driver, ErrNoDriver)
	if err != nil {
		return nil, err
	}

	s, err := d.Open(ctx, cfg)
	if err != nil {
		return nil, drivers.OpenError(cfg.Driver, err)
	}

	// Keep the store, and close it in Close when it can be closed.
	c, err := NewStore(cfg, s)
	if err != nil {
		return nil, err
	}

	c.closer, _ = s.(io.Closer)

	return c, nil
}

// NewStore returns a cache over a Store the app provides. cfg.Driver,
// cfg.URL and cfg.MaxBytes are not used. The app closes s; Close leaves it
// open.
func NewStore(cfg Config, s Store) (*Cache, error) {
	if err := check(cfg); err != nil {
		return nil, err
	}

	if s == nil {
		return nil, errors.New("cache: Store is nil")
	}

	return &Cache{store: s, prefix: cfg.Prefix + ":", ttl: cfg.TTL}, nil
}

// check refuses a prefix that is not a name and a TTL not above zero.
func check(cfg Config) error {
	var errs []error
	if reason, colon := checkName(cfg.Prefix); reason != "" || colon {
		reason = cmp.Or(reason, colonReason)
		e := config.Invalid("cache", "Prefix", cfg.Prefix, "is not a name: "+reason)
		e.Err = fmt.Errorf("%w: %s", ErrKey, reason)
		errs = append(errs, e)
	}

	if cfg.TTL <= 0 {
		errs = append(errs, config.Invalid("cache", "TTL", cfg.TTL, "must be above zero"))
	}

	return errors.Join(errs...)
}

// Close closes the store New opened when it is an io.Closer, such as the
// redis driver's connections. A Store given to NewStore stays open.
func (c *Cache) Close() error {
	if c == nil || c.closer == nil {
		return nil
	}

	return c.closer.Close()
}

// Space returns the space name, whose keys are Prefix:name:key. A name that is
// empty, over 250 bytes, or holds a colon or control byte makes every call on
// the space fail with ErrKey.
func (c *Cache) Space(name string) *Space {
	if c == nil {
		return &Space{name: name, err: errNoCache}
	}

	var err error
	if reason, colon := checkName(name); reason != "" || colon {
		err = fmt.Errorf("%w: %s: space name", ErrKey, cmp.Or(reason, colonReason))
	}

	return &Space{c: c, name: name, prefix: c.prefix + name + ":", err: err}
}

// Get returns the value for key and whether it was there.
func (s *Space) Get(ctx context.Context, key string) ([]byte, bool, error) {
	start := since()
	op := probe.Start(ctx, probe.Cache, "get", s.name, nil)
	v, ok, err := s.get(ctx, key)
	found := 0
	if ok {
		found = 1
	}

	op.End(found, err)
	s.got(ctx, start, ok, err)

	return v, ok, err
}

// get checks key, then reads its value.
func (s *Space) get(ctx context.Context, key string) ([]byte, bool, error) {
	k, err := s.key(key)
	if err != nil {
		return nil, false, err
	}

	return s.c.store.Get(ctx, k)
}

// Set writes value for key until ttl passes; ttl 0 means Config.TTL.
func (s *Space) Set(ctx context.Context, key string, value []byte, ttl time.Duration) error {
	// Let the Write listeners stop it.
	if err := s.checkWrite(ctx, "set", key); err != nil {
		return err
	}

	// Write it inside its span.
	start := since()
	op := probe.Start(ctx, probe.Cache, "set", s.name, nil)
	k, err := s.key(key)
	if err == nil {
		err = s.set(ctx, k, value, ttl)
	}

	op.End(0, err)
	s.wroteKey(ctx, "set", start, err)

	return err
}

// set checks value and ttl, then writes value for the full key k.
func (s *Space) set(ctx context.Context, k string, value []byte, ttl time.Duration) error {
	if len(value) > MaxValue {
		return ErrTooLarge
	}

	if ttl < 0 {
		return ErrTTL
	}

	return s.c.store.Set(ctx, k, value, cmp.Or(ttl, s.c.ttl))
}

// Delete removes key.
func (s *Space) Delete(ctx context.Context, key string) error {
	// Let the Write listeners stop it.
	if err := s.checkWrite(ctx, "delete", key); err != nil {
		return err
	}

	// Delete it inside its span.
	start := since()
	op := probe.Start(ctx, probe.Cache, "delete", s.name, nil)
	k, err := s.key(key)
	if err == nil {
		err = s.c.store.Delete(ctx, k)
	}

	op.End(0, err)
	s.wroteKey(ctx, "delete", start, err)

	return err
}

// refused is the count Count returns with an error: above any limit, and
// clear of overflow after int(n)+1 on a 32-bit platform.
const refused = 1 << 30

// Count adds one to key's count in a window from its first Count and returns
// the new count. On an error it returns 1<<30, so treat an error as refused.
func (s *Space) Count(ctx context.Context, key string, window time.Duration) (int64, error) {
	op := probe.Start(ctx, probe.Cache, "count", s.name, nil)
	n, err := s.count(ctx, key, window)
	op.End(0, err)
	if err != nil {
		return refused, err
	}

	return n, nil
}

// count checks key and window, then counts.
func (s *Space) count(ctx context.Context, key string, window time.Duration) (int64, error) {
	k, err := s.key(key)
	if err != nil {
		return 0, err
	}

	if window <= 0 {
		return 0, ErrTTL
	}

	return s.c.store.Incr(ctx, k, window)
}

// key checks key and returns it with the space's prefix.
func (s *Space) key(key string) (string, error) {
	if s.err != nil {
		return "", s.err
	}

	if reason, _ := checkName(key); reason != "" {
		return "", fmt.Errorf("%w: %s", ErrKey, reason)
	}

	return s.prefix + key, nil
}

// colonReason is why a prefix or a space name with a colon is refused; a key
// may hold one.
const colonReason = "holds a colon"

// checkName returns why name is not a name, "" when it is one, and whether
// it holds a colon. A name is 1 to maxKey bytes with no control byte.
func checkName(name string) (reason string, colon bool) {
	if name == "" || len(name) > maxKey {
		return "empty or over 250 bytes", false
	}

	for i := range len(name) {
		switch b := name[i]; {
		case b < 0x20 || b == 0x7f:
			return "holds a control byte", false
		case b == ':':
			colon = true
		}
	}

	return "", colon
}

// Remember returns key's value, or runs fn once and stores its result for ttl,
// 0 meaning Config.TTL. Callers of one key in this process share one run, and
// a stored value that does not decode is a miss.
func Remember[T any](ctx context.Context, s *Space, key string, ttl time.Duration, c Codec[T], fn func(ctx context.Context) (T, error)) (T, error) {
	op := probe.Start(ctx, probe.Cache, "remember", s.name, nil)
	v, err := remember(op.Inside(ctx), s, key, ttl, c, fn)
	op.End(0, err)

	return v, err
}

// remember is Remember inside its span, so the spans fn opens are its
// children.
func remember[T any](ctx context.Context, s *Space, key string, ttl time.Duration, c Codec[T], fn func(ctx context.Context) (T, error)) (T, error) {
	var zero T
	k, err := s.key(key)
	if err != nil {
		return zero, err
	}

	if ttl < 0 {
		return zero, ErrTTL
	}

	// Return the stored value if there is one.
	start := since()
	v0, _, ok, err := lookup(ctx, s, k, c)
	s.got(ctx, start, ok, err)
	if ok || err != nil {
		return v0, err
	}

	// On a miss, one caller per key looks again, runs fn and stores the
	// result; the others decode the bytes it found or stored.
	var v T
	led := false
	b, err := s.c.flight.do(ctx, k, func(ctx context.Context) ([]byte, error) {
		led = true
		got, b, ok, err := lookup(ctx, s, k, c)
		if ok || err != nil {
			v = got

			return bytes.Clone(b), err
		}

		// Compute, encode and store.
		if got, err = fn(ctx); err != nil {
			return nil, err
		}

		if b, err = c.Encode(got); err != nil {
			return nil, err
		}

		if err := s.checkWrite(ctx, "set", key); err != nil {
			return nil, err
		}

		start := since()
		err = s.set(ctx, k, b, ttl)
		s.wroteKey(ctx, "set", start, err)
		if err != nil {
			return nil, err
		}

		// Share a copy: Encode may have kept v's own bytes.
		v = got

		return bytes.Clone(b), nil
	})

	switch {
	case err != nil:
		return zero, err
	case led:
		return v, nil
	}

	// Decode a copy, so no two callers share bytes.
	return c.Decode(bytes.Clone(b))
}

// lookup returns the value for the full key k, decoded and as bytes, and
// whether there was one that decodes.
func lookup[T any](ctx context.Context, s *Space, k string, c Codec[T]) (T, []byte, bool, error) {
	var zero T
	b, ok, err := s.c.store.Get(ctx, k)
	if err != nil || !ok {
		return zero, nil, false, err
	}

	v, err := c.Decode(b)
	if err != nil {
		return zero, nil, false, nil
	}

	return v, b, true, nil
}
