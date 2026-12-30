package httpclient_test

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptrace"
	"runtime"
	"strings"
	"testing"
	"time"

	"go.vel.build/velocity/httpclient"
	"go.vel.build/velocity/internal/upgradehook"
)

// switchTo returns a request to url that asks for a WebSocket.
func switchTo(t *testing.T, ctx context.Context, url string) *http.Request {
	t.Helper()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		t.Fatal(err)
	}

	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", "websocket")

	return req
}

// takeAll is a check that takes every 101.
func takeAll(*http.Response) error { return nil }

// dialsLeft reports whether a goroutine of a dial still runs.
func dialsLeft() bool {
	buf := make([]byte, 1<<20)
	all := string(buf[:runtime.Stack(buf, true)])

	return strings.Contains(all, "dialConn") || strings.Contains(all, "net.(*Dialer)")
}

// TestUpgradeLookup checks that a name lookup that hangs ends with the
// context of the request, with nothing left behind, and is bounded by
// DialTimeout too.
func TestUpgradeLookup(t *testing.T) {
	hang := &net.Resolver{PreferGo: true, Dial: func(ctx context.Context, _, _ string) (net.Conn, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	}}
	for _, byCtx := range []bool{true, false} {
		cfg := httpclient.DefaultConfig()
		cfg.DialTimeout = time.Minute
		ctx := t.Context()
		if byCtx {
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(ctx, 50*time.Millisecond)
			defer cancel()
		} else {
			cfg.DialTimeout = 50 * time.Millisecond
		}

		c, err := httpclient.NewResolver(cfg, nil, hang)
		if err != nil {
			t.Fatal(err)
		}

		start := time.Now()
		_, _, err = upgradehook.Upgrade(c, switchTo(t, ctx, "http://slow-dns.test/"+secret), takeAll)
		if ne, ok := errors.AsType[net.Error](err); !ok || !ne.Timeout() || time.Since(start) > 5*time.Second || strings.Contains(err.Error(), secret) {
			t.Errorf("by ctx %v: err = %v after %v", byCtx, err, time.Since(start))
		}

		for i := 0; dialsLeft(); i++ {
			if i > 200 {
				t.Fatalf("by ctx %v: a dial is left behind", byCtx)
			}

			time.Sleep(10 * time.Millisecond)
		}
	}
}

// TestUpgradeGuard checks that a name is judged by the address it resolves
// to when it is dialed.
func TestUpgradeGuard(t *testing.T) {
	c := netClient(t, httpclient.DefaultConfig(), nil, &fakeDNS{answer: always("10.0.0.7"), seen: map[string]int{}})
	_, _, err := upgradehook.Upgrade(c, switchTo(t, t.Context(), "http://inside.test/"+secret), takeAll)
	if !errors.Is(err, httpclient.ErrBlocked) || strings.Contains(err.Error(), "10.0.0.7") || strings.Contains(err.Error(), secret) {
		t.Errorf("err = %v", err)
	}
}

// TestUpgradeCheck checks that the error of check comes back, that the
// connection is closed then, and that a trace of the caller's own still
// sees the connection.
func TestUpgradeCheck(t *testing.T) {
	gone := make(chan error, 1)
	srv := newServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		nc, brw, err := http.NewResponseController(w).Hijack()
		if err != nil {
			t.Error(err)
			return
		}

		defer nc.Close()
		nc.Write([]byte("HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n\r\n"))
		nc.SetReadDeadline(time.Now().Add(5 * time.Second))
		_, err = brw.ReadByte()
		gone <- err
	}))
	cfg := httpclient.DefaultConfig()
	cfg.Allow = loopback
	c := netClient(t, cfg, nil, nil)
	saw := false
	ctx := httptrace.WithClientTrace(t.Context(), &httptrace.ClientTrace{GotConn: func(httptrace.GotConnInfo) { saw = true }})
	refused := errors.New("not this one")
	_, _, err := upgradehook.Upgrade(c, switchTo(t, ctx, srv.URL+"/"+secret), func(r *http.Response) error {
		if r.StatusCode != http.StatusSwitchingProtocols {
			t.Errorf("check got %d", r.StatusCode)
		}

		return refused
	})
	if !errors.Is(err, refused) || strings.Contains(err.Error(), secret) || !saw {
		t.Errorf("err = %v, the caller's trace ran %v", err, saw)
	}

	if err := <-gone; err == nil || strings.Contains(err.Error(), "timeout") {
		t.Errorf("the server's read = %v, want a closed connection", err)
	}
}
