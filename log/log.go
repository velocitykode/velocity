// Package log writes log lines. New returns a Logger that writes to the
// destinations its settings list; pass it to the code that writes lines:
//
//	l, err := log.New(log.DefaultConfig())
//	defer l.Close()
//	l.Info(ctx, "user shown", "id", 1)
//
// Stack lists the destinations: stdout, stderr and file, one or more. A
// velocity app sets Stack and File with its LogStack and LogFile fields,
// such as from LOG_STACK and LOG_FILE:
//
//	LOG_STACK=stderr,file
//	LOG_FILE=storage/logs/app.log
//
// File is a path as written, relative to the working folder or absolute.
// New makes its missing folders and appends to it. Rotate the file with a
// tool of the host, such as logrotate with copytruncate.
//
// NewWriter writes to any io.Writer instead, and ignores Stack and File:
//
//	l, err := log.NewWriter(log.DefaultConfig(), &buf)
//
// Each line is the time, the level, the message and then the pairs:
//
//	time=2026-12-14T18:45:20.792+05:00 level=INFO msg="user shown" id=1
//
// With puts pairs in a context, and every line written with that context has
// them:
//
//	ctx = log.With(ctx, "request_id", "a1")
//	l.Info(ctx, "user shown", "id", 1) // ... id=1 request_id=a1
//
// A line written inside a trace, once package trace runs, also has trace_id
// and span_id, after the pairs.
//
// A value under a key such as authorization, cookie, password, token,
// secret, jwt or api_key, or one ending in _token or _secret, in snake or
// camel case, is written as [secret], as are the secret fields of an
// http.Header or a map of headers, and the user info and secret query values
// of a URL in a string. A config.Secret is [secret] wherever it is. A logged
// *http.Request shows its method and path only. A string or error value has
// its line breaks, ESC and other control or format characters escaped, and
// is cut at 8 KiB; a line is cut at 64 KiB.
//
// In a string or error the log masks the user info of a URL, the values of
// secret keys in a query or fragment, and a token after Bearer, and no other
// form. So a secret belongs in a config.Secret, never in the text of an error.
//
// Hide a value with a config.Secret, not with a method of a type of your
// own: a string type is written as its text, whatever its String or
// MarshalText says, and in a struct or a list a type is asked only as
// log/slog asks it.
package log

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"time"
	"unicode"

	"go.vel.build/velocity/config"
	"go.vel.build/velocity/internal/mask"
	"go.vel.build/velocity/internal/probe"
)

// Config is the log settings.
type Config struct {
	// Format is the form of each line: json or text.
	Format string
	// Level is the lowest level written: debug, info, warn or error.
	Level string
	// Stack lists where New writes each line: stdout, stderr or file.
	Stack []string
	// File is the file the file destination appends to.
	File string
}

// DefaultConfig returns text lines from level info up, to standard output.
// The file destination, when listed, writes app.log in the working folder.
func DefaultConfig() Config {
	return Config{Format: "text", Level: "info", Stack: []string{"stdout"}, File: "app.log"}
}

const (
	// dirMode is the mode of each folder New makes for File.
	dirMode = 0o750
	// fileMode is the mode of File when New makes it.
	fileMode = 0o600
)

// levels maps each Level setting to its slog level.
var levels = map[string]slog.Level{
	"debug": slog.LevelDebug,
	"error": slog.LevelError,
	"info":  slog.LevelInfo,
	"warn":  slog.LevelWarn,
}

// Logger writes log lines. Many goroutines can use one at once.
type Logger struct {
	// h writes each line.
	h handler
	// std is the logger Slog returns.
	std *slog.Logger
	// file is the file New opened, or nil.
	file *os.File
}

// NewWriter returns a Logger that writes to w as cfg says, ignoring Stack
// and File. It fails when cfg has a value it cannot use or w is nil.
func NewWriter(cfg Config, w io.Writer) (*Logger, error) {
	// Refuse a logger with nowhere to write.
	if w == nil {
		return nil, errors.New("log: Writer is nil")
	}

	// Check the format and the level.
	if err := checkLines(cfg); err != nil {
		return nil, err
	}

	return build(cfg, w), nil
}

