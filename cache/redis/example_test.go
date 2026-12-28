package redis_test

import (
	"context"
	"fmt"
	"time"

	"go.vel.build/velocity/cache"
	_ "go.vel.build/velocity/cache/redis"
	"go.vel.build/velocity/config"
)

// cache.New opens the redis driver when Config.Driver is redis; the pool
// dials on first use.
func Example() {
	cfg := cache.DefaultConfig()
	cfg.Driver, cfg.URL = "redis", config.NewSecret("redis://127.0.0.1:6379/0")
	c, err := cache.New(context.Background(), cfg)
	if err != nil {
		panic(err)
	}

	defer c.Close()

	// Count a login try, shared by every instance on the server.
	n, err := c.Space("login-attempts").Count(context.Background(), "jane@example.com", 15*time.Minute)
	fmt.Println(n, err)
}
