package log_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"go.vel.build/velocity/log"
)

// clock matches the time at the start of a text or JSON line.
var clock = regexp.MustCompile(`(?m)^time=\S+ |"time":"[^"]+",`)

// lines returns what out holds, without the times.
func lines(out *bytes.Buffer) string { return clock.ReplaceAllString(out.String(), "") }

// logger returns a Logger with the given settings that writes to w.
func logger(t testing.TB, w io.Writer, format, level string) *log.Logger {
	t.Helper()
	l, err := log.NewWriter(log.Config{Format: format, Level: level}, w)
	if err != nil {
		t.Fatal(err)
	}

	return l
}

// Each method writes one line at its level, with its pairs; a line below the
// level is dropped.
func ExampleLogger() {
	var out bytes.Buffer
	l, err := log.NewWriter(log.DefaultConfig(), &out)
	if err != nil {
		fmt.Println(err)
		return
	}

	ctx := context.Background()
	l.Debug(ctx, "dropped")
	l.Info(ctx, "user shown", "id", 1)
	l.Warn(ctx, "slow query", "ms", 950)
	l.Error(ctx, "charge failed", "error", errors.New("card declined"))
	fmt.Print(lines(&out))
	// Output:
	// level=INFO msg="user shown" id=1
	// level=WARN msg="slow query" ms=950
	// level=ERROR msg="charge failed" error="card declined"
}

// Every line written with the context has the pairs With put in it.
func ExampleWith() {
	var out bytes.Buffer
	l, err := log.NewWriter(log.DefaultConfig(), &out)
	if err != nil {
		fmt.Println(err)
		return
	}

	ctx := log.With(context.Background(), "request_id", "a1")
	l.Info(ctx, "user shown", "id", 1)
	l.Info(log.With(ctx, "user", "ada"), "paid")
	l.Info(context.Background(), "stopped")
	fmt.Print(lines(&out))
	// Output:
	// level=INFO msg="user shown" id=1 request_id=a1
	// level=INFO msg=paid request_id=a1 user=ada
	// level=INFO msg=stopped
}

// A value NewWriter cannot use is an error.
func ExampleNewWriter_error() {
	_, err := log.NewWriter(log.Config{Format: "xml", Level: "info"}, io.Discard)
	fmt.Println(err)
	_, err = log.NewWriter(log.Config{Format: "json", Level: "loud"}, io.Discard)
	fmt.Println(err)
	_, err = log.NewWriter(log.DefaultConfig(), nil)
	fmt.Println(err)
	// Output:
	// log: Format="xml" is not json or text
	// log: Level="loud" is not debug, info, warn or error
	// log: Writer is nil
}

// A stack New cannot use is an error, before any file is opened.
func ExampleNew_error() {
	_, err := log.New(log.Config{Format: "text", Level: "info"})
	fmt.Println(err)
	_, err = log.New(log.Config{Format: "text", Level: "info", Stack: []string{"stdout", "syslog", "stdout"}})
	fmt.Println(err)
	_, err = log.New(log.Config{Format: "text", Level: "info", Stack: []string{"file"}})
	fmt.Println(err)
	// Output:
	// log: Stack=[] must be set
	// log: Stack[1]="syslog" is not stdout, stderr or file
	// log: Stack[2]="stdout" is listed twice
	// log: File="" must be set for the file destination
}

// redirect points *std at a pipe until the test ends, and returns a func that
// gives what reached it.
func redirect(t *testing.T, std **os.File) func() string {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}

	old := *std
	*std = w
	t.Cleanup(func() { *std = old })

	return func() string {
		w.Close()
		b, err := io.ReadAll(r)
		if err != nil {
			t.Fatal(err)
		}

		return clock.ReplaceAllString(string(b), "")
	}
}

// open runs New with the stack, writes one info line and closes the Logger.
func open(t *testing.T, cfg log.Config) {
	t.Helper()
	l, err := log.New(cfg)
	if err != nil {
		t.Fatal(err)
	}

	l.Info(t.Context(), "up", "id", 1)
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
}

