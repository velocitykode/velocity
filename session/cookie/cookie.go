// Package cookie is the cookie driver for session. Importing this package
// registers the cookie driver; Config.Driver cookie selects it, which
// velocity.New sets from the app's SessionDriver field.
//
// The whole session lives in the cookie, encrypted, and the server keeps
// nothing. Destroy clears the cookie in this browser only, so a copy taken
// before stays valid until Idle or Absolute ends it. Use the file driver or a
// Store when sessions must be revocable.
package cookie

import "go.vel.build/velocity/session"

func init() { session.Register(driver{}) }

// driver opens no store; sessions live in the cookie.
type driver struct{}

// Name returns cookie.
func (driver) Name() string { return "cookie" }

// Open returns a nil Store: the whole session lives in the cookie.
func (driver) Open(session.Config) (session.Store, error) { return nil, nil }
