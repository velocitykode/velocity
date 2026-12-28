package velocity

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"reflect"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"go.vel.build/velocity/config"
	"go.vel.build/velocity/crypt"
)

// runUsage is the usage for a program named shop; %s is the drivers.
const runUsage = `Usage:
  shop [command] [flags]

  With no command, shop starts the web server.

Commands:
  schedule       Print the commands the platform runs on a timer, as JSON.

key:
  key generate   Write a new app key to .env.

db:
  db migrate     Run pending migrations.
  db status      List migrations: ran, pending or changed.

Drivers:
%s
Flags:
  -h, --help     Show this help.
`

// usageFor is runUsage with the drivers the test binary holds.
func usageFor(t *testing.T) string {
	t.Helper()
	cl := &commandLine{name: "shop"}
	if err := cl.build(nil); err != nil {
		t.Fatal(err)
	}

	out := captureStderr(t, func() { cl.usage("") })
	_, drivers, _ := strings.Cut(out, "Drivers:\n")
	drivers, _, _ = strings.Cut(drivers, "\nFlags:")

	return fmt.Sprintf(runUsage, drivers)
}

// captureStderr returns what f writes to stderr.
func captureStderr(t *testing.T, f func()) string {
	t.Helper()
	var buf bytes.Buffer
	old := stderr
	stderr = &buf
	defer func() { stderr = old }()
	f()

	return buf.String()
}

// run runs args after the name shop on app with cmds, as Listen does before
// it would serve, and returns the error, whether a command ran, and what
// went to stderr.
func run(t *testing.T, app *App, args []string, cmds ...Command) (err error, ran bool, out string) {
	t.Helper()
	app.args = append([]string{"shop"}, args...)
	app.commands = nil
	app.Commands(cmds...)
	out = captureStderr(t, func() {
		var f func(context.Context) error
		if f, err = app.parse(); err == nil && f != nil {
			err, ran = f(t.Context()), true
		}
	})

	return err, ran, out
}

// fakeOut makes commandOut the returned buffer.
func fakeOut(t *testing.T) *bytes.Buffer {
	var out bytes.Buffer
	old := commandOut
	commandOut = &out
	t.Cleanup(func() { commandOut = old })

	return &out
}

// TestParseNoCommand checks that with no command parse finds none and
// writes nothing, so the app serves.
func TestParseNoCommand(t *testing.T) {
	err, ran, out := run(t, &App{}, nil)
	if err != nil || ran || out != "" {
		t.Errorf("parse = %v, ran %v, stderr %q; want nil, false, nothing", err, ran, out)
	}
}

// TestParseUnknown checks that parse writes the usage and returns a usage
// error for an unknown command.
func TestParseUnknown(t *testing.T) {
	usage := usageFor(t)
	for args, want := range map[string]string{
		"migrat": `velocity: bad usage: unknown command "migrat"`,
		"-help":  `velocity: bad usage: unknown command "-help"`,
	} {
		err, ran, out := run(t, &App{}, strings.Fields(args))
		if !errors.Is(err, ErrUsage) || err.Error() != want || exitCode(err) != 2 || ran || out != usage {
			t.Errorf("parse %s = %v, ran %v, stderr %q; want %q and the usage", args, err, ran, out, want)
		}
	}
}

// TestParseName checks that the program is named app without arguments,
// and that a name with a control character is quoted in the usage, so it
// cannot drive the terminal.
func TestParseName(t *testing.T) {
	oldArgs := os.Args
	t.Cleanup(func() { os.Args = oldArgs })

	// No arguments at all: os.Args stands in.
	os.Args = []string{}
	if f, err := (&App{}).parse(); f != nil || err != nil {
		t.Errorf("parse with no arguments = %v, %v", f != nil, err)
	}

	os.Args = []string{"/srv/shop", "-h"}
	if out := captureStderr(t, func() { (&App{}).parse() }); !strings.HasPrefix(out, "Usage:\n  shop [command]") {
		t.Errorf("stderr = %q", out)
	}

	out := captureStderr(t, func() { (&App{args: []string{"/tmp/\x1b[2Japp", "-h"}}).parse() })
	if !strings.HasPrefix(out, "Usage:\n  \"\\x1b[2Japp\" [command]") || strings.ContainsRune(out, 0x1b) {
		t.Errorf("stderr = %q", out)
	}
}

