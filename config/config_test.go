package config_test

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"go.vel.build/velocity/config"
	"go.vel.build/velocity/problem"
)

// mailConfig stands for a subsystem's own Config: its fields name their
// keys and know nothing of the app that holds them.
type mailConfig struct {
	// From is the sender address (MAIL_FROM, required).
	From string `env:"MAIL_FROM"`
	// Password is the SMTP password (MAIL_PASSWORD, required).
	Password config.Secret `env:"MAIL_PASSWORD"`
	// Port is the SMTP port (MAIL_PORT, default 587).
	Port uint16 `env:"MAIL_PORT" default:"587"`
	// TimeoutSeconds bounds one send, in seconds (MAIL_TIMEOUT_SECONDS,
	// default 10).
	TimeoutSeconds float64 `env:"MAIL_TIMEOUT_SECONDS" default:"10"`
}

// appConfig stands for an app's settings: its own keys plus one section per
// subsystem.
type appConfig struct {
	// Debug turns on debug output (APP_DEBUG, default false).
	Debug bool `env:"APP_DEBUG" default:"false"`
	// Mail is the mail subsystem's settings.
	Mail mailConfig
	// Port is the HTTP port (APP_PORT, default 8080).
	Port uint16 `env:"APP_PORT" default:"8080"`
}

// Parse fills the app's struct and each section from the list it is given,
// here a literal list as a test would pass; absent keys take their default.
func ExampleParse() {
	cfg, err := config.Parse[appConfig]([]string{
		"APP_PORT=9000",
		"MAIL_FROM=shop@example.com",
		"MAIL_PASSWORD=hunter2",
		"PATH=/usr/bin",
	})
	fmt.Println(err)
	fmt.Println(cfg.Port, cfg.Debug, cfg.Mail.From, cfg.Mail.Port, cfg.Mail.TimeoutSeconds)
	// Output:
	// <nil>
	// 9000 false shop@example.com 587 10
}

// Parse reports every bad value in one error, one line each, and returns the
// zero value; every line is of class problem.Invalid.
func ExampleParse_values() {
	cfg, err := config.Parse[appConfig]([]string{
		"APP_DEBUG=yes",
		"APP_PORT=70000",
		"MAIL_FROM=",
	})
	fmt.Println(err)
	fmt.Println(errors.Is(err, config.ErrValue), errors.Is(err, config.ErrRequired), errors.Is(err, problem.Invalid))
	fmt.Println(cfg.Port)
	// Output:
	// config: APP_DEBUG="yes": invalid value: not true or false
	// config: MAIL_FROM: required key not set
	// config: MAIL_PASSWORD: required key not set
	// config: APP_PORT="70000": invalid value: out of range
	// true true true
	// 0
}

// badConfig declares two fields Parse cannot fill.
type badConfig struct {
	// Name has an option after its key.
	Name string `env:"APP_NAME,required"`
	// Port has a key that is not upper case.
	Port int `env:"app_port" default:"80"`
}

// Parse checks the declaration before it reads any value, and names each
// field it cannot fill.
func ExampleParse_declaration() {
	_, err := config.Parse[badConfig]([]string{"APP_NAME=shop"})
	fmt.Println(err)
	fmt.Println(errors.Is(err, config.ErrDeclaration))
	// Output:
	// config: field Name: bad declaration: key "APP_NAME,required" is not upper case letters, digits and _
	// config: field Port: bad declaration: key "app_port" is not upper case letters, digits and _
	// true
}

// tlsConfig is a section with a rule that ties two of its fields together.
type tlsConfig struct {
	// Cert is the certificate file (TLS_CERT, default empty).
	Cert string `env:"TLS_CERT" default:""`
	// Key is the private key file (TLS_KEY, default empty).
	Key string `env:"TLS_KEY" default:""`
}

// Validate requires the certificate and key to be set together.
func (c tlsConfig) Validate() error {
	if (c.Cert == "") != (c.Key == "") {
		return errors.New("tls: TLS_CERT and TLS_KEY must be set together")
	}
	return nil
}

// serverConfig holds the TLS section.
type serverConfig struct {
	// TLS is the TLS section.
	TLS tlsConfig
}

