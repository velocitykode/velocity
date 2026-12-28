package memory_test

import (
	"context"
	"fmt"
	"time"

	"go.vel.build/velocity/ratelimit"
	"go.vel.build/velocity/ratelimit/memory"
)

// A limiter on a store for one process: two tries at once, then one a
// minute.
func ExampleNew() {
	store, err := memory.New(100_000)
	if err != nil {
		panic(err)
	}

	login, err := ratelimit.New(ratelimit.Config{Name: "login", Rate: 1, Per: time.Minute, Burst: 2}, store)
	if err != nil {
		panic(err)
	}

	// Two tries go ahead at once; the third waits about a minute.
	for range 3 {
		ok, wait, err := login.Allow(context.Background(), "203.0.113.7")
		fmt.Println(ok, wait.Round(time.Second), err)
	}

	// Output:
	// true 0s <nil>
	// true 0s <nil>
	// false 1m0s <nil>
}
