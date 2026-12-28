package httpclient_test

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"go.vel.build/velocity/httpclient"
)

// h2Server is an HTTP/2 server on 127.0.0.1 that answers each complete
// request with RST_STREAM REFUSED_STREAM for the first refuse requests, then
// 200. It counts the complete requests on seen.
func h2Server(t *testing.T, refuse int32, seen *atomic.Int32) (string, *x509.CertPool) {
	t.Helper()

	// Borrow a test certificate.
	ts := httptest.NewTLSServer(nil)
	cert := ts.TLS.Certificates[0]
	pool := x509.NewCertPool()
	pool.AddCert(ts.Certificate())
	ts.Close()

	ln, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: []tls.Certificate{cert}, NextProtos: []string{"h2"}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })

	// frame writes one HTTP/2 frame.
	frame := func(c net.Conn, typ, flags byte, stream uint32, p []byte) {
		h := make([]byte, 9)
		h[0], h[1], h[2] = byte(len(p)>>16), byte(len(p)>>8), byte(len(p))
		h[3], h[4] = typ, flags
		binary.BigEndian.PutUint32(h[5:], stream)
		c.Write(append(h, p...))
	}

	// serve reads frames and answers each request at its END_STREAM. A
	// connection that does not open with the HTTP/2 preface is closed.
	serve := func(c net.Conn) {
		defer c.Close()
		pre := make([]byte, 24)
		if _, err := io.ReadFull(c, pre); err != nil || string(pre) != "PRI * HTTP/2.0\r\n\r\nSM\r\n\r\n" {
			return
		}

		frame(c, 4, 0, 0, nil)
		for {
			h := make([]byte, 9)
			if _, err := io.ReadFull(c, h); err != nil {
				return
			}

			n := int(h[0])<<16 | int(h[1])<<8 | int(h[2])
			typ, flags := h[3], h[4]
			sid := binary.BigEndian.Uint32(h[5:]) & 0x7fffffff
			if _, err := io.ReadFull(c, make([]byte, n)); err != nil {
				return
			}

			switch {
			case typ == 4 && flags&1 == 0:
				frame(c, 4, 1, 0, nil)
			case (typ == 1 || typ == 0) && flags&1 != 0 && seen.Add(1) <= refuse:
				frame(c, 3, 0, sid, []byte{0, 0, 0, 7})
			case (typ == 1 || typ == 0) && flags&1 != 0:
				frame(c, 1, 0x5, sid, []byte{0x88})
			}
		}
	}

	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}

			go serve(c)
		}
	}()

	return ln.Addr().String(), pool
}

// TestTransportResend checks that the transport never sends an unkeyed POST
// again when the server refuses its stream after the whole request, that a
// request with an Idempotency-Key keeps the transport's resend, and, as the
// package doc says, that HTTP/2 sends a bodyless POST or PATCH again, keyed
// or not.
func TestTransportResend(t *testing.T) {
	tests := []struct {
		name   string
		method string
		body   bool
		key    string
		// want is how many times the server gets the whole request; ok is
		// whether Do ends with the 200.
		want int32
		ok   bool
	}{
		{"unkeyed", http.MethodPost, true, "", 1, false},
		{"keyed", http.MethodPost, true, "Idempotency-Key", 3, true},
		{"x-keyed", http.MethodPost, true, "X-Idempotency-Key", 3, true},
		{"bodyless", http.MethodPost, false, "", 3, true},
		{"bodyless, lower case", "post", false, "", 3, true},
		{"bodyless PATCH", http.MethodPatch, false, "", 3, true},
		{"bodyless, keyed", http.MethodPost, false, "Idempotency-Key", 3, true},
	}
	for _, tt := range tests {
		var seen atomic.Int32
		addr, pool := h2Server(t, 2, &seen)

		cfg := httpclient.DefaultConfig()
		cfg.Allow = loopback
		cfg.RootCAs = pool
		cfg.Timeout = 20 * time.Second
		c, err := httpclient.New(cfg, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()

		req, err := httpclient.NewJSON(t.Context(), tt.method, "https://"+addr+"/charge", map[string]int{"cents": 100})
		if !tt.body {
			req, err = http.NewRequestWithContext(t.Context(), tt.method, "https://"+addr+"/charge", nil)
		}

		if err != nil {
			t.Fatal(err)
		}

		if tt.key != "" {
			req.Header.Set(tt.key, "order-1001")
		}

		resp, err := c.Do(req)
		if err == nil {
			resp.Body.Close()
		}

		if seen.Load() != tt.want || (err == nil) != tt.ok {
			t.Errorf("%s: the server got the POST %d times, err %v; want %d times, ok %v", tt.name, seen.Load(), err, tt.want, tt.ok)
		}
	}
}

// TestBodylessPost checks that a bodyless POST or PATCH, keyed or not, keeps
// HTTP/2 and sends Content-Length: 0.
func TestBodylessPost(t *testing.T) {
	type seen struct {
		proto  int
		length string
		te     []string
	}
	got := make(chan seen, 1)
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got <- seen{r.ProtoMajor, r.Header.Get("Content-Length"), r.TransferEncoding}
	}))
	srv.EnableHTTP2 = true
	srv.StartTLS()
	defer srv.Close()

	pool := x509.NewCertPool()
	pool.AddCert(srv.Certificate())
	cfg := httpclient.DefaultConfig()
	cfg.Allow = loopback
	cfg.RootCAs = pool
	c, err := httpclient.New(cfg, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	tests := []struct {
		name, method, key string
		want              seen
	}{
		{"unkeyed POST", http.MethodPost, "", seen{2, "0", nil}},
		{"unkeyed PATCH", http.MethodPatch, "", seen{2, "0", nil}},
		{"keyed POST", http.MethodPost, "Idempotency-Key", seen{2, "0", nil}},
		{"GET", http.MethodGet, "", seen{2, "", nil}},
	}
	for _, tt := range tests {
		req, _ := http.NewRequestWithContext(t.Context(), tt.method, srv.URL+"/", nil)
		if tt.key != "" {
			req.Header.Set(tt.key, "order-1001")
		}

		resp, err := c.Do(req)
		if err != nil {
			t.Fatalf("%s: %v", tt.name, err)
		}
		resp.Body.Close()

		if s := <-got; s.proto != tt.want.proto || s.length != tt.want.length || len(s.te) != 0 {
			t.Errorf("%s: HTTP/%d, Content-Length %q, Transfer-Encoding %v; want HTTP/%d, %q, none", tt.name, s.proto, s.length, s.te, tt.want.proto, tt.want.length)
		}
	}
}