// Parse calls a section's Validate method once every value in it parses, and
// names the section in the error.
func ExampleParse_validate() {
	_, err := config.Parse[serverConfig]([]string{"TLS_CERT=cert.pem"})
	fmt.Println(err)
	// Output:
	// config: field TLS: tls: TLS_CERT and TLS_KEY must be set together
}

// sharedConfig has two fields that read one key, and a Secret with a default.
type sharedConfig struct {
	// AppKey signs sessions (APP_KEY, default empty).
	AppKey config.Secret `env:"APP_KEY" default:""`
	// Audit is the audit log's format (FORMAT, default plain).
	Audit string `env:"FORMAT" default:"plain"`
	// Log is the log's format (FORMAT, default json).
	Log string `env:"FORMAT" default:"json"`
}

// Fields that share a key all read its value, and each keeps its own default
// when the key is absent; a Secret with a default is optional.
func ExampleParse_sharedKey() {
	for _, environ := range [][]string{nil, {"FORMAT=xml", "APP_KEY=abc"}} {
		cfg, err := config.Parse[sharedConfig](environ)
		fmt.Printf("%q %q %q %v\n", cfg.Audit, cfg.Log, cfg.AppKey.Reveal(), err)
	}
	// Output:
	// "plain" "json" "" <nil>
	// "xml" "xml" "abc" <nil>
}

// Error gives the key and field of a problem to code that wants them.
func ExampleError() {
	_, err := config.Parse[appConfig]([]string{"MAIL_FROM=a@b.c", "MAIL_PASSWORD=x", "MAIL_TIMEOUT_SECONDS=soon"})
	if e, ok := errors.AsType[*config.Error](err); ok {
		fmt.Println(e.Key, e.Field, e.Value)
	}
	// Output:
	// MAIL_TIMEOUT_SECONDS Mail.TimeoutSeconds soon
}

// Error.Unwrap returns the condition, so errors.Is reaches the sentinel
// and its class.
func ExampleError_Unwrap() {
	_, err := config.Parse[appConfig]([]string{"MAIL_FROM=a@b.c", "MAIL_PASSWORD=x", "APP_PORT=x"})
	e, _ := errors.AsType[*config.Error](err)
	fmt.Println(e.Unwrap())
	fmt.Println(errors.Is(e.Unwrap(), config.ErrValue), errors.Is(e.Unwrap(), problem.Invalid))
	// Output:
	// config: invalid value: not a whole number
	// true true
}

// kinds holds one field of each type Parse parses, all optional.
type kinds struct {
	// Bool is a bool (K_BOOL, default false).
	Bool bool `env:"K_BOOL" default:"false"`
	// Float is a float64 (K_FLOAT, default 0.5).
	Float float64 `env:"K_FLOAT" default:"0.5"`
	// Int8 is a signed integer (K_INT8, default 0).
	Int8 int8 `env:"K_INT8" default:"0"`
	// Name is a string (K_NAME, default x).
	Name string `env:"K_NAME" default:"x"`
	// Uint is an unsigned integer (K_UINT, default 0).
	Uint uint `env:"K_UINT" default:"0"`
}

// TestParseValues checks how each type parses a value, and how the list's
// entries are read.
func TestParseValues(t *testing.T) {
	for _, tt := range []struct {
		name    string
		environ []string
		want    string
	}{
		{"defaults", nil, "{false 0.5 0 x 0} <nil>"},
		{"each type", []string{"K_BOOL=true", "K_FLOAT=-1.5e3", "K_INT8=-128", "K_NAME=y", "K_UINT=7"}, "{true -1500 -128 y 7} <nil>"},
		{"empty values keep the defaults", []string{"K_BOOL=", "K_FLOAT=", "K_INT8=", "K_NAME=", "K_UINT="}, "{false 0.5 0 x 0} <nil>"},
		{"empty value, then a value", []string{"K_UINT=", "K_UINT=2"}, "{false 0.5 0 x 0} <nil>"},
		{"first entry wins", []string{"K_UINT=1", "K_UINT=2"}, "{false 0.5 0 x 1} <nil>"},
		{"entry without =", []string{"K_UINT"}, "{false 0.5 0 x 0} <nil>"},
		{"bool other spelling", []string{"K_BOOL=TRUE"}, `{false 0 0  0} config: K_BOOL="TRUE": invalid value: not true or false`},
		{"float point only", []string{"K_FLOAT=.5"}, "{false 0.5 0 x 0} <nil>"},
		{"float not decimal", []string{"K_FLOAT=NaN"}, `{false 0 0  0} config: K_FLOAT="NaN": invalid value: not a decimal number`},
		{"float hex", []string{"K_FLOAT=0x1p-2"}, `{false 0 0  0} config: K_FLOAT="0x1p-2": invalid value: not a decimal number`},
		{"float range", []string{"K_FLOAT=1e999"}, `{false 0 0  0} config: K_FLOAT="1e999": invalid value: out of range`},
		{"int range", []string{"K_INT8=128"}, `{false 0 0  0} config: K_INT8="128": invalid value: out of range`},
		{"int text", []string{"K_INT8=1.5"}, `{false 0 0  0} config: K_INT8="1.5": invalid value: not a whole number`},
		{"uint sign", []string{"K_UINT=-1"}, `{false 0 0  0} config: K_UINT="-1": invalid value: not a whole number`},
	} {
		cfg, err := config.Parse[kinds](tt.environ)
		if got := fmt.Sprint(cfg, " ", err); got != tt.want {
			t.Errorf("%s:\n got %s\nwant %s", tt.name, got, tt.want)
		}
	}
}

