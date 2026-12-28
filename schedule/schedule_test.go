package schedule

import (
	"errors"
	"strings"
	"testing"
	"time"
	_ "time/tzdata"
)

// at parses an RFC 3339 time or fails the test.
func at(t testing.TB, s string) time.Time {
	t.Helper()
	v, err := time.Parse(time.RFC3339, s)
	if err != nil {
		t.Fatal(err)
	}

	return v
}

// must parses spec in zone or fails the test.
func must(t testing.TB, spec, zone string) Spec {
	t.Helper()
	s, err := Parse(spec, zone)
	if err != nil {
		t.Fatal(err)
	}

	return s
}

// runsAfter returns the n times spec in zone runs after from, in RFC 3339 UTC.
func runsAfter(t *testing.T, spec, zone, from string, n int) []string {
	t.Helper()
	s := must(t, spec, zone)
	next := at(t, from)
	var out []string
	for range n {
		next = s.Next(next)
		out = append(out, next.UTC().Format(time.RFC3339))
	}

	return out
}

// TestNext checks the runs of plain specs, the POSIX day rule and leap days.
func TestNext(t *testing.T) {
	for _, c := range []struct {
		name, spec, zone, from string
		want                   []string
	}{
		{"every minute", "* * * * *", "", "2027-01-01T00:00:00Z",
			[]string{"2027-01-01T00:01:00Z", "2027-01-01T00:02:00Z"}},
		{"after is not a run", "15 3 * * *", "", "2027-01-01T03:15:00Z",
			[]string{"2027-01-02T03:15:00Z"}},
		{"a second into the run", "15 3 * * *", "", "2027-01-01T03:14:59.5Z",
			[]string{"2027-01-01T03:15:00Z", "2027-01-02T03:15:00Z"}},
		{"steps and lists", "0-30/15,45 9 * * *", "", "2027-01-01T09:20:00Z",
			[]string{"2027-01-01T09:30:00Z", "2027-01-01T09:45:00Z", "2027-01-02T09:00:00Z"}},
		{"star step hour", "0 */6 * * *", "", "2027-01-01T05:00:00Z",
			[]string{"2027-01-01T06:00:00Z", "2027-01-01T12:00:00Z"}},
		{"either day when both are restricted", "0 3 1 * 1", "", "2027-02-26T00:00:00Z",
			[]string{"2027-03-01T03:00:00Z", "2027-03-08T03:00:00Z", "2027-03-15T03:00:00Z"}},
		{"both days when one starts with star", "0 0 */2 * 1", "", "2027-03-01T00:00:00Z",
			[]string{"2027-03-15T00:00:00Z", "2027-03-29T00:00:00Z"}},
		{"weekday only", "0 0 * * 0", "", "2027-03-01T00:00:00Z",
			[]string{"2027-03-07T00:00:00Z"}},
		{"leap day", "0 0 29 2 *", "", "2027-01-01T00:00:00Z",
			[]string{"2028-02-29T00:00:00Z", "2032-02-29T00:00:00Z"}},
		{"month list rolls the year", "0 0 1 1,7 *", "", "2027-07-01T00:00:00Z",
			[]string{"2028-01-01T00:00:00Z", "2028-07-01T00:00:00Z"}},
		{"zone without changes", "0 9 * * *", "Asia/Tokyo", "2027-01-01T00:00:00Z",
			[]string{"2027-01-02T00:00:00Z"}},
	} {
		if got := runsAfter(t, c.spec, c.zone, c.from, len(c.want)); strings.Join(got, " ") != strings.Join(c.want, " ") {
			t.Errorf("%s: %s after %s = %v, want %v", c.name, c.spec, c.from, got, c.want)
		}
	}
}

