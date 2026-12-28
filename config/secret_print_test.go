package config_test

import (
	"bytes"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"

	"go.vel.build/velocity/config"
	"go.vel.build/velocity/internal/secrettest"
)

// TestSecretNeverPrints checks that no verb of fmt, JSON or slog shows the
// text of a Secret, wherever the Secret is.
func TestSecretNeverPrints(t *testing.T) {
	for name, v := range secrettest.Values() {
		for _, flag := range []string{"", "+", "#", "-40", "040", " ", ".3"} {
			for _, verb := range "vTtbcdoOqxXUeEfFgGspw!" {
				format := "%" + flag + string(verb)
				if got := fmt.Sprintf(format, v); secrettest.Shows(got) {
					t.Errorf("%s: %s prints %s", name, format, got)
				}
				if got := fmt.Errorf(format, v).Error(); secrettest.Shows(got) {
					t.Errorf("%s: Errorf %s gives %s", name, format, got)
				}
			}
		}

		// JSON may refuse a value, but its error may not show the text either.
		one, err := json.Marshal(v)
		if got := string(one) + fmt.Sprint(err); secrettest.Shows(got) {
			t.Errorf("%s: encoding/json writes %s", name, got)
		}
		two, err := jsonv2.Marshal(v)
		if got := string(two) + fmt.Sprint(err); secrettest.Shows(got) {
			t.Errorf("%s: encoding/json/v2 writes %s", name, got)
		}

		var out bytes.Buffer
		slog.New(slog.NewTextHandler(&out, nil)).Info("m", "v", v)
		slog.New(slog.NewJSONHandler(&out, nil)).Info("m", "v", v)
		if secrettest.Shows(out.String()) {
			t.Errorf("%s: slog writes %s", name, out.String())
		}
	}
}

// TestSecretPrints checks what stands in the place of the text.
func TestSecretPrints(t *testing.T) {
	s := config.NewSecret("a")
	for _, v := range []any{s, &s, config.Secret{}} {
		j, err := json.Marshal(v)
		if got := fmt.Sprintf("%v %+v %#v %s %q %d", v, v, v, v, v, v); got != strings.TrimSpace(strings.Repeat("[secret] ", 6)) || err != nil || string(j) != `"[secret]"` {
			t.Errorf("%T prints %s, JSON %s, %v", v, got, j, err)
		}
	}
}

// TestSecretValue checks Reveal, ==, the zero value and a Secret as a key.
func TestSecretValue(t *testing.T) {
	a, b := config.NewSecret("a"), config.NewSecret(strings.Clone("a"))
	if a.Reveal() != "a" || a != b || a == config.NewSecret("b") {
		t.Errorf("Reveal = %q, equal %v", a.Reveal(), a == b)
	}

	var zero config.Secret
	if zero.Reveal() != "" || zero != config.NewSecret("") || zero == a {
		t.Errorf("the zero Secret is not the empty text")
	}

	if m := map[config.Secret]int{a: 1}; m[b] != 1 || m[zero] != 0 {
		t.Errorf("a Secret does not find its key: %v", m)
	}
}

// TestSecretLoads checks how Parse fills a Secret and a list, and each error.
func TestSecretLoads(t *testing.T) {
	type cfg struct {
		Key  config.Secret   `env:"KEY"`
		Def  config.Secret   `env:"DEF" default:"d"`
		None config.Secret   `env:"NONE" default:""`
		Keys []config.Secret `env:"KEYS" default:""`
	}
	got, err := config.Parse[cfg]([]string{"KEY= k ", "KEYS=a,b"})
	if err != nil || got.Key.Reveal() != " k " || got.Def.Reveal() != "d" || got.None != (config.Secret{}) || len(got.Keys) != 2 || got.Keys[1].Reveal() != "b" {
		t.Errorf("Parse = %q %q, %d keys, %v", got.Key.Reveal(), got.Def.Reveal(), len(got.Keys), err)
	}

	_, err = config.Parse[cfg]([]string{"KEY=", "KEYS=" + secrettest.Plain + ","})
	if want := "config: KEY: required key not set\nconfig: KEYS=\"[secret]\": invalid value: item 2 is empty"; !errors.Is(err, config.ErrRequired) || err.Error() != want {
		t.Errorf("Parse = %v, want %s", err, want)
	}

	// A Secret without a tag is a mistake, not a section of settings.
	type untagged struct{ Key config.Secret }
	if _, err := config.Parse[untagged](nil); err == nil || err.Error() != "config: field Key: bad declaration: no env tag" {
		t.Errorf("Parse = %v, want no env tag", err)
	}
	type defaulted struct {
		Keys []config.Secret `env:"KEYS" default:"PLAINTEXT,"`
	}
	if _, err := config.Parse[defaulted](nil); err == nil || err.Error() != "config: field Keys: bad declaration: default [secret] does not parse" {
		t.Errorf("Parse = %v, want the default masked", err)
	}

	// Any other struct with a tag is not supported.
	type timed struct {
		At time.Time `env:"AT"`
	}
	if _, err := config.Parse[timed](nil); err == nil || !strings.Contains(err.Error(), "type time.Time is not supported") {
		t.Errorf("Parse = %v, want not supported", err)
	}
}
