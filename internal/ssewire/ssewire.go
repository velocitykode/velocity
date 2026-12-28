// Package ssewire writes and reads the server-sent events format (WHATWG
// HTML, 9.2), for sse, httpclient and webtest.
package ssewire

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"unicode/utf8"
)

// ErrTooLarge is the error for an event, or one line, over the decoder's
// limit.
var ErrTooLarge = errors.New("event too large")

// Event is one event: its id, event and data fields. Name "" is message.
type Event struct {
	ID, Name, Data string
}

// Encode appends e with id, "" for none. Each CR, LF or CRLF in its data
// starts a new data line, so data can never start a field of its own; an
// id or name holding CR, LF or NUL is left out for the same reason.
func Encode(b []byte, id string, e Event) []byte {
	if id != "" && field(id) {
		b = append(append(append(b, "id: "...), id...), '\n')
	}

	if e.Name != "" && field(e.Name) {
		b = append(append(append(b, "event: "...), e.Name...), '\n')
	}

	data := strings.ReplaceAll(e.Data, "\r\n", "\n")
	for l := range strings.SplitSeq(data, "\n") {
		for p := range strings.SplitSeq(l, "\r") {
			b = append(append(append(b, "data: "...), p...), '\n')
		}
	}

	return append(b, '\n')
}

// field reports whether v can be one field's value: no CR, LF or NUL.
func field(v string) bool { return !strings.ContainsAny(v, "\r\n\x00") }

// Decoder reads events from a stream as a browser's EventSource does
// (WHATWG HTML, 9.2.6). Lines end in CR, LF or CRLF; comments are skipped.
type Decoder struct {
	// OnRetry gets each valid retry field, in milliseconds; nil drops them.
	OnRetry func(ms int64)
	// r reads the stream; limit bounds one event's bytes, fields and line
	// ends included.
	r     *bufio.Reader
	limit int
	// id is the last event id buffer, which each event takes.
	id string
	// cr says the last line ended in CR, so an LF that follows is its end.
	cr bool
	// started is false until the first line, whose BOM is dropped.
	started bool
	// line holds the line being read.
	line []byte
}

// NewDecoder returns a decoder of r whose events are at most limit bytes.
func NewDecoder(r io.Reader, limit int) *Decoder {
	return &Decoder{r: bufio.NewReader(r), limit: limit}
}

// Next returns the next event. At the end of the stream it fails with
// io.EOF, or io.ErrUnexpectedEOF when the stream ends inside an event.
func (d *Decoder) Next() (Event, error) {
	var (
		e    Event
		data []byte
		has  bool
		used int
	)

	for {
		// Read one line within what the event has left.
		l, err := d.readLine(d.limit - used)
		if err == io.EOF {
			if used > 0 || len(l) > 0 {
				return Event{}, io.ErrUnexpectedEOF
			}

			return Event{}, io.EOF
		}

		if err != nil {
			return Event{}, err
		}

		used += len(l) + 1

		// A blank line sends the event, unless it has no data field.
		if len(l) == 0 {
			if !has {
				e, data, used = Event{}, data[:0], 0
				continue
			}

			e.ID, e.Data = d.id, valid(data[:len(data)-1])
			return e, nil
		}

		// Split the field from its value; a comment line holds nothing.
		field, value, _ := bytes.Cut(l, []byte(":"))
		value, _ = bytes.CutPrefix(value, []byte(" "))
		switch string(field) {
		case "data":
			data = append(append(data, value...), '\n')
			has = true
		case "event":
			e.Name = valid(value)
		case "id":
			if bytes.IndexByte(value, 0) < 0 {
				d.id = valid(value)
			}
		case "retry":
			if ms, err := strconv.ParseInt(string(value), 10, 64); err == nil && ms >= 0 && d.OnRetry != nil && value[0] != '+' {
				d.OnRetry(ms)
			}
		}
	}
}

// readLine returns the next line without its end, failing with
// ErrTooLarge past max bytes. A last line without an end comes with io.EOF.
func (d *Decoder) readLine(max int) ([]byte, error) {
	d.line = d.line[:0]
	for {
		// Fill the buffer, waiting for at least one byte.
		if _, err := d.r.Peek(1); err != nil {
			return d.line, err
		}

		p, _ := d.r.Peek(d.r.Buffered())

		// An LF right after a CR ends the same line.
		if d.cr {
			d.cr = false
			if p[0] == '\n' {
				d.r.Discard(1)
				continue
			}
		}

		// Take the bytes up to the line's end, or all there are.
		i := bytes.IndexAny(p, "\r\n")
		n := i
		if i < 0 {
			n = len(p)
		}

		if len(d.line)+n >= max {
			return nil, fmt.Errorf("%w: over %d bytes", ErrTooLarge, d.limit)
		}

		d.line = append(d.line, p[:n]...)
		if i < 0 {
			d.r.Discard(n)
			continue
		}

		d.cr = p[i] == '\r'
		d.r.Discard(i + 1)

		// Drop a BOM at the start of the stream.
		if !d.started {
			d.started = true
			d.line, _ = bytes.CutPrefix(d.line, []byte("\uFEFF"))
		}

		return d.line, nil
	}
}

// valid returns b as a string, each bad UTF-8 sequence replaced by U+FFFD.
func valid(b []byte) string {
	if utf8.Valid(b) {
		return string(b)
	}

	return strings.ToValidUTF8(string(b), "\uFFFD")
}

// Heartbeat is the comment line a quiet stream sends, so a proxy does not
// cut it; a reader skips it.
var Heartbeat = []byte(":\n")
