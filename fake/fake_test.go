package fake_test

import (
	"math"
	"regexp"
	"strings"
	"testing"
	"time"

	"go.vel.build/velocity/fake"
)

// sample returns one of each value a Faker makes, in a fixed order.
func sample(f *fake.Faker) []string {
	at := f.TimeBetween(time.Unix(0, 0), time.Unix(1e9, 0))

	return []string{
		f.Name(), f.FirstName(), f.LastName(), f.Email(3), f.Username(4),
		f.Phone(), f.Sentence(5), f.Paragraph(2), f.URL(), f.Token(6),
		strings.Repeat("x", f.Int(1, 9)), map[bool]string{true: "t", false: "f"}[f.Bool()],
		at.String(), fake.Pick(f, "a", "b", "c"),
	}
}

// TestDeterministic checks that a seed gives the same values each time,
// and that another seed gives others.
func TestDeterministic(t *testing.T) {
	a, b, c := sample(fake.New(42)), sample(fake.New(42)), sample(fake.New(43))
	if strings.Join(a, "|") != strings.Join(b, "|") {
		t.Errorf("same seed differs:\n%v\n%v", a, b)
	}

	if strings.Join(a, "|") == strings.Join(c, "|") {
		t.Errorf("seeds 42 and 43 agree: %v", a)
	}
}

// TestShapes checks the form of each value over many seeds.
func TestShapes(t *testing.T) {
	email := regexp.MustCompile(`^[a-z]+\.[a-z]+17@example\.test$`)
	user := regexp.MustCompile(`^[a-z]+[a-z]17$`)
	phone := regexp.MustCompile(`^\+1 \d{3} 555 01\d\d$`)
	url := regexp.MustCompile(`^https://example\.test/[a-z]+-[a-z]+$`)
	sentence := regexp.MustCompile(`^[A-Z][a-z]*( [a-z]+){3}\.$`)
	token := regexp.MustCompile(`^[a-z2-7]{26}$`)
	for seed := range uint64(200) {
		f := fake.New(seed)
		if name := f.Name(); strings.Count(name, " ") != 1 {
			t.Errorf("Name %q", name)
		}

		for got, re := range map[string]*regexp.Regexp{f.Email(17): email, f.Username(17): user, f.Phone(): phone, f.URL(): url, f.Sentence(4): sentence, f.Token(17): token} {
			if !re.MatchString(got) {
				t.Errorf("%q does not match %s", got, re)
			}
		}

		p := f.Paragraph(3)
		if n := strings.Count(p, "."); n != 3 {
			t.Errorf("Paragraph has %d sentences: %q", n, p)
		}

		for s := range strings.SplitSeq(p, ". ") {
			if n := len(strings.Fields(s)); n < 6 || n > 12 {
				t.Errorf("sentence of %d words: %q", n, s)
			}
		}
	}
}

// TestUnique checks that Email, Username and Token differ for each n.
func TestUnique(t *testing.T) {
	seen := map[string]bool{}
	f := fake.New(1)
	for n := range 2000 {
		for _, v := range []string{f.Email(n), f.Username(n), f.Token(n)} {
			if seen[v] {
				t.Fatalf("%q twice", v)
			}

			seen[v] = true
		}
	}
}

// TestNumbers checks Int, Bool and TimeBetween stay in range and reach
// both ends.
func TestNumbers(t *testing.T) {
	f := fake.New(7)
	got := map[int]bool{}
	bools := map[bool]bool{}
	from := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	to := from.Add(time.Hour)
	for range 1000 {
		n := f.Int(-2, 2)
		if n < -2 || n > 2 {
			t.Fatalf("Int(-2, 2) = %d", n)
		}

		got[n] = true
		bools[f.Bool()] = true
		if at := f.TimeBetween(from, to); at.Before(from) || !at.Before(to) {
			t.Fatalf("TimeBetween = %v", at)
		}
	}

	if len(got) != 5 || len(bools) != 2 {
		t.Errorf("Int reached %v, Bool %v", got, bools)
	}

	// One value, the full range, and an empty span.
	if n := f.Int(3, 3); n != 3 {
		t.Errorf("Int(3, 3) = %d", n)
	}

	f.Int(math.MinInt, math.MaxInt)
	if at := f.TimeBetween(from, from); !at.Equal(from) {
		t.Errorf("TimeBetween(from, from) = %v", at)
	}
}

// TestPanics checks that each bad argument panics with its message.
func TestPanics(t *testing.T) {
	f := fake.New(1)
	now := time.Now()
	for want, fn := range map[string]func(){
		"fake: Int min is above max":                  func() { f.Int(2, 1) },
		"fake: TimeBetween to is before from":         func() { f.TimeBetween(now, now.Add(-1)) },
		"fake: Pick needs at least one item":          func() { fake.Pick[int](f) },
		"fake: Email n is negative":                   func() { f.Email(-1) },
		"fake: Username n is negative":                func() { f.Username(-1) },
		"fake: Token n is negative":                   func() { f.Token(-1) },
		"fake: Sentence needs at least one word":      func() { f.Sentence(0) },
		"fake: Paragraph needs at least one sentence": func() { f.Paragraph(0) },
	} {
		func() {
			defer func() {
				if got := recover(); got != want {
					t.Errorf("got panic %v; want %q", got, want)
				}
			}()

			fn()
		}()
	}
}

// TestNameParts checks that Email and Username build on the name made
// last, and make a part not made yet.
func TestNameParts(t *testing.T) {
	f := fake.New(3)
	first, last := f.FirstName(), f.LastName()
	want := strings.ToLower(first) + "." + strings.ToLower(last) + "5@example.test"
	if got := f.Email(5); got != want {
		t.Errorf("Email = %q; want %q", got, want)
	}

	if got := f.Username(5); got != strings.ToLower(first)+strings.ToLower(last[:1])+"5" {
		t.Errorf("Username = %q", got)
	}

	// Only a last name made: the first is made, then kept.
	g := fake.New(4)
	last = g.LastName()
	e := g.Email(1)
	if !strings.Contains(e, "."+strings.ToLower(last)+"1@") || g.Email(2) != strings.Replace(e, "1@", "2@", 1) {
		t.Errorf("Email after LastName %q: %q", last, e)
	}
}