// TestNextDST checks the gaps and repeats of the clocks changing: a fixed
// time runs once, at the gap's end or at the first of two; a wild spec
// follows real time.
func TestNextDST(t *testing.T) {
	for _, c := range []struct {
		name, spec, zone, from string
		want                   []string
	}{
		// London 2027: 01:00 GMT becomes 02:00 BST on 28 March (01:00Z).
		{"London gap, fixed time runs at its end", "30 1 * * *", "Europe/London", "2027-03-27T12:00:00Z",
			[]string{"2027-03-28T01:00:00Z", "2027-03-29T00:30:00Z"}},
		{"London gap, fixed hour on the hour", "0 1 * * *", "Europe/London", "2027-03-27T12:00:00Z",
			[]string{"2027-03-28T01:00:00Z", "2027-03-29T00:00:00Z"}},
		{"London gap, two fixed times run once", "0,30 1 * * *", "Europe/London", "2027-03-27T12:00:00Z",
			[]string{"2027-03-28T01:00:00Z", "2027-03-29T00:00:00Z"}},
		{"London gap, a fixed time and the gap's end run once", "0 1,2 * * *", "Europe/London", "2027-03-27T12:00:00Z",
			[]string{"2027-03-28T01:00:00Z", "2027-03-29T00:00:00Z"}},
		{"London gap, wild minute skips it", "*/30 * * * *", "Europe/London", "2027-03-28T00:15:00Z",
			[]string{"2027-03-28T00:30:00Z", "2027-03-28T01:00:00Z", "2027-03-28T01:30:00Z"}},
		{"London gap, wild hour skips it", "15 * * * *", "Europe/London", "2027-03-28T00:30:00Z",
			[]string{"2027-03-28T01:15:00Z", "2027-03-28T02:15:00Z"}},
		// London 2027: 02:00 BST becomes 01:00 GMT on 31 October (01:00Z).
		{"London repeat, fixed time runs at the first", "30 1 * * *", "Europe/London", "2027-10-30T12:00:00Z",
			[]string{"2027-10-31T00:30:00Z", "2027-11-01T01:30:00Z"}},
		{"London repeat, from inside the second copy", "30 1 * * *", "Europe/London", "2027-10-31T01:10:00Z",
			[]string{"2027-11-01T01:30:00Z"}},
		{"London repeat, the hour after runs once", "0 2 * * *", "Europe/London", "2027-10-30T12:00:00Z",
			[]string{"2027-10-31T02:00:00Z", "2027-11-01T02:00:00Z"}},
		{"London repeat, wild minute runs in both copies", "*/30 * * * *", "Europe/London", "2027-10-31T00:10:00Z",
			[]string{"2027-10-31T00:30:00Z", "2027-10-31T01:00:00Z", "2027-10-31T01:30:00Z", "2027-10-31T02:00:00Z"}},
		{"London repeat, wild hour runs in both copies", "45 * * * *", "Europe/London", "2027-10-30T23:50:00Z",
			[]string{"2027-10-31T00:45:00Z", "2027-10-31T01:45:00Z", "2027-10-31T02:45:00Z"}},
		// New York 2027: 02:00 EST becomes 03:00 EDT on 14 March (07:00Z);
		// 02:00 EDT becomes 01:00 EST on 7 November (06:00Z).
		{"New York gap", "30 2 * * *", "America/New_York", "2027-03-13T12:00:00Z",
			[]string{"2027-03-14T07:00:00Z", "2027-03-15T06:30:00Z"}},
		{"New York repeat", "30 1 * * *", "America/New_York", "2027-11-06T12:00:00Z",
			[]string{"2027-11-07T05:30:00Z", "2027-11-08T06:30:00Z"}},
		// Lord Howe 2027: 02:00 +1030 becomes 02:30 +11 on 3 October (15:30Z).
		{"Lord Howe half-hour gap", "15 2 * * *", "Australia/Lord_Howe", "2027-10-02T00:00:00Z",
			[]string{"2027-10-02T15:30:00Z", "2027-10-03T15:15:00Z"}},
	} {
		if got := runsAfter(t, c.spec, c.zone, c.from, len(c.want)); strings.Join(got, " ") != strings.Join(c.want, " ") {
			t.Errorf("%s: %s after %s = %v, want %v", c.name, c.spec, c.from, got, c.want)
		}
	}
}

// TestNextZone checks that Next returns the time in the spec's zone.
func TestNextZone(t *testing.T) {
	got := must(t, "15 3 * * *", "Europe/London").Next(at(t, "2027-03-29T00:00:00Z"))
	if got.Format(time.RFC3339) != "2027-03-29T03:15:00+01:00" {
		t.Errorf("Next = %s, want 2027-03-29T03:15:00+01:00", got.Format(time.RFC3339))
	}
}

