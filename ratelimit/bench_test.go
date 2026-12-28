package ratelimit_test

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"go.vel.build/velocity/ratelimit"
	"go.vel.build/velocity/ratelimit/memory"
)

// benchLimit admits every request of the benchmarks that measure the allowed
// path.
var benchLimit = ratelimit.Limit{Rate: 1 << 30, Per: time.Nanosecond, Burst: 1 << 30}

// benchOK is the handler behind the middleware.
var benchOK = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "ok") })

// benchLimiter returns a limiter of benchLimit on a memory store.
func benchLimiter(b *testing.B) *ratelimit.Limiter {
	b.Helper()
	store, err := memory.New(100_000)
	if err != nil {
		b.Fatal(err)
	}

	lim, err := ratelimit.New(ratelimit.Config{Name: "test", Limit: benchLimit}, store)
	if err != nil {
		b.Fatal(err)
	}

	return lim
}

// BenchmarkAllow measures Limiter.Allow, which reads the clock, on one key.
func BenchmarkAllow(b *testing.B) {
	lim := benchLimiter(b)
	ctx := b.Context()
	for b.Loop() {
		lim.Allow(ctx, "203.0.113.7")
	}
}

// BenchmarkAllowParallel measures Allow from all CPUs over 10,000 keys.
func BenchmarkAllowParallel(b *testing.B) {
	lim := benchLimiter(b)
	keys := make([]string, 10_000)
	for i := range keys {
		keys[i] = "10.0." + strconv.Itoa(i/256) + "." + strconv.Itoa(i%256)
	}

	var next atomic.Int64
	b.RunParallel(func(pb *testing.PB) {
		i := int(next.Add(1)) * 7919
		for pb.Next() {
			lim.Allow(b.Context(), keys[i%len(keys)])
			i++
		}
	})
}

// BenchmarkHTTPMiddleware measures an allowed request through the middleware,
// keyed by ClientIP; BenchmarkBare is the same handler without it.
func BenchmarkHTTPMiddleware(b *testing.B) {
	benchServe(b, benchLimiter(b).HTTPMiddleware(ratelimit.ClientIP)(benchOK))
}

// BenchmarkBare measures the handler of BenchmarkHTTPMiddleware alone.
func BenchmarkBare(b *testing.B) { benchServe(b, benchOK) }

// benchServe sends one request to h per loop.
func benchServe(b *testing.B, h http.Handler) {
	r := httptest.NewRequest("GET", "/", nil)
	w := httptest.NewRecorder()
	for b.Loop() {
		w.Body.Reset()
		h.ServeHTTP(w, r)
	}
}
