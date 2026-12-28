package velocity

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"go.vel.build/velocity/config"
	"go.vel.build/velocity/crypt"
	"go.vel.build/velocity/internal/probe"
	"go.vel.build/velocity/internal/registry"
	"go.vel.build/velocity/internal/tablefile"
)

// Command is a command Run runs when the program's arguments name it,
// such as ./app report sales.
type Command struct {
	// Name names the command, such as sales.
	Name string
	// Group, if set, is the group the command is in, such as report.
	Group string
	// Help is the line usage shows for the command.
	Help string
	// Args are the arguments the command takes, in order. With none, it
	// takes no arguments.
	Args []Arg
	// Flags are the flags the command takes. With none, it takes no flags.
	Flags []Flag
	// Run runs the command with the arguments and flags given. An error
	// that wraps ErrUsage writes the command's usage, and Exit ends the
	// program with 2 for it.
	Run func(ctx context.Context, app *App, in Input) error
}

// Arg is an argument a command takes, such as the name in ./app hello Ali.
type Arg struct {
	// Name names the argument in usage and Input.Arg.
	Name string
	// Help is the line usage shows for it.
	Help string
	// Default is its value when it is not given.
	Default string
	// Required makes it a usage error to leave it out. Required arguments
	// come before the others.
	Required bool
}

// Flag is a flag a command takes, such as --loud, or --days=30 when it
// takes a value.
type Flag struct {
	// Name names the flag without its dashes, such as loud.
	Name string
	// Help is the line usage shows for it.
	Help string
	// Value makes it take a value, as --days=30 or --days 30. In the
	// spaced form the value cannot start with "-"; use --name=-1 for that.
	// Without it, the flag is on or off.
	Value bool
	// Default is the value of a flag that takes one when it is not given.
	Default string
}

// Input is the arguments and flags a command was given, as its Args and
// Flags declare them, and where it writes.
type Input struct {
	// Out is where the command writes its results: stdout.
	Out io.Writer
	// cmd is the command, whose Args and Flags name what Input holds.
	cmd *Command
	// args are the arguments by name, defaults filled in.
	args map[string]string
	// flags are the flags given or defaulted, by name; an on flag is "".
	flags map[string]string
}

// Arg returns the argument name, or its default when it was not given. It
// panics when the command declares no such argument.
func (in Input) Arg(name string) string {
	if !slices.ContainsFunc(in.cmd.Args, func(a Arg) bool { return a.Name == name }) {
		panic(fmt.Sprintf("velocity: command %q has no argument %q", in.cmd.label(), name))
	}

	return in.args[name]
}

// Bool reports whether the flag name was given. It panics when the command
// declares no such flag, or when the flag takes a value.
func (in Input) Bool(name string) bool {
	in.flag(name, false)
	_, ok := in.flags[name]

	return ok
}

// String returns the value of the flag name, or its default when it was not
// given. It panics when the command declares no such flag, or when the flag
// takes no value.
func (in Input) String(name string) string {
	in.flag(name, true)

	return in.flags[name]
}

// flag panics unless the command declares the flag name, taking a value or
// not as value says.
func (in Input) flag(name string, value bool) {
	i := slices.IndexFunc(in.cmd.Flags, func(f Flag) bool { return f.Name == name })
	switch {
	case i < 0:
		panic(fmt.Sprintf("velocity: command %q has no flag --%s", in.cmd.label(), name))
	case in.cmd.Flags[i].Value != value && value:
		panic(fmt.Sprintf("velocity: flag --%s of %q takes no value; use Bool", name, in.cmd.label()))
	case in.cmd.Flags[i].Value != value:
		panic(fmt.Sprintf("velocity: flag --%s of %q takes a value; use String", name, in.cmd.label()))
	}
}

// Commands adds commands Run runs when the program's arguments name them,
// in the order given.
func (a *App) Commands(cmds ...Command) { a.commands = append(a.commands, cmds...) }

// label is the command as the program's arguments name it, such as db
// migrate.
func (c *Command) label() string { return strings.TrimSpace(c.Group + " " + c.Name) }

