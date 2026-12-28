package velocity

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
	_ "time/tzdata"
)

// scheduled runs args on an app named shop with hello, the report group
// and entries, and returns the error, whether a command ran, and stdout.
func scheduled(t *testing.T, args []string, entries ...Entry) (err error, ran bool, out string) {
	t.Helper()
	var calls []string
	var got Input
	app := &App{name: "shop"}
	app.Schedule(entries...)
	buf := fakeOut(t)
	err, ran, _ = run(t, app, args, append(appCommands(&calls), hello(&got))...)

	return err, ran, buf.String()
}

// entries are a valid schedule: a grouped command with no options, a
// command with an argument and flags, a built-in, in a zone and not.
var entries = []Entry{
	{Name: "sales-daily", Cron: "15 3 * * *", Zone: "Europe/London", Command: []string{"report", "sales"}, Timeout: 10 * time.Minute},
	{Name: "greet", Cron: "*/30 * * * *", Command: []string{"hello", "--loud", "--times", "2", "Ali"}, Timeout: 90 * time.Second, Overlap: Allow},
	{Name: "a-key", Cron: "0 0 1 1 *", Command: []string{"key", "generate"}, Timeout: time.Second},
}

// scheduleJSON is what ./app schedule writes for entries, sorted by name.
const scheduleJSON = `{
  "version": 1,
  "velocity": "` + Version + `",
  "app": "shop",
  "entries": [
    {
      "name": "a-key",
      "command": "key generate",
      "argv": [
        "key",
        "generate"
      ],
      "cron": "0 0 1 1 *",
      "timezone": "UTC",
      "timeout_seconds": 1,
      "overlap": "skip"
    },
    {
      "name": "greet",
      "command": "hello",
      "argv": [
        "hello",
        "--loud",
        "--times",
        "2",
        "Ali"
      ],
      "cron": "*/30 * * * *",
      "timezone": "UTC",
      "timeout_seconds": 90,
      "overlap": "allow"
    },
    {
      "name": "sales-daily",
      "command": "report sales",
      "argv": [
        "report",
        "sales"
      ],
      "cron": "15 3 * * *",
      "timezone": "Europe/London",
      "timeout_seconds": 600,
      "overlap": "skip"
    }
  ]
}
`

// TestScheduleList checks that ./app schedule writes the entries as JSON
// version 1, sorted by name, and an empty list for an app without any.
func TestScheduleList(t *testing.T) {
	err, ran, out := scheduled(t, []string{"schedule"}, entries...)
	if err != nil || !ran || out != scheduleJSON {
		t.Errorf("schedule = %v, ran %v, stdout:\n%s\nwant:\n%s", err, ran, out, scheduleJSON)
	}

	// Without entries the list is empty, not null, and without a Name the
	// app field is left out.
	app := &App{}
	buf := fakeOut(t)
	want := "{\n  \"version\": 1,\n  \"velocity\": \"" + Version + "\",\n  \"entries\": []\n}\n"
	if err, _, _ := run(t, app, []string{"schedule"}); err != nil || buf.String() != want {
		t.Errorf("empty schedule = %v, stdout:\n%s\nwant:\n%s", err, buf.String(), want)
	}
}

// TestScheduleNext checks that --next N adds each entry's next N run
// times, in RFC 3339 with the zone's offset, counted from now.
func TestScheduleNext(t *testing.T) {
	old := now
	now = func() time.Time { return time.Date(2027, 3, 27, 12, 0, 0, 0, time.UTC) }
	t.Cleanup(func() { now = old })

	err, _, out := scheduled(t, []string{"schedule", "--next=2"}, entries[0])
	want := `"next": [
        "2027-03-28T03:15:00+01:00",
        "2027-03-29T03:15:00+01:00"
      ]`
	if err != nil || !strings.Contains(out, want) {
		t.Errorf("schedule --next=2 = %v, stdout:\n%s\nwant it to hold:\n%s", err, out, want)
	}

	// A count that is no number from 1 to 100 is a usage error.
	for _, v := range []string{"0", "101", "x", "-1"} {
		err, _, _ := scheduled(t, []string{"schedule", "--next=" + v}, entries...)
		if !errors.Is(err, ErrUsage) || !strings.Contains(err.Error(), "--next takes a number from 1 to 100") {
			t.Errorf("schedule --next=%s = %v, want a usage error", v, err)
		}
	}
}

// failWriter fails every write.
type failWriter struct{}

// Write returns an error.
func (failWriter) Write([]byte) (int, error) { return 0, errors.New("disk full") }

