package cache

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"go.vel.build/velocity/config"
	"go.vel.build/velocity/internal/jsonwire"
	"go.vel.build/velocity/internal/testkit"
	"go.vel.build/velocity/problem"
)

// TestDefaultConfig checks the documented defaults.
func TestDefaultConfig(t *testing.T) {
	want := Config{Prefix: "cache", TTL: time.Hour, MaxBytes: 64 << 20}
	if got := DefaultConfig(); got != want {
		t.Errorf("DefaultConfig = %+v, want %+v", got, want)
	}
}

// with returns the default config on the memory driver, changed by edit.
func with(edit func(*Config)) Config {
	cfg := DefaultConfig()
	cfg.Driver = "memory"
	edit(&cfg)

	return cfg
}

// testDriver is a Driver named name whose Open returns store and err.
type testDriver struct {
	name  string
	store Store
	err   error
	// opened counts the calls of Open.
	opened int
	// ctx is the context Open got.
	ctx context.Context
}

func (d *testDriver) Name() string { return d.name }

func (d *testDriver) Open(ctx context.Context, _ Config) (Store, error) {
	d.opened++
	d.ctx = ctx

	return d.store, d.err
}

// TestNew checks that New opens the driver Config.Driver names and passes
// the cache settings on.
func TestNew(t *testing.T) {
	want := &testDriver{name: "test-new", store: newFake()}
	Register(want)
	c, err := New(t.Context(), with(func(c *Config) { c.Driver = "test-new" }))
	if err != nil {
		t.Fatal(err)
	}

	// The driver opens with New's context.
	if want.ctx != t.Context() {
		t.Errorf("Open got ctx %v, want New's", want.ctx)
	}

	if c.store != want.store || c.prefix != "cache:" || c.ttl != time.Hour || want.opened != 1 {
		t.Errorf("New opened %v with prefix %q, ttl %s; opened %d", c.store, c.prefix, c.ttl, want.opened)
	}

	if err := c.Close(); err != nil {
		t.Errorf("Close: %v", err)
	}
}

// TestNewRefuses checks each config New and NewStore refuse, and that New
// opens no driver for a bad config.
func TestNewRefuses(t *testing.T) {
	d := &testDriver{name: "test-refuses", store: newFake()}
	Register(d)
	for _, tc := range []struct {
		cfg  Config
		want string
	}{
		{with(func(c *Config) { c.Driver = "" }), `cache: driver "" must be set`},
		{with(func(c *Config) { c.TTL = 0 }), "cache: TTL=0s must be above zero"},
		{with(func(c *Config) { c.TTL, c.Prefix = 0, "a:b" }), "cache: Prefix=\"a:b\" is not a name: holds a colon\ncache: TTL=0s must be above zero"},
		{with(func(c *Config) { c.TTL = -1 }), "cache: TTL=-1ns must be above zero"},
		{with(func(c *Config) { c.Prefix = "" }), `cache: Prefix="" is not a name: empty or over 250 bytes`},
		{with(func(c *Config) { c.Prefix = "a:b" }), `cache: Prefix="a:b" is not a name: holds a colon`},
		{with(func(c *Config) { c.Prefix = "a\nb" }), `cache: Prefix="a\nb" is not a name: holds a control byte`},
	} {
		if tc.cfg.Driver != "" {
			tc.cfg.Driver = d.name
		}

		_, err := New(t.Context(), tc.cfg)
		if _, ok := errors.AsType[*config.SettingError](err); !ok || err.Error() != tc.want {
			t.Errorf("New(%v) = %v, want the SettingError %s", tc.cfg, err, tc.want)
		}
	}

	if d.opened != 0 {
		t.Errorf("New opened the driver %d times for a bad config", d.opened)
	}

	if _, err := NewStore(with(func(c *Config) { c.TTL = 0 }), newFake()); err == nil || err.Error() != "cache: TTL=0s must be above zero" {
		t.Errorf("NewStore with TTL 0 = %v", err)
	}

	if _, err := NewStore(DefaultConfig(), nil); err == nil || err.Error() != "cache: Store is nil" {
		t.Errorf("NewStore with a nil Store = %v", err)
	}
}

