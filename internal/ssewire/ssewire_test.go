package ssewire

import (
	"errors"
	"io"
	"strings"
	"testing"
	"testing/iotest"
)

// read decodes in with limit and returns its events and the final error.
func read(t *testing.T, in io.Reader, limit int, retry func(int64)) ([]Event, error) {
	t.Helper()
	d := NewDecoder(in, limit)
	d.OnRetry = retry
	var got []Event
	for {
		e, err := d.Next()
		if err != nil {
			return got, err
		}

		got = append(got, e)
	}
}

func TestDecoder(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want []Event
		err  error
	}{
		{"lf", "data: a\n\n", []Event{{Data: "a"}}, io.EOF},
		{"crlf", "data: a\r\n\r\n", []Event{{Data: "a"}}, io.EOF},
		{"cr", "data: a\r\rdata: b\r\r", []Event{{Data: "a"}, {Data: "b"}}, io.EOF},
		{"bom", "\uFEFFdata: a\n\n", []Event{{Data: "a"}}, io.EOF},
		{"bom only first", "data: a\n\n\uFEFFdata: b\n\n", []Event{{Data: "a"}}, io.EOF},
		{"comment", ": hi\ndata: a\n\n", []Event{{Data: "a"}}, io.EOF},
		{"no space", "data:a\n\n", []Event{{Data: "a"}}, io.EOF},
		{"two spaces", "data:  a\n\n", []Event{{Data: " a"}}, io.EOF},
		{"field only", "data\n\n", []Event{{Data: ""}}, io.EOF},
		{"lines", "data: a\ndata: b\n\n", []Event{{Data: "a\nb"}}, io.EOF},
		{"name", "event: x\ndata: a\n\ndata: b\n\n", []Event{{Name: "x", Data: "a"}, {Data: "b"}}, io.EOF},
		{"no data resets name", "event: x\n\ndata: b\n\n", []Event{{Data: "b"}}, io.EOF},
		{"id persists", "id: 7\ndata: a\n\ndata: b\n\n", []Event{{ID: "7", Data: "a"}, {ID: "7", Data: "b"}}, io.EOF},
		{"id cleared", "id: 7\ndata: a\n\nid\ndata: b\n\n", []Event{{ID: "7", Data: "a"}, {Data: "b"}}, io.EOF},
		{"id nul", "id: 7\ndata: a\n\nid: 8\x00\ndata: b\n\n", []Event{{ID: "7", Data: "a"}, {ID: "7", Data: "b"}}, io.EOF},
		{"unknown field", "foo: bar\ndata: a\n\n", []Event{{Data: "a"}}, io.EOF},
		{"bad utf8", "event: \xff\nid: \xfe\ndata: \xff\n\n", []Event{{ID: "\uFFFD", Name: "\uFFFD", Data: "\uFFFD"}}, io.EOF},
		{"empty", "", nil, io.EOF},
		{"blank lines", "\n\n\n", nil, io.EOF},
		{"cut mid line", "data: a", nil, io.ErrUnexpectedEOF},
		{"cut after fields", "data: a\n", nil, io.ErrUnexpectedEOF},
		{"cut after event", "data: a\n\nevent: x\n", []Event{{Data: "a"}}, io.ErrUnexpectedEOF},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := read(t, strings.NewReader(tt.in), 64, nil)
			if !errors.Is(err, tt.err) {
				t.Fatalf("err = %v, want %v", err, tt.err)
			}

			if len(got) != len(tt.want) {
				t.Fatalf("got %+v, want %+v", got, tt.want)
			}

			for i := range got {
				if got[i] != tt.want[i] {
					t.Fatalf("event %d = %+v, want %+v", i, got[i], tt.want[i])
				}
			}
		})
	}
}

// TestSplitReads reads every input one byte at a time, so a CR ends one
// read and its LF starts the next.
func TestSplitReads(t *testing.T) {
	in := "data: a\r\n\r\ndata: b\r\rdata: c\n\n"
	got, err := read(t, iotest.OneByteReader(strings.NewReader(in)), 64, nil)
	if err != io.EOF || len(got) != 3 || got[0].Data != "a" || got[1].Data != "b" || got[2].Data != "c" {
		t.Fatalf("got %+v, %v", got, err)
	}
}

