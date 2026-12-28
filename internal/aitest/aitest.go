// Package aitest is a fake model provider on a local port, for the tests
// of the ai drivers: each request gets the next scripted answer. Only tests
// import it.
package aitest

import (
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
)

// Request is a request the server got.
type Request struct {
	Path   string
	Header http.Header
	Body   string
}

// Server answers each request with the next of its answers.
type Server struct {
	// URL is the server's base URL, on 127.0.0.1 above port 55000.
	URL string

	mu      sync.Mutex
	answers []http.HandlerFunc
	reqs    []Request
}

// listen opens a TCP listener; tests replace it.
var listen = net.Listen

// New starts a server that answers with as, in order, closed at cleanup.
func New(t testing.TB, as ...http.HandlerFunc) *Server {
	t.Helper()

	// Listen above port 55000, where nothing else of this machine listens.
	var l net.Listener
	var err error
	for range 100 {
		if l, err = listen("tcp", fmt.Sprintf("127.0.0.1:%d", 55000+rand.IntN(10000))); err == nil {
			break
		}
	}

	if err != nil {
		t.Fatal(err)

		return nil
	}

	s := &Server{answers: as}
	hs := httptest.NewUnstartedServer(http.HandlerFunc(s.serve))
	hs.Listener.Close()
	hs.Listener = l
	hs.Start()
	t.Cleanup(hs.Close)
	s.URL = hs.URL

	return s
}

// serve records r and answers with the next answer, or 500 past the last.
func (s *Server) serve(w http.ResponseWriter, r *http.Request) {
	b, _ := io.ReadAll(r.Body)
	s.mu.Lock()
	i := len(s.reqs)
	s.reqs = append(s.reqs, Request{Path: r.URL.Path, Header: r.Header.Clone(), Body: string(b)})
	s.mu.Unlock()

	if i >= len(s.answers) {
		http.Error(w, `{"error":{"type":"api_error"}}`, http.StatusInternalServerError)
		return
	}

	s.answers[i](w, r)
}

// Requests returns the requests the server got.
func (s *Server) Requests() []Request {
	s.mu.Lock()
	defer s.mu.Unlock()

	return append([]Request(nil), s.reqs...)
}

// Stream answers with the server-sent events body, as given.
func Stream(body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, body)
	}
}

// Status answers with status, the Retry-After header retry when set, and
// body.
func Status(status int, retry, body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		if retry != "" {
			w.Header().Set("Retry-After", retry)
		}

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		io.WriteString(w, body)
	}
}

// JSON answers 200 with body.
func JSON(body string) http.HandlerFunc { return Status(http.StatusOK, "", body) }
