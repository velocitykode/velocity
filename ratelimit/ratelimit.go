// Package ratelimit limits how often each key, such as a client IP, may make
// a request. It needs no third-party module and works with any net/http
// server:
//
//	store, err := memory.New(100_000)
//	lim, err := ratelimit.New(ratelimit.Config{
//		Name:  "api",
//		Limit: ratelimit.Limit{Rate: 10, Per: time.Second, Burst: 20},
//	}, store)
//	http.ListenAndServe(":4000", lim.HTTPMiddleware(ratelimit.ClientIP)(mux))
//
// OpenStore opens the Store StoreConfig.Driver names instead, from the
// drivers the program imports, such as ratelimit/memory.
//
// Each Limiter keeps its keys under its Name, so limiters that share a Store,
// such as one for an API and a stricter one for its login, never count each
// other's requests.
//
// A Limit is a token bucket: a key may make Burst requests at once, and then
// Rate requests per Per. It is computed as GCRA (ITU-T I.371, Annex A.1),
// which keeps one time per key, the theoretical arrival time (TAT) of the
// next request; Limit.Step runs one step of it for a Store.
package ratelimit

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"math"
	"strings"
	"time"

	"go.vel.build/velocity/config"
	"go.vel.build/velocity/internal/registry"
)

// Limit is how often a key may make a request: Rate requests per Per on
// average, and up to Burst at once.
type Limit struct {
	// Rate is how many requests a key may make in each Per.
	Rate int
	// Per is the period of Rate.
	Per time.Duration
	// Burst is how many requests a key may make at once.
	Burst int
}

// gcra returns the emission interval and the burst tolerance of l in
// nanoseconds. It fails with the setting error for each field of l that
// admits nothing, never refills or overflows.
func (l Limit) gcra() (interval, tolerance int64, err error) {
	// Refuse a limit that admits nothing or never refills.
	var errs []error
	if l.Rate < 1 {
		errs = append(errs, config.Invalid("ratelimit", "Rate", l.Rate, "must be at least 1"))
	}

	if l.Per <= 0 {
		errs = append(errs, config.Invalid("ratelimit", "Per", l.Per, "must be above zero"))
	}

	if l.Burst < 1 {
		errs = append(errs, config.Invalid("ratelimit", "Burst", l.Burst, "must be at least 1"))
	}

	if err := errors.Join(errs...); err != nil {
		return 0, 0, err
	}

	// Round the interval up, so the limit never admits more than Rate per Per.
	per, rate := int64(l.Per), int64(l.Rate)
	interval = per / rate
	if per%rate != 0 {
		interval++
	}

	// The tolerance lets Burst requests through at once; the bucket,
	// interval plus tolerance, must fit in a time.Duration.
	if int64(l.Burst) > math.MaxInt64/interval {
		return 0, 0, config.Invalid("ratelimit", "Burst", l.Burst, "times Per/Rate overflows a time.Duration")
	}

	return interval, int64(l.Burst-1) * interval, nil
}

// step runs the GCRA virtual scheduling algorithm for one request at now on a
// key whose theoretical arrival time is tat. It returns the new TAT and the
// wait, which is 0 when the request conforms. As in ITU-T Rec. I.371,
// Annex A.1: a request before TAT - tolerance does not conform and leaves
// TAT unchanged; one at or after it conforms and sets TAT to
// max(TAT, now) + interval. So a refused request may come back at
// TAT - tolerance, and the wait is TAT - tolerance - now, held at
// math.MaxInt64. When TAT + interval would pass math.MaxInt64, no request
// can conform again, so the wait is math.MaxInt64 and time past the int64
// range never admits.
func step(tat, now, interval, tolerance int64) (int64, int64) {
	// Refuse every request once TAT cannot move on.
	tat = max(tat, now)
	if tat > math.MaxInt64-interval {
		return tat, math.MaxInt64
	}

	// Refuse a request before TAT - tolerance. TAT - now is exact as a
	// uint64, since TAT >= now.
	if over := uint64(tat) - uint64(now); over > uint64(tolerance) {
		return tat, int64(min(over-uint64(tolerance), math.MaxInt64))
	}

	return tat + interval, 0
}

// Step runs one GCRA step for a request at now on a key whose TAT is tat,
// in nanoseconds; a new key's TAT is now. It returns the TAT to keep, which
// a Store writes back only when wait is 0, and the wait, held at
// math.MaxInt64. It fails when l is not valid.
func (l Limit) Step(tat, now int64) (newTAT, wait int64, err error) {
	interval, tolerance, err := l.gcra()
	if err != nil {
		return 0, 0, err
	}

	newTAT, wait = step(tat, now, interval, tolerance)

	return newTAT, wait, nil
}

