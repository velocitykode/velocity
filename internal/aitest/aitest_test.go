package aitest

import (
	"errors"
	"io"
	"net"
	"net/http"
	"testing"
)

// failTB records a Fatal instead of ending the test.
type failTB struct {
	testing.TB
	failed bool
}

func (f *failTB) Fatal(...any) { f.failed = true }

func TestServer(t *testing.T) {
	s := New(t, JSON(`{"a":1}`), Stream("data: x\n\n"), Status(429, "3", "{}"))
	for i, want := range []string{`{"a":1}`, "data: x\n\n", "{}", ""} {
		resp, err := http.Post(s.URL+"/p", "application/json", nil)
		if err != nil {
			t.Fatal(err)
		}

		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if i < 3 && string(b) != want {
			t.Fatalf("answer %d = %q", i, b)
		}

		if i == 3 && resp.StatusCode != 500 {
			t.Fatalf("past the last = %d", resp.StatusCode)
		}
	}

	if r := s.Requests(); len(r) != 4 || r[0].Path != "/p" {
		t.Fatalf("requests = %+v", r)
	}

	// A port it cannot listen on fails the test.
	old := listen
	t.Cleanup(func() { listen = old })
	listen = func(string, string) (net.Listener, error) { return nil, errors.New("in use") }
	f := &failTB{TB: t}
	if New(f) != nil || !f.failed {
		t.Fatal("New passed without a port")
	}
}
