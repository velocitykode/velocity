package ratelimit

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"go.vel.build/velocity/internal/testkit"
)

// TestEvents checks that a refused request emits Limited with the
// limiter, the key's SHA-256 and the wait, and an allowed one nothing.
func TestEvents(t *testing.T) {
	h, _ := newLimited(t, Limit{Rate: 1, Per: time.Minute, Burst: 1}, ClientIP)

	var got testkit.Got[Limited]
	stop := testkit.Events(t, got.Listener())
	for range 2 {
		h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/", nil))
	}
	stop()

	if l := got.List(); len(l) != 1 || l[0].Limiter != "test" || l[0].Key != hashed("192.0.2.1") || l[0].Wait <= 0 {
		t.Fatalf("limited %+v", l)
	}
}

// hashed is the hex SHA-256 of key.
func hashed(key string) string {
	sum := sha256.Sum256([]byte(key))

	return hex.EncodeToString(sum[:])
}

// TestLongKey checks that a key up to 256 bytes reaches the store as it is,
// and a longer one as its SHA-256, so a store never holds a key over 256
// bytes plus the name.
func TestLongKey(t *testing.T) {
	var keys []string
	s := storeFunc(func(_ context.Context, key string, _ time.Time, _ Limit) (time.Duration, error) {
		keys = append(keys, key)

		return 0, nil
	})

	l, err := New(Config{Name: "login", Rate: 1, Per: time.Second, Burst: 1}, s)
	if err != nil {
		t.Fatal(err)
	}

	short, long := strings.Repeat("a", 256), strings.Repeat("a", 257)
	for _, k := range []string{short, long} {
		if _, _, err := l.Allow(t.Context(), k); err != nil {
			t.Fatal(err)
		}
	}

	if len(keys) != 2 || keys[0] != "login:"+short || keys[1] != "login:sha256:"+hashed(long) {
		t.Fatalf("store keys = %q", keys)
	}
}