// TestNewDriver checks New without the named driver, and with a driver
// that fails or opens no store.
func TestNewDriver(t *testing.T) {
	named := func(name string) Config { return with(func(c *Config) { c.Driver = name }) }
	if _, err := New(t.Context(), named("test-missing")); !errors.Is(err, ErrNoDriver) || err.Error() != "cache: no driver test-missing: "+testkit.NoDriver("cache") {
		t.Errorf("New without the driver = %v, want ErrNoDriver", err)
	}

	// A driver's setting error stands as it is.
	setting := config.Invalid("cache", "URL", config.NewSecret("x"), "is bad")
	Register(&testDriver{name: "test-setting", err: setting})
	if _, err := New(t.Context(), named("test-setting")); err != setting {
		t.Errorf("New with a driver's setting error = %v, want it as it is", err)
	}

	// Any other error names the driver.
	boom := errors.New("boom")
	Register(&testDriver{name: "test-boom", err: boom})
	if _, err := New(t.Context(), named("test-boom")); !errors.Is(err, boom) || err.Error() != "cache: driver test-boom: boom" {
		t.Errorf("New with a failing driver = %v", err)
	}

	Register(&testDriver{name: "test-nostore"})
	if _, err := New(t.Context(), named("test-nostore")); err == nil || err.Error() != "cache: Store is nil" {
		t.Errorf("New with a driver that opens no store = %v", err)
	}
}

// TestConfigPrintsNoURL checks that no way of printing or logging a Config
// shows the URL.
func TestConfigPrintsNoURL(t *testing.T) {
	cfg := Config{Driver: "redis", URL: config.NewSecret("rediss://app:hunter2@cache.example:6379"), Prefix: "shop", TTL: time.Minute, MaxBytes: 1}
	var out []string
	for _, verb := range []string{"%v", "%+v", "%#v", "%s", "%q", "%x", "%d"} {
		out = append(out, fmt.Sprintf(verb, cfg), fmt.Sprintf(verb, &cfg))
	}

	j, err := jsonwire.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}

	var logs bytes.Buffer
	slog.New(slog.NewTextHandler(&logs, nil)).Info("boot", "cache", cfg)
	slog.New(slog.NewJSONHandler(&logs, nil)).Info("boot", "cache", cfg)
	out = append(out, string(j), logs.String())
	for _, s := range out {
		if strings.Contains(s, "hunter2") || strings.Contains(s, "cache.example") {
			t.Errorf("printed the URL: %s", s)
		}
	}

	if want := "{Driver:redis URL:[secret] Prefix:shop TTL:1m0s MaxBytes:1}"; out[2] != want {
		t.Errorf("%%+v = %s, want %s", out[2], want)
	}
}

// TestCloseStore checks that Close closes a store New opened that is an
// io.Closer, and leaves a store given to NewStore and one with no Close
// alone.
func TestCloseStore(t *testing.T) {
	cl := &closer{fakeStore: newFake(), err: errors.New("closed")}
	Register(&testDriver{name: "test-closer", store: cl})
	cfg := with(func(c *Config) { c.Driver = "test-closer" })
	c, err := New(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}

	if err := c.Close(); err != cl.err || cl.closes != 1 {
		t.Errorf("Close = %v after %d closes, want the store's error after 1", err, cl.closes)
	}

	// The app closes a store it gave NewStore.
	given := &closer{fakeStore: newFake(), err: errors.New("closed")}
	g, _ := NewStore(DefaultConfig(), given)
	if err := g.Close(); err != nil || given.closes != 0 {
		t.Errorf("Close of a NewStore store = %v after %d closes, want nil after 0", err, given.closes)
	}

	Register(&testDriver{name: "test-plain", store: newFake()})
	m, err := New(t.Context(), with(func(c *Config) { c.Driver = "test-plain" }))
	if err != nil {
		t.Fatal(err)
	}

	if err := m.Close(); err != nil {
		t.Errorf("Close of a store with no Close = %v", err)
	}
}

// closer is a fake store with a Close method that counts its calls.
type closer struct {
	*fakeStore
	err    error
	closes int
}

func (c *closer) Close() error {
	c.closes++

	return c.err
}

