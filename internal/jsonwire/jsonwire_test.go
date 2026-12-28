package jsonwire

import (
	"bytes"
	jsonv1 "encoding/json"
	"errors"
	"math"
	"testing"
	"time"
)

// sample holds what v1 and v2 encode differently by default.
type sample struct {
	HTML   string
	Map    map[string]int
	Nil    []int
	Bytes  []byte
	Wait   time.Duration
	Empty  string `json:",omitempty"`
	Lower  int    `json:"lower"`
	Broken string
}

// TestSameAsV1 checks that Marshal, Write and Unmarshal give what
// encoding/json gives.
func TestSameAsV1(t *testing.T) {
	v := sample{HTML: "<a href='x'>&</a>\u2028", Map: map[string]int{"b": 2, "a": 1}, Bytes: []byte{1, 2}, Wait: time.Second, Lower: 3, Broken: "\xff"}
	want, err := jsonv1.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}

	if got, err := Marshal(v); err != nil || !bytes.Equal(got, want) {
		t.Errorf("Marshal = %s, %v\nwant %s", got, err, want)
	}

	var buf, v1buf bytes.Buffer
	if err := jsonv1.NewEncoder(&v1buf).Encode(v); err != nil {
		t.Fatal(err)
	}

	if err := Write(&buf, v); err != nil || buf.String() != v1buf.String() {
		t.Errorf("Write = %q, %v\nwant %q", buf.String(), err, v1buf.String())
	}

	// v1 matches names case-insensitively and keeps the last duplicate.
	var got, v1got sample
	in := []byte(`{"html":"x","LOWER":1,"lower":2}`)
	if err := Unmarshal(in, &got); err != nil {
		t.Fatal(err)
	}

	if err := jsonv1.Unmarshal(in, &v1got); err != nil {
		t.Fatal(err)
	}

	if got.HTML != v1got.HTML || got.Lower != v1got.Lower {
		t.Errorf("Unmarshal = %+v, want %+v", got, v1got)
	}
}

// failWriter fails every write.
type failWriter struct{}

func (failWriter) Write([]byte) (int, error) { return 0, errors.ErrUnsupported }

// TestWriteFails checks that Write writes nothing for a value it cannot
// encode, and returns the writer's error.
func TestWriteFails(t *testing.T) {
	var buf bytes.Buffer
	if err := Write(&buf, math.NaN()); err == nil || buf.Len() != 0 {
		t.Errorf("Write(NaN) = %v, wrote %q", err, buf.String())
	}

	if err := Write(failWriter{}, 1); !errors.Is(err, errors.ErrUnsupported) {
		t.Errorf("Write to a failing writer = %v", err)
	}
}
