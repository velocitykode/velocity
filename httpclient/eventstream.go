package httpclient

import (
	"cmp"
	"errors"
	"fmt"
	"io"
	"iter"
	"mime"
	"net/http"

	"go.vel.build/velocity/internal/ssewire"
)

// ErrNotEvents is the error for a 2xx answer Events cannot read: one that
// is not text/event-stream.
var ErrNotEvents = errors.New("httpclient: not an event stream")

// defaultMaxEvent is the most bytes of one event when Events is given a max
// not above zero.
const defaultMaxEvent = 1 << 20

// Event is one server-sent event of a stream.
type Event struct {
	// ID is the last id field the stream sent, "" for none.
	ID string
	// Name is its event field; "" is message.
	Name string
	// Data is its data lines, joined by newlines.
	Data string
}

// Events returns the server-sent events of resp, each at most max bytes, 1
// MiB when max is not above zero, and closes its body when the loop ends. It
// fails with a *StatusError for a status that is not 2xx, ErrNotEvents for
// another media type, ErrTooLarge for a bigger event, and
// io.ErrUnexpectedEOF for a body that ends inside an event.
func Events(resp *http.Response, max int) iter.Seq2[Event, error] {
	if max <= 0 {
		max = defaultMaxEvent
	}

	return func(yield func(Event, error) bool) {
		// A nil response is a failed Do's; there is nothing to read.
		if resp == nil {
			yield(Event{}, errNilResponse)
			return
		}

		defer resp.Body.Close()

		// Refuse what is not a stream of events.
		if err := streamOf(resp); err != nil {
			yield(Event{}, err)
			return
		}

		// Hand on each event until the body ends or the loop stops.
		d := ssewire.NewDecoder(resp.Body, max)
		for {
			e, err := d.Next()
			switch {
			case err == io.EOF:
				return
			case errors.Is(err, ssewire.ErrTooLarge):
				yield(Event{}, fmt.Errorf("%w: event over %d bytes", ErrTooLarge, max))
				return
			case err != nil:
				yield(Event{}, err)
				return
			}

			if !yield(Event(e), nil) {
				return
			}
		}
	}
}

// errNilResponse is the error for Events of a nil response.
var errNilResponse = errors.New("httpclient: Events of a nil response")

// streamOf returns the error for a resp Events cannot read.
func streamOf(resp *http.Response) error {
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		e := &StatusError{Status: resp.StatusCode, Method: http.MethodGet}
		if r := resp.Request; r != nil && r.URL != nil {
			e.Method, e.URL = cmp.Or(r.Method, http.MethodGet), clean(r.URL)
		}

		return e
	}

	if mt, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type")); mt != "text/event-stream" {
		return ErrNotEvents
	}

	return nil
}