// TestParseHelp checks that -h and --help write the usage and are no
// error, before any command or after an unknown one, up to "--".
func TestParseHelp(t *testing.T) {
	usage := usageFor(t)
	for _, args := range [][]string{{"-h"}, {"--help"}, {"migrat", "--help"}, {"-h", "--"}, {"-h", "db"}} {
		err, ran, out := run(t, &App{}, args)
		if !errors.Is(err, errHelp) || ran || out != usage {
			t.Errorf("parse %q = %v, ran %v, stderr %q; want errHelp and the usage", args, err, ran, out)
		}
	}
}

// hello is a command with an optional argument, a flag and a value flag.
func hello(got *Input) Command {
	return Command{
		Name: "hello",
		Help: "Greet a name.",
		Args: []Arg{{Name: "name", Help: "who to greet", Default: "world"}},
		Flags: []Flag{
			{Name: "loud", Help: "shout"},
			{Name: "times", Help: "how often", Value: true, Default: "1"},
		},
		Run: func(_ context.Context, _ *App, in Input) error { *got = in; return nil },
	}
}

// helloUsage is the usage of hello.
const helloUsage = `Usage:
  shop hello [--loud] [--times=<times>] [name]

  Greet a name.

Arguments, by place or as name=value:
  name         who to greet (default: world)

Flags:
  --loud       shout
  --times      how often (default: 1)
  -h, --help   Show this help.
`

// hire is a command with two arguments and a flag, for arguments by name.
func hire(got *Input) Command {
	return Command{
		Name:  "hire",
		Help:  "Hire someone.",
		Args:  []Arg{{Name: "name", Required: true}, {Name: "job", Default: "dev"}},
		Flags: []Flag{{Name: "high"}},
		Run:   func(_ context.Context, _ *App, in Input) error { *got = in; return nil },
	}
}

// TestInputByName checks that arguments may be given as name=value, in any
// order and mixed with those by place, and that a word whose part before =
// cannot name an argument stays a word by place.
func TestInputByName(t *testing.T) {
	tests := []struct {
		args      []string
		name, job string
		high      bool
	}{
		{[]string{"hire", "name=Ali Raza", "job=dev", "--high"}, "Ali Raza", "dev", true},
		{[]string{"hire", "job=ops", "name=Ali"}, "Ali", "ops", false},
		{[]string{"hire", "job=ops", "Ali"}, "Ali", "ops", false},
		{[]string{"hire", "Ali", "job=a=b"}, "Ali", "a=b", false},
		{[]string{"hire", "name="}, "", "dev", false},
		{[]string{"hire", "=x"}, "=x", "dev", false},
		{[]string{"hire", "a b=c"}, "a b=c", "dev", false},
		{[]string{"hire", "--", "job=ops"}, "job=ops", "dev", false},
	}
	for _, tt := range tests {
		var in Input
		err, ran, out := run(t, &App{}, tt.args, hire(&in))
		if err != nil || !ran || out != "" {
			t.Errorf("%q = %v, ran %v, stderr %q", tt.args, err, ran, out)
			continue
		}

		if in.Arg("name") != tt.name || in.Arg("job") != tt.job || in.Bool("high") != tt.high {
			t.Errorf("%q: name %q job %q high %v; want %q %q %v", tt.args, in.Arg("name"), in.Arg("job"), in.Bool("high"), tt.name, tt.job, tt.high)
		}
	}

	// A name the command does not declare, a name given twice, or more
	// words by place than are left is a usage error.
	for args, want := range map[string]string{
		"hire nme=Ali":         `velocity: bad usage: hire has no argument "nme"`,
		"hire name=a name=b":   "velocity: bad usage: hire got name twice",
		"hire job=ops Ali Bob": `velocity: bad usage: hire takes at most 1 more argument, got "Bob"`,
		"hire name=a job=b c":  `velocity: bad usage: hire takes no more arguments, got "c"`,
		"key generate x=1":     `velocity: bad usage: key generate has no argument "x"`,
	} {
		var in Input
		err, ran, _ := run(t, &App{}, strings.Fields(args), hire(&in))
		if !errors.Is(err, ErrUsage) || err.Error() != want || ran {
			t.Errorf("%s = %v, ran %v; want %q", args, err, ran, want)
		}
	}
}

