package config_test

import (
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"

	"go.vel.build/velocity/config"
)

// lists is a struct with a list of each supported kind.
type lists struct {
	// Hosts is a required list (L_HOSTS).
	Hosts []string `env:"L_HOSTS"`
	// Tags is an optional list that defaults to none (L_TAGS, default none).
	Tags []string `env:"L_TAGS" default:""`
	// Zones is an optional list with items by default (L_ZONES, default a,b).
	Zones []string `env:"L_ZONES" default:"a,b"`
	// Keys is an optional list of secrets (L_KEYS, default none).
	Keys []config.Secret `env:"L_KEYS" default:""`
}

// A []string takes a comma-separated value; items are taken as written.
func ExampleParse_list() {
	cfg, err := config.Parse[lists]([]string{"L_HOSTS=a.example,b.example", "L_KEYS=k1,k2"})
	fmt.Println(err)
	fmt.Printf("%q %q %q %v\n", cfg.Hosts, cfg.Tags, cfg.Zones, cfg.Keys)
	// Output:
	// <nil>
	// ["a.example" "b.example"] [] ["a" "b"] [[secret] [secret]]
}

// TestParseList checks the item rule, and that an empty value counts as no
// value: a required list gets ErrRequired, an optional one its default.
func TestParseList(t *testing.T) {
	for _, tt := range []struct {
		name    string
		environ []string
		want    string
	}{
		{"one item", []string{"L_HOSTS=a"}, `["a"] [] ["a" "b"] <nil>`},
		{"items as written", []string{"L_HOSTS=a b,ü,x=y", "L_TAGS=t"}, `["a b" "ü" "x=y"] ["t"] ["a" "b"] <nil>`},
		{"empty value keeps the default", []string{"L_HOSTS=h", "L_ZONES="}, `["h"] [] ["a" "b"] <nil>`},
		{"value over the default", []string{"L_HOSTS=h", "L_ZONES=c"}, `["h"] [] ["c"] <nil>`},
		{"required missing", nil, `[] [] [] config: L_HOSTS: required key not set`},
		{"required empty", []string{"L_HOSTS="}, `[] [] [] config: L_HOSTS: required key not set`},
		{"empty middle item", []string{"L_HOSTS=a,,b"}, `[] [] [] config: L_HOSTS="a,,b": invalid value: item 2 is empty`},
		{"leading comma", []string{"L_HOSTS=,a"}, `[] [] [] config: L_HOSTS=",a": invalid value: item 1 is empty`},
		{"trailing comma", []string{"L_HOSTS=a,"}, `[] [] [] config: L_HOSTS="a,": invalid value: item 2 is empty`},
		{"only a comma", []string{"L_HOSTS=,"}, `[] [] [] config: L_HOSTS=",": invalid value: item 1 is empty`},
		{"space before", []string{"L_HOSTS= a,b"}, `[] [] [] config: L_HOSTS=" a,b": invalid value: item 1 has space around it`},
		{"space after", []string{"L_HOSTS=a,b "}, `[] [] [] config: L_HOSTS="a,b ": invalid value: item 2 has space around it`},
		{"space after a comma", []string{"L_HOSTS=a, b"}, `[] [] [] config: L_HOSTS="a, b": invalid value: item 2 has space around it`},
		{"tab", []string{"L_HOSTS=a\t"}, `[] [] [] config: L_HOSTS="a\t": invalid value: item 1 has space around it`},
		{"unicode space", []string{"L_HOSTS=a\u00a0"}, `[] [] [] config: L_HOSTS="a\u00a0": invalid value: item 1 has space around it`},
		{"only space", []string{"L_HOSTS= "}, `[] [] [] config: L_HOSTS=" ": invalid value: item 1 has space around it`},
		{"every problem", []string{"L_TAGS=a,,b", "L_ZONES= z"}, "[] [] [] config: L_HOSTS: required key not set\n" +
			`config: L_TAGS="a,,b": invalid value: item 2 is empty` + "\n" +
			`config: L_ZONES=" z": invalid value: item 1 has space around it`},
	} {
		cfg, err := config.Parse[lists](tt.environ)
		if got := fmt.Sprintf("%q %q %q %v", cfg.Hosts, cfg.Tags, cfg.Zones, err); got != tt.want {
			t.Errorf("%s:\n got %s\nwant %s", tt.name, got, tt.want)
		}

		if err != nil && !errors.Is(err, config.ErrRequired) && !errors.Is(err, config.ErrValue) {
			t.Errorf("%s: error %v is neither ErrRequired nor ErrValue", tt.name, err)
		}
	}
}

// TestParseListNil checks that an empty list is nil, not an empty slice.
func TestParseListNil(t *testing.T) {
	cfg, err := config.Parse[lists]([]string{"L_HOSTS=h", "L_TAGS="})
	if err != nil || cfg.Tags != nil || cfg.Keys != nil {
		t.Errorf("Tags = %#v, Keys = %d items, err = %v; want nil, nil, nil", cfg.Tags, len(cfg.Keys), err)
	}
}