// Store keeps the TAT of each key. Take must be one atomic step per key:
// read the TAT (a new key's is now), run Limit.Step, and write the new TAT
// back when the wait is 0. Time counts as nanoseconds since 1970, so servers
// share one clock. A store that drops a key before its TAT gives it a fresh
// burst, and must say when it does.
type Store interface {
	// Take counts one request of key at now under l. It returns 0 when the
	// request may go ahead, or else how long until one may: the wait of
	// l.Step. It fails when l is not valid or the store cannot answer.
	Take(ctx context.Context, key string, now time.Time, l Limit) (time.Duration, error)
}

// Config is a limiter's settings: its name and its limit. There is no
// DefaultConfig: a limit has no safe default, so each limiter sets its own,
// and its Name.
type Config struct {
	// Name starts each of the limiter's keys in the Store, as Name:key, so
	// two limiters on one Store keep apart. It must be set and hold no colon.
	Name string
	// Limit is how often each key may make a request.
	Limit
}

// StoreConfig is the settings of the Store OpenStore opens.
type StoreConfig struct {
	// Driver names the driver OpenStore opens, such as memory.
	Driver string
	// Size is the most keys the memory driver holds.
	Size int
}

// DefaultStoreConfig returns a Size of 100,000 keys. It names no driver:
// the app sets Driver.
func DefaultStoreConfig() StoreConfig { return StoreConfig{Size: 100_000} }

// Driver opens a Store for OpenStore, such as the memory driver.
type Driver interface {
	// Name returns the name StoreConfig.Driver picks it by, such as memory.
	Name() string
	// Open returns the store for cfg. ctx bounds any work it does to open.
	Open(ctx context.Context, cfg StoreConfig) (Store, error)
}

// ErrNoDriver means no driver is registered under StoreConfig.Driver.
var ErrNoDriver = errors.New("ratelimit: no driver")

// drivers is the drivers Register keeps.
var drivers = registry.New[Driver]("ratelimit", "memory")

// Register makes d available to OpenStore under its name; a driver package
// calls it in init. It panics when another driver has the name.
func Register(d Driver) { drivers.Add(d.Name(), d) }

// OpenStore returns the Store cfg.Driver names, opened by the driver
// registered under that name. It fails with ErrNoDriver when there is none.
func OpenStore(ctx context.Context, cfg StoreConfig) (Store, error) {
	// Find the driver StoreConfig.Driver names.
	d, err := drivers.Find(cfg.Driver, ErrNoDriver)
	if err != nil {
		return nil, err
	}

	// Open its store.
	s, err := d.Open(ctx, cfg)
	if err != nil {
		return nil, drivers.OpenError(cfg.Driver, err)
	}

	if s == nil {
		return nil, errors.New("ratelimit: Store is nil")
	}

	return s, nil
}

// Limiter holds one Limit for every key in a Store, under its Name.
type Limiter struct {
	// limit is the limit for each key.
	limit Limit
	// prefix is the Name and a colon, which start each key in the store.
	prefix string
	// store keeps the state of each key.
	store Store
}

// New returns a Limiter that applies cfg's limit to each key in s, under
// cfg's Name. It fails when cfg is not valid or s is nil.
func New(cfg Config, s Store) (*Limiter, error) {
	// Check the name and the limit once, so Allow fails only when the store
	// does.
	var errs []error
	switch {
	case cfg.Name == "":
		errs = append(errs, config.Invalid("ratelimit", "Name", cfg.Name, "must be set"))
	case strings.Contains(cfg.Name, ":"):
		errs = append(errs, config.Invalid("ratelimit", "Name", cfg.Name, "must not hold a colon"))
	}

	if _, _, err := cfg.Limit.gcra(); err != nil {
		errs = append(errs, err)
	}

	if err := errors.Join(errs...); err != nil {
		return nil, err
	}

	// Refuse a limiter with nowhere to keep state.
	if s == nil {
		return nil, errors.New("ratelimit: Store is nil")
	}

	return &Limiter{limit: cfg.Limit, prefix: cfg.Name + ":", store: s}, nil
}

// maxKey is the longest key a store gets as it is; a longer one goes as
// sha256: and its hash.
const maxKey = 256

// Allow counts one request of key now. It reports whether the request may go
// ahead and, if not, how long until one may, and emits Limited. It fails
// when the store fails.
func (l *Limiter) Allow(ctx context.Context, key string) (bool, time.Duration, error) {
	// Keep a long key's size off the store.
	stored := key
	if len(key) > maxKey {
		stored = "sha256:" + hash(key)
	}

	wait, err := l.store.Take(ctx, l.prefix+stored, time.Now(), l.limit)
	ok := err == nil && wait <= 0

	// Tell the Limited listeners about a refusal, with the key hashed: it
	// may be an email or other personal data.
	if !ok && err == nil && limited.On() {
		limited.Emit(ctx, Limited{Limiter: strings.TrimSuffix(l.prefix, ":"), Key: hash(key), Wait: wait})
	}

	return ok, wait, err
}

// hash returns the hex SHA-256 of key.
func hash(key string) string {
	sum := sha256.Sum256([]byte(key))

	return hex.EncodeToString(sum[:])
}
