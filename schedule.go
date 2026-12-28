package velocity

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.vel.build/velocity/schedule"
)

// Entry is one command the platform runs on a timer. ./app schedule lists
// the entries as JSON for the platform to read; the app runs no timer.
type Entry struct {
	// Name names the entry, such as send-digest. It is the platform's key for
	// the entry's history and its overlap lock, so renaming it starts both
	// anew.
	Name string
	// Cron is when it runs, a 5-field crontab spec such as 15 3 * * *, as
	// package schedule reads it.
	Cron string
	// Zone is the IANA time zone Cron is read in, such as Europe/London; ""
	// is UTC. An app that names a zone imports time/tzdata, so the zone loads
	// on a box without zone files.
	Zone string
	// Command is what follows ./app, such as []string{"digest", "send"}: a
	// command of the app and the arguments and flags it takes.
	Command []string
	// Timeout is the longest a run may take, in whole seconds; the platform
	// stops the run after it.
	Timeout time.Duration
	// Overlap is what the platform does when a tick comes while the last run
	// still runs.
	Overlap Overlap
}

// Overlap is what the platform does when a tick comes while the entry's
// last run still runs.
type Overlap int

const (
	// Skip skips the tick. It is the zero value.
	Skip Overlap = iota
	// Allow starts another run beside the last.
	Allow
)

// String returns the overlap as the JSON writes it: skip or allow.
func (o Overlap) String() string {
	switch o {
	case Skip:
		return "skip"
	case Allow:
		return "allow"
	}

	return "Overlap(" + strconv.Itoa(int(o)) + ")"
}

// Schedule adds entries the platform runs on a timer, in the order given.
// Run refuses them, before it serves or runs a command, when one names no
// command of the app or arguments its command refuses, has a bad Cron or
// Zone, a name that is empty, has a space or a leading "-", or is given
// twice, a Timeout that is not whole seconds above 0, or an unknown Overlap.
func (a *App) Schedule(entries ...Entry) { a.schedule = append(a.schedule, entries...) }

// errSchedule is the error, wrapped, for an entry Run cannot list: a bug in
// the code, so Exit ends the program with 1 for it.
var errSchedule = errors.New("velocity: bad schedule")

// planned is an entry Run has checked.
type planned struct {
	Entry
	// label is its command as usage names it, such as digest send.
	label string
	// spec is its Cron read in its Zone.
	spec schedule.Spec
}

// plan checks the app's entries against the commands and keeps them, or
// refuses the first it cannot list.
func (cl *commandLine) plan(a *App) error {
	a.planned = nil
	for _, e := range a.schedule {
		p, why := cl.check(e, a.planned)
		if why != "" {
			return fmt.Errorf("%w: entry %q %s", errSchedule, e.Name, why)
		}

		a.planned = append(a.planned, p)
	}

	return nil
}

// check returns e checked, or why it cannot be listed beside done.
func (cl *commandLine) check(e Entry, done []planned) (planned, string) {
	// Check the name, the timeout and the overlap.
	switch {
	case e.Name == "":
		return planned{}, "has no name"
	case !plain(e.Name) || !printable(e.Name):
		return planned{}, `has a name with a space, a leading "-" or a control character`
	case slices.ContainsFunc(done, func(p planned) bool { return p.Name == e.Name }):
		return planned{}, "is given twice"
	case e.Timeout <= 0 || e.Timeout%time.Second != 0:
		return planned{}, "needs a Timeout of whole seconds above 0"
	case e.Overlap != Skip && e.Overlap != Allow:
		return planned{}, fmt.Sprintf("has an unknown Overlap %d", int(e.Overlap))
	}

	// Read the spec in its zone.
	spec, err := schedule.Parse(e.Cron, e.Zone)
	if err != nil {
		return planned{}, "has a bad spec: " + strings.TrimPrefix(err.Error(), schedule.ErrSpec.Error()+": ")
	}

	// Find the command, a group's name first, as parse does.
	group, rest := "", e.Command
	if len(rest) > 0 && slices.Contains(cl.groups, rest[0]) {
		group, rest = rest[0], rest[1:]
	}

	cmd := cl.find(group, rest)
	if cmd == nil {
		return planned{}, fmt.Sprintf("names %q, which is no command", strings.Join(e.Command, " "))
	}

	// Its command must take the arguments and flags given.
	if _, err := cmd.input(rest[1:]); errors.Is(err, errHelp) {
		return planned{}, "asks for help, which runs no command"
	} else if err != nil {
		return planned{}, "has arguments its command refuses: " + strings.TrimPrefix(err.Error(), ErrUsage.Error()+": ")
	}

	return planned{Entry: e, label: cmd.label(), spec: spec}, ""
}

// now is the clock --next counts from. Tests replace it.
var now = time.Now

// list is the JSON ./app schedule writes.
type list struct {
	Version  int         `json:"version"`
	Velocity string      `json:"velocity"`
	App      string      `json:"app,omitzero"`
	Entries  []listEntry `json:"entries"`
}

// listEntry is an entry in the JSON.
type listEntry struct {
	Name           string   `json:"name"`
	Command        string   `json:"command"`
	Argv           []string `json:"argv"`
	Cron           string   `json:"cron"`
	Timezone       string   `json:"timezone"`
	TimeoutSeconds int64    `json:"timeout_seconds"`
	Overlap        string   `json:"overlap"`
	Next           []string `json:"next,omitzero"`
}

// maxNext is the most run times --next lists for an entry.
const maxNext = 100

// writeSchedule writes the app's entries, sorted by name, as JSON version 1
// to stdout; --next N adds each entry's next N run times in RFC 3339.
func writeSchedule(_ context.Context, app *App, in Input) error {
	// Read how many run times to list.
	n := 0
	if v := in.String("next"); v != "" {
		var err error
		if n, err = strconv.Atoi(v); err != nil || n < 1 || n > maxNext {
			return fmt.Errorf("%w: --next takes a number from 1 to %d, got %q", ErrUsage, maxNext, v)
		}
	}

	// List the entries by name.
	out := list{Version: 1, Velocity: Version, App: app.name, Entries: []listEntry{}}
	from := now()
	for _, p := range app.planned {
		e := listEntry{
			Name:           p.Name,
			Command:        p.label,
			Argv:           slices.Clone(p.Command),
			Cron:           p.Cron,
			Timezone:       cmp.Or(p.Zone, "UTC"),
			TimeoutSeconds: int64(p.Timeout / time.Second),
			Overlap:        p.Overlap.String(),
		}

		// Add the next run times.
		next := from
		for range n {
			next = p.spec.Next(next)
			e.Next = append(e.Next, next.Format(time.RFC3339))
		}

		out.Entries = append(out.Entries, e)
	}

	slices.SortFunc(out.Entries, func(a, b listEntry) int { return cmp.Compare(a.Name, b.Name) })

	// Write it, indented for review.
	enc := json.NewEncoder(in.Out)
	enc.SetIndent("", "  ")

	return enc.Encode(out)
}
