package config_test

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"go.vel.build/velocity/config"
)

// TestInvalid checks how each kind of value prints in a SettingError.
func TestInvalid(t *testing.T) {
	for _, tt := range []struct {
		err  *config.SettingError
		want string
	}{
		{config.Invalid("cache", "MaxBytes", int64(-1), "must be above zero"), "cache: MaxBytes=-1 must be above zero"},
		{config.Invalid("cache", "TTL", -time.Second, "must be above zero"), "cache: TTL=-1s must be above zero"},
		{config.Invalid("log", "Level", "loud", "is not info"), `log: Level="loud" is not info`},
		{config.Invalid("crypt", "Key", config.NewSecret("hunter2"), "is not base64"), "crypt: Key=[secret] is not base64"},
		{config.Invalid("crypt", "Key", config.NewSecret(""), "must be set"), `crypt: Key="" must be set`},
		{config.Invalid("storage", "Driver", "s4", "is unknown (local, memory, s3)"), `storage: driver "s4" is unknown (local, memory, s3)`},
	} {
		if got := tt.err.Error(); got != tt.want {
			t.Errorf("Error = %s, want %s", got, tt.want)
		}
	}
}

// TestSettingErrorUnwrap checks that a SettingError wraps its Err and is
// found in a wrapped error.
func TestSettingErrorUnwrap(t *testing.T) {
	cause := errors.New("bad key")
	e := config.Invalid("crypt", "Key", config.NewSecret("x"), "is not base64")
	e.Err = cause
	err := fmt.Errorf("boot: %w", e)
	if !errors.Is(err, cause) {
		t.Error("errors.Is does not find Err")
	}

	if got, ok := errors.AsType[*config.SettingError](err); !ok || got.Field != "Key" || got.Package != "crypt" {
		t.Errorf("AsType = %+v, %v", got, ok)
	}
}