// TestParseDeclaration checks each declaration problem no Example shows.
func TestParseDeclaration(t *testing.T) {
	// section is a struct to embed.
	type section struct {
		// A is unused.
		A string `env:"A" default:""`
	}
	for _, tt := range []struct {
		name string
		load func() error
		want string
	}{
		{"not a struct", func() error { _, err := config.Parse[int](nil); return err }, "config: bad declaration: int is not a struct"},
		{"unexported", func() error { _, err := config.Parse[struct{ a int }](nil); return err }, "config: field a: bad declaration: unexported field"},
		{"embedded", func() error { _, err := config.Parse[struct{ section }](nil); return err }, "config: field section: bad declaration: embedded field"},
		{"no tag", func() error {
			_, err := config.Parse[struct{ A int }](nil)
			return err
		}, "config: field A: bad declaration: no env tag"},
		{"type", func() error {
			_, err := config.Parse[struct {
				A map[string]string `env:"A" default:""`
			}](nil)
			return err
		}, "config: field A: bad declaration: type map[string]string is not supported"},
		{"float32", func() error {
			_, err := config.Parse[struct {
				A float32 `env:"A" default:"1"`
			}](nil)
			return err
		}, "config: field A: bad declaration: type float32 is not supported"},
		{"struct with tag", func() error {
			_, err := config.Parse[struct {
				A struct{} `env:"A"`
			}](nil)
			return err
		}, "config: field A: bad declaration: type struct {} is not supported"},
		{"default does not parse", func() error {
			_, err := config.Parse[struct {
				A int `env:"A" default:"x"`
			}](nil)
			return err
		}, `config: field A: bad declaration: default "x" does not parse`},
		{"default does not parse with a value", func() error {
			_, err := config.Parse[struct {
				A int `env:"A" default:"x"`
			}]([]string{"A=1"})
			return err
		}, `config: field A: bad declaration: default "x" does not parse`},
		{"declaration stops before values", func() error {
			_, err := config.Parse[struct {
				A int `env:"A" default:"1"`
				B int
			}]([]string{"A=x"})
			return err
		}, "config: field B: bad declaration: no env tag"},
	} {
		if got := fmt.Sprint(tt.load()); got != tt.want {
			t.Errorf("%s:\n got %s\nwant %s", tt.name, got, tt.want)
		}
	}
}

// checked is a section whose Validate method rejects A=bad.
type checked struct {
	// A is checked by Validate (CK_A, default ok).
	A string `env:"CK_A" default:"ok"`
}

// Validate rejects A=bad.
func (c checked) Validate() error {
	if c.A == "bad" {
		return errors.New("A is bad")
	}

	return nil
}

// checkedApp holds a checked section, and its own Validate method always
// fails, to show when it runs.
type checkedApp struct {
	// C is the checked section.
	C checked
	// N is a number (CK_N, default 1).
	N int `env:"CK_N" default:"1"`
}

// Validate always fails.
func (checkedApp) Validate() error { return errors.New("app rule") }

// unfilled is a section declared badly, whose Validate method would panic.
type unfilled struct {
	// P has a type Parse cannot fill, so it stays nil.
	P *int `env:"UF_P"`
}