// TestNextNever checks that Next returns the zero Time for the zero Spec
// and for a spec that never runs.
func TestNextNever(t *testing.T) {
	from := at(t, "2027-01-01T00:00:00Z")
	if got := (Spec{}).Next(from); !got.IsZero() {
		t.Errorf("zero Spec Next = %v, want the zero Time", got)
	}

	if got := (Spec{loc: time.UTC}).Next(from); !got.IsZero() {
		t.Errorf("Spec without runs Next = %v, want the zero Time", got)
	}
}

// TestParseRefused checks that Parse refuses bad specs and zones with
// ErrSpec and says why.
func TestParseRefused(t *testing.T) {
	for _, c := range []struct{ spec, zone, want string }{
		{"* * * *", "", `has 4 fields, want 5`},
		{"0 * * * * *", "", `has 6 fields, want 5`},
		{"@daily", "", `has 1 fields, want 5`},
		{"60 * * * *", "", `minute 60 is out of range 0-59`},
		{"* 24 * * *", "", `hour 24 is out of range 0-23`},
		{"* * 0 * *", "", `day of month 0 is out of range 1-31`},
		{"* * * 13 *", "", `month 13 is out of range 1-12`},
		{"* * * * 7", "", `day of week 7 is out of range 0-6`},
		{"* * * JAN *", "", `month "JAN" is not a number`},
		{"* * * * MON", "", `day of week "MON" is not a number`},
		{"99999999999999999999 * * * *", "", `minute 99999999999999999999 is out of range 0-59`},
		{"5-1 * * * *", "", `minute "5-1": the range runs backwards`},
		{"x-5 * * * *", "", `minute "x" is not a number`},
		{"1-x * * * *", "", `minute "x" is not a number`},
		{"5/15 * * * *", "", `minute "5/15": a step needs * or a range`},
		{"*/0 * * * *", "", `minute "*/0": the step must be a whole number from 1`},
		{"*/x * * * *", "", `minute "*/x": the step must be a whole number from 1`},
		{"*/+5 * * * *", "", `minute "*/+5": the step must be a whole number from 1`},
		{"1,,2 * * * *", "", `minute "" is not a number`},
		{"1-59/9223372036854775807 * * * *", "", `minute "1-59/9223372036854775807": the step must be a whole number from 1 to 59`},
		{"*/60 * * * *", "", `minute "*/60": the step must be a whole number from 1 to 59`},
		{"0 0 * * */7", "", `day of week "*/7": the step must be a whole number from 1 to 6`},
		{"0 0 * * *" + strings.Repeat(" ", 252), "", `spec is 261 bytes, the most is 256`},
		{"0 0 30 2 *", "", `never runs: its months have none of its days`},
		{"0 0 31 4,6,9,11 *", "", `never runs`},
		{"0 0 * * *", "Local", `zone Local differs from box to box`},
		{"0 0 * * *", "Mars/Olympus", `zone "Mars/Olympus" not found; import _ "time/tzdata" in the app`},
	} {
		_, err := Parse(c.spec, c.zone)
		if !errors.Is(err, ErrSpec) || !strings.Contains(err.Error(), c.want) {
			t.Errorf("Parse(%q, %q) = %v, want ErrSpec with %q", c.spec, c.zone, err, c.want)
		}
	}
}

// TestParseAccepted checks specs Parse takes: days that exist in a month
// listed, and Feb 30 rescued by a day of week under the POSIX rule.
func TestParseAccepted(t *testing.T) {
	for _, spec := range []string{"0 0 31 1-12 *", "0 0 29 2 *", "0 0 30 2 1", "0\t0  1 * *", "0 0 */5 * *", "*/59 * * * *", "0 0 * * */6", "0 0 * * *" + strings.Repeat(" ", 247)} {
		if _, err := Parse(spec, ""); err != nil {
			t.Errorf("Parse(%q) = %v, want nil", spec, err)
		}
	}
}

// BenchmarkNext measures Next for a wild spec and for a fixed time in a zone
// with clock changes.
func BenchmarkNext(b *testing.B) {
	for _, c := range []struct{ name, spec, zone string }{
		{"every15m-utc", "*/15 * * * *", ""},
		{"daily-london", "30 2 * * *", "Europe/London"},
		{"leapday-utc", "0 0 29 2 *", ""},
	} {
		b.Run(c.name, func(b *testing.B) {
			s := must(b, c.spec, c.zone)
			from := at(b, "2027-03-27T12:00:00Z")
			b.ReportAllocs()
			for b.Loop() {
				s.Next(from)
			}
		})
	}
}
