package registry

import (
	"errors"
	"slices"
	"testing"

	"go.vel.build/velocity/config"
)

// TestRegistry checks Add, Get, Names and All.
func TestRegistry(t *testing.T) {
	r := New[int]("test-registry")
	r.Add("b", 2)
	r.Add("a", 1)

	// Get finds a driver by name, and only one it has.
	if d, ok := r.Get("a"); !ok || d != 1 {
		t.Errorf("Get(a) = %d, %v", d, ok)
	}

	if _, ok := r.Get("c"); ok {
		t.Error("Get(c) found a driver")
	}

	// Names and All list the names sorted.
	if got := r.Names(); !slices.Equal(got, []string{"a", "b"}) {
		t.Errorf("Names = %q", got)
	}

	i := slices.IndexFunc(All(), func(s Service) bool { return s.Name == "test-registry" })
	if i < 0 || !slices.Equal(All()[i].Drivers, []string{"a", "b"}) {
		t.Errorf("All = %+v", All())
	}
}

// TestAddPanics checks that Add panics on a clash or an empty name.
func TestAddPanics(t *testing.T) {
	r := New[int]("test-panics")
	r.Add("a", 1)
	for _, tt := range []struct{ name, want string }{
		{"a", "test-panics: Register called twice for driver a"},
		{"", "test-panics: Register of a driver with no name"},
	} {
		func() {
			defer func() {
				if got := recover(); got != tt.want {
					t.Errorf("Add(%q) panicked with %v, want %s", tt.name, got, tt.want)
				}
			}()
			r.Add(tt.name, 2)
		}()
	}
}

// TestFind checks that Find refuses an empty name and one no driver has.
func TestFind(t *testing.T) {
	errNone := errors.New("test: no driver")
	r := New[int]("test-find", "b")
	if _, err := r.Find("c", errNone); !errors.Is(err, errNone) || err.Error() != "test: no driver c: import a driver package for it; none is imported" {
		t.Errorf("Find(c) with no driver = %v", err)
	}

	r.Add("a", 1)
	if d, err := r.Find("a", errNone); d != 1 || err != nil {
		t.Errorf("Find(a) = %d, %v", d, err)
	}

	_, err := r.Find("", errNone)
	if _, ok := errors.AsType[*config.SettingError](err); !ok || err.Error() != `test-find: driver "" must be set` {
		t.Errorf("Find() = %v", err)
	}

	_, err = r.Find("b", errNone)
	if !errors.Is(err, errNone) || err.Error() != `test: no driver b: import _ "go.vel.build/velocity/test-find/b"` {
		t.Errorf("Find(b) = %v", err)
	}

	_, err = r.Find("c", errNone)
	if !errors.Is(err, errNone) || err.Error() != "test: no driver c: import a driver package for it; imported: a" {
		t.Errorf("Find(c) = %v", err)
	}
}

// TestOpenError checks that OpenError keeps a setting error and nil, and
// names the driver in any other.
func TestOpenError(t *testing.T) {
	r := New[int]("test-open")
	setting := config.Invalid("test", "Dir", "", "must be set")
	boom := errors.New("boom")
	for _, tt := range []struct {
		err  error
		want string
	}{{nil, ""}, {setting, setting.Error()}, {boom, "test-open: driver a: boom"}} {
		got := r.OpenError("a", tt.err)
		if (got == nil) != (tt.err == nil) || got != nil && (got.Error() != tt.want || !errors.Is(got, tt.err)) {
			t.Errorf("OpenError(%v) = %v, want %s", tt.err, got, tt.want)
		}
	}
}