// flaky is a store whose calls fail, or whose first Get misses, on demand.
type flaky struct {
	*fakeStore
	// getErr, setErr and incrErr fail Get, Set and Incr.
	getErr, setErr, incrErr error
	// missFirst makes the first Get miss.
	missFirst bool
}

func (f *flaky) Get(ctx context.Context, key string) ([]byte, bool, error) {
	if f.getErr != nil {
		return nil, false, f.getErr
	}

	if f.missFirst {
		f.missFirst = false

		return nil, false, nil
	}

	return f.fakeStore.Get(ctx, key)
}

func (f *flaky) Set(ctx context.Context, key string, v []byte, ttl time.Duration) error {
	if f.setErr != nil {
		return f.setErr
	}

	return f.fakeStore.Set(ctx, key, v, ttl)
}

func (f *flaky) Incr(ctx context.Context, key string, window time.Duration) (int64, error) {
	if f.incrErr != nil {
		return 0, f.incrErr
	}

	return f.fakeStore.Incr(ctx, key, window)
}

// space returns space s of a cache over store.
func space(t *testing.T, store Store) *Space {
	t.Helper()
	c, err := NewStore(DefaultConfig(), store)
	if err != nil {
		t.Fatal(err)
	}

	return c.Space("s")
}

// TestRemember checks Remember's single-caller paths.
func TestRemember(t *testing.T) {
	ctx := t.Context()
	boom := errors.New("boom")
	calls := 0
	fn := func(v int64, err error) func(context.Context) (int64, error) {
		return func(context.Context) (int64, error) {
			calls++

			return v, err
		}
	}

	// A miss computes and stores; a hit does not compute.
	s := space(t, newFake())
	for range 2 {
		if v, err := Remember(ctx, s, "n", 0, Int64, fn(7, nil)); v != 7 || err != nil {
			t.Fatalf("Remember = %d, %v", v, err)
		}
	}

	if calls != 1 {
		t.Errorf("calls = %d, want 1", calls)
	}

	// A stored value that does not decode is a miss.
	if err := s.Set(ctx, "n", []byte("not a number"), 0); err != nil {
		t.Fatal(err)
	}

	if v, err := Remember(ctx, s, "n", 0, Int64, fn(8, nil)); v != 8 || err != nil || calls != 2 {
		t.Errorf("Remember over a bad value = %d, %v, calls %d", v, err, calls)
	}

	// fn's error is returned and nothing is stored.
	if _, err := Remember(ctx, s, "e", 0, Int64, fn(0, boom)); err != boom {
		t.Errorf("Remember with a failing fn = %v", err)
	}

	if _, ok, _ := s.Get(ctx, "e"); ok {
		t.Error("a failed fn stored a value")
	}

	// An encoding error, a value over MaxValue and a negative ttl.
	bad := Codec[int64]{Encode: func(int64) ([]byte, error) { return nil, boom }, Decode: Int64.Decode}
	if _, err := Remember(ctx, s, "x", 0, bad, fn(1, nil)); err != boom {
		t.Errorf("Remember with a failing Encode = %v", err)
	}

	huge := Codec[int64]{Encode: func(int64) ([]byte, error) { return make([]byte, MaxValue+1), nil }, Decode: Int64.Decode}
	if _, err := Remember(ctx, s, "x", 0, huge, fn(1, nil)); !errors.Is(err, ErrTooLarge) {
		t.Errorf("Remember of a huge value = %v", err)
	}

	if _, err := Remember(ctx, s, "x", -1, Int64, fn(1, nil)); !errors.Is(err, ErrTTL) {
		t.Errorf("Remember with a negative ttl = %v", err)
	}
}