// read returns the file at path, without the times.
func read(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	return clock.ReplaceAllString(string(b), "")
}

// line is the line open writes, in text.
const line = "level=INFO msg=up id=1\n"

// stack returns the default settings with the given destinations.
func stack(names ...string) log.Config {
	cfg := log.DefaultConfig()
	cfg.Stack = names

	return cfg
}

// TestStackDefault checks that the default stack writes to standard output
// only, and makes no file.
func TestStackDefault(t *testing.T) {
	t.Chdir(t.TempDir())
	out, errOut := redirect(t, &os.Stdout), redirect(t, &os.Stderr)
	open(t, log.DefaultConfig())
	if got := out(); got != line {
		t.Errorf("stdout = %q, want %q", got, line)
	}

	if got := errOut(); got != "" {
		t.Errorf("stderr = %q, want nothing", got)
	}

	if _, err := os.Stat("app.log"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("app.log: %v, want none", err)
	}
}

// TestStackStderr checks that stderr writes to standard error only.
func TestStackStderr(t *testing.T) {
	out, errOut := redirect(t, &os.Stdout), redirect(t, &os.Stderr)
	open(t, stack("stderr"))
	if got := errOut(); got != line {
		t.Errorf("stderr = %q, want %q", got, line)
	}

	if got := out(); got != "" {
		t.Errorf("stdout = %q, want nothing", got)
	}
}

// TestStackFileDefault checks that file appends to app.log in the working
// folder, made with mode 0600, across two Opens.
func TestStackFileDefault(t *testing.T) {
	t.Chdir(t.TempDir())
	open(t, stack("file"))
	open(t, stack("file"))
	if got := read(t, "app.log"); got != line+line {
		t.Errorf("app.log = %q, want two lines", got)
	}

	if fi, err := os.Stat("app.log"); err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("app.log mode = %v, %v; want 0600", fi.Mode().Perm(), err)
	}
}

// TestStackFileNested checks that file makes the missing folders of File,
// relative or absolute, with mode 0750.
func TestStackFileNested(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	abs := filepath.Join(t.TempDir(), "var", "log", "app.log")
	for _, path := range []string{"storage/logs/app.log", abs} {
		cfg := stack("file")
		cfg.File = path
		open(t, cfg)
		if got := read(t, path); got != line {
			t.Errorf("%s = %q, want %q", path, got, line)
		}

		if fi, err := os.Stat(filepath.Dir(path)); err != nil || fi.Mode().Perm() != 0o750 {
			t.Errorf("%s folder mode = %v, %v; want 0750", path, fi.Mode().Perm(), err)
		}
	}
}

// TestStackStderrAndFile checks that every destination gets the same line, in
// the same format.
func TestStackStderrAndFile(t *testing.T) {
	t.Chdir(t.TempDir())
	errOut := redirect(t, &os.Stderr)
	cfg := stack("stderr", "file")
	cfg.Format = "json"
	open(t, cfg)
	want := `{"level":"INFO","msg":"up","id":1}` + "\n"
	if got := errOut(); got != want {
		t.Errorf("stderr = %q, want %q", got, want)
	}

	if got := read(t, "app.log"); got != want {
		t.Errorf("app.log = %q, want %q", got, want)
	}
}

// TestStackFailingDestination checks that a destination that fails, such as
// a closed standard output, does not stop the others.
func TestStackFailingDestination(t *testing.T) {
	t.Chdir(t.TempDir())
	redirect(t, &os.Stdout)()
	open(t, stack("stdout", "file"))
	if got := read(t, "app.log"); got != line {
		t.Errorf("app.log = %q, want %q", got, line)
	}
}