// builtins are the built-in commands.
var builtins = []Command{
	{Group: "key", Name: "generate", Help: "Write a new app key to .env.", Run: writeKey},
	{Group: "db", Name: "migrate", Help: "Run pending migrations.", Run: dbMigrate},
	{Group: "db", Name: "status", Help: "List migrations: ran, pending or changed.", Run: dbStatus},
	{
		Name: "schedule", Help: "Print the commands the platform runs on a timer, as JSON.",
		Flags: []Flag{{Name: "next", Help: "Add each entry's next N run times.", Value: true}},
		Run:   writeSchedule,
	},
}

// errHelp is what parse returns after writing the usage for -h.
var errHelp = errors.New("velocity: help")

// errCommand is the error, wrapped, for a command the app declares in a way
// Run cannot run: a bug in the code, not in the arguments, so Exit ends the
// program with 1 for it.
var errCommand = errors.New("velocity: bad command")

// commandLine is the program's arguments and the commands they can name.
type commandLine struct {
	// name is the program's name; it heads the usage.
	name string
	// args are the arguments after the name.
	args []string
	// commands are the built-in ones, then the app's.
	commands []Command
	// groups are the groups of the commands.
	groups []string
}

// parse returns a func that runs the command the program's arguments name,
// or nil for none. It writes the usage for -h, which it returns as errHelp,
// and for bad arguments. A command without a name or Run, with a name or
// group that has a space, a leading "-" or a character usage cannot print,
// that clashes with another, or with Args or Flags it cannot parse by, is
// errCommand, a code bug that exits 1; so is a schedule entry it refuses,
// as errSchedule.
func (a *App) parse() (func(context.Context) error, error) {
	// The program's name heads the usage. It comes from outside, so it is
	// quoted when it holds a character that could drive the terminal.
	args := a.args
	if args == nil {
		args = os.Args
	}

	cl := &commandLine{name: "app"}
	if len(args) > 0 {
		cl.name, cl.args = filepath.Base(args[0]), args[1:]
	}

	if !printable(cl.name) {
		cl.name = strconv.Quote(cl.name)
	}

	// Add the app's commands to the built-in ones, then check the schedule
	// against them.
	if err := cl.build(a.commands); err != nil {
		return nil, err
	}

	if err := cl.plan(a); err != nil {
		return nil, err
	}

	// A group's name comes before its command's.
	group, rest := "", cl.args
	if len(rest) > 0 && slices.Contains(cl.groups, rest[0]) {
		group, rest = rest[0], rest[1:]
	}

	// A command parses what follows its name by its Args and Flags.
	if cmd := cl.find(group, rest); cmd != nil {
		in, err := cmd.input(rest[1:])
		if err != nil {
			cl.commandUsage(cmd)
			return nil, err
		}

		return func(ctx context.Context) error { return cl.run(ctx, a, cmd, in) }, nil
	}

	// Look for help in the flags, which end at "--".
	flags := cl.args
	if i := slices.Index(flags, "--"); i >= 0 {
		flags = flags[:i]
	}

	// Find the reason there is no command to run.
	var err error
	switch {
	case slices.ContainsFunc(flags, isHelp):
		cl.usage(group)
		return nil, errHelp
	case len(cl.args) == 0:
		return nil, nil
	case len(rest) == 0:
		err = fmt.Errorf("%w: %s needs a command", ErrUsage, group)
	default:
		err = fmt.Errorf("%w: unknown command %q", ErrUsage, strings.TrimSpace(group+" "+rest[0]))
	}

	cl.usage(group)

	return nil, err
}

// run runs cmd with in. An error that wraps ErrUsage writes cmd's usage.
// One for a missing table comes with the message that names the fix. When
// tracing is on, the command is a trace: its own, or the one
// TRACEPARENT and TRACESTATE name. It emits CommandStarted and
// CommandFinished.
func (cl *commandLine) run(ctx context.Context, a *App, cmd *Command, in Input) error {
	// Start the command's trace when tracing is on.
	ctx, root := probe.Begin(ctx, probe.SourceOf(a.tracer), probe.Command, os.Getenv("TRACEPARENT"), os.Getenv("TRACESTATE"))
	if root.Valid() {
		root.Command(cmd.label())
	}

	// Run it between its events, then end the trace.
	start := time.Now()
	if commandStarted.On() {
		commandStarted.Emit(ctx, CommandStarted{Name: cmd.label()})
	}

	a.start()
	err := cmd.Run(ctx, a, in)

	// A table or column that is missing gets the message that names the fix; db
	// migrate is that fix, so its error stays as it is.
	if cmd.Group != "db" && tablefile.Missing(err) {
		err = errors.Join(a.checkTables(ctx), err)
	}

	root.End("", 0, probe.CodeOf(err))
	if commandFinished.On() {
		commandFinished.Emit(ctx, CommandFinished{Name: cmd.label(), Duration: time.Since(start), Error: probe.ErrorKind(err)})
	}

	if errors.Is(err, ErrUsage) {
		cl.commandUsage(cmd)
	}

	return err
}