// Validate reads P.
func (u unfilled) Validate() error { return fmt.Errorf("P is %d", *u.P) }

// TestParseValidate checks when Validate runs: once everything inside its
// struct is valid, whatever is wrong elsewhere.
func TestParseValidate(t *testing.T) {
	for _, tt := range []struct {
		name string
		load func() error
		want string
	}{
		{"all valid", func() error { _, err := config.Parse[checkedApp](nil); return err }, "config: app rule"},
		{"section fails", func() error {
			_, err := config.Parse[checkedApp]([]string{"CK_A=bad"})
			return err
		}, "config: field C: A is bad"},
		{"bad value beside a valid section", func() error {
			_, err := config.Parse[checkedApp]([]string{"CK_N=x"})
			return err
		}, `config: CK_N="x": invalid value: not a whole number`},
		{"bad value beside a failing section", func() error {
			_, err := config.Parse[checkedApp]([]string{"CK_A=bad", "CK_N=x"})
			return err
		}, "config: field C: A is bad\nconfig: CK_N=\"x\": invalid value: not a whole number"},
		{"badly declared section", func() error {
			_, err := config.Parse[struct{ U unfilled }](nil)
			return err
		}, "config: field U.P: bad declaration: type *int is not supported"},
	} {
		if got := fmt.Sprint(tt.load()); got != tt.want {
			t.Errorf("%s:\n got %q\nwant %q", tt.name, got, tt.want)
		}
	}
}

// twoRules is a section whose Validate method joins two errors.
type twoRules struct {
	// A is unused (TR_A, default empty).
	A string `env:"TR_A" default:""`
}

// Validate returns two joined errors, one per line.
func (twoRules) Validate() error {
	return errors.Join(errors.New("first rule"), errors.New("second rule"))
}

// twoParses is a section whose Validate method joins the errors of two Parse
// calls, each starting with config: .
type twoParses struct {
	// A is unused (TL_A, default empty).
	A string `env:"TL_A" default:""`
}

// Validate returns two joined Parse errors, one per line.
func (twoParses) Validate() error {
	_, first := config.Parse[struct{ S twoRules }](nil)
	_, second := config.Parse[int](nil)
	return errors.Join(first, second)
}

// TestErrorLines checks that every line of a joined Validate error names its
// section once, with a single config: prefix.
func TestErrorLines(t *testing.T) {
	for _, tt := range []struct {
		load func() error
		name string
		want string
	}{
		{
			load: func() error { _, err := config.Parse[struct{ S twoRules }](nil); return err },
			name: "joined Validate error",
			want: "config: field S: first rule\nconfig: field S: second rule",
		},
		{
			load: func() error { _, err := config.Parse[struct{ T twoParses }](nil); return err },
			name: "joined Parse errors",
			want: "config: field T: field S: first rule\nconfig: field T: field S: second rule\nconfig: field T: bad declaration: int is not a struct",
		},
	} {
		if got := fmt.Sprint(tt.load()); got != tt.want {
			t.Errorf("%s:\n got %q\nwant %q", tt.name, got, tt.want)
		}
	}
}

// durations holds a time.Duration with a default.
type durations struct {
	// Wait is a duration (D_WAIT, default 5s).
	Wait time.Duration `env:"D_WAIT" default:"5s"`
}

func TestParseDuration(t *testing.T) {
	for _, tt := range []struct {
		name    string
		environ []string
		want    time.Duration
		err     string
	}{
		{"default", nil, 5 * time.Second, ""},
		{"minutes and seconds", []string{"D_WAIT=1m30s"}, 90 * time.Second, ""},
		{"zero", []string{"D_WAIT=0"}, 0, ""},
		{"no unit", []string{"D_WAIT=5"}, 0, `config: D_WAIT="5": invalid value: not a duration such as 5s or 1m30s`},
		{"text", []string{"D_WAIT=soon"}, 0, `config: D_WAIT="soon": invalid value: not a duration such as 5s or 1m30s`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, err := config.Parse[durations](tt.environ)
			if tt.err != "" {
				if err == nil || err.Error() != tt.err {
					t.Fatalf("err = %v, want %s", err, tt.err)
				}

				return
			}

			if err != nil || got.Wait != tt.want {
				t.Errorf("Parse = %v, %v, want %v", got.Wait, err, tt.want)
			}
		})
	}
}
