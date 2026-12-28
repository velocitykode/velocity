package cache_test

import (
	"context"
	"fmt"
	"time"

	"go.vel.build/velocity/cache"
	_ "go.vel.build/velocity/cache/memory"
)

// A space keeps a feature's values apart from every other space's.
func Example() {
	cfg := cache.DefaultConfig()
	cfg.Driver = "memory"
	c, err := cache.New(context.Background(), cfg)
	if err != nil {
		panic(err)
	}

	defer c.Close()

	// Write a report, then read it back.
	ctx := context.Background()
	reports := c.Space("reports")
	if err := reports.Set(ctx, "daily", []byte("42 orders"), 10*time.Minute); err != nil {
		panic(err)
	}

	data, ok, err := reports.Get(ctx, "daily")
	fmt.Println(string(data), ok, err)

	// Another space does not see it.
	_, ok, _ = c.Space("exports").Get(ctx, "daily")
	fmt.Println(ok)
	// Output:
	// 42 orders true <nil>
	// false
}

// Callers that miss at once share one run of fn.
func ExampleRemember() {
	cfg := cache.DefaultConfig()
	cfg.Driver = "memory"
	c, _ := cache.New(context.Background(), cfg)
	fx := c.Space("fx")
	rate, err := cache.Remember(context.Background(), fx, "usd-eur", time.Hour, cache.String,
		func(ctx context.Context) (string, error) {
			return "0.92", nil // the slow call, such as an API
		})

	fmt.Println(rate, err)
	// Output: 0.92 <nil>
}

// Count throttles: the sixth try in the window is refused, and so is any
// try Count cannot count.
func ExampleSpace_Count() {
	cfg := cache.DefaultConfig()
	cfg.Driver = "memory"
	c, _ := cache.New(context.Background(), cfg)
	logins := c.Space("login-attempts")
	for range 6 {
		n, err := logins.Count(context.Background(), "jane@example.com", 15*time.Minute)
		switch {
		case err != nil:
			fmt.Println("refused: cannot count")
		case n > 5:
			fmt.Println("refused at try", n)
		}
	}
	// Output: refused at try 6
}
