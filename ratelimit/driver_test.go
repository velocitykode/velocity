package ratelimit

import (
	"context"
	"errors"
	"testing"

	"go.vel.build/velocity/config"
	"go.vel.build/velocity/internal/testkit"
)

// testDriver is a driver that returns store and err, and keeps the config
// and context Open got.
type testDriver struct {
	name  string
	store Store
	err   error
	cfg   StoreConfig
	ctx   context.Context
}

func (d *testDriver) Name() string { return d.name }

func (d *testDriver) Open(ctx context.Context, cfg StoreConfig) (Store, error) {
	d.ctx, d.cfg = ctx, cfg

	return d.store, d.err
}

// The test drivers, registered once so the tests run again with -count.
var (
	okDriver      = &testDriver{name: "test-ok", store: newStepStore()}
	settingDriver = &testDriver{name: "test-setting", err: config.Invalid("ratelimit", "Size", 0, "must be at least 1")}
	boomDriver    = &testDriver{name: "test-boom", err: errors.New("boom")}
	nilDriver     = &testDriver{name: "test-nostore"}
)

// init registers the test drivers.
func init() {
	for _, d := range []*testDriver{okDriver, settingDriver, boomDriver, nilDriver} {
		Register(d)
	}
}

// TestDefaultStoreConfig checks the defaults the doc names.
func TestDefaultStoreConfig(t *testing.T) {
	if got := DefaultStoreConfig(); got != (StoreConfig{Size: 100_000}) {
		t.Errorf("DefaultStoreConfig = %+v", got)
	}
}

// TestOpenStore checks that OpenStore opens the driver StoreConfig.Driver
// names with the config and ctx.
func TestOpenStore(t *testing.T) {
	cfg := DefaultStoreConfig()
	cfg.Driver = "test-ok"
	s, err := OpenStore(t.Context(), cfg)
	if err != nil || s != okDriver.store {
		t.Fatalf("OpenStore = %v, %v, want the driver's store", s, err)
	}

	if okDriver.cfg != cfg || okDriver.ctx != t.Context() {
		t.Errorf("Open got %+v and another ctx, want %+v and the caller's", okDriver.cfg, cfg)
	}
}

// TestOpenStoreRefuses checks each way OpenStore fails, and its text.
func TestOpenStoreRefuses(t *testing.T) {
	for _, tt := range []struct {
		driver string
		is     error
		want   string
	}{
		{"", nil, `ratelimit: driver "" must be set`},
		{"test-missing", ErrNoDriver, "ratelimit: no driver test-missing: " + testkit.NoDriver("ratelimit")},
		{"test-setting", settingDriver.err, "ratelimit: Size=0 must be at least 1"},
		{"test-boom", boomDriver.err, "ratelimit: driver test-boom: boom"},
		{"test-nostore", nil, "ratelimit: Store is nil"},
	} {
		s, err := OpenStore(t.Context(), StoreConfig{Driver: tt.driver})
		if s != nil || err == nil || err.Error() != tt.want || tt.is != nil && !errors.Is(err, tt.is) {
			t.Errorf("OpenStore(%q) = %v, %v, want %s", tt.driver, s, err, tt.want)
		}
	}

	// An empty driver is a setting error.
	if _, err := OpenStore(t.Context(), StoreConfig{}); !isSetting(err) {
		t.Errorf("OpenStore with no driver = %v, want a SettingError", err)
	}
}

// isSetting reports whether err is a *config.SettingError.
func isSetting(err error) bool {
	_, ok := errors.AsType[*config.SettingError](err)

	return ok
}