// New returns a Logger that writes to each destination of cfg.Stack. It
// fails when cfg has a value it cannot use or File cannot be opened. Close
// closes the file.
func New(cfg Config) (*Logger, error) {
	// Check every setting before touching the disk.
	if err := errors.Join(checkLines(cfg), checkStack(cfg)); err != nil {
		return nil, err
	}

	// Pick each destination; standard output and error as they are now.
	var ws []io.Writer
	var file *os.File
	for _, name := range cfg.Stack {
		switch name {
		case "stdout":
			ws = append(ws, os.Stdout)
		case "stderr":
			ws = append(ws, os.Stderr)
		case "file":
			f, err := openFile(cfg.File)
			if err != nil {
				return nil, err
			}

			file = f
			ws = append(ws, f)
		}
	}

	// Write to the one destination, or to each of them.
	var w io.Writer = tee(ws)
	if len(ws) == 1 {
		w = ws[0]
	}

	l := build(cfg, w)
	l.file = file

	return l, nil
}

// Close closes the file New opened, if any. Lines written after it are lost
// from the file; stdout and stderr still get them.
func (l *Logger) Close() error {
	if l.file == nil {
		return nil
	}

	return l.file.Close()
}

// checkLines returns an error for each of Format and Level it cannot use.
func checkLines(cfg Config) error {
	var errs []error
	if cfg.Format != "json" && cfg.Format != "text" {
		errs = append(errs, config.Invalid("log", "Format", cfg.Format, "is not json or text"))
	}

	if _, ok := levels[cfg.Level]; !ok {
		errs = append(errs, config.Invalid("log", "Level", cfg.Level, "is not debug, info, warn or error"))
	}

	return errors.Join(errs...)
}

// checkStack returns an error for each destination it cannot use: none at
// all, an unknown name or one listed twice, and an empty File for file.
func checkStack(cfg Config) error {
	if len(cfg.Stack) == 0 {
		return config.Invalid("log", "Stack", cfg.Stack, "must be set")
	}

	var errs []error
	for i, name := range cfg.Stack {
		field := fmt.Sprintf("Stack[%d]", i)
		switch {
		case name != "stdout" && name != "stderr" && name != "file":
			errs = append(errs, config.Invalid("log", field, name, "is not stdout, stderr or file"))
		case slices.Contains(cfg.Stack[:i], name):
			errs = append(errs, config.Invalid("log", field, name, "is listed twice"))
		case name == "file" && cfg.File == "":
			errs = append(errs, config.Invalid("log", "File", cfg.File, "must be set for the file destination"))
		}
	}

	return errors.Join(errs...)
}

// openFile makes the missing folders of path and opens it to append.
func openFile(path string) (*os.File, error) {
	// Make the missing folders.
	if err := os.MkdirAll(filepath.Dir(path), dirMode); err != nil {
		return nil, fileError(path, err)
	}

	// Open the file to append, made when missing.
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, fileMode)
	if err != nil {
		return nil, fileError(path, err)
	}

	return f, nil
}

// fileError returns the SettingError for a File that cannot be opened. It
// wraps err, so errors.Is finds fs.ErrPermission and the like.
func fileError(path string, err error) error {
	se := config.Invalid("log", "File", path, "cannot be opened: "+err.Error())
	se.Err = err

	return se
}

// build returns a Logger that writes to w in cfg's format, from cfg's level
// up. cfg has been checked.
func build(cfg Config, w io.Writer) *Logger {
	// Scrub each value, and cut each line, whatever the format.
	opts := &slog.HandlerOptions{ReplaceAttr: scrub}
	w = lineCap{w}
	var inner slog.Handler = slog.NewTextHandler(w, opts)
	if cfg.Format == "json" {
		inner = slog.NewJSONHandler(w, opts)
	}

	h := handler{Handler: inner, level: levels[cfg.Level]}

	return &Logger{h: h, std: slog.New(h)}
}

// tee writes each line to every writer, also when one of them fails, so a
// closed standard output does not stop the file.
type tee []io.Writer

// Write writes p to each writer and returns their errors joined.
func (t tee) Write(p []byte) (int, error) {
	var errs []error
	for _, w := range t {
		if _, err := w.Write(p); err != nil {
			errs = append(errs, err)
		}
	}

	return len(p), errors.Join(errs...)
}

// Debug writes msg and the key-value pairs in args at level DEBUG.
func (l *Logger) Debug(ctx context.Context, msg string, args ...any) {
	l.log(ctx, slog.LevelDebug, msg, args)
}

// Error writes msg and the key-value pairs in args at level ERROR.
func (l *Logger) Error(ctx context.Context, msg string, args ...any) {
	l.log(ctx, slog.LevelError, msg, args)
}