// TestInput checks that a command gets its arguments and flags as declared,
// in any order, with defaults for those not given.
func TestInput(t *testing.T) {
	tests := []struct {
		args  string
		name  string
		loud  bool
		times string
	}{
		{"hello", "world", false, "1"},
		{"hello Ali", "Ali", false, "1"},
		{"hello --loud Ali", "Ali", true, "1"},
		{"hello Ali --loud", "Ali", true, "1"},
		{"hello --times=3 Ali", "Ali", false, "3"},
		{"hello --times 3 --loud", "world", true, "3"},
		{"hello --times= Ali", "Ali", false, ""},
		{"hello -- --loud", "--loud", false, "1"},
		{"hello - ", "-", false, "1"},
	}
	for _, tt := range tests {
		var in Input
		err, ran, out := run(t, &App{}, strings.Fields(tt.args), hello(&in))
		if err != nil || !ran || out != "" {
			t.Errorf("%s = %v, ran %v, stderr %q", tt.args, err, ran, out)
			continue
		}

		if in.Arg("name") != tt.name || in.Bool("loud") != tt.loud || in.String("times") != tt.times {
			t.Errorf("%s: name %q loud %v times %q; want %q %v %q", tt.args, in.Arg("name"), in.Bool("loud"), in.String("times"), tt.name, tt.loud, tt.times)
		}
	}
}

// TestInputRefused checks that input a command does not declare is a usage
// error that writes the command's usage, and that -h writes it as help.
func TestInputRefused(t *testing.T) {
	var in Input
	pair := Command{Name: "pair", Help: "Pair.", Args: []Arg{{Name: "a"}, {Name: "b"}}, Run: func(context.Context, *App, Input) error { return nil }}
	required := Command{Name: "greet", Help: "Greet.", Args: []Arg{{Name: "name", Help: "who", Required: true}}, Run: func(context.Context, *App, Input) error { return nil }}
	tests := []struct {
		args string
		cmd  Command
		err  string
	}{
		{"hello --lod", hello(&in), "velocity: bad usage: hello has no flag --lod"},
		{"hello -x", hello(&in), "velocity: bad usage: hello has no flag -x"},
		{"hello --loud=yes", hello(&in), "velocity: bad usage: --loud of hello takes no value"},
		{"hello --times", hello(&in), "velocity: bad usage: --times of hello needs a value"},
		{"hello --times --loud", hello(&in), "velocity: bad usage: --times of hello needs a value"},
		{"hello Ali Sara", hello(&in), `velocity: bad usage: hello takes at most 1 argument, got "Sara"`},
		{"pair a b c", pair, `velocity: bad usage: pair takes at most 2 arguments, got "c"`},
		{"key generate now", Command{}, `velocity: bad usage: key generate takes no arguments, got "now"`},
		{"greet", required, "velocity: bad usage: greet needs <name>"},
	}
	for _, tt := range tests {
		var cmds []Command
		if tt.cmd.Name != "" {
			cmds = append(cmds, tt.cmd)
		}

		err, ran, out := run(t, &App{}, strings.Fields(tt.args), cmds...)
		if !errors.Is(err, ErrUsage) || err.Error() != tt.err || ran || !strings.HasPrefix(out, "Usage:\n  shop "+strings.Fields(tt.args)[0]) {
			t.Errorf("%s = %v, ran %v, stderr %q; want %q and its usage", tt.args, err, ran, out, tt.err)
		}
	}

	// -h writes the command's usage, even after other input.
	for _, args := range []string{"hello -h", "hello Ali Sara --help"} {
		if err, ran, out := run(t, &App{}, strings.Fields(args), hello(&in)); !errors.Is(err, errHelp) || ran || out != helloUsage {
			t.Errorf("%s = %v, ran %v, stderr:\n%s", args, err, ran, out)
		}
	}

	// A required argument shows as <name>.
	if _, _, out := run(t, &App{}, []string{"greet", "-h"}, required); !strings.HasPrefix(out, "Usage:\n  shop greet <name>\n") {
		t.Errorf("greet -h stderr:\n%s", out)
	}
}