// TestRememberStore checks Remember when the store fails, and when the value
// appears between the first look and the second.
func TestRememberStore(t *testing.T) {
	ctx := t.Context()
	boom := errors.New("boom")
	never := func(context.Context) (string, error) { return "", errors.New("fn ran") }
	if _, err := Remember(ctx, space(t, &flaky{fakeStore: newFake(), getErr: boom}), "k", 0, String, never); err != boom {
		t.Errorf("Remember with a failing Get = %v", err)
	}

	f := &flaky{fakeStore: newFake(), setErr: boom}
	if _, err := Remember(ctx, space(t, f), "k", 0, String, func(context.Context) (string, error) { return "v", nil }); err != boom {
		t.Errorf("Remember with a failing Set = %v", err)
	}

	// The second look finds the value, so fn does not run.
	f = &flaky{fakeStore: newFake(), missFirst: true}
	s := space(t, f)
	if err := s.Set(ctx, "k", []byte("stored"), 0); err != nil {
		t.Fatal(err)
	}

	if v, err := Remember(ctx, s, "k", 0, String, never); v != "stored" || err != nil {
		t.Errorf("Remember = %q, %v, want stored", v, err)
	}
}

// TestStampede checks that many goroutines on many missing keys run fn once
// per key, and each gets its own key's value.
func TestStampede(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := space(t, newFake())
		const keys, callers = 20, 50
		runs := make([]atomic.Int64, keys)
		var bad atomic.Int64
		var wg sync.WaitGroup
		start := make(chan struct{})
		for k := range keys {
			key := strconv.Itoa(k)
			for range callers {
				wg.Go(func() {
					<-start
					v, err := Remember(t.Context(), s, key, time.Minute, String, func(context.Context) (string, error) {
						runs[k].Add(1)
						time.Sleep(10 * time.Millisecond)

						return "v" + key, nil
					})

					if err != nil || v != "v"+key {
						bad.Add(1)
					}
				})
			}
		}

		close(start)
		wg.Wait()
		for k := range runs {
			if n := runs[k].Load(); n != 1 {
				t.Errorf("key %d: fn ran %d times, want 1", k, n)
			}
		}

		if bad.Load() != 0 {
			t.Errorf("%d callers got a wrong value or an error", bad.Load())
		}
	})
}

// TestInt64Quiet checks that Int64's error does not quote the bytes.
func TestInt64Quiet(t *testing.T) {
	if _, err := Int64.Decode([]byte("secret-token")); err == nil || strings.Contains(err.Error(), "secret") {
		t.Errorf("Decode error = %v, want one without the bytes", err)
	}

	if n, err := Int64.Decode([]byte("-42")); n != -42 || err != nil {
		t.Errorf("Decode = %d, %v", n, err)
	}
}

// TestRememberOwnBytes checks that callers sharing one run of fn each get
// their own bytes, even through a codec that keeps its input.
func TestRememberOwnBytes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		raw := Codec[[]byte]{
			Encode: func(v []byte) ([]byte, error) { return v, nil },
			Decode: func(b []byte) ([]byte, error) { return b, nil },
		}

		s := space(t, newFake())
		const n = 20
		got := make([][]byte, n)
		var wg sync.WaitGroup
		start := make(chan struct{})
		for i := range got {
			wg.Go(func() {
				<-start
				got[i], _ = Remember(t.Context(), s, "k", 0, raw, func(context.Context) ([]byte, error) {
					time.Sleep(20 * time.Millisecond)

					return []byte("value"), nil
				})

				got[i][0] = byte('A' + i)
			})
		}

		close(start)
		wg.Wait()
		for i := range got {
			if string(got[i][1:]) != "alue" || got[i][0] != byte('A'+i) {
				t.Errorf("caller %d got %q: bytes are shared", i, got[i])
			}
		}
	})
}

// TestCountRefusesOnError checks that every Count error comes with a count
// that refuses, so a caller that drops the error still says no.
func TestCountRefusesOnError(t *testing.T) {
	ctx := t.Context()

	// s counts; full refuses every count, as a full store does.
	s, full := space(t, newFake()), space(t, &flaky{fakeStore: newFake(), incrErr: ErrCountsFull})
	if n, err := s.Count(ctx, "k1", time.Hour); n != 1 || err != nil {
		t.Fatalf("first Count = %d, %v", n, err)
	}

	for _, tc := range []struct {
		name string
		call func() (int64, error)
	}{
		{"bad key", func() (int64, error) { return s.Count(ctx, "", time.Hour) }},
		{"bad window", func() (int64, error) { return s.Count(ctx, "k", 0) }},
		{"budget full", func() (int64, error) { return full.Count(ctx, "other", time.Hour) }},
	} {
		n, err := tc.call()
		if err == nil || n != 1<<30 {
			t.Errorf("%s: Count = %d, %v, want 1<<30 and an error", tc.name, n, err)
		}

		// A caller that drops the error still refuses, after n+1, and after
		// int(n) and int(n)+1 as a 32-bit platform computes them.
		if n <= 5 || n+1 <= 5 || int32(n) <= 5 || int32(n)+1 <= 5 {
			t.Errorf("%s: a dropped error allows the try", tc.name)
		}
	}

	if _, err := full.Count(ctx, "other", time.Hour); !errors.Is(err, ErrCountsFull) {
		t.Errorf("Count on a full budget = %v, want ErrCountsFull", err)
	}
}

