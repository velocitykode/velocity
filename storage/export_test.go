package storage

import (
	"io"
	"time"
)

// SetUploadDeadlines sets how long Upload waits for the next body bytes,
// the slowest rate and the longest body, and returns a func that puts them
// back.
func SetUploadDeadlines(idle time.Duration, rate int64, total time.Duration) func() {
	oldIdle, oldRate, oldTotal := uploadIdle, uploadRate, uploadTotal
	uploadIdle, uploadRate, uploadTotal = idle, rate, total

	return func() { uploadIdle, uploadRate, uploadTotal = oldIdle, oldRate, oldTotal }
}

// Wait returns how long the next read of a body may wait, after spent in
// reads and n bytes.
func Wait(spent time.Duration, n int64) time.Duration {
	return (&idleBody{spent: spent, n: n}).wait()
}

// Guard returns rc behind the wrapper Serve reads through, and its first
// read error.
func Guard(rc io.ReadSeekCloser) (io.ReadSeekCloser, func() error) {
	g := &guarded{rc: rc}

	return g, g.Err
}

// Purpose returns the Signer purpose of f's links.
func Purpose(f *Files) string { return f.purpose() }