// TestInputPanics checks that reading an argument or flag the command does
// not declare, or a flag the wrong way, panics.
func TestInputPanics(t *testing.T) {
	var in Input
	run(t, &App{}, []string{"hello"}, hello(&in))
	tests := []struct {
		f    func()
		want string
	}{
		{func() { in.Arg("nope") }, `velocity: command "hello" has no argument "nope"`},
		{func() { in.Bool("nope") }, `velocity: command "hello" has no flag --nope`},
		{func() { in.String("loud") }, `velocity: flag --loud of "hello" takes no value; use Bool`},
		{func() { in.Bool("times") }, `velocity: flag --times of "hello" takes a value; use String`},
	}
	for _, tt := range tests {
		func() {
			defer func() {
				if got := recover(); got != tt.want {
					t.Errorf("panic %v, want %q", got, tt.want)
				}
			}()
			tt.f()
		}()
	}
}

// appCommands are an app's own commands: one alone and two in a group.
func appCommands(calls *[]string) []Command {
	record := func(name string) func(context.Context, *App, Input) error {
		return func(context.Context, *App, Input) error { *calls = append(*calls, name); return nil }
	}

	return []Command{
		{Name: "seed", Help: "Add demo rows.", Run: record("seed")},
		{Name: "sales", Group: "report", Help: "Print the sales report.", Run: record("sales")},
		{Name: "stock", Group: "report", Help: "Print the stock report.", Run: record("stock")},
	}
}

// reportUsage is the usage of the app's report group.
const reportUsage = `Usage:
  shop report <command> [flags]

report:
  report sales   Print the sales report.
  report stock   Print the stock report.

Flags:
  -h, --help     Show this help.
`

// TestCommands checks that an app's commands run when named, and show in
// the usage under their group.
func TestCommands(t *testing.T) {
	var calls []string
	cmds := appCommands(&calls)
	for _, args := range []string{"seed", "report sales", "report stock"} {
		if err, ran, out := run(t, &App{}, strings.Fields(args), cmds...); err != nil || !ran || out != "" {
			t.Errorf("run %s = %v, ran %v, stderr %q", args, err, ran, out)
		}
	}

	if want := []string{"seed", "sales", "stock"}; !slices.Equal(calls, want) {
		t.Errorf("calls %q, want %q", calls, want)
	}

	// -h lists them, the grouped ones under their group.
	_, _, out := run(t, &App{}, []string{"-h"}, cmds...)
	if !strings.Contains(out, "Commands:\n  schedule       Print the commands the platform runs on a timer, as JSON.\n  seed           Add demo rows.\n\nkey:\n  key generate   Write a new app key to .env.\n\ndb:\n  db migrate     Run pending migrations.\n  db status      List migrations: ran, pending or changed.\n\nreport:\n  report sales   Print the sales report.\n  report stock   Print the stock report.\n") {
		t.Errorf("-h stderr:\n%s", out)
	}

	// The group's own -h lists the group.
	for _, args := range []string{"report -h", "report --help"} {
		if err, _, out := run(t, &App{}, strings.Fields(args), cmds...); !errors.Is(err, errHelp) || out != reportUsage {
			t.Errorf("run %s = %v, stderr:\n%s", args, err, out)
		}
	}

	// The group alone or an unknown command in it is a usage error.
	for args, want := range map[string]string{"report": "velocity: bad usage: report needs a command", "report nope": `velocity: bad usage: unknown command "report nope"`} {
		err, _, out := run(t, &App{}, strings.Fields(args), cmds...)
		if err == nil || err.Error() != want || out != reportUsage {
			t.Errorf("run %s = %v, stderr:\n%s", args, err, out)
		}
	}
}