// TestSpaceChecks checks that every call refuses a bad key or space name,
// Set refuses a value over MaxValue or a negative ttl, and Delete removes.
func TestSpaceChecks(t *testing.T) {
	ctx := t.Context()
	c, err := NewStore(DefaultConfig(), newFake())
	if err != nil {
		t.Fatal(err)
	}

	// Write, delete, and delete again.
	s := c.Space("s")
	if err := s.Set(ctx, "a:b", []byte("v"), 0); err != nil {
		t.Fatal(err)
	}

	for range 2 {
		if err := s.Delete(ctx, "a:b"); err != nil {
			t.Fatalf("Delete: %v", err)
		}
	}

	if _, ok, _ := s.Get(ctx, "a:b"); ok {
		t.Error("Get after Delete found it")
	}

	// A value over MaxValue and a negative ttl.
	if err := s.Set(ctx, "big", make([]byte, MaxValue+1), 0); !errors.Is(err, ErrTooLarge) {
		t.Errorf("Set over MaxValue = %v, want ErrTooLarge", err)
	}

	if err := s.Set(ctx, "neg", []byte("v"), -time.Second); !errors.Is(err, ErrTTL) || err.Error() != "cache: ttl below zero or window not above zero" {
		t.Errorf("Set with a negative ttl = %v, want ErrTTL", err)
	}

	// Each bad key fails every call, in a good space and in a bad one.
	never := func(context.Context) (string, error) { return "", errors.New("fn ran") }
	for _, sp := range []*Space{s, c.Space("a:b"), c.Space(""), c.Space("a\x00")} {
		for _, key := range []string{"", strings.Repeat("k", 251), "a\r\nFLUSHALL", "del\x7f"} {
			if sp != s {
				key = "k"
			}

			_, _, gerr := sp.Get(ctx, key)
			serr := sp.Set(ctx, key, []byte("v"), 0)
			derr := sp.Delete(ctx, key)
			_, cerr := sp.Count(ctx, key, time.Minute)
			_, rerr := Remember(ctx, sp, key, 0, String, never)
			for _, err := range []error{gerr, serr, derr, cerr, rerr} {
				if !errors.Is(err, ErrKey) {
					t.Errorf("key %q: error %v, want ErrKey", key, err)
				}
			}
		}
	}
}

// TestProblemClasses checks the class and text of each error a client can
// cause, so web answers 422, 413 or 503, not 500.
func TestProblemClasses(t *testing.T) {
	c, err := NewStore(DefaultConfig(), newFake())
	if err != nil {
		t.Fatal(err)
	}

	s := c.Space("s")
	_, _, keyErr := s.Get(t.Context(), "")
	tooLarge := s.Set(t.Context(), "k", make([]byte, MaxValue+1), 0)
	for _, tc := range []struct {
		err   error
		want  error
		class *problem.Class
		text  string
	}{
		{keyErr, ErrKey, problem.Invalid, "cache: bad key: empty or over 250 bytes"},
		{tooLarge, ErrTooLarge, problem.TooLarge, "cache: value too large"},
		{ErrCountsFull, ErrCountsFull, problem.Unavailable, "cache: the count budget is full"},
	} {
		if !errors.Is(tc.err, tc.want) || !errors.Is(tc.err, tc.class) || tc.err.Error() != tc.text {
			t.Errorf("error %v: want %v of class %v, text %q", tc.err, tc.want, tc.class, tc.text)
		}
	}
}