// TestStackRefused checks that New refuses every setting it cannot use, all
// at once, and touches no disk.
func TestStackRefused(t *testing.T) {
	t.Chdir(t.TempDir())
	for _, tt := range []struct {
		name string
		cfg  log.Config
		want string
	}{
		{"nil", log.Config{Format: "text", Level: "info"}, "log: Stack=[] must be set"},
		{"empty", log.Config{Format: "text", Level: "info", Stack: []string{}, File: "app.log"}, "log: Stack=[] must be set"},
		{"unknown", stack("stdout", "Stderr"), `log: Stack[1]="Stderr" is not stdout, stderr or file`},
		{"duplicate", stack("file", "stderr", "file"), `log: Stack[2]="file" is listed twice`},
		{"no file", log.Config{Format: "text", Level: "info", Stack: []string{"file"}}, `log: File="" must be set for the file destination`},
		{"all", log.Config{Format: "xml", Level: "loud", Stack: []string{"file", "x"}, File: "app.log"},
			"log: Format=\"xml\" is not json or text\nlog: Level=\"loud\" is not debug, info, warn or error\nlog: Stack[1]=\"x\" is not stdout, stderr or file"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := log.New(tt.cfg); err == nil || err.Error() != tt.want {
				t.Errorf("New = %v\nwant %s", err, tt.want)
			}
		})
	}

	if entries, _ := os.ReadDir("."); len(entries) != 0 {
		t.Errorf("New made %v", entries)
	}
}

// TestFileFails checks that a File New cannot make or open is a setting
// error that keeps its cause.
func TestFileFails(t *testing.T) {
	t.Chdir(t.TempDir())
	if err := os.WriteFile("taken", nil, 0o600); err != nil {
		t.Fatal(err)
	}

	if err := os.Mkdir("logs", 0o750); err != nil {
		t.Fatal(err)
	}

	for _, tt := range []struct {
		path, want string
	}{
		{"taken/app.log", `log: File="taken/app.log" cannot be opened: mkdir taken: not a directory`},
		{"logs", `log: File="logs" cannot be opened: open logs: is a directory`},
	} {
		cfg := stack("stdout", "file")
		cfg.File = tt.path
		_, err := log.New(cfg)
		if err == nil || err.Error() != tt.want {
			t.Errorf("New(%s) = %v\nwant %s", tt.path, err, tt.want)
		}

		if _, ok := errors.AsType[*fs.PathError](err); !ok {
			t.Errorf("New(%s) = %v, keeps no *fs.PathError", tt.path, err)
		}
	}
}

// TestClose checks that Close closes the file New opened, and that a Logger
// without one closes cleanly.
func TestClose(t *testing.T) {
	t.Chdir(t.TempDir())
	l, err := log.New(stack("file"))
	if err != nil {
		t.Fatal(err)
	}

	if err := l.Close(); err != nil {
		t.Fatal(err)
	}

	if err := l.Close(); !errors.Is(err, os.ErrClosed) {
		t.Errorf("second Close = %v, want os.ErrClosed", err)
	}

	if err := logger(t, io.Discard, "text", "info").Close(); err != nil {
		t.Errorf("NewWriter Logger Close = %v", err)
	}
}

// TestLevels checks which lines each level writes, through both the Logger and
// its slog one.
func TestLevels(t *testing.T) {
	all := []string{"debug", "info", "warn", "error"}
	for i, level := range all {
		t.Run(level, func(t *testing.T) {
			var want strings.Builder
			for _, l := range all[i:] {
				fmt.Fprintf(&want, "level=%s msg=m k=1\n", strings.ToUpper(l))
			}

			var out bytes.Buffer
			l, ctx := logger(t, &out, "text", level), t.Context()
			l.Debug(ctx, "m", "k", 1)
			l.Info(ctx, "m", "k", 1)
			l.Warn(ctx, "m", "k", 1)
			l.Error(ctx, "m", "k", 1)
			if got := lines(&out); got != want.String() {
				t.Errorf("Logger: got %q, want %q", got, want.String())
			}

			out.Reset()
			s := l.Slog()
			s.DebugContext(ctx, "m", "k", 1)
			s.InfoContext(ctx, "m", "k", 1)
			s.WarnContext(ctx, "m", "k", 1)
			s.ErrorContext(ctx, "m", "k", 1)
			if got := lines(&out); got != want.String() {
				t.Errorf("Slog: got %q, want %q", got, want.String())
			}
		})
	}
}