// TestCommandErrors checks that a command gets the app, that a usage error
// it returns writes its usage, and that any other error comes back as it
// is.
func TestCommandErrors(t *testing.T) {
	app := &App{}
	fail := Command{Name: "fail", Group: "job", Help: "Fail as asked.", Flags: []Flag{{Name: "usage"}}, Run: func(ctx context.Context, a *App, in Input) error {
		if a != app {
			t.Error("command got another app")
		}

		if in.Bool("usage") {
			return fmt.Errorf("%w: job fail cannot today", ErrUsage)
		}

		return errors.New("job: disk full")
	}}

	// A usage error writes the command's usage.
	err, _, out := run(t, app, []string{"job", "fail", "--usage"}, fail)
	if !errors.Is(err, ErrUsage) || out != "Usage:\n  shop job fail [--usage]\n\n  Fail as asked.\n\nFlags:\n  --usage      \n  -h, --help   Show this help.\n" {
		t.Errorf("usage error = %v, stderr %q", err, out)
	}

	// Any other error comes back as it is.
	err, _, out = run(t, app, []string{"job", "fail"}, fail)
	if err == nil || err.Error() != "job: disk full" || exitCode(err) != 1 || out != "" {
		t.Errorf("error = %v, stderr %q", err, out)
	}
}

