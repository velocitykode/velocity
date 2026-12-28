package ssewire

import (
	"errors"
	"net/http"
	"time"
)

// Writer writes to one event stream: each write bounded by a deadline and
// flushed, so a client that stops reading holds nothing past the deadline.
// One goroutine writes at a time.
type Writer struct {
	// Until, when set, bounds every write in place of Timeout.
	Until time.Time
	// w and rc reach the response; r tells when the client went away;
	// timeout bounds one write.
	w       http.ResponseWriter
	rc      *http.ResponseController
	r       *http.Request
	timeout time.Duration
}

// NewWriter returns a writer of the response to r, each write bounded by
// timeout. It clears the server's write deadline for the request, so the
// stream outlives the server's write timeout. The read deadline stays: it
// bounds the drain of a body the client never finishes, and does not end
// the stream.
func NewWriter(w http.ResponseWriter, r *http.Request, timeout time.Duration) *Writer {
	// Clear the write deadline; a response without one has none to clear.
	rc := http.NewResponseController(w)
	_ = rc.SetWriteDeadline(time.Time{})

	return &Writer{w: w, rc: rc, r: r, timeout: timeout}
}

// Write writes b and flushes it, then clears the bound, so an idle stream
// is not cut off between writes. A writer that cannot set a deadline
// writes without one.
func (o *Writer) Write(b []byte) error {
	// Bound the write.
	dl := o.Until
	if dl.IsZero() {
		dl = time.Now().Add(o.timeout)
	}

	if err := o.rc.SetWriteDeadline(dl); err != nil && !errors.Is(err, http.ErrNotSupported) {
		return err
	}

	// Write and flush.
	if _, err := o.w.Write(b); err != nil {
		return err
	}

	if err := o.rc.Flush(); err != nil {
		return err
	}

	// Clear the bound until the next write.
	_ = o.rc.SetWriteDeadline(time.Time{})

	return nil
}

// Gone reports whether the client went away.
func (o *Writer) Gone() bool {
	return o.r.Context().Err() != nil
}