// input parses args, what follows the command's name, by its Args and
// Flags. -h or --help before any "--" returns errHelp.
func (c *Command) input(args []string) (Input, error) {
	in := Input{Out: commandOut, cmd: c, args: map[string]string{}, flags: map[string]string{}}

	// Help wins over anything else before "--".
	flags := args
	if i := slices.Index(flags, "--"); i >= 0 {
		flags = flags[:i]
	}

	if slices.ContainsFunc(flags, isHelp) {
		return in, errHelp
	}

	// Sort the flags from the arguments, those by name from those by place;
	// after "--" all are by place.
	var given []string
	byName := map[string]*string{}
	for i := 0; i < len(args); i++ {
		arg := args[i]
		switch {
		case arg == "--":
			given = append(given, args[i+1:]...)
			i = len(args)
		case strings.HasPrefix(arg, "--"):
			// A flag the command declares, with its value if it takes one.
			name, value, hasValue := strings.Cut(arg[2:], "=")
			f := c.findFlag(name)
			switch {
			case f == nil:
				return in, fmt.Errorf("%w: %s has no flag --%s", ErrUsage, c.label(), name)
			case !f.Value && hasValue:
				return in, fmt.Errorf("%w: --%s of %s takes no value", ErrUsage, name, c.label())
			case f.Value && !hasValue && i+1 < len(args) && !strings.HasPrefix(args[i+1], "-"):
				i++
				value = args[i]
			case f.Value && !hasValue:
				return in, fmt.Errorf("%w: --%s of %s needs a value", ErrUsage, name, c.label())
			}

			in.flags[name] = value
		case len(arg) > 1 && strings.HasPrefix(arg, "-"):
			return in, fmt.Errorf("%w: %s has no flag %s", ErrUsage, c.label(), arg)
		default:
			// name=value gives an argument by name; another word, by place.
			name, value, named := strings.Cut(arg, "=")
			switch {
			case !named || name == "" || !plain(name):
				given = append(given, arg)
			case !slices.ContainsFunc(c.Args, func(a Arg) bool { return a.Name == name }):
				return in, fmt.Errorf("%w: %s has no argument %q", ErrUsage, c.label(), name)
			case byName[name] != nil:
				return in, fmt.Errorf("%w: %s got %s twice", ErrUsage, c.label(), name)
			default:
				byName[name] = &value
			}
		}
	}

	// Match the arguments to the declared ones: those not given by name take
	// the words given by place, in order.
	free := 0
	for _, a := range c.Args {
		if byName[a.Name] == nil {
			free++
		}
	}

	if len(given) > free {
		noun, more := "arguments", ""
		if free == 1 {
			noun = "argument"
		}

		if free < len(c.Args) {
			more = "more "
		}

		if free == 0 {
			return in, fmt.Errorf("%w: %s takes no %s%s, got %q", ErrUsage, c.label(), more, "arguments", given[0])
		}

		return in, fmt.Errorf("%w: %s takes at most %d %s%s, got %q", ErrUsage, c.label(), free, more, noun, given[free])
	}

	for _, a := range c.Args {
		switch {
		case byName[a.Name] != nil:
			in.args[a.Name] = *byName[a.Name]
		case len(given) > 0:
			in.args[a.Name], given = given[0], given[1:]
		case a.Required:
			return in, fmt.Errorf("%w: %s needs <%s>", ErrUsage, c.label(), a.Name)
		default:
			in.args[a.Name] = a.Default
		}
	}

	// Fill in the defaults of value flags not given.
	for _, f := range c.Flags {
		if _, ok := in.flags[f.Name]; !ok && f.Value {
			in.flags[f.Name] = f.Default
		}
	}

	return in, nil
}