// TestCommandsRefused checks that parse refuses commands it cannot run,
// before it runs anything.
func TestCommandsRefused(t *testing.T) {
	ok := func(context.Context, *App, Input) error { return nil }
	tests := []struct {
		cmds []Command
		err  string
	}{
		{[]Command{{Run: ok}}, `command "" has no name`},
		{[]Command{{Name: "two words", Run: ok}}, `command "two words" has a space or a leading "-"`},
		{[]Command{{Name: "x", Group: "my group", Run: ok}}, `command "my group x" has a space or a leading "-"`},
		{[]Command{{Name: "-v", Run: ok}}, `command "-v" has a space or a leading "-"`},
		{[]Command{{Name: "x"}}, `command "x" has no Run`},
		{[]Command{{Name: "x\x1b]0;pwned\a", Run: ok}}, `command "x\x1b]0;pwned\a" has a character usage cannot print, such as a control character`},
		{[]Command{{Name: "x", Group: "g\x00", Run: ok}}, `command "g\x00 x" has a character usage cannot print, such as a control character`},
		{[]Command{{Name: "x", Help: "h\x1b[2J", Run: ok}}, `command "x" has a character usage cannot print, such as a control character`},
		{[]Command{{Name: "generate", Group: "key", Run: ok}}, `command "key generate" clashes with a built-in command`},
		{[]Command{{Name: "x", Run: ok}, {Name: "x", Run: ok}}, `command "x" is given twice`},
		{[]Command{{Name: "report", Run: ok}, {Name: "x", Group: "report", Run: ok}}, `command "report" clashes with the group "report"`},
		{[]Command{{Name: "key", Run: ok}}, `command "key" clashes with the group "key"`},
		{[]Command{{Name: "x", Run: ok, Args: []Arg{{}}}}, `command "x" has an argument "" usage cannot show`},
		{[]Command{{Name: "x", Run: ok, Args: []Arg{{Name: "a b"}}}}, `command "x" has an argument "a b" usage cannot show`},
		{[]Command{{Name: "x", Run: ok, Args: []Arg{{Name: "a", Help: "\x1b"}}}}, `command "x" has an argument "a" usage cannot show`},
		{[]Command{{Name: "x", Run: ok, Args: []Arg{{Name: "a"}, {Name: "a"}}}}, `command "x" has the argument "a" twice`},
		{[]Command{{Name: "x", Run: ok, Args: []Arg{{Name: "a", Required: true, Default: "b"}}}}, `command "x" has a required argument "a" with a default`},
		{[]Command{{Name: "x", Run: ok, Args: []Arg{{Name: "a"}, {Name: "b", Required: true}}}}, `command "x" has a required argument "b" after an optional one`},
		{[]Command{{Name: "x", Run: ok, Flags: []Flag{{}}}}, `command "x" has a flag "" usage cannot show`},
		{[]Command{{Name: "x", Run: ok, Flags: []Flag{{Name: "a=b"}}}}, `command "x" has a flag "a=b" usage cannot show`},
		{[]Command{{Name: "x", Run: ok, Flags: []Flag{{Name: "-a"}}}}, `command "x" has a flag "-a" usage cannot show`},
		{[]Command{{Name: "x", Run: ok, Flags: []Flag{{Name: "help"}}}}, `command "x" has the flag --help, which is help's`},
		{[]Command{{Name: "x", Run: ok, Flags: []Flag{{Name: "h"}}}}, `command "x" has the flag --h, which is help's`},
		{[]Command{{Name: "x", Run: ok, Flags: []Flag{{Name: "a"}, {Name: "a"}}}}, `command "x" has the flag --a twice`},
		{[]Command{{Name: "x", Run: ok, Flags: []Flag{{Name: "a", Default: "b"}}}}, `command "x" has a default for --a, which takes no value`},
	}
	for _, tt := range tests {
		err, ran, out := run(t, &App{}, []string{"-h"}, tt.cmds...)
		if want := "velocity: bad command: " + tt.err; err == nil || err.Error() != want || exitCode(err) != 1 || ran || out != "" {
			t.Errorf("parse = %v, ran %v, stderr %q; want %q", err, ran, out, want)
		}
	}
}