func TestRetry(t *testing.T) {
	var got []int64
	_, err := read(t, strings.NewReader("retry: 3000\nretry: +5\nretry: -5\nretry: x\nretry\nretry: 0\n\n"), 64, func(ms int64) { got = append(got, ms) })
	if err != io.EOF || len(got) != 2 || got[0] != 3000 || got[1] != 0 {
		t.Fatalf("retries = %v, %v", got, err)
	}

	// No OnRetry drops them.
	if _, err := read(t, strings.NewReader("retry: 1\n\n"), 64, nil); err != io.EOF {
		t.Fatalf("nil OnRetry = %v", err)
	}
}

func TestLimit(t *testing.T) {
	// One line past the limit.
	if _, err := read(t, strings.NewReader("data: "+strings.Repeat("x", 100)+"\n\n"), 64, nil); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("line = %v", err)
	}

	// Lines of one event that pass the limit together.
	in := strings.Repeat("data: "+strings.Repeat("x", 20)+"\n", 4) + "\n"
	if _, err := read(t, strings.NewReader(in), 64, nil); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("event = %v", err)
	}

	// Blank lines between events do not count against the next event.
	in = strings.Repeat("data: "+strings.Repeat("x", 20)+"\n\n", 5)
	if got, err := read(t, strings.NewReader(in), 64, nil); err != io.EOF || len(got) != 5 {
		t.Fatalf("events = %d, %v", len(got), err)
	}
}

func TestReadError(t *testing.T) {
	boom := errors.New("boom")
	if _, err := read(t, iotest.ErrReader(boom), 64, nil); !errors.Is(err, boom) {
		t.Fatalf("err = %v", err)
	}
}

func TestEncode(t *testing.T) {
	got := string(Encode(nil, "7", Event{Name: "note", Data: "a\r\nid: 99\revent: evil\n\ndata: x"}))
	want := "id: 7\nevent: note\ndata: a\ndata: id: 99\ndata: event: evil\ndata: \ndata: data: x\n\n"
	if got != want {
		t.Errorf("Encode = %q, want %q", got, want)
	}

	if got := string(Encode(nil, "", Event{})); got != "data: \n\n" {
		t.Errorf("Encode empty = %q", got)
	}
}

// TestRoundTrip decodes what Encode wrote back to the same event, line ends
// made LF.
func TestRoundTrip(t *testing.T) {
	for _, e := range []Event{{ID: "1", Name: "n", Data: "a\r\nb\rc\nd"}, {Data: ""}, {Name: "x", Data: "\n"}} {
		got, err := read(t, strings.NewReader(string(Encode(nil, e.ID, e))), 64, nil)
		want := strings.NewReplacer("\r\n", "\n", "\r", "\n").Replace(e.Data)
		if err != io.EOF || len(got) != 1 || got[0].Data != want || got[0].Name != e.Name || got[0].ID != e.ID {
			t.Fatalf("round trip of %+v = %+v, %v", e, got, err)
		}
	}
}

func TestHeartbeat(t *testing.T) {
	if got, err := read(t, strings.NewReader(string(Heartbeat)+"data: a\n\n"), 64, nil); err != io.EOF || len(got) != 1 {
		t.Fatalf("heartbeat not skipped: %+v, %v", got, err)
	}
}

// TestEncodeFieldBreaks checks that an id or name holding CR, LF or NUL is
// left out, so it can never start a field or event of its own.
func TestEncodeFieldBreaks(t *testing.T) {
	for _, bad := range []string{"7\ndata: evil", "7\revent: x", "7\x00"} {
		got := string(Encode(nil, bad, Event{Name: bad, Data: "ok"}))
		if got != "data: ok\n\n" {
			t.Errorf("Encode(%q) = %q", bad, got)
		}
	}
}
