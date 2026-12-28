package log_test

import (
	"bytes"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.vel.build/velocity/config"
	"go.vel.build/velocity/internal/secrettest"
	"go.vel.build/velocity/log"
	"go.vel.build/velocity/oauth"
)

// TestSecret checks that no line shows the text of a config.Secret, wherever
// it is in a value and however the value is logged.
func TestSecret(t *testing.T) {
	values := secrettest.Values()
	values["oauth source"] = oauth.Static("https://a.test", config.NewSecret(secrettest.Plain))

	ctx := t.Context()
	for how, write := range map[string]func(l *log.Logger, v any){
		"pair":    func(l *log.Logger, v any) { l.Info(ctx, "m", "v", v) },
		"no key":  func(l *log.Logger, v any) { l.Error(ctx, "m", v) },
		"With":    func(l *log.Logger, v any) { l.Info(log.With(ctx, "v", v), "m") },
		"Slog":    func(l *log.Logger, v any) { l.Slog().Info("m", slog.Any("v", v)) },
		"handler": func(l *log.Logger, v any) { l.Slog().WithGroup("g").With("v", v).Info("m") },
		"message": func(l *log.Logger, v any) { l.Info(ctx, fmt.Sprintf("m %v %+v %#v", v, v, v)) },
	} {
		for _, format := range []string{"text", "json"} {
			for name, v := range values {
				var out bytes.Buffer
				write(logger(t, &out, format, "info"), v)
				if got := out.String(); secrettest.Shows(got) || !strings.Contains(got, "m") {
					t.Errorf("%s, %s, %s: %s", how, format, name, got)
				}
			}
		}
	}
}

// TestSecretInFile checks the file of a Stack, and what stands for a Secret.
func TestSecretInFile(t *testing.T) {
	for format, want := range map[string]string{"text": "v=[secret]", "json": `"v":"[secret]"`} {
		cfg := log.DefaultConfig()
		cfg.Format, cfg.Stack, cfg.File = format, []string{"file"}, filepath.Join(t.TempDir(), "app.log")
		l, err := log.New(cfg)
		if err != nil {
			t.Fatal(err)
		}

		l.Info(t.Context(), "m", "v", config.NewSecret(secrettest.Plain))
		if err := l.Close(); err != nil {
			t.Fatal(err)
		}

		got, err := os.ReadFile(cfg.File)
		if err != nil || secrettest.Shows(string(got)) || !strings.Contains(string(got), want) {
			t.Errorf("%s: file = %s, %v, want %s", format, got, err, want)
		}
	}
}
