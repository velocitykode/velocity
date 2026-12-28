package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"strings"
	"syscall"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
)

// plainError returns the error of pgx itself for raw.
func plainError(t *testing.T, raw string) error {
	t.Helper()
	full, err := dsn(raw)
	if err != nil {
		t.Fatal(err)
	}

	pool, err := sql.Open("pgx", full)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()

	return pool.PingContext(t.Context())
}

// TestOpenError checks that the error of an ordinary failure is the text of
// pgx, with the host, the user and the database.
func TestOpenError(t *testing.T) {
	urls := map[string][]string{
		"postgres://ada:pass@127.0.0.1:1/shop":                    {"user=ada database=shop", "127.0.0.1:1", "connection refused"},
		"postgres://ada%40corp:pa%2Fss@127.0.0.1:1/shop":          {"user=ada@corp database=shop", "connection refused"},
		"postgresql://ada@[::1]:1,127.0.0.1:1/shop":               {"user=ada database=shop", "[::1]:1", "127.0.0.1:1"},
		"postgres://ada:pass@host.invalid/shop":                   {"user=ada database=shop", "host.invalid"},
		"postgres://ada:pass@127.0.0.1:1/shop?sslmode=on":         {"127.0.0.1:1/shop", "sslmode is invalid"},
		"postgres://127.0.0.1:1/shop?user=ada&password=pass":      {"user=ada database=shop", "connection refused"},
		"postgres://127.0.0.1:1/shop?password=pass&sslmode=other": {"127.0.0.1:1/shop", "sslmode is invalid"},
	}

	// A server that is there refuses a password and a database.
	if raw := os.Getenv("POSTGRES_TEST_URL"); raw != "" {
		u, err := url.Parse(raw)
		if err != nil {
			t.Fatal(err)
		}

		u.Path = "/shop_missing"
		urls[u.String()] = []string{`database "shop_missing" does not exist`, "SQLSTATE 3D000"}
		u.Path, u.User = "/postgres", url.UserPassword("ada_missing", "pass")
		urls[u.String()] = []string{"user=ada_missing database=postgres", "SQLSTATE 28"}
	}

	for raw, want := range urls {
		_, _, err := (driver{}).Open(t.Context(), raw)
		plain := plainError(t, raw)
		if err == nil || plain == nil || err.Error() != plain.Error() || strings.Contains(err.Error(), "pass@") || strings.Contains(err.Error(), "password=pass") {
			t.Errorf("%s: error = %v, want %v", raw, err, plain)
			continue
		}

		for _, w := range want {
			if !strings.Contains(err.Error(), w) {
				t.Errorf("%s: error = %v, want %s in it", raw, err, w)
			}
		}
	}
}

// TestOpenQuiet checks the error for a URL that can be read in more than one
// way: it says what went wrong and holds no part of the URL.
func TestOpenQuiet(t *testing.T) {
	for raw, want := range map[string]string{
		"postgres://hushu:/hushp@127.0.0.1:1/hushd":         "",
		"postgres://hushu:12/hushp@127.0.0.1:1/hushd":       "",
		"postgres://hushu:?hushp@127.0.0.1:1/hushd":         "",
		"postgres://hushu:hush/p@127.0.0.1:1/hushd":         "",
		"postgres://127.0.0.1:1/hushp@hushh/hushd":          "connection refused",
		"postgres://hushu:hushp@hushp@127.0.0.1:1/hushd":    "",
		"postgres://hushu%3Ahushp@127.0.0.1:1/hushd":        "connection refused",
		"postgres://hushu:hushp@127.0.0.1:1/hushd%2Fhush":   "connection refused",
		"postgres://hushu:hush p@127.0.0.1:1/hushd":         "",
		"postgres://hushu:hush\"p@127.0.0.1:1/hushd":        "",
		"postgres://hushu:%hush@127.0.0.1:1/hushd":          "bad URL",
		"postgres://hushu:hushp@127.0.0.1:hush/hushd":       "bad URL",
		"postgres://hushu:hushp@127.0.0.1:hush,h:1/hushd":   "bad URL",
		"postgres://hushu:hushp@127.0.0.1:123456/hushd":     "bad URL",
		"postgres://127.0.0.1:1/hushd?password=a&hushp":     "bad URL",
		"postgres://hushu:hushp":                            "",
		"postgres://hushu:hushp@127.0.0.1:1/hushd?a=hush@h": "",
	} {
		_, _, err := (driver{}).Open(t.Context(), raw)
		if err == nil {
			t.Errorf("%s: no error", raw)
			continue
		}

		for _, got := range []string{err.Error(), fmt.Sprintf("%+v", err), fmt.Sprintf("%q", err)} {
			if strings.Contains(got, "hush") || strings.Contains(got, "127.0.0.1") || !strings.Contains(got, want) || !strings.Contains(got, "check the URL") {
				t.Errorf("%s: error = %s, want %s", raw, got, want)
			}
		}
	}
}

// TestQuiet checks the short text of each kind, and that the cause stays
// reachable.
func TestQuiet(t *testing.T) {
	for _, c := range []struct {
		err  error
		want string
	}{
		{&pgconn.PgError{Severity: "FATAL", Code: "3D000", Message: `no "hush"`}, "refused by the server (SQLSTATE 3D000)"},
		{fmt.Errorf("hush: %w", context.Canceled), "context canceled"},
		{fmt.Errorf("hush: %w", context.DeadlineExceeded), "timeout"},
		{fmt.Errorf("hush: %w", &net.DNSError{Name: "hush"}), "host not found"},
		{fmt.Errorf("hush: %w", syscall.ECONNREFUSED), "connection refused"},
		{errors.New("hush"), "connection failed"},
	} {
		if got := quiet(c.err); got.Error() != c.want+"; "+advice || !errors.Is(got, c.err) {
			t.Errorf("quiet(%v) = %v, want %s", c.err, got, c.want)
		}
	}
}
