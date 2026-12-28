// Package secrettest gives the tests of the packages that write values, such
// as log and trace, a config.Secret in every place a value can be. Only tests
// import it.
package secrettest

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync/atomic"

	"go.vel.build/velocity/config"
)

// Plain is the text of every Secret in Values. Nothing written may hold it.
const Plain = "PLAINTEXT"

// forms are the ways Plain can show: as it is, in hex, and as bytes.
var forms = []string{Plain, "504c41494e54455854", "504C41494E54455854", "80 76 65 73 78 84 69 88 84", "0x50, 0x4c", "UExBSU5URVhU"}

// Shows reports whether out holds Plain in any form.
func Shows(out string) bool {
	for _, f := range forms {
		if strings.Contains(out, f) {
			return true
		}
	}

	return false
}

// The types that hold a Secret.
type (
	hidden         struct{ key config.Secret }
	open           struct{ Key config.Secret }
	nested         struct{ in *hidden }
	box[T any]     struct{ v T }
	alias          config.Secret
	embeds         struct{ open }
	valuer         struct{ v any }
	grouper        struct{ v any }
	failure        struct{ key config.Secret }
	embeddedSecret struct {
		config.Secret
		Name string
	}
)

// LogValue returns v.
func (v valuer) LogValue() slog.Value { return slog.AnyValue(v.v) }

// LogValue returns v in a group.
func (g grouper) LogValue() slog.Value { return slog.GroupValue(slog.Any("v", g.v)) }

// Error prints the whole error, its field included.
func (f failure) Error() string { return fmt.Sprintf("failed: %+v", struct{ k config.Secret }{f.key}) }

// ctxKey is a key of a context.
type ctxKey struct{}

// Values returns values that hold a Secret of Plain, by what they are.
func Values() map[string]any {
	s := config.NewSecret(Plain)
	h := hidden{s}
	var stored atomic.Value
	stored.Store(h)
	var pointed atomic.Pointer[hidden]
	pointed.Store(&h)

	return map[string]any{
		"secret":              s,
		"pointer":             &s,
		"pointer to pointer":  new(&s),
		"exported field":      open{s},
		"unexported field":    h,
		"pointer to struct":   &h,
		"pointer in struct":   nested{&h},
		"embedded struct":     embeds{open{s}},
		"embedded secret":     embeddedSecret{s, "a"},
		"generic":             box[config.Secret]{s},
		"generic any":         box[any]{h},
		"alias":               alias(s),
		"alias field":         struct{ A alias }{alias(s)},
		"slice":               []config.Secret{s},
		"array":               [1]config.Secret{s},
		"slice of structs":    []hidden{h},
		"slice of pointers":   []*hidden{&h},
		"any slice":           []any{s, h, &h},
		"map":                 map[string]config.Secret{"a": s},
		"any map":             map[string]any{"a": s, "b": h},
		"map key":             map[config.Secret]int{s: 1},
		"any map key":         map[any]int{s: 1},
		"struct map key":      map[hidden]int{h: 1},
		"map key in slice":    []any{map[config.Secret]int{s: 1}},
		"atomic value":        &stored,
		"atomic pointer":      &pointed,
		"context":             context.WithValue(context.Background(), ctxKey{}, h),
		"slog value":          slog.AnyValue(s),
		"slog values":         []slog.Value{slog.AnyValue(h)},
		"slog group":          slog.GroupValue(slog.Any("a", s), slog.Any("b", h)),
		"slog attrs":          []any{slog.Any("a", h), []slog.Attr{slog.Any("a", s)}},
		"LogValuer":           valuer{s},
		"LogValuer of struct": valuer{h},
		"LogValuer group":     grouper{h},
		"LogValuer slice":     []any{valuer{s}, grouper{h}},
		"LogValuer struct":    struct{ V valuer }{valuer{h}},
		"error":               fmt.Errorf("start: %v", s),
		"error of struct":     fmt.Errorf("start: %+v %#v", h, h),
		"error type":          failure{s},
		"wrapped error":       fmt.Errorf("start: %w", failure{s}),
		"joined errors":       errors.Join(failure{s}, errors.New("other")),
		"text":                fmt.Sprintf("%v %+v %#v %s %q %x %d", h, h, h, h, h, h, h),
	}
}