// Info writes msg and the key-value pairs in args at level INFO.
func (l *Logger) Info(ctx context.Context, msg string, args ...any) {
	l.log(ctx, slog.LevelInfo, msg, args)
}

// Warn writes msg and the key-value pairs in args at level WARN.
func (l *Logger) Warn(ctx context.Context, msg string, args ...any) {
	l.log(ctx, slog.LevelWarn, msg, args)
}

// Slog returns l as a *slog.Logger, for a library that takes one. Its lines go
// to the same place, at the same level and in the same format.
func (l *Logger) Slog() *slog.Logger { return l.std }

// log writes one line, unless its level is below l's. It is small enough to
// inline, so a dropped line costs no call.
func (l *Logger) log(ctx context.Context, level slog.Level, msg string, args []any) {
	if level >= l.h.level {
		l.write(ctx, level, msg, args)
	}
}

// write hands one line to the handler. It skips slog.Logger, which looks up
// the calling function for every line.
func (l *Logger) write(ctx context.Context, level slog.Level, msg string, args []any) {
	r := slog.NewRecord(time.Now(), level, msg, 0)
	r.Add(args...)
	l.h.Handle(ctx, r)
}

// pairsKey is the context key of the pairs With adds.
type pairsKey struct{}

// With returns a context with the key-value pairs in args. Every line written
// with it has them, after those of ctx.
func With(ctx context.Context, args ...any) context.Context {
	// Keep the pairs as one group without a key, which a line shows inline,
	// after the group of ctx.
	pairs := slog.Group("", args...)
	if old, ok := ctx.Value(pairsKey{}).(slog.Attr); ok {
		pairs = slog.GroupAttrs("", old, pairs)
	}

	return context.WithValue(ctx, pairsKey{}, pairs)
}

// handler writes the lines from its level up, each with the pairs of its
// context.
type handler struct {
	slog.Handler
	// level is the lowest level written.
	level slog.Level
}

// Enabled reports whether a line at level is written.
func (h handler) Enabled(_ context.Context, level slog.Level) bool { return level >= h.level }

// Handle writes r with the pairs of ctx, then, inside a trace, its
// trace_id and span_id.
func (h handler) Handle(ctx context.Context, r slog.Record) error {
	// Add to a copy of r, so a record other handlers share stays as it was.
	pairs, ok := ctx.Value(pairsKey{}).(slog.Attr)
	trace, id, traced := probe.IDs(ctx)
	if ok || traced {
		r = r.Clone()
	}

	if ok {
		r.AddAttrs(pairs)
	}

	if traced {
		r.AddAttrs(slog.String("trace_id", hex.EncodeToString(trace[:])), slog.String("span_id", hex.EncodeToString(id[:])))
	}

	return h.Handler.Handle(ctx, r)
}

// WithAttrs returns a handler that adds attrs to every line.
func (h handler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return handler{h.Handler.WithAttrs(attrs), h.level}
}

// WithGroup returns a handler that puts the pairs of each line in group name.
func (h handler) WithGroup(name string) slog.Handler {
	return handler{h.Handler.WithGroup(name), h.level}
}

// The caps on what one line writes: a string value, and the whole line.
const (
	maxValue = 8 << 10
	maxLine  = 64 << 10
)

// cutMark ends a value or line that was cut.
const cutMark = "...(cut)"

// secretHeaders are the http.Header fields written as masked.
var secretHeaders = []string{"Authorization", "Proxy-Authorization", "Cookie", "Set-Cookie", "X-Api-Key"}