// TestJSON checks a JSON line with the pairs of the call and the context.
func TestJSON(t *testing.T) {
	var out bytes.Buffer
	logger(t, &out, "json", "info").Info(log.With(t.Context(), "request_id", "a1"), "user shown", "id", 1)
	if got, want := lines(&out), `{"level":"INFO","msg":"user shown","id":1,"request_id":"a1"}`+"\n"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

// TestSlog checks that a library's lines have the context's pairs, also from a
// logger it makes itself.
func TestSlog(t *testing.T) {
	var out bytes.Buffer
	s, ctx := logger(t, &out, "text", "info").Slog(), log.With(t.Context(), "request_id", "a1")
	s.With("lib", "db").InfoContext(ctx, "query")
	s.WithGroup("db").InfoContext(t.Context(), "query", "ms", 2)
	s.LogAttrs(ctx, slog.LevelInfo, "query", slog.Int("ms", 2))
	want := "level=INFO msg=query lib=db request_id=a1\nlevel=INFO msg=query db.ms=2\nlevel=INFO msg=query ms=2 request_id=a1\n"
	if got := lines(&out); got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

// TestWithApart checks that contexts made from the same one do not share
// pairs, and that a line with many pairs keeps them all.
func TestWithApart(t *testing.T) {
	var out bytes.Buffer
	l := logger(t, &out, "text", "info")
	parent := log.With(t.Context(), "a", 1, "b", 2, "c", 3)
	x, y := log.With(parent, "job", "x"), log.With(parent, "job", "y")
	l.Info(x, "m", "d", 4, "e", 5, "f", 6, "g", 7)
	l.Info(y, "m")
	want := "level=INFO msg=m d=4 e=5 f=6 g=7 a=1 b=2 c=3 job=x\nlevel=INFO msg=m a=1 b=2 c=3 job=y\n"
	if got := lines(&out); got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

// TestWithNested checks that the pairs of nested contexts keep their order,
// also inside a group a library opens.
func TestWithNested(t *testing.T) {
	var out bytes.Buffer
	ctx := log.With(log.With(t.Context(), "request_id", "a1"), slog.Group("user", "id", 7))
	logger(t, &out, "json", "info").Slog().WithGroup("db").InfoContext(ctx, "query", "ms", 2)
	if got, want := lines(&out), `{"level":"INFO","msg":"query","db":{"ms":2,"request_id":"a1","user":{"id":7}}}`+"\n"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

// codeError is an error whose Error needs a value.
type codeError struct{ code int }

// Error returns the code.
func (e *codeError) Error() string { return fmt.Sprint("code ", e.code) }

// TestNilError checks that a nil pointer in an error is logged as <nil>, and
// does not panic out of the logger.
func TestNilError(t *testing.T) {
	for _, format := range []string{"text", "json"} {
		var out bytes.Buffer
		var none *codeError
		logger(t, &out, format, "info").Info(t.Context(), "m", "error", error(none), "list", []any{none, &codeError{7}})
		if got := out.String(); !strings.Contains(got, "<nil>") && !strings.Contains(got, `\u003cnil`) || !strings.Contains(got, "code 7") {
			t.Errorf("%s: line = %s", format, got)
		}
	}
}

// styledError is an error that fmt writes in another way than Error.
type styledError struct{ err error }

// Error returns the plain text.
func (e styledError) Error() string { return "plain " + e.err.Error() }

// Format writes another text.
func (styledError) Format(f fmt.State, _ rune) { io.WriteString(f, "styled") }

// TestErrorText checks that an error with a Format method is logged by its
// Error text, and that an Error that panics does not end the program.
func TestErrorText(t *testing.T) {
	for _, format := range []string{"text", "json"} {
		var out bytes.Buffer
		logger(t, &out, format, "info").Info(t.Context(), "m", "a", styledError{errors.New("one")}, "b", styledError{})
		if got := out.String(); !strings.Contains(got, "plain one") || strings.Contains(got, "styled") || !strings.Contains(got, "PANIC=Error method: ") {
			t.Errorf("%s: line = %s", format, got)
		}
	}
}

// TestSharedRecord checks that adding the pairs of the context does not change
// a record other handlers share.
func TestSharedRecord(t *testing.T) {
	// Fill the record one pair at a time, so its slice has room to spare.
	r := slog.NewRecord(time.Time{}, slog.LevelInfo, "m", 0)
	for i := range 8 {
		r.AddAttrs(slog.Int(fmt.Sprint("k", i), i))
	}

	// Hand it to the handler twice, with other pairs each time.
	var out bytes.Buffer
	h := logger(t, &out, "text", "info").Slog().Handler()
	for _, job := range []string{"x", "y"} {
		if err := h.Handle(log.With(t.Context(), "job", job), r); err != nil {
			t.Fatal(err)
		}
	}

	// Each line has only its own pairs.
	want := "level=INFO msg=m k0=0 k1=1 k2=2 k3=3 k4=4 k5=5 k6=6 k7=7 job=x\nlevel=INFO msg=m k0=0 k1=1 k2=2 k3=3 k4=4 k5=5 k6=6 k7=7 job=y\n"
	if got := lines(&out); got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

// TestConcurrent checks that lines written at once, with one shared context,
// do not mix.
func TestConcurrent(t *testing.T) {
	var out bytes.Buffer
	l, ctx := logger(t, &out, "text", "info"), log.With(t.Context(), "request_id", "a1")
	var wg sync.WaitGroup
	for range 100 {
		wg.Go(func() { l.Info(ctx, "up", "id", 1) })
	}

	wg.Wait()
	if got, want := lines(&out), strings.Repeat("level=INFO msg=up id=1 request_id=a1\n", 100); got != want {
		t.Errorf("got %q", got)
	}
}

// TestDroppedAllocs checks that a dropped line with constant pairs allocates
// nothing.
func TestDroppedAllocs(t *testing.T) {
	l, ctx := logger(t, io.Discard, "text", "info"), log.With(t.Context(), "request_id", "a1")
	if n := testing.AllocsPerRun(100, func() { l.Debug(ctx, "show user", "id", 1) }); n != 0 {
		t.Errorf("%v allocations, want 0", n)
	}
}

// id is a pair's value the compiler does not know.
var id = "user-1234"

// BenchmarkLogger measures one line through Logger and through plain slog.
func BenchmarkLogger(b *testing.B) {
	ctx := log.With(b.Context(), "request_id", "a1")
	for _, format := range []string{"text", "json"} {
		l := logger(b, io.Discard, format, "info")
		plain := slog.New(slog.NewTextHandler(io.Discard, nil))
		if format == "json" {
			plain = slog.New(slog.NewJSONHandler(io.Discard, nil))
		}

		for name, f := range map[string]func(){
			"written":       func() { l.Info(b.Context(), "user shown", "id", id) },
			"written with":  func() { l.Info(ctx, "user shown", "id", id) },
			"written slog":  func() { plain.InfoContext(ctx, "user shown", "id", id) },
			"dropped":       func() { l.Debug(ctx, "show user", "id", id) },
			"dropped const": func() { l.Debug(ctx, "show user", "id", "1") },
			"dropped slog":  func() { plain.DebugContext(ctx, "show user", "id", id) },
			"dropped attrs": func() { l.Slog().LogAttrs(ctx, slog.LevelDebug, "show user", slog.String("id", id)) },
		} {
			b.Run(format+"/"+name, func(b *testing.B) {
				b.ReportAllocs()
				for b.Loop() {
					f()
				}
			})
		}
	}
}

// BenchmarkWith measures putting one pair in a context.
func BenchmarkWith(b *testing.B) {
	b.ReportAllocs()
	for b.Loop() {
		log.With(b.Context(), "request_id", id)
	}
}
