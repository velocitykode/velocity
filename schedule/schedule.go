// Package schedule reads the crontab specs an app's schedule list holds and
// finds when each runs next. It runs nothing and keeps no timer: the
// platform reads the list and starts each run.
//
// A spec has 5 fields, as POSIX crontab has them: minute 0-59, hour 0-23,
// day of month 1-31, month 1-12 and day of week 0-6, 0 being Sunday. A field
// is *, a number, a range such as 1-5, or a list of these such as 1,15. A
// step such as */15 or 0-30/10 takes every nth value of * or of a range;
// n runs from 1 to the field's top value, such as 59 for minute.
// Names such as MON, macros such as @daily, a seconds field and day of week
// 7 are refused.
//
// When day of month and day of week are both restricted, a day that matches
// either runs, as POSIX says: 0 3 1 * 1 runs on the 1st and on each Monday.
// A field that starts with * is not restricted, so */2 * 1 runs on even days
// that are Mondays.
//
// A spec is read in an IANA time zone, such as Europe/London; "" is UTC.
// Zones load from the box's zone files, which scratch and distroless images
// lack; an app whose schedule names a zone imports time/tzdata to carry them
// in its binary. When the clocks change, a spec with a fixed hour and minute, such as
// 30 2 * * *, runs once a day: at the end of a gap when its time is skipped,
// and at the first of the two times when its time comes twice. A spec with *
// in its minute or hour field, such as */15 * * * *, follows real time: it
// skips the times a gap removes and runs in both copies of a repeated hour.
package schedule

import (
	"errors"
	"fmt"
	"math/bits"
	"strconv"
	"strings"
	"time"
)

// ErrSpec is the error, wrapped, for a spec or zone Parse refuses.
var ErrSpec = errors.New("schedule: bad spec")

// Spec is a parsed spec in its time zone. Its zero value never runs.
type Spec struct {
	// minute, hour, dom, month and dow hold a bit for each value that runs.
	minute, hour, dom, month, dow uint64
	// domStar and dowStar report whether the day fields start with *.
	domStar, dowStar bool
	// wild reports whether the minute or hour field starts with *, so the
	// spec follows real time when the clocks change.
	wild bool
	// loc is the zone the spec is read in.
	loc *time.Location
}

// field is the name and range of one of a spec's fields.
type field struct {
	name     string
	min, max int
}

// fields are the spec's fields, in order.
var fields = [5]field{
	{"minute", 0, 59},
	{"hour", 0, 23},
	{"day of month", 1, 31},
	{"month", 1, 12},
	{"day of week", 0, 6},
}

// day is a day in seconds.
const day = 24 * 60 * 60

// maxSpec is the longest spec Parse reads, in bytes.
const maxSpec = 256

// years is how many years past its start Next looks: a full cycle of the
// calendar, so every day and weekday a spec can match comes in it.
const years = 400

// Parse reads spec in zone, an IANA name such as Europe/London, or "" for UTC.
// It refuses Local, a zone the box has no file for unless the app imports
// time/tzdata, a spec over 256 bytes, and one whose days never come, such as
// 0 0 30 2 *.
func Parse(spec, zone string) (Spec, error) {
	// Load the zone.
	var s Spec
	switch zone {
	case "":
		s.loc = time.UTC
	case "Local":
		return Spec{}, fmt.Errorf("%w: zone Local differs from box to box; name an IANA zone such as Europe/London", ErrSpec)
	default:
		loc, err := time.LoadLocation(zone)
		if err != nil {
			return Spec{}, fmt.Errorf("%w: zone %q not found; import _ \"time/tzdata\" in the app", ErrSpec, zone)
		}

		s.loc = loc
	}

	// Refuse a spec too long to be one, before reading it.
	if len(spec) > maxSpec {
		return Spec{}, fmt.Errorf("%w: spec is %d bytes, the most is %d", ErrSpec, len(spec), maxSpec)
	}

	// Read the 5 fields.
	parts := strings.Fields(spec)
	if len(parts) != len(fields) {
		return Spec{}, fmt.Errorf("%w: cron %q has %d fields, want 5: minute hour day-of-month month day-of-week", ErrSpec, spec, len(parts))
	}

	masks := [5]*uint64{&s.minute, &s.hour, &s.dom, &s.month, &s.dow}
	for i, p := range parts {
		m, err := parseField(p, fields[i])
		if err != nil {
			return Spec{}, fmt.Errorf("%w: cron %q: %w", ErrSpec, spec, err)
		}

		*masks[i] = m
	}

	s.wild = strings.HasPrefix(parts[0], "*") || strings.HasPrefix(parts[1], "*")
	s.domStar, s.dowStar = strings.HasPrefix(parts[2], "*"), strings.HasPrefix(parts[4], "*")

	// A spec that matches days by day of month alone must name a day its
	// months have.
	if s.dowStar && !s.domStar && !s.daysExist() {
		return Spec{}, fmt.Errorf("%w: cron %q never runs: its months have none of its days", ErrSpec, spec)
	}

	return s, nil
}