// scrub returns a as a line may show it: masked under a secret key, an
// http.Header with its secret fields masked, and a string or error with
// its control and format characters escaped and cut at maxValue.
func scrub(groups []string, a slog.Attr) slog.Attr {
	// Everything inside a group named like a secret is one.
	if slices.ContainsFunc(groups, mask.Key) && a.Value.Kind() != slog.KindGroup {
		return slog.String(a.Key, mask.Mark)
	}

	if mask.Key(a.Key) && a.Value.Kind() != slog.KindGroup {
		return slog.String(a.Key, mask.Mark)
	}

	switch v := a.Value.Any().(type) {
	case string:
		return slog.String(a.Key, text(v))
	case http.Header:
		return slog.Any(a.Key, maskHeader(v))
	case map[string][]string:
		return slog.Any(a.Key, maskHeader(http.Header(v)))
	case url.Values:
		out := make(url.Values, len(v))
		for k, vs := range v {
			if mask.Key(k) {
				out[k] = []string{mask.Mark}
				continue
			}

			for _, x := range vs {
				out[k] = append(out[k], text(x))
			}
		}

		return slog.Any(a.Key, out)
	case *url.URL:
		if v == nil {
			return slog.String(a.Key, "<nil>")
		}

		return slog.String(a.Key, text(v.String()))
	case url.URL:
		return slog.String(a.Key, text(v.String()))
	case *http.Request:
		// A request shows its method and path, never its headers or query.
		if v == nil || v.URL == nil {
			return slog.String(a.Key, "<nil>")
		}

		return slog.String(a.Key, text(v.Method+" "+v.URL.Path))
	case error:
		return slog.String(a.Key, text(errorText(v)))
	case map[string]string:
		out := make(map[string]string, len(v))
		for k, s := range v {
			out[k] = cond(mask.Key(k), mask.Mark, text(s))
		}

		return slog.Any(a.Key, out)
	case []string:
		out := make([]string, len(v))
		for i, x := range v {
			out[i] = text(x)
		}

		return slog.Any(a.Key, out)
	case []any:
		out := make([]any, len(v))
		for i, x := range v {
			out[i] = scrub(nil, slog.Any(a.Key, x)).Value.Any()
		}

		return slog.Any(a.Key, out)
	case map[string]any:
		out := make(map[string]any, len(v))
		for k, x := range v {
			out[k] = cond[any](mask.Key(k), mask.Mark, scrub(nil, slog.Any(k, x)).Value.Any())
		}

		return slog.Any(a.Key, out)
	}

	// A value of a named string type is a string too.
	if rv := reflect.ValueOf(a.Value.Any()); a.Value.Kind() == slog.KindAny && rv.Kind() == reflect.String {
		return slog.String(a.Key, text(rv.String()))
	}

	return a
}

// errorText returns the text of err's Error. When Error panics it returns
// what fmt writes then: <nil> for a nil pointer, else the panic.
func errorText(err error) (s string) {
	defer func() {
		v := recover()
		if v == nil {
			return
		}

		s = fmt.Sprintf("%%!v(PANIC=Error method: %v)", v)
		if rv := reflect.ValueOf(err); rv.Kind() == reflect.Pointer && rv.IsNil() {
			s = "<nil>"
		}
	}()

	return err.Error()
}

// cond returns a when ok, else b.
func cond[T any](ok bool, a, b T) T {
	if ok {
		return a
	}

	return b
}

// maskHeader returns a copy of h with its secret fields masked, matched in
// any case.
func maskHeader(h http.Header) http.Header {
	out := make(http.Header, len(h))
	for k, vs := range h {
		if mask.Key(k) || slices.ContainsFunc(secretHeaders, func(s string) bool { return strings.EqualFold(s, k) }) {
			vs = []string{mask.Mark}
		}

		out[k] = vs
	}

	return out
}

// text returns s as a line shows it: cut at maxValue bytes, the secrets in
// its URLs and its bearer tokens masked, then cleaned.
func text(s string) string {
	out := clean(mask.Text(s, maxValue))
	if len(s) > maxValue {
		out += cutMark
	}

	return out
}

// clean returns s with each control or format character, such as a line
// break, ESC or U+202E, as a \u escape.
func clean(s string) string {
	if !strings.ContainsFunc(s, hidden) {
		return s
	}

	var b strings.Builder
	for _, r := range s {
		if hidden(r) {
			fmt.Fprintf(&b, "\\u%04x", r)
			continue
		}

		b.WriteRune(r)
	}

	return b.String()
}

// hidden reports whether r is a control or format character.
func hidden(r rune) bool { return unicode.IsControl(r) || unicode.Is(unicode.Cf, r) }

// lineCap writes each line to w, cut to maxLine bytes with cutMark and a
// line break.
type lineCap struct{ w io.Writer }

// Write writes p, or its head when p is over maxLine.
func (c lineCap) Write(p []byte) (int, error) {
	if len(p) <= maxLine {
		return c.w.Write(p)
	}

	head := append(slices.Clip(p[:maxLine-len(cutMark)-1]), cutMark+"\n"...)
	if _, err := c.w.Write(head); err != nil {
		return 0, err
	}

	return len(p), nil
}