// TestKey checks that key generate writes a fresh APP_KEY to .env and says
// so, and that key alone lists its group.
func TestKey(t *testing.T) {
	// Run in an empty folder with an old key and another line in .env.
	t.Chdir(t.TempDir())
	if err := os.WriteFile(".env", []byte("APP_KEY=old\nNAME=shop\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	out := fakeOut(t)
	if err, ran, stderr := run(t, &App{}, []string{"key", "generate"}); err != nil || !ran {
		t.Fatalf("key generate = %v, ran %v, stderr %q", err, ran, stderr)
	}

	if out.String() != "New APP_KEY written to .env\n" {
		t.Errorf("stdout = %q", out.String())
	}

	// The new key replaced the old one, crypt takes it, and NAME stays.
	data, err := os.ReadFile(".env")
	if err != nil {
		t.Fatal(err)
	}

	key, rest, _ := strings.Cut(string(data), "\n")
	value, ok := strings.CutPrefix(key, "APP_KEY=")
	if !ok || value == "old" || rest != "NAME=shop\n" {
		t.Fatalf(".env = %q", data)
	}

	if _, err := crypt.New(crypt.Config{Key: config.NewSecret(value)}); err != nil {
		t.Errorf("crypt.New(written key) = %v", err)
	}

	// key alone names no command: it lists the group.
	err, ran, stderr := run(t, &App{}, []string{"key"})
	if want := "velocity: bad usage: key needs a command"; err == nil || err.Error() != want || ran || !strings.Contains(stderr, "key:\n  key generate   Write a new app key to .env.\n") {
		t.Errorf("key = %v, ran %v, stderr %q; want %q and the group", err, ran, stderr, want)
	}
}

// TestKeyEnvTag checks that key generate writes the key AppKey's env tag
// names, and says which.
func TestKeyEnvTag(t *testing.T) {
	t.Chdir(t.TempDir())
	if err := os.WriteFile(".env", []byte("APP_KEY=keep\nSHOP_KEY=old\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	out := fakeOut(t)
	app := &App{keyEnv: envKey(reflect.ValueOf(struct {
		AppKey config.Secret `env:"SHOP_KEY"`
	}{}), "AppKey", "APP_KEY")}
	if err, ran, stderr := run(t, app, []string{"key", "generate"}); err != nil || !ran {
		t.Fatalf("key generate = %v, ran %v, stderr %q", err, ran, stderr)
	}

	data, _ := os.ReadFile(".env")
	first, key, _ := strings.Cut(strings.TrimSuffix(string(data), "\n"), "\n")
	value, ok := strings.CutPrefix(key, "SHOP_KEY=")
	if out.String() != "New SHOP_KEY written to .env\n" || first != "APP_KEY=keep" || !ok || value == "old" {
		t.Errorf("stdout %q, .env %q", out.String(), data)
	}
}

// TestKeyFails checks that key generate returns the error when .env cannot be
// written.
func TestKeyFails(t *testing.T) {
	// A folder named .env cannot be written as a file.
	t.Chdir(t.TempDir())
	if err := os.Mkdir(".env", 0o700); err != nil {
		t.Fatal(err)
	}

	if err, _, _ := run(t, &App{}, []string{"key", "generate"}); !errors.Is(err, config.ErrFile) {
		t.Errorf("key generate = %v, want config.ErrFile", err)
	}
}

// TestRun checks that Run runs the command the arguments name with the
// app, that SIGTERM ends its context, and that it then closes the app.
func TestRun(t *testing.T) {
	app, err := New(t.Context(), listenConfig(freeAddr(t)))
	if err != nil {
		t.Fatal(err)
	}

	started := make(chan struct{})
	app.Commands(Command{Name: "wait", Run: func(ctx context.Context, a *App, _ Input) error {
		if a != app {
			t.Error("command got another app")
		}

		close(started)
		<-ctx.Done()

		return ctx.Err()
	}})
	closes := 0
	app.OnClose(func() error { closes++; return nil })
	app.args = []string{"shop", "wait"}
	result := make(chan error, 1)
	go func() { result <- app.Run(t.Context()) }()

	select {
	case <-started:
	case <-time.After(10 * time.Second):
		t.Fatal("command never started")
	}

	signalSelf(t, syscall.SIGTERM)
	if err := waitListen(t, result); !errors.Is(err, context.Canceled) || closes != 1 {
		t.Errorf("Run = %v, closes %d; want context.Canceled, 1", err, closes)
	}
}

// TestRunServes checks that with no command Run serves until ctx ends, and
// that -h and bad usage close the app without serving.
func TestRunServes(t *testing.T) {
	// No command: Run serves; the serve setup cancels ctx, so it returns.
	app, err := New(t.Context(), listenConfig(freeAddr(t)))
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	served := false
	app.OnServe(func(context.Context) error { served = true; cancel(); return nil })
	app.args = []string{"shop"}
	if err := app.Run(ctx); err != nil || !served {
		t.Errorf("Run with no command = %v, served %v; want nil, true", err, served)
	}

	// -h and bad usage do not serve, and close the app.
	for args, want := range map[string]error{"-h": nil, "nope": ErrUsage} {
		app, err := New(t.Context(), listenConfig(freeAddr(t)))
		if err != nil {
			t.Fatal(err)
		}

		closes, served := 0, false
		app.OnClose(func() error { closes++; return nil })
		app.OnServe(func(context.Context) error { served = true; return nil })
		app.args = []string{"shop", args}
		captureStderr(t, func() { err = app.Run(t.Context()) })
		if !errors.Is(err, want) || (want == nil) != (err == nil) || closes != 1 || served {
			t.Errorf("Run %s = %v, closes %d, served %v; want %v, 1, false", args, err, closes, served, want)
		}
	}
}