// TestScheduleWriteFails checks that a failed write is the command's error.
func TestScheduleWriteFails(t *testing.T) {
	old := commandOut
	commandOut = failWriter{}
	t.Cleanup(func() { commandOut = old })

	if err, _, _ := run(t, &App{}, []string{"schedule"}); err == nil || !strings.Contains(err.Error(), "disk full") {
		t.Errorf("schedule to a failing writer = %v, want disk full", err)
	}
}

// TestScheduleRefused checks that Run refuses a bad entry before it runs a
// command or serves, with errSchedule, which exits 1.
func TestScheduleRefused(t *testing.T) {
	ok := entries[0]
	with := func(f func(e *Entry)) []Entry {
		e := ok
		f(&e)
		return []Entry{e}
	}

	for _, c := range []struct {
		entries []Entry
		want    string
	}{
		{with(func(e *Entry) { e.Name = "" }), `entry "" has no name`},
		{with(func(e *Entry) { e.Name = "two words" }), `has a name with a space, a leading "-" or a control character`},
		{with(func(e *Entry) { e.Name = "-x" }), `has a name with a space`},
		{with(func(e *Entry) { e.Name = "bell\a" }), `has a name with a space`},
		{[]Entry{ok, ok}, `entry "sales-daily" is given twice`},
		{with(func(e *Entry) { e.Timeout = 0 }), `needs a Timeout of whole seconds above 0`},
		{with(func(e *Entry) { e.Timeout = -time.Second }), `needs a Timeout of whole seconds above 0`},
		{with(func(e *Entry) { e.Timeout = 1500 * time.Millisecond }), `needs a Timeout of whole seconds above 0`},
		{with(func(e *Entry) { e.Overlap = 7 }), `has an unknown Overlap 7`},
		{with(func(e *Entry) { e.Cron = "15 3 * *" }), `entry "sales-daily" has a bad spec: cron "15 3 * *" has 4 fields, want 5`},
		{with(func(e *Entry) { e.Zone = "Local" }), `zone Local differs from box to box`},
		{with(func(e *Entry) { e.Zone = "Mars/Olympus" }), `entry "sales-daily" has a bad spec: zone "Mars/Olympus" not found; import _ "time/tzdata" in the app`},
		{with(func(e *Entry) { e.Command = nil }), `names "", which is no command`},
		{with(func(e *Entry) { e.Command = []string{"report", "sale"} }), `names "report sale", which is no command`},
		{with(func(e *Entry) { e.Command = []string{"report"} }), `names "report", which is no command`},
		{with(func(e *Entry) { e.Command = []string{"hello", "--shout"} }), `has arguments its command refuses: hello has no flag --shout`},
		{with(func(e *Entry) { e.Command = []string{"hello", "a", "b"} }), `has arguments its command refuses: hello takes at most 1 argument`},
		{with(func(e *Entry) { e.Command = []string{"hello", "--help"} }), `asks for help, which runs no command`},
	} {
		// A command is not run, and with no command the app does not serve.
		for _, args := range [][]string{{"seed"}, {"schedule"}, nil} {
			err, ran, _ := scheduled(t, args, c.entries...)
			if !errors.Is(err, errSchedule) || errors.Is(err, ErrUsage) || exitCode(err) != 1 || ran || !strings.Contains(err.Error(), c.want) {
				t.Errorf("%v with %+v = %v, ran %v; want errSchedule with %q", args, c.entries, err, ran, c.want)
			}
		}
	}
}

// TestScheduleRun checks that Run refuses a bad entry before it serves,
// and closes the app.
func TestScheduleRun(t *testing.T) {
	app, err := New(t.Context(), listenConfig(freeAddr(t)))
	if err != nil {
		t.Fatal(err)
	}

	served := false
	app.OnServe(func(context.Context) error { served = true; return nil })
	app.args = []string{"shop"}
	app.Schedule(Entry{Name: "x", Cron: "* * * *", Command: []string{"key", "generate"}, Timeout: time.Second})
	if err := app.Run(t.Context()); !errors.Is(err, errSchedule) || served {
		t.Errorf("Run = %v, served %v; want errSchedule, not served", err, served)
	}

	select {
	case <-app.Done():
	default:
		t.Error("Run left the app open")
	}
}

// TestOverlapString checks the names of the overlap values.
func TestOverlapString(t *testing.T) {
	for o, want := range map[Overlap]string{Skip: "skip", Allow: "allow", 9: "Overlap(9)"} {
		if got := o.String(); got != want {
			t.Errorf("Overlap(%d).String() = %q, want %q", int(o), got, want)
		}
	}
}

// TestNewName checks that New keeps the app's Name for the schedule list.
func TestNewName(t *testing.T) {
	app, err := newApp(struct{ Name string }{"shop"})
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { app.Close() })
	if app.name != "shop" {
		t.Errorf("name = %q, want shop", app.name)
	}
}
