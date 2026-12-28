package memory_test

import (
	"context"
	"fmt"
	"time"

	"go.vel.build/velocity/cache"
	_ "go.vel.build/velocity/cache/memory"
)

// cache.New opens the memory driver when Config.Driver is memory.
func Example() {
	cfg := cache.DefaultConfig()
	cfg.Driver = "memory"
	c, err := cache.New(context.Background(), cfg)
	if err != nil {
		panic(err)
	}

	defer c.Close()

	// Write a value, then read it back.
	ctx := context.Background()
	reports := c.Space("reports")
	if err := reports.Set(ctx, "daily", []byte("42 orders"), 10*time.Minute); err != nil {
		panic(err)
	}

	data, ok, err := reports.Get(ctx, "daily")
	fmt.Println(string(data), ok, err)
	// Output: 42 orders true <nil>
}
