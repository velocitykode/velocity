package sse

import (
	"context"
	"errors"

	"go.vel.build/velocity/db"
	"go.vel.build/velocity/internal/registry"
)

// Message is one event as a store keeps it. The store sets ID when it
// publishes; IDs sort in publish order within one store.
type Message struct {
	// ID names the event in its store, and goes to the browser as its id.
	ID string
	// Channel is the channel it was published to.
	Channel string
	// Name is its event field, "" for message.
	Name string
	// Data is its text.
	Data string
}

// Store is a driver: how events reach the hubs of every process. One that
// can write in the app's transaction is also a TxStore.
type Store interface {
	// Publish sends m to the Listen of every process.
	Publish(ctx context.Context, m Message) error
	// Listen runs fn for each message published, by any process, in
	// order, until ctx is done or the store fails. A later Listen goes on
	// from where the last one stopped.
	Listen(ctx context.Context, fn func(Message)) error
	// Since returns up to n messages on channels published after the one
	// with id, oldest first, or ErrGone when the store no longer keeps id.
	Since(ctx context.Context, id string, channels []string, n int) ([]Message, error)
	// Close releases what the store holds, such as connections.
	Close() error
}

// TxStore is a store that can also write an event inside the app's own
// transaction, with PublishTx, so it commits or rolls back with the app's
// writes. A store that is not one gets the event once the transaction
// commits. Of the framework's drivers only the database driver is one.
type TxStore interface {
	Store
	// PublishTx publishes m through q, the app's *db.Tx or *db.DB.
	PublishTx(ctx context.Context, q db.Querier, m Message) error
}

// Driver opens a store for Open, such as the redis driver.
type Driver interface {
	// Name returns the name Config.Driver picks it by, such as redis.
	Name() string
	// Open returns the store for cfg. ctx bounds any work it does to open.
	Open(ctx context.Context, cfg Config) (Store, error)
}

// ErrNoDriver means no driver is registered under Config.Driver.
var ErrNoDriver = errors.New("sse: no driver")

// ErrGone means the store no longer keeps an event, or never had it, so
// what came after it cannot be replayed.
var ErrGone = errors.New("sse: event no longer kept")

// drivers is the drivers Register keeps.
var drivers = registry.New[Driver]("sse", "memory", "redis")

// Register makes d available to Open under its name; a driver package calls
// it in init. It panics when another driver has the name.
func Register(d Driver) { drivers.Add(d.Name(), d) }
