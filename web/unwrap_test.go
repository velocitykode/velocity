package web

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// TestResponseController checks that http.ResponseController reaches the
// server's writer through the router's: a handler can set its deadlines and
// read the body while it writes.
func TestResponseController(t *testing.T) {
	// Route a handler that sets its deadlines and full duplex.
	r, _ := newRouter(t)
	r.Handle("GET /ctl", func(w http.ResponseWriter, _ *http.Request) error {
		rc := http.NewResponseController(w)
		if err := rc.SetWriteDeadline(time.Now().Add(time.Minute)); err != nil {
			return err
		}

		if err := rc.SetReadDeadline(time.Now().Add(time.Minute)); err != nil {
			return err
		}

		if err := rc.EnableFullDuplex(); err != nil {
			return err
		}

		_, err := io.WriteString(w, "ok")

		return err
	})

	srv := httptest.NewServer(r)
	defer srv.Close()

	// Each call reaches the server's writer, so the handler answers.
	resp, err := http.Get(srv.URL + "/ctl")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	b, err := io.ReadAll(resp.Body)
	if err != nil || resp.StatusCode != 200 || string(b) != "ok" {
		t.Errorf("got %d %q, %v; want 200 ok", resp.StatusCode, b, err)
	}
}