// parseField returns the bits of the values field f, written s, runs at.
func parseField(s string, f field) (uint64, error) {
	var m uint64
	for item := range strings.SplitSeq(s, ",") {
		// Read the range: *, a number or lo-hi.
		rng, stepText, hasStep := strings.Cut(item, "/")
		lo, hi := f.min, f.max
		if rng != "*" {
			loText, hiText, isRange := strings.Cut(rng, "-")
			if hasStep && !isRange {
				return 0, fmt.Errorf("%s %q: a step needs * or a range, such as */15 or 0-30/10", f.name, item)
			}

			var err error
			if lo, err = number(loText, f); err != nil {
				return 0, err
			}

			hi = lo
			if isRange {
				if hi, err = number(hiText, f); err != nil {
					return 0, err
				}
			}

			if lo > hi {
				return 0, fmt.Errorf("%s %q: the range runs backwards", f.name, item)
			}
		}

		// Read the step.
		step := 1
		if hasStep {
			var err error
			step, err = strconv.Atoi(stepText)
			if err != nil || step < 1 || step > f.max || !digits(stepText) {
				return 0, fmt.Errorf("%s %q: the step must be a whole number from 1 to %d", f.name, item, f.max)
			}
		}

		// Set the bit of each value.
		for v := lo; v <= hi; v += step {
			m |= 1 << v
		}
	}

	return m, nil
}

// number reads s, a value of field f.
func number(s string, f field) (int, error) {
	if !digits(s) {
		return 0, fmt.Errorf("%s %q is not a number", f.name, s)
	}

	n, err := strconv.Atoi(s)
	if err != nil || n < f.min || n > f.max {
		return 0, fmt.Errorf("%s %s is out of range %d-%d", f.name, s, f.min, f.max)
	}

	return n, nil
}

// digits reports whether s is one or more ASCII digits.
func digits(s string) bool {
	return s != "" && strings.Trim(s, "0123456789") == ""
}

// daysExist reports whether a month of the spec has a day of month of the
// spec; February has 29 days.
func (s Spec) daysExist() bool {
	for m := range 12 {
		last := [12]int{31, 29, 31, 30, 31, 30, 31, 31, 30, 31, 30, 31}[m]
		if s.month&(1<<(m+1)) != 0 && s.dom&(1<<(last+1)-2) != 0 {
			return true
		}
	}

	return false
}

// Next returns the first time after after that the spec runs, in its zone.
// It returns the zero Time for the zero Spec.
func (s Spec) Next(after time.Time) time.Time {
	if s.loc == nil {
		return time.Time{}
	}

	// Start at the wall time of after, earlier by the hour a coming change
	// of the clocks takes back.
	a := after.Unix()
	lo := min(s.offset(a), s.offset(a+day))
	c := time.Unix(a+lo, 0).UTC().Truncate(time.Minute)
	limit := c.Year() + years

	// Take the earliest run after after. Near a change of the clocks a later
	// wall time can run earlier, so look on while one still could.
	var best int64
	found := false
	for {
		var ok bool
		if c, ok = s.match(c, limit); !ok {
			break
		}

		u := c.Unix()
		if found && u-max(s.offset(u-day), s.offset(u+day)) > best {
			break
		}

		runs, n := s.runs(c)
		for _, t := range runs[:n] {
			if t > a && (!found || t < best) {
				best, found = t, true
			}
		}

		c = c.Add(time.Minute)
	}

	if !found {
		return time.Time{}
	}

	return time.Unix(best, 0).In(s.loc)
}

// match returns the first wall time from c, a wall time held in UTC, that
// the spec's fields match, or false past the year limit.
func (s Spec) match(c time.Time, limit int) (time.Time, bool) {
	for c.Year() <= limit {
		y, mo, d := c.Date()
		h, mi := c.Hour(), c.Minute()
		switch {
		case s.month&(1<<mo) == 0:
			c = time.Date(y, mo+1, 1, 0, 0, 0, 0, time.UTC)
		case !s.dayMatches(c):
			c = time.Date(y, mo, d+1, 0, 0, 0, 0, time.UTC)
		case s.hour&(1<<h) == 0:
			c = time.Date(y, mo, d, h+1, 0, 0, 0, time.UTC)
		case s.minute&(1<<mi) == 0:
			// Jump to the next minute that runs, or to the next hour.
			if next := s.minute >> mi; next != 0 {
				c = time.Date(y, mo, d, h, mi+bits.TrailingZeros64(next), 0, 0, time.UTC)
			} else {
				c = time.Date(y, mo, d, h+1, 0, 0, 0, time.UTC)
			}
		default:
			return c, true
		}
	}

	return time.Time{}, false
}

// dayMatches reports whether the day of c runs: either day field when both
// are restricted, else both.
func (s Spec) dayMatches(c time.Time) bool {
	dom := s.dom&(1<<c.Day()) != 0
	dow := s.dow&(1<<c.Weekday()) != 0
	if s.domStar || s.dowStar {
		return dom && dow
	}

	return dom || dow
}

// runs returns the times, in Unix seconds and in order, that the wall time
// c, held in UTC, runs at in the spec's zone: one, none in a gap a wild spec
// skips, or two in a repeated hour a wild spec runs twice.
func (s Spec) runs(c time.Time) ([2]int64, int) {
	// Each offset in force around c gives a time; keep those that read as c.
	u := c.Unix()
	before, after := s.offset(u-day), s.offset(u+day)
	var out [2]int64
	n := 0
	for i, o := range [2]int64{before, after} {
		if i == 1 && o == before {
			break
		}

		if t := u - o; s.offset(t) == o {
			out[n] = t
			n++
		}
	}

	switch {
	case n == 0 && s.wild:
		// A gap took the time away; real time has nothing to run.
	case n == 0:
		// A gap took the time away; a fixed time runs when the gap ends.
		start, _ := time.Unix(u-before, 0).In(s.loc).ZoneBounds()
		out[0], n = start.Unix(), 1
	case n == 2 && !s.wild:
		// The time comes twice; a fixed time runs at the first.
		n = 1
	}

	return out, n
}

// offset returns the zone's offset from UTC, in seconds, at t, in Unix
// seconds.
func (s Spec) offset(t int64) int64 {
	_, o := time.Unix(t, 0).In(s.loc).Zone()

	return int64(o)
}
