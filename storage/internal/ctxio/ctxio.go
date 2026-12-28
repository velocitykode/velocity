// Package ctxio holds the reader that stops at a context's end, so the
// storage drivers stop copying a body once its request is gone, and the
// one test of a reader's clean end they all use.
package ctxio

import (
	"context"
	"io"
)

// Reader reads from R until Ctx is done.
type Reader struct {
	// Ctx stops the reads.
	Ctx context.Context
	// R is the source.
	R io.Reader
}

// Read fails with the context's error once it is done.
func (c *Reader) Read(p []byte) (int, error) {
	if err := c.Ctx.Err(); err != nil {
		return 0, err
	}

	return c.R.Read(p)
}

// CleanEOF reports whether err is a reader's clean end: io.EOF itself, as
// io's contract says. A wrapped io.EOF is a read that failed, so this is ==
// and not errors.Is.
func CleanEOF(err error) bool { return err == io.EOF }
