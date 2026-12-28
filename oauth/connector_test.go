package oauth

import (
	"context"
	"crypto/rand"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"go.vel.build/velocity/config"
	"go.vel.build/velocity/httpclient"
	"go.vel.build/velocity/internal/apptest"
	"go.vel.build/velocity/internal/testkit"
)

// testConnector returns a Connector with no database, enough for the
// checks Finish runs before it reads one.
func testConnector(t *testing.T) *Connector {
	return &Connector{sealer: testkit.Keyring(t), redirect: "https://app.test/cb"}
}

// finishWith runs Finish for owner with a start cookie of st, or none for
// a zero st, and the callback query q.
func (c *Connector) finishWith(owner string, st connectState, q url.Values) error {
	r := httptest.NewRequest(http.MethodGet, c.callback(st.Issuer, st.Resource)+"?"+q.Encode(), nil)
	if st.State != "" {
		r.AddCookie(&http.Cookie{Name: connectCookie, Value: sealJSON(c.sealer, purposeConnect, []connectState{st})})
	}

	_, err := c.Finish(httptest.NewRecorder(), r, owner)

	return err
}

// TestFinishChecks checks Finish refuses a callback with no cookie, a
// broken one, another owner, another state, or one past its time, before
// anything is sent; the suite checks iss.
func TestFinishChecks(t *testing.T) {
	c := testConnector(t)
	st := connectState{Owner: "u1", State: "s1", Issuer: "https://as.test", Expires: time.Now().Add(time.Minute).Unix()}
	ok := url.Values{"state": {"s1"}, "code": {"c"}, "iss": {"https://as.test"}}

	// The start cookie and the state.
	old := st
	old.Expires = time.Now().Add(-time.Second).Unix()
	for what, err := range map[string]error{
		"no cookie":     c.finishWith("u1", connectState{}, ok),
		"another owner": c.finishWith("u2", st, ok),
		"no owner":      c.finishWith("", st, ok),
		"another state": c.finishWith("u1", st, url.Values{"state": {"s2"}, "iss": {"https://as.test"}}),
		"past its time": c.finishWith("u1", old, ok),
	} {
		if !errors.Is(err, errConnect) {
			t.Errorf("%s = %v", what, err)
		}
	}

	r := httptest.NewRequest(http.MethodGet, "https://app.test/cb?state=s1", nil)
	r.AddCookie(&http.Cookie{Name: connectCookie, Value: "broken"})
	if _, err := c.Finish(httptest.NewRecorder(), r, "u1"); !errors.Is(err, errConnect) {
		t.Fatalf("broken cookie = %v", err)
	}
}

// TestAudience checks which tokens may go to a resource.
func TestAudience(t *testing.T) {
	enc := func(s string) string { return b64.EncodeToString([]byte(s)) }
	for tok, want := range map[string]bool{
		"opaque":                  true,
		"a.!!.c":                  false,
		"a." + enc("nope") + ".c": false,
		"a..c":                    false,
		"a.YQ\n.c":                false,
		"a." + enc(`{"aud":"https://r.test"}`) + ".c":       true,
		"a." + enc(`{"aud":["x","https://r.test"]}`) + ".c": true,
		"a." + enc(`{"aud":"https://other.test"}`) + ".c":   false,
		"a." + enc(`{}`) + ".c":                             false,
		"a." + enc(`{"aud":7}`) + ".c":                      false,
	} {
		if got := audienceOK(tok, "https://r.test"); got != want {
			t.Errorf("audienceOK(%q) = %v", tok, got)
		}
	}
}

// TestFlights checks a caller that waits on a run in progress returns at
// its own end, and the run goes on.
func TestFlights(t *testing.T) {
	var f flights
	started, release := make(chan struct{}), make(chan struct{})
	done := make(chan string)
	go func() {
		v, _ := f.do(context.Background(), flightKey{kind: "k"}, func(context.Context) (string, error) {
			close(started)
			<-release
			return "v", nil
		})
		done <- v
	}()

	<-started
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := f.do(ctx, flightKey{kind: "k"}, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("waiter = %v", err)
	}

	close(release)
	if v := <-done; v != "v" {
		t.Fatalf("run = %q", v)
	}
}

// TestConnectorBits checks revocation with no endpoint sends nothing, and
// the app's Name names the client.
func TestConnectorBits(t *testing.T) {
	testConnector(t).revokeAt(t.Context(), "", tokenAnswer{Access: "a"}, "c", config.Secret{})
	if n := appName(apptest.New(t, nil, map[string]any{"Name": "shop"})); n != "shop" {
		t.Fatalf("appName = %q", n)
	}
}

