// Package queuehook gives the queue suite a queue's store, to run the
// store suite on the database driver. Only tests use it.
package queuehook

// Store returns the store of a *queue.Queue, as a queue.Store. Package
// queue sets it.
var Store func(q any) any