// findFlag returns the flag name the command declares, or nil.
func (c *Command) findFlag(name string) *Flag {
	i := slices.IndexFunc(c.Flags, func(f Flag) bool { return f.Name == name })
	if i < 0 {
		return nil
	}

	return &c.Flags[i]
}

// find returns the command of group that args names first, or nil.
func (cl *commandLine) find(group string, args []string) *Command {
	i := slices.IndexFunc(cl.commands, func(c Command) bool {
		return len(args) > 0 && c.Group == group && c.Name == args[0]
	})
	if i < 0 {
		return nil
	}

	return &cl.commands[i]
}

// build adds cmds to the built-in commands, or refuses the first it cannot
// run.
func (cl *commandLine) build(cmds []Command) error {
	// Start with the built-in commands and their groups.
	for _, c := range builtins {
		cl.add(c)
	}

	// Check each of the app's, then add it.
	for _, c := range cmds {
		// Check the command on its own.
		label := c.label()
		var why string
		taken := cl.find(c.Group, []string{c.Name}) != nil
		switch {
		case c.Name == "":
			why = "has no name"
		case !plain(c.Name) || c.Group != "" && !plain(c.Group):
			why = `has a space or a leading "-"`
		case !printable(c.Name + c.Group + c.Help):
			why = "has a character usage cannot print, such as a control character"
		case c.Run == nil:
			why = "has no Run"
		case taken && slices.ContainsFunc(builtins, func(b Command) bool { return b.label() == label }):
			why = "clashes with a built-in command"
		case taken:
			why = "is given twice"
		default:
			why = c.checkInputs()
		}

		if why != "" {
			return fmt.Errorf("%w: command %q %s", errCommand, label, why)
		}

		cl.add(c)
	}

	// A group and a command without one cannot share a name.
	for _, c := range cl.commands {
		if c.Group == "" && slices.Contains(cl.groups, c.Name) {
			return fmt.Errorf("%w: command %q clashes with the group %q", errCommand, c.Name, c.Name)
		}
	}

	return nil
}

// add adds c, and its group when new.
func (cl *commandLine) add(c Command) {
	if c.Group != "" && !slices.Contains(cl.groups, c.Group) {
		cl.groups = append(cl.groups, c.Group)
	}

	cl.commands = append(cl.commands, c)
}

// checkInputs returns why the command's Args or Flags cannot be parsed by,
// or "".
func (c *Command) checkInputs() string {
	var names []string
	optional := false
	for _, a := range c.Args {
		switch {
		case a.Name == "" || !plain(a.Name) || !printable(a.Name+a.Help+a.Default):
			return fmt.Sprintf("has an argument %q usage cannot show", a.Name)
		case slices.Contains(names, a.Name):
			return fmt.Sprintf("has the argument %q twice", a.Name)
		case a.Required && a.Default != "":
			return fmt.Sprintf("has a required argument %q with a default", a.Name)
		case a.Required && optional:
			return fmt.Sprintf("has a required argument %q after an optional one", a.Name)
		}

		names = append(names, a.Name)
		optional = optional || !a.Required
	}

	names = nil
	for _, f := range c.Flags {
		switch {
		case f.Name == "" || !plain(f.Name) || strings.Contains(f.Name, "=") || !printable(f.Name+f.Help+f.Default):
			return fmt.Sprintf("has a flag %q usage cannot show", f.Name)
		case f.Name == "h" || f.Name == "help":
			return fmt.Sprintf("has the flag --%s, which is help's", f.Name)
		case slices.Contains(names, f.Name):
			return fmt.Sprintf("has the flag --%s twice", f.Name)
		case !f.Value && f.Default != "":
			return fmt.Sprintf("has a default for --%s, which takes no value", f.Name)
		}

		names = append(names, f.Name)
	}

	return ""
}

// plain reports whether s can name a command: no space, no leading "-".
func plain(s string) bool {
	return !strings.HasPrefix(s, "-") && !strings.ContainsFunc(s, unicode.IsSpace)
}

// printable reports whether usage can show s as it is: no control
// characters, which could drive the terminal.
func printable(s string) bool {
	return !strings.ContainsFunc(s, func(r rune) bool { return !unicode.IsPrint(r) })
}