// TestConnectCookie checks the start cookie keeps the last five connects
// under 4 KiB at their longest, drops the oldest when one is too long, and
// a missing or broken cookie waits for nothing.
func TestConnectCookie(t *testing.T) {
	c := testConnector(t)
	long := func(n int) connectState {
		u := "https://" + strings.Repeat("a", 40) + ".test/" + strings.Repeat("p", 40)
		return connectState{Owner: strings.Repeat("o", 64), State: rand.Text() + strconv.Itoa(n), Verifier: rand.Text() + rand.Text(), Resource: u, Issuer: u, ClientID: u, Scopes: []string{"apps:read", "apps:write"},
			Expires: time.Now().Add(time.Minute).Unix()}
	}

	// Six at their longest: the last five, under 4 KiB with the name and
	// attributes.
	var p []connectState
	for n := range 6 {
		p = append(p, long(n))
	}

	w := httptest.NewRecorder()
	c.setConnects(w, p)
	set := w.Header().Get("Set-Cookie")
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	r.Header.Set("Cookie", strings.SplitN(set, ";", 2)[0])
	got := c.connectsOf(r)
	if len(set) >= 4096 || len(got) != maxConnects || got[0].State != p[1].State {
		t.Fatalf("cookie of %d bytes holds %d", len(set), len(got))
	}

	// One too long for the cookie drops the older ones.
	huge := long(9)
	huge.Resource = strings.Repeat("r", 1800)
	w = httptest.NewRecorder()
	c.setConnects(w, append(p[:4], huge))
	r.Header.Set("Cookie", strings.SplitN(w.Header().Get("Set-Cookie"), ";", 2)[0])
	if got := c.connectsOf(r); len(got) == 0 || len(got) >= maxConnects || got[len(got)-1].State != huge.State {
		t.Fatalf("kept %d", len(got))
	}

	// None at all deletes it; a broken one waits for nothing.
	w = httptest.NewRecorder()
	c.setConnects(w, []connectState{{Resource: strings.Repeat("r", 5000)}})
	if !strings.Contains(w.Header().Get("Set-Cookie"), "Max-Age=0") {
		t.Fatalf("cookie %q", w.Header().Get("Set-Cookie"))
	}

	r.Header.Set("Cookie", connectCookie+"=broken")
	if got := c.connectsOf(r); got != nil {
		t.Fatalf("broken cookie gave %d", len(got))
	}
}

// TestFinishMetadata checks Finish fails when the issuer's metadata cannot
// be had, before anything is sent.
func TestFinishMetadata(t *testing.T) {
	app := apptest.New(t, nil, map[string]any{"RateLimitDriver": "memory"})
	client, err := httpclient.NewTest(httpclient.DefaultConfig(), nil, nil, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNotFound) }))
	if err != nil {
		t.Fatal(err)
	}

	c := testConnector(t)
	c.client, c.servers = client, app.Cache.Space(serverSpace)
	st := connectState{Owner: "u1", State: "s1", Issuer: "https://as.test", Expires: time.Now().Add(time.Minute).Unix()}
	if err := c.finishWith("u1", st, url.Values{"state": {"s1"}}); err == nil || errors.Is(err, errConnect) {
		t.Fatalf("Finish = %v", err)
	}
}

// TestFlightsPanic checks a run that panics clears its entry and gives its
// error to the caller and the waiters, and the next caller runs again.
func TestFlightsPanic(t *testing.T) {
	var f flights
	key := flightKey{kind: "k"}
	started, release := make(chan struct{}), make(chan struct{})
	done := make(chan error)
	go func() {
		_, err := f.do(context.Background(), key, func(context.Context) (string, error) {
			close(started)
			<-release
			panic("boom")
		})
		done <- err
	}()

	<-started
	waited := make(chan error)
	go func() {
		_, err := f.do(context.Background(), key, nil)
		waited <- err
	}()

	time.Sleep(10 * time.Millisecond)
	close(release)
	if err := <-done; err == nil || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("caller = %v", err)
	}

	if err := <-waited; err == nil {
		t.Fatal("waiter = nil")
	}

	if v, err := f.do(context.Background(), key, func(context.Context) (string, error) { return "again", nil }); v != "again" || err != nil {
		t.Fatalf("next = %q, %v", v, err)
	}
}

// TestTokenCallNoRedirect checks a token call whose endpoint redirects is
// refused with the 3xx: nothing reaches the target, and the client's
// secret goes nowhere else.
func TestTokenCallNoRedirect(t *testing.T) {
	var elsewhere atomic.Int32
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/token" {
			http.Redirect(w, r, "https://evil.test/steal", http.StatusFound)

			return
		}

		elsewhere.Add(1)
	})
	hc, err := httpclient.NewTest(httpclient.DefaultConfig(), nil, nil, h)
	if err != nil {
		t.Fatal(err)
	}

	c := testConnector(t)
	c.client = hc
	_, err = c.tokenCall(t.Context(), "https://as.test/token", url.Values{"grant_type": {"refresh_token"}}, "cid", config.NewSecret("secret"))
	if tr, ok := errors.AsType[*tokenRefused](err); !ok || tr.status != http.StatusFound || elsewhere.Load() != 0 {
		t.Fatalf("token call = %v, elsewhere %d", err, elsewhere.Load())
	}
}
