package httpclient

import (
	"net"

	"go.vel.build/velocity/log"
)

// NewResolver returns a Client like New that logs to logger and resolves
// names with r.
func NewResolver(cfg Config, logger *log.Logger, r *net.Resolver) (*Client, error) {
	return newNet(cfg, &Client{logger: logger}, r)
}