// writeKey writes a fresh key to the line of .env AppKey is loaded from: its
// env tag, else APP_KEY. Sessions and links sealed with the old key stop
// opening.
func writeKey(_ context.Context, app *App, in Input) error {
	key := cmp.Or(app.keyEnv, "APP_KEY")
	path, err := config.WriteEnv(key, crypt.NewKey())
	if err != nil {
		return err
	}

	fmt.Fprintf(in.Out, "New %s written to %s\n", key, path)

	return nil
}

// isHelp reports whether arg asks for the usage.
func isHelp(arg string) bool {
	return arg == "-h" || arg == "--help"
}

// usage writes how to run the program, its commands under their group's
// heading and the drivers of each service, to stderr. With a group, it lists
// that group alone.
func (cl *commandLine) usage(group string) {
	// Line the summaries up past the longest name shown.
	width := len("-h, --help") + 3
	for _, c := range cl.commands {
		if group == "" || c.Group == group {
			width = max(width, len(c.label())+3)
		}
	}

	// The commands without a group head the list, when there are any.
	if group == "" {
		fmt.Fprintf(stderr, "Usage:\n  %s [command] [flags]\n\n  With no command, %s starts the web server.\n", cl.name, cl.name)
		if slices.ContainsFunc(cl.commands, func(c Command) bool { return c.Group == "" }) {
			fmt.Fprintf(stderr, "\nCommands:\n")
			cl.writeGroup("", width)
		}

		for _, g := range cl.groups {
			fmt.Fprintf(stderr, "\n%s:\n", g)
			cl.writeGroup(g, width)
		}

		// Then each linked service and the drivers the binary registers.
		fmt.Fprintf(stderr, "\nDrivers:\n")
		for _, svc := range registry.All() {
			fmt.Fprintf(stderr, "  %-*s%s\n", width, svc.Name, cmp.Or(strings.Join(svc.Drivers, ", "), "none"))
		}
	} else {
		fmt.Fprintf(stderr, "Usage:\n  %s %s <command> [flags]\n\n%s:\n", cl.name, group, group)
		cl.writeGroup(group, width)
	}

	fmt.Fprintf(stderr, "\nFlags:\n  %-*s%s\n", width, "-h, --help", "Show this help.")
}

// writeGroup writes a line for each command of group to stderr, the
// summaries at width.
func (cl *commandLine) writeGroup(group string, width int) {
	for _, c := range cl.commands {
		if c.Group == group {
			fmt.Fprintf(stderr, "  %-*s%s\n", width, c.label(), c.Help)
		}
	}
}

// commandUsage writes how to run cmd, its arguments and its flags, to
// stderr.
func (cl *commandLine) commandUsage(cmd *Command) {
	// The line shows the flags, then the arguments: <name> when required.
	line := []string{cl.name, cmd.label()}
	for _, f := range cmd.Flags {
		if f.Value {
			line = append(line, fmt.Sprintf("[--%s=<%s>]", f.Name, f.Name))
		} else {
			line = append(line, "[--"+f.Name+"]")
		}
	}

	for _, a := range cmd.Args {
		if a.Required {
			line = append(line, "<"+a.Name+">")
		} else {
			line = append(line, "["+a.Name+"]")
		}
	}

	fmt.Fprintf(stderr, "Usage:\n  %s\n\n  %s\n", strings.Join(line, " "), cmd.Help)

	// Line the help up past the longest name shown.
	width := len("-h, --help") + 3
	for _, a := range cmd.Args {
		width = max(width, len(a.Name)+3)
	}

	for _, f := range cmd.Flags {
		width = max(width, len(f.Name)+5)
	}

	// Then each argument and flag, with its default.
	if len(cmd.Args) > 0 {
		fmt.Fprintf(stderr, "\nArguments, by place or as name=value:\n")
		for _, a := range cmd.Args {
			fmt.Fprintf(stderr, "  %-*s%s\n", width, a.Name, withDefault(a.Help, a.Default))
		}
	}

	fmt.Fprintf(stderr, "\nFlags:\n")
	for _, f := range cmd.Flags {
		fmt.Fprintf(stderr, "  %-*s%s\n", width, "--"+f.Name, withDefault(f.Help, f.Default))
	}

	fmt.Fprintf(stderr, "  %-*s%s\n", width, "-h, --help", "Show this help.")
}

// withDefault returns help with the default after it, when there is one.
func withDefault(help, def string) string {
	if def == "" {
		return help
	}

	return strings.TrimSpace(help + " (default: " + def + ")")
}
