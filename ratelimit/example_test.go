package ratelimit_test

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"time"

	"go.vel.build/velocity/ratelimit"
	"go.vel.build/velocity/ratelimit/memory"
)

// A limiter in front of a plain net/http handler: two requests at once, then
// one a minute.
func ExampleLimiter_HTTPMiddleware() {
	store, err := memory.New(100_000)
	if err != nil {
		panic(err)
	}

	lim, err := ratelimit.New(ratelimit.Config{Name: "hello", Rate: 1, Per: time.Minute, Burst: 2}, store)
	if err != nil {
		panic(err)
	}

	hello := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, "hello") })
	h := lim.HTTPMiddleware(ratelimit.ClientIP)(hello)

	// A server would run http.ListenAndServe(":4000", h).
	for range 3 {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("GET", "/", nil))
		fmt.Printf("%d Retry-After=%q\n", w.Code, w.Header().Get("Retry-After"))
	}

	// Output:
	// 200 Retry-After=""
	// 200 Retry-After=""
	// 429 Retry-After="60"
}

// Behind an AWS Application Load Balancer, trust only the subnets it is in,
// here 10.0.1.0/24 and 10.0.2.0/24, and key by the client address it appends
// to X-Forwarded-For.
func ExampleTrustProxies() {
	key := ratelimit.TrustProxies(netip.MustParsePrefix("10.0.1.0/24"), netip.MustParsePrefix("10.0.2.0/24"))

	r := httptest.NewRequest("GET", "/", nil)
	r.RemoteAddr = "10.0.1.5:43122"
	r.Header.Set("X-Forwarded-For", "6.6.6.6, 203.0.113.7")
	fmt.Println(key(r))

	// Output:
	// 203.0.113.7
}