// TestParseListDeclaration checks which slices Parse refuses, and a default
// that breaks the item rule.
func TestParseListDeclaration(t *testing.T) {
	for _, tt := range []struct {
		name string
		load func() error
		want string
	}{
		{"ints", func() error {
			_, err := config.Parse[struct {
				A []int `env:"A" default:""`
			}](nil)
			return err
		}, "config: field A: bad declaration: type []int is not supported"},
		{"durations", func() error {
			_, err := config.Parse[struct {
				A []time.Duration `env:"A" default:""`
			}](nil)
			return err
		}, "config: field A: bad declaration: type []time.Duration is not supported"},
		{"bytes", func() error {
			_, err := config.Parse[struct {
				A []byte `env:"A" default:""`
			}](nil)
			return err
		}, "config: field A: bad declaration: type []uint8 is not supported"},
		{"nested", func() error {
			_, err := config.Parse[struct {
				A [][]string `env:"A" default:""`
			}](nil)
			return err
		}, "config: field A: bad declaration: type [][]string is not supported"},
		{"array", func() error {
			_, err := config.Parse[struct {
				A [2]string `env:"A" default:""`
			}](nil)
			return err
		}, "config: field A: bad declaration: type [2]string is not supported"},
		{"empty item in default", func() error {
			_, err := config.Parse[struct {
				A []string `env:"A" default:"a,"`
			}](nil)
			return err
		}, `config: field A: bad declaration: default "a," does not parse`},
		{"space in default", func() error {
			_, err := config.Parse[struct {
				A []string `env:"A" default:"a, b"`
			}]([]string{"A=c"})
			return err
		}, `config: field A: bad declaration: default "a, b" does not parse`},
	} {
		if got := fmt.Sprint(tt.load()); got != tt.want {
			t.Errorf("%s:\n got %s\nwant %s", tt.name, got, tt.want)
		}
	}
}

// key is a value that looks like an app key: the base64 of 32 bytes.
const key = "q3Jt8mZ0vY9nW2xL5cB7dF1gH4jK6pR0sT8uV2wX3yA="

// keyring holds secrets in a list, inside a struct.
type keyring struct {
	// Keys are app keys (KR_KEYS, required).
	Keys []config.Secret `env:"KR_KEYS"`
}

// TestSecretListHidden checks that a []Secret never shows a key: with each
// fmt verb, through encoding/json and log/slog, inside a struct, and in the
// error for a bad value.
func TestSecretListHidden(t *testing.T) {
	cfg, err := config.Parse[keyring]([]string{"KR_KEYS=" + key + "," + key})
	if err != nil || len(cfg.Keys) != 2 || cfg.Keys[1].Reveal() != key {
		t.Fatalf("Parse = %d keys, %v", len(cfg.Keys), err)
	}

	// Each fmt verb, on the slice and on the struct.
	var out []string
	for _, verb := range []string{"%v", "%+v", "%#v", "%s", "%q", "%x", "%X", "%d"} {
		out = append(out, fmt.Sprintf(verb, cfg.Keys), fmt.Sprintf(verb, cfg))
	}

	// encoding/json and log/slog.
	j, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}

	var logged strings.Builder
	slog.New(slog.NewJSONHandler(&logged, nil)).Info("cfg", "keys", cfg.Keys, "cfg", cfg)
	var text strings.Builder
	slog.New(slog.NewTextHandler(&text, nil)).Info("cfg", "keys", cfg.Keys, "cfg", cfg)
	out = append(out, string(j), logged.String(), text.String())

	// The error for a bad value, both its text and its fields.
	_, err = config.Parse[keyring]([]string{"KR_KEYS=" + key + ", " + key})
	e, ok := errors.AsType[*config.Error](err)
	if !ok || !errors.Is(err, config.ErrValue) {
		t.Fatalf("error = %v, want a *config.Error of ErrValue", err)
	}

	out = append(out, err.Error(), fmt.Sprintf("%+v", e), e.Value)

	// No output holds any piece of the key, and each shows the mask.
	for _, o := range out {
		if strings.Contains(o, key[:8]) || strings.Contains(o, key[len(key)-8:]) {
			t.Errorf("output shows the key: %s", o)
		}
	}

	if want := `config: KR_KEYS="[secret]": invalid value: item 2 has space around it`; err.Error() != want {
		t.Errorf("error = %q, want %q", err, want)
	}

	if !strings.Contains(string(j), `["[secret]","[secret]"]`) {
		t.Errorf("json = %s", j)
	}
}

// TestSecretDefaultHidden checks that a bad default on a []Secret never
// shows in the declaration error.
func TestSecretDefaultHidden(t *testing.T) {
	_, err := config.Parse[struct {
		Bad []config.Secret `env:"B" default:"s3cr3t-default, x"`
	}](nil)
	if want := "config: field Bad: bad declaration: default [secret] does not parse"; fmt.Sprint(err) != want {
		t.Errorf("error = %v, want %s", err, want)
	}
}

// TestParseListCap checks that a list holds at most 1024 items.
func TestParseListCap(t *testing.T) {
	at := strings.Repeat("a,", 1023) + "a"
	if cfg, err := config.Parse[lists]([]string{"L_HOSTS=" + at}); err != nil || len(cfg.Hosts) != 1024 {
		t.Errorf("1024 items: %d, %v; want 1024, nil", len(cfg.Hosts), err)
	}

	_, err := config.Parse[lists]([]string{"L_HOSTS=" + at + ",a"})
	if !errors.Is(err, config.ErrValue) || !strings.Contains(err.Error(), "has 1025 items, the most is 1024") {
		t.Errorf("1025 items: %v, want ErrValue naming the count", err)
	}
}
