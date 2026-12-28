package httpclient_test

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"go.vel.build/velocity/httpclient"
	"go.vel.build/velocity/internal/noredirect"
	"go.vel.build/velocity/log"
)

// secret is a value a URL carries that no error or log line may show.
const secret = "s3cr3t"

// memClient returns a NewTest client for cfg and h, and fails the test if
// NewTest refuses them.
func memClient(t *testing.T, cfg httpclient.Config, h http.Handler) *httpclient.Client {
	t.Helper()

	return memClientWith(t, cfg, nil, nil, h)
}

// memClientWith is memClient with a logger and a request id func.
func memClientWith(t *testing.T, cfg httpclient.Config, logger *log.Logger, requestID func(context.Context) string, h http.Handler) *httpclient.Client {
	t.Helper()
	c, err := httpclient.NewTest(cfg, logger, requestID, h)
	if err != nil {
		t.Fatalf("NewTest: %v", err)
	}

	return c
}

// lineLog returns a logger that writes lines in format, json or text, to w.
func lineLog(t *testing.T, format string, w io.Writer) *log.Logger {
	t.Helper()
	logger, err := log.NewWriter(log.Config{Format: format, Level: "debug"}, w)
	if err != nil {
		t.Fatal(err)
	}

	return logger
}

// get sends a GET for target and returns the status and the whole body.
func get(t *testing.T, c *httpclient.Client, target string) (int, string, error) {
	t.Helper()
	resp, err := c.Get(t.Context(), target)
	if err != nil {
		return 0, "", err
	}
	defer resp.Body.Close()

	b, err := io.ReadAll(resp.Body)

	return resp.StatusCode, string(b), err
}

// recorder answers with the next status in statuses, the last one after
// that, and keeps the time, method, body and X-Request-Id of each request.
type recorder struct {
	mu       sync.Mutex
	statuses []int
	header   http.Header
	times    []time.Time
	bodies   []string
	ids      []string
}

// ServeHTTP answers one request.
func (r *recorder) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	b, _ := io.ReadAll(req.Body)
	r.mu.Lock()
	n := len(r.times)
	r.times = append(r.times, time.Now())
	r.bodies = append(r.bodies, string(b))
	r.ids = append(r.ids, req.Header.Get("X-Request-Id"))
	status := r.statuses[min(n, len(r.statuses)-1)]
	r.mu.Unlock()

	maps.Copy(w.Header(), r.header)

	w.WriteHeader(status)
	fmt.Fprintf(w, "attempt %d", n+1)
}

// count returns how many requests reached r.
func (r *recorder) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()

	return len(r.times)
}

// TestDefaultConfig checks the defaults the page states.
func TestDefaultConfig(t *testing.T) {
	cfg := httpclient.DefaultConfig()
	want := httpclient.Config{
		Timeout:       30 * time.Second,
		DialTimeout:   5 * time.Second,
		TLSTimeout:    5 * time.Second,
		HeaderTimeout: 10 * time.Second,
		MaxBody:       1 << 20,
		MaxRedirects:  5,
		Retries:       2,
	}
	if fmt.Sprintf("%+v", cfg) != fmt.Sprintf("%+v", want) {
		t.Errorf("DefaultConfig = %+v, want %+v", cfg, want)
	}
}

// TestNewRefuses checks that New and NewTest refuse a limit not above zero,
// a negative count, a bad Allow prefix and a nil handler, naming each.
func TestNewRefuses(t *testing.T) {
	for _, tt := range []struct {
		name string
		edit func(*httpclient.Config)
		want string
	}{
		{"timeout", func(c *httpclient.Config) { c.Timeout = 0 }, "httpclient: Timeout=0s must be above zero"},
		{"dial", func(c *httpclient.Config) { c.DialTimeout = -time.Second }, "httpclient: DialTimeout=-1s must be above zero"},
		{"tls", func(c *httpclient.Config) { c.TLSTimeout = 0 }, "httpclient: TLSTimeout=0s must be above zero"},
		{"header", func(c *httpclient.Config) { c.HeaderTimeout = 0 }, "httpclient: HeaderTimeout=0s must be above zero"},
		{"body", func(c *httpclient.Config) { c.MaxBody = 0 }, "httpclient: MaxBody=0 must be above zero"},
		{"redirects", func(c *httpclient.Config) { c.MaxRedirects = -1 }, "httpclient: MaxRedirects=-1 must not be below zero"},
		{"retries", func(c *httpclient.Config) { c.Retries = -1 }, "httpclient: Retries=-1 must not be below zero"},
		{"big body", func(c *httpclient.Config) { c.MaxBody = 256<<20 + 1 }, "httpclient: MaxBody=268435457 must be at most 268435456"},
		{"many redirects", func(c *httpclient.Config) { c.MaxRedirects = 11 }, "httpclient: MaxRedirects=11 must be at most 10"},
		{"many retries", func(c *httpclient.Config) { c.Retries = 6 }, "httpclient: Retries=6 must be at most 5"},
		{"allow", func(c *httpclient.Config) { c.Allow = []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8"), {}} }, "httpclient: Allow[1]=invalid Prefix is not a valid prefix"},
		{"mapped allow", func(c *httpclient.Config) { c.Allow = []netip.Prefix{netip.MustParsePrefix("::ffff:10.0.0.0/104")} }, "httpclient: Allow[0]=::ffff:10.0.0.0/104 is IPv4-mapped; write it as IPv4"},
		{"zero", func(c *httpclient.Config) { *c = httpclient.Config{} }, "httpclient: Timeout=0s must be above zero\nhttpclient: DialTimeout=0s must be above zero\nhttpclient: TLSTimeout=0s must be above zero\nhttpclient: HeaderTimeout=0s must be above zero\nhttpclient: MaxBody=0 must be above zero"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cfg := httpclient.DefaultConfig()
			tt.edit(&cfg)
			if c, err := httpclient.New(cfg, nil, nil); c != nil || err == nil || err.Error() != tt.want {
				t.Errorf("New = %v, %v, want %s", c, err, tt.want)
			}

			if c, err := httpclient.NewTest(cfg, nil, nil, http.NotFoundHandler()); c != nil || err == nil || err.Error() != tt.want {
				t.Errorf("NewTest = %v, %v, want %s", c, err, tt.want)
			}
		})
	}

	// Zero redirects and zero retries are limits too, and so is each upper bound.
	cfg := httpclient.DefaultConfig()
	cfg.MaxRedirects, cfg.Retries = 0, 0
	if _, err := httpclient.New(cfg, nil, nil); err != nil {
		t.Errorf("New with 0 redirects and retries = %v", err)
	}

	cfg.MaxBody, cfg.MaxRedirects, cfg.Retries = 256<<20, 10, 5
	if _, err := httpclient.New(cfg, nil, nil); err != nil {
		t.Errorf("New at the upper bounds = %v", err)
	}

	if _, err := httpclient.NewTest(httpclient.DefaultConfig(), nil, nil, nil); err == nil || err.Error() != "httpclient: Handler is nil" {
		t.Errorf("NewTest(nil handler) = %v", err)
	}
}

// TestClose checks that Close closes the idle connections and a client
// still works after it.
func TestClose(t *testing.T) {
	c := memClient(t, httpclient.DefaultConfig(), http.NotFoundHandler())
	if err := c.Close(); err != nil {
		t.Fatalf("Close = %v", err)
	}

	resp, err := c.Get(t.Context(), "https://api.example/x")
	if err != nil {
		t.Fatal(err)
	}

	resp.Body.Close()
}

// TestNewTest checks that a NewTest client answers an https URL from the
// handler with no network and no TLS.
func TestNewTest(t *testing.T) {
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "%s %s tls=%v", r.Method, r.Host, r.TLS != nil)
	})

	c := memClient(t, httpclient.DefaultConfig(), h)
	status, body, err := get(t, c, "https://rates.example.com/latest")
	if err != nil || status != 200 || body != "GET rates.example.com tls=false" {
		t.Errorf("Get = %d %q %v", status, body, err)
	}
}

// TestDoNilRequest checks that Do refuses a nil request or URL.
func TestDoNilRequest(t *testing.T) {
	c := memClient(t, httpclient.DefaultConfig(), http.NotFoundHandler())
	for _, req := range []*http.Request{nil, {Method: http.MethodGet}} {
		if resp, err := c.Do(req); resp != nil || err == nil || err.Error() != "httpclient: nil request" {
			t.Errorf("Do(%v) = %v, %v", req, resp, err)
		}
	}
}

// TestGetBadURL checks that a URL Get cannot parse fails without showing
// the URL.
func TestGetBadURL(t *testing.T) {
	c := memClient(t, httpclient.DefaultConfig(), http.NotFoundHandler())
	_, err := c.Get(t.Context(), "http://user:"+secret+"@x/%zz?token="+secret)
	if err == nil || strings.Contains(err.Error(), secret) || !strings.HasPrefix(err.Error(), "httpclient: bad URL: ") {
		t.Errorf("Get = %v", err)
	}

	if _, err := c.Get(nil, "http://x/"); err == nil {
		t.Error("Get(nil ctx) = nil error")
	}
}

// TestMaxBody checks that a body of MaxBody bytes reads whole, one byte more
// fails with ErrTooLarge after MaxBody bytes, and an endless body ends.
func TestMaxBody(t *testing.T) {
	cfg := httpclient.DefaultConfig()
	cfg.MaxBody = 10
	for _, tt := range []struct {
		name string
		body func(w io.Writer)
		read int
		err  error
	}{
		{"at cap", func(w io.Writer) { io.WriteString(w, "0123456789") }, 10, nil},
		{"over cap", func(w io.Writer) { io.WriteString(w, "0123456789x") }, 10, httpclient.ErrTooLarge},
		{"endless", func(w io.Writer) {
			for {
				if _, err := io.WriteString(w, "xxxxxxxx"); err != nil {
					return
				}
			}
		}, 10, httpclient.ErrTooLarge},
	} {
		t.Run(tt.name, func(t *testing.T) {
			h := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { tt.body(w) })
			c := memClient(t, cfg, h)
			_, body, err := get(t, c, "http://api.test/")
			if len(body) != tt.read || !errors.Is(err, tt.err) {
				t.Errorf("read %d bytes, %v, want %d, %v", len(body), err, tt.read, tt.err)
			}
		})
	}
}

// TestMaxBodySticky checks that every Read after ErrTooLarge fails too, and
// that an empty read before the cap passes through.
func TestMaxBodySticky(t *testing.T) {
	cfg := httpclient.DefaultConfig()
	cfg.MaxBody = 4
	c := memClient(t, cfg, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, "123456") }))
	resp, err := c.Get(t.Context(), "http://api.test/")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	if n, err := resp.Body.Read(nil); n != 0 || err != nil {
		t.Errorf("Read(nil) = %d, %v", n, err)
	}

	b := make([]byte, 100)
	n, err := io.ReadFull(resp.Body, b)
	if n != 4 || !errors.Is(err, httpclient.ErrTooLarge) {
		t.Errorf("ReadFull = %d, %v", n, err)
	}

	if n, err := resp.Body.Read(b); n != 0 || !errors.Is(err, httpclient.ErrTooLarge) {
		t.Errorf("Read after cap = %d, %v", n, err)
	}
}

// TestMaxBodyGzip checks that the cap counts the bytes after the transport
// decompresses a gzip body, so a small compressed body cannot fill memory.
func TestMaxBodyGzip(t *testing.T) {
	var zipped bytes.Buffer
	zw := gzip.NewWriter(&zipped)
	zw.Write(make([]byte, 8<<20))
	zw.Close()

	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Encoding", "gzip")
		w.Write(zipped.Bytes())
	})

	c := memClient(t, httpclient.DefaultConfig(), h)
	_, body, err := get(t, c, "http://api.test/")
	if len(body) != 1<<20 || !errors.Is(err, httpclient.ErrTooLarge) {
		t.Errorf("read %d bytes of %d compressed, %v", len(body), zipped.Len(), err)
	}
}

// TestTimeoutBody checks that Timeout bounds reading the body too.
func TestTimeoutBody(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			io.WriteString(w, "start")
			w.(http.Flusher).Flush()
			select {
			case <-time.After(time.Hour):
			case <-r.Context().Done():
			}
		})

		c := memClient(t, httpclient.DefaultConfig(), h)
		start := time.Now()
		resp, err := c.Get(t.Context(), "http://slow.test/")
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()

		_, err = io.ReadAll(resp.Body)
		if !errors.Is(err, context.DeadlineExceeded) || time.Since(start) != 30*time.Second {
			t.Errorf("ReadAll = %v after %s", err, time.Since(start))
		}
	})
}

// TestHeaderTimeout checks that a server slow to send headers fails the
// attempt at HeaderTimeout, and that the attempt is retried.
func TestHeaderTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var mu sync.Mutex
		n := 0
		h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			n++
			mu.Unlock()
			select {
			case <-time.After(time.Hour):
			case <-r.Context().Done():
			}
		})

		cfg := httpclient.DefaultConfig()
		cfg.Retries = 1
		cfg.Timeout = time.Minute
		c := memClient(t, cfg, h)
		start := time.Now()
		_, err := c.Get(t.Context(), "http://slow.test/")
		ne, ok := errors.AsType[net.Error](err)
		if !ok || !ne.Timeout() || !strings.Contains(err.Error(), "timeout awaiting response headers") {
			t.Errorf("Get = %v", err)
		}

		// Two attempts of 10s each, and a backoff under 200ms between.
		mu.Lock()
		defer mu.Unlock()
		if d := time.Since(start); d < 20*time.Second || d >= 20*time.Second+200*time.Millisecond || n != 2 {
			t.Errorf("took %s over %d attempts", d, n)
		}
	})
}

// TestTimeoutWhole checks that Timeout ends a call whose attempts and waits
// together run past it, with the deadline error.
func TestTimeoutWhole(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		rec := &recorder{statuses: []int{503}, header: http.Header{"Retry-After": {"4"}}}
		cfg := httpclient.DefaultConfig()
		cfg.Timeout = 10 * time.Second
		cfg.Retries = 5
		c := memClient(t, cfg, rec)

		// Waits of 4s fit twice in 10s; the third does not, so the 503 comes
		// back at once.
		start := time.Now()
		status, _, err := get(t, c, "http://api.test/")
		if err != nil || status != 503 || rec.count() != 3 || time.Since(start) != 8*time.Second {
			t.Errorf("Get = %d, %v after %d attempts in %s", status, err, rec.count(), time.Since(start))
		}
	})
}

// TestRedirects checks that up to MaxRedirects redirects are followed, one
// more fails with ErrRedirects, and 0 follows none.
func TestRedirects(t *testing.T) {
	// hop redirects /n to /n-1 until /0.
	hop := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n, _ := strconv.Atoi(strings.TrimPrefix(r.URL.Path, "/"))
		if n == 0 {
			io.WriteString(w, "end")
			return
		}

		http.Redirect(w, r, "/"+strconv.Itoa(n-1)+"?token="+secret, http.StatusFound)
	})

	for _, tt := range []struct {
		max, hops int
		ok        bool
	}{{5, 5, true}, {5, 6, false}, {0, 0, true}, {0, 1, false}, {1, 1, true}} {
		cfg := httpclient.DefaultConfig()
		cfg.MaxRedirects = tt.max
		c := memClient(t, cfg, hop)
		status, body, err := get(t, c, "https://api.test/"+strconv.Itoa(tt.hops))
		switch {
		case tt.ok && (err != nil || status != 200 || body != "end"):
			t.Errorf("max %d, %d hops: %d %q %v", tt.max, tt.hops, status, body, err)
		case !tt.ok && (!errors.Is(err, httpclient.ErrRedirects) || strings.Contains(err.Error(), secret)):
			t.Errorf("max %d, %d hops: err %v, want ErrRedirects without the query", tt.max, tt.hops, err)
		}
	}
}

// TestNoRedirect checks that a request marked by noredirect gets the 3xx
// answer itself and the target is never asked.
func TestNoRedirect(t *testing.T) {
	var reached atomic.Int32
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/next" {
			reached.Add(1)
		}

		http.Redirect(w, r, "/next", http.StatusFound)
	})
	c := memClient(t, httpclient.DefaultConfig(), h)

	req, _ := http.NewRequestWithContext(noredirect.With(t.Context()), http.MethodGet, "https://api.test/first", nil)
	resp, err := c.Do(req)
	if err != nil || resp.StatusCode != http.StatusFound || reached.Load() != 0 {
		t.Fatalf("marked = %v %v, reached %d", resp, err, reached.Load())
	}

	resp.Body.Close()
}

// TestRedirectDowngrade checks that a redirect from https to http fails,
// even after an https to https hop, and http to https is followed.
func TestRedirectDowngrade(t *testing.T) {
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/up":
			http.Redirect(w, r, "https://api.test/end", http.StatusFound)
		case "/hop":
			http.Redirect(w, r, "https://other.test/down", http.StatusFound)
		case "/down":
			http.Redirect(w, r, "http://api.test/end", http.StatusMovedPermanently)
		default:
			io.WriteString(w, "end")
		}
	})

	c := memClient(t, httpclient.DefaultConfig(), h)
	for _, target := range []string{"https://api.test/down", "https://api.test/hop"} {
		if _, _, err := get(t, c, target); !errors.Is(err, httpclient.ErrRedirects) || !strings.Contains(err.Error(), "https to http") {
			t.Errorf("Get %s = %v", target, err)
		}
	}

	if status, _, err := get(t, c, "http://api.test/up"); err != nil || status != 200 {
		t.Errorf("http to https = %d, %v", status, err)
	}
}

// TestBadLocation checks that a Location header Go cannot parse fails
// without quoting it.
func TestBadLocation(t *testing.T) {
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Location", "http://[::1%zz/?token="+secret)
		w.WriteHeader(http.StatusFound)
	})

	c := memClient(t, httpclient.DefaultConfig(), h)
	_, _, err := get(t, c, "http://api.test/a?token="+secret)
	if err == nil || strings.Contains(err.Error(), secret) || !strings.Contains(err.Error(), "httpclient: bad Location header") {
		t.Errorf("Get = %v", err)
	}
}

// TestRetryStatus checks which statuses an idempotent request is retried
// on, and that the last response comes back when retries run out.
func TestRetryStatus(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		for _, tt := range []struct {
			status, attempts int
		}{{429, 3}, {502, 3}, {503, 3}, {504, 3}, {500, 1}, {501, 1}, {404, 1}, {200, 1}, {301, 1}} {
			rec := &recorder{statuses: []int{tt.status}, header: http.Header{"Location": {"http://x.test/"}}}
			cfg := httpclient.DefaultConfig()
			cfg.MaxRedirects = 0
			c := memClient(t, cfg, rec)
			resp, err := c.Get(t.Context(), "http://api.test/")
			if tt.status == 301 {
				if !errors.Is(err, httpclient.ErrRedirects) || rec.count() != 1 {
					t.Errorf("301: %v after %d", err, rec.count())
				}

				continue
			}

			if err != nil || resp.StatusCode != tt.status || rec.count() != tt.attempts {
				t.Fatalf("status %d: %v, %d attempts, want %d", tt.status, err, rec.count(), tt.attempts)
			}

			b, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if string(b) != fmt.Sprintf("attempt %d", tt.attempts) {
				t.Errorf("status %d: body %q is not the last attempt's", tt.status, b)
			}
		}
	})
}

// TestRetryMethods checks that GET, HEAD, OPTIONS, PUT and DELETE are
// retried and POST and PATCH are sent once.
func TestRetryMethods(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		for method, attempts := range map[string]int{"GET": 3, "HEAD": 3, "OPTIONS": 3, "PUT": 3, "DELETE": 3, "POST": 1, "PATCH": 1, "CONNECT": 1, "TRACE": 1} {
			rec := &recorder{statuses: []int{503}}
			c := memClient(t, httpclient.DefaultConfig(), rec)
			req, _ := http.NewRequestWithContext(t.Context(), method, "http://api.test/", nil)
			resp, err := c.Do(req)
			if err != nil || rec.count() != attempts {
				t.Errorf("%s: %v after %d attempts, want %d", method, err, rec.count(), attempts)
				continue
			}

			resp.Body.Close()
		}
	})
}

// TestRetryBody checks that a PUT body is sent again when Do can make a new
// one, and that a body it cannot resend is sent once.
func TestRetryBody(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// bytes.Reader sets GetBody.
		rec := &recorder{statuses: []int{503, 200}}
		c := memClient(t, httpclient.DefaultConfig(), rec)
		req, _ := http.NewRequestWithContext(t.Context(), http.MethodPut, "http://api.test/items/42", bytes.NewReader([]byte("item")))
		resp, err := c.Do(req)
		if err != nil || resp.StatusCode != 200 || strings.Join(rec.bodies, ",") != "item,item" {
			t.Errorf("PUT = %v, bodies %q", err, rec.bodies)
		}

		resp.Body.Close()

		// A plain reader has no GetBody.
		rec = &recorder{statuses: []int{503, 200}}
		c = memClient(t, httpclient.DefaultConfig(), rec)
		req, _ = http.NewRequestWithContext(t.Context(), http.MethodPut, "http://api.test/items/42", io.MultiReader(strings.NewReader("item")))
		resp, err = c.Do(req)
		if err != nil || resp.StatusCode != 503 || rec.count() != 1 {
			t.Errorf("PUT with a one-shot body = %v after %d", err, rec.count())
		}

		resp.Body.Close()

		// A GetBody that fails ends the call with its error.
		rec = &recorder{statuses: []int{503, 200}}
		c = memClient(t, httpclient.DefaultConfig(), rec)
		req, _ = http.NewRequestWithContext(t.Context(), http.MethodPut, "http://api.test/items/42?token="+secret, bytes.NewReader([]byte("item")))
		calls := 0
		req.GetBody = func() (io.ReadCloser, error) { calls++; return nil, io.ErrUnexpectedEOF }
		if _, err := c.Do(req); err == nil || !errors.Is(err, io.ErrUnexpectedEOF) || strings.Contains(err.Error(), secret) || calls != 1 {
			t.Errorf("GetBody error = %v after %d calls", err, calls)
		}
	})
}

// TestRetryJitter checks that each backoff wait is under the full jitter
// bound: 200ms before the second attempt, doubling up to the fifth retry.
func TestRetryJitter(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg := httpclient.DefaultConfig()
		cfg.Retries = 5
		cfg.Timeout = time.Hour
		var longest [5]time.Duration
		for range 50 {
			rec := &recorder{statuses: []int{503}}
			c := memClient(t, cfg, rec)
			status, _, err := get(t, c, "http://api.test/")
			if err != nil || status != 503 || rec.count() != 6 {
				t.Fatalf("Get = %d, %v after %d", status, err, rec.count())
			}

			for i := range 5 {
				wait := rec.times[i+1].Sub(rec.times[i])
				bound := min(200*time.Millisecond<<i, 20*time.Second)
				if wait < 0 || wait >= bound {
					t.Fatalf("wait %d = %s, want under %s", i+1, wait, bound)
				}

				longest[i] = max(longest[i], wait)
			}
		}

		// The waits spread over their range, not stuck at zero.
		for i, d := range longest {
			if d < min(100*time.Millisecond<<i, 10*time.Second) {
				t.Errorf("longest wait %d = %s over 50 calls", i+1, d)
			}
		}
	})
}

// TestRetryAfter checks that a Retry-After in seconds or as a date is waited
// for when it is at most 20s and fits in the time left, and that a longer one
// returns the response at once.
func TestRetryAfter(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		for _, tt := range []struct {
			name     string
			value    func() string
			attempts int
			took     time.Duration
		}{
			{"seconds", func() string { return "2" }, 2, 2 * time.Second},
			{"zero", func() string { return "0" }, 2, 0},
			{"date", func() string { return time.Now().Add(5 * time.Second).UTC().Format(http.TimeFormat) }, 2, 5 * time.Second},
			{"past date", func() string { return time.Now().Add(-time.Hour).UTC().Format(http.TimeFormat) }, 2, 0},
			{"longest wait", func() string { return "20" }, 2, 20 * time.Second},
			{"past longest wait", func() string { return "21" }, 1, 0},
			{"past timeout", func() string { return "60" }, 1, 0},
			{"huge", func() string { return "99999999999999999999" }, 1, 0},
			{"overflow", func() string { return "9223372036854775807" }, 1, 0},
		} {
			rec := &recorder{statuses: []int{429, 200}, header: http.Header{"Retry-After": {tt.value()}}}
			cfg := httpclient.DefaultConfig()
			cfg.Timeout = time.Minute
			c := memClient(t, cfg, rec)
			start := time.Now()
			status, _, err := get(t, c, "http://api.test/")
			want := []int{429, 200}[tt.attempts-1]
			if err != nil || status != want || rec.count() != tt.attempts || time.Since(start) != tt.took {
				t.Errorf("%s: %d, %v after %d attempts in %s", tt.name, status, err, rec.count(), time.Since(start))
			}
		}

		// A value that is neither falls back to the backoff.
		for _, v := range []string{"soon", "-1", "+3", "1.5"} {
			rec := &recorder{statuses: []int{503, 200}, header: http.Header{"Retry-After": {v}}}
			c := memClient(t, httpclient.DefaultConfig(), rec)
			start := time.Now()
			status, _, err := get(t, c, "http://api.test/")
			if err != nil || status != 200 || time.Since(start) >= 200*time.Millisecond {
				t.Errorf("Retry-After %q: %d, %v in %s", v, status, err, time.Since(start))
			}
		}
	})
}

// TestRetryCanceled checks that a caller who cancels during a backoff wait
// gets the cancel at once, without the query.
func TestRetryCanceled(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		rec := &recorder{statuses: []int{503}, header: http.Header{"Retry-After": {"10"}}}
		c := memClient(t, httpclient.DefaultConfig(), rec)
		ctx, cancel := context.WithCancel(t.Context())
		time.AfterFunc(3*time.Second, cancel)
		start := time.Now()
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "http://api.test/a?token="+secret, nil)
		_, err := c.Do(req)
		if !errors.Is(err, context.Canceled) || strings.Contains(err.Error(), secret) || time.Since(start) != 3*time.Second {
			t.Errorf("Do = %v after %s", err, time.Since(start))
		}

		if _, ok := errors.AsType[*url.Error](err); !ok || err.Error() != `Get "http://api.test": context canceled` {
			t.Errorf("Do = %q, want a *url.Error", err)
		}

		// A context done before the call is not retried.
		ctx, cancel = context.WithCancel(t.Context())
		cancel()
		req, _ = http.NewRequestWithContext(ctx, http.MethodGet, "http://api.test/", nil)
		if _, err := c.Do(req); !errors.Is(err, context.Canceled) {
			t.Errorf("Do with a done context = %v", err)
		}
	})
}

// TestRetryDropped checks that a connection the server drops before any
// response is retried for GET and not for POST.
func TestRetryDropped(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var mu sync.Mutex
		n := 0
		h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			n++
			first := n == 1
			mu.Unlock()
			if first {
				conn, _, _ := w.(http.Hijacker).Hijack()
				conn.Close()
				return
			}

			io.WriteString(w, "ok")
		})

		c := memClient(t, httpclient.DefaultConfig(), h)
		status, body, err := get(t, c, "http://api.test/")
		if err != nil || status != 200 || body != "ok" || n != 2 {
			t.Errorf("GET = %d %q %v after %d", status, body, err, n)
		}

		n = 0
		req, _ := httpclient.NewJSON(t.Context(), http.MethodPost, "http://api.test/", 1)
		if _, err := c.Do(req); err == nil || n != 1 {
			t.Errorf("POST = %v after %d", err, n)
		}
	})
}

// TestRequestID checks that the id from RequestID goes out as X-Request-Id
// on every attempt, that a caller's own header is kept, and that nil or ""
// sends none.
func TestRequestID(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		type key struct{}
		ctx := context.WithValue(t.Context(), key{}, "req-7")
		fromCtx := func(ctx context.Context) string { s, _ := ctx.Value(key{}).(string); return s }

		for _, tt := range []struct {
			name   string
			id     func(context.Context) string
			header string
			want   string
		}{
			{"from ctx", fromCtx, "", "req-7"},
			{"caller's own", fromCtx, "mine", "mine"},
			{"nil func", nil, "", ""},
			{"empty id", func(context.Context) string { return "" }, "", ""},
		} {
			rec := &recorder{statuses: []int{503, 200}}
			cfg := httpclient.DefaultConfig()
			rid := tt.id
			c := memClientWith(t, cfg, nil, rid, rec)
			req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "http://api.test/", nil)
			if tt.header != "" {
				req.Header.Set("X-Request-Id", tt.header)
			}

			resp, err := c.Do(req)
			if err != nil || strings.Join(rec.ids, ",") != tt.want+","+tt.want {
				t.Errorf("%s: %v, ids %q", tt.name, err, rec.ids)
				continue
			}

			resp.Body.Close()
		}

		// A request with no Header map gets one.
		rec := &recorder{statuses: []int{200}}
		cfg := httpclient.DefaultConfig()
		rid := fromCtx
		c := memClientWith(t, cfg, nil, rid, rec)
		u, _ := url.Parse("http://api.test/")
		resp, err := c.Do((&http.Request{Method: http.MethodGet, URL: u}).WithContext(ctx))
		if err != nil || rec.ids[0] != "req-7" {
			t.Errorf("no Header map: %v, ids %q", err, rec.ids)
		} else {
			resp.Body.Close()
		}
	})
}

// TestRequestIDRedirect checks that the id travels with each redirect hop.
func TestRequestIDRedirect(t *testing.T) {
	var ids []string
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ids = append(ids, r.Header.Get("X-Request-Id"))
		if r.URL.Path == "/a" {
			http.Redirect(w, r, "/b", http.StatusFound)
		}
	})

	cfg := httpclient.DefaultConfig()
	rid := func(context.Context) string { return "r1" }
	c := memClientWith(t, cfg, nil, rid, h)
	if _, _, err := get(t, c, "http://api.test/a"); err != nil || strings.Join(ids, ",") != "r1,r1" {
		t.Errorf("Get = %v, ids %q", err, ids)
	}
}

// TestLog checks the one line per call: method, host, path, status,
// attempts and time, and never the query, user info, headers or body.
func TestLog(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var out bytes.Buffer
		cfg := httpclient.DefaultConfig()
		lg := lineLog(t, "json", &out)
		c := memClientWith(t, cfg, lg, nil, &recorder{statuses: []int{503, 201}})

		req, _ := httpclient.NewJSON(t.Context(), http.MethodPut, "https://user:"+secret+"@api.test/v1/items?token="+secret, map[string]string{"card": secret})
		req.Header.Set("Authorization", "Bearer "+secret)
		resp, err := c.Do(req)
		if err != nil {
			t.Fatal(err)
		}

		resp.Body.Close()

		var line map[string]any
		if err := json.Unmarshal(out.Bytes(), &line); err != nil {
			t.Fatalf("log %q: %v", out.String(), err)
		}

		if d, ok := line["duration"].(float64); !ok || d < 0 || d >= float64(200*time.Millisecond) {
			t.Errorf("duration = %v", line["duration"])
		}

		delete(line, "time")
		delete(line, "duration")
		want := `map[attempts:2 host:api.test level:INFO method:PUT msg:http call status:201]`
		if fmt.Sprint(line) != want || strings.Contains(out.String(), secret) {
			t.Errorf("log = %s\nwant %s", out.String(), want)
		}

		// A failed call logs status 0 and its redacted error.
		out.Reset()
		cfg.MaxRedirects = 0
		h := http.RedirectHandler("/next?token="+secret, http.StatusFound)
		c = memClientWith(t, cfg, lg, nil, h)
		if _, err := c.Get(t.Context(), "http://api.test/a?token="+secret); err == nil {
			t.Fatal("Get = nil error")
		}

		got := out.String()
		if !strings.Contains(got, `"status":0`) || !strings.Contains(got, `"error":"Get \"http://api.test\": httpclient: redirect refused: more than 0"`) || strings.Contains(got, secret) {
			t.Errorf("log = %s", got)
		}
	})
}

// TestStatusError checks the error text and that its URL leaves out the
// query and user info.
func TestStatusError(t *testing.T) {
	e := &httpclient.StatusError{Status: 502, Method: "POST", URL: "https://pay.example.com/v1/charges"}
	if e.Error() != "httpclient: POST https://pay.example.com/v1/charges: status 502" {
		t.Errorf("Error = %q", e.Error())
	}
}

// TestRedirectsPerCall checks that MaxRedirects counts every redirect of a
// call, across retries: a redirect to a 503 is followed once, then the
// retry's redirect is refused.
func TestRedirectsPerCall(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var mu sync.Mutex
		var paths []string
		h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			paths = append(paths, r.URL.Path)
			mu.Unlock()
			if r.URL.Path == "/a" {
				http.Redirect(w, r, "/b", http.StatusFound)
				return
			}

			w.WriteHeader(http.StatusServiceUnavailable)
		})

		cfg := httpclient.DefaultConfig()
		cfg.MaxRedirects = 1
		c := memClient(t, cfg, h)
		_, err := c.Get(t.Context(), "http://api.test/a")
		if !errors.Is(err, httpclient.ErrRedirects) || strings.Join(paths, ",") != "/a,/b,/a" {
			t.Errorf("Get = %v, paths %q", err, paths)
		}
	})
}

// TestRetryAfterKeepsResponse checks that a wait that fits, but leaves less
// time than the attempt took, returns the response instead of waiting into a
// deadline error.
func TestRetryAfterKeepsResponse(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var mu sync.Mutex
		n := 0
		h := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			mu.Lock()
			n++
			mu.Unlock()
			time.Sleep(1500 * time.Millisecond)
			w.Header().Set("Retry-After", "8")
			w.WriteHeader(http.StatusServiceUnavailable)
		})

		cfg := httpclient.DefaultConfig()
		cfg.Timeout = 10 * time.Second
		c := memClient(t, cfg, h)
		start := time.Now()
		status, _, err := get(t, c, "http://api.test/")
		mu.Lock()
		defer mu.Unlock()
		if err != nil || status != 503 || n != 1 || time.Since(start) != 1500*time.Millisecond {
			t.Errorf("Get = %d, %v after %d attempts in %s", status, err, n, time.Since(start))
		}
	})
}

// TestRedirectHeaders checks that a redirect drops Referer, that one to
// another host keeps only plain headers, and that the caller's keys stay on
// the same host.
func TestRedirectHeaders(t *testing.T) {
	seen := map[string]http.Header{}
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen[r.Host+r.URL.Path] = r.Header.Clone()
		switch r.URL.Path {
		case "/same":
			http.Redirect(w, r, "/end", http.StatusFound)
		case "/away":
			http.Redirect(w, r, "https://other.test/end", http.StatusFound)
		}
	})

	cfg := httpclient.DefaultConfig()
	rid := func(context.Context) string { return "r1" }
	c := memClientWith(t, cfg, nil, rid, h)
	for _, path := range []string{"/same", "/away"} {
		req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://api.test"+path+"?token="+secret, nil)
		req.Header.Set("X-Api-Key", secret)
		req.Header.Set("Accept", "application/json")
		req.Header["x-raw-key"] = []string{secret}
		req.Header["authorization"] = []string{"Bearer " + secret}
		req.Header["referer"] = []string{"https://api.test/?token=" + secret}
		resp, err := c.Do(req)
		if err != nil {
			t.Fatal(err)
		}

		resp.Body.Close()
	}

	same, away := seen["api.test/end"], seen["other.test/end"]
	switch {
	case same.Get("X-Api-Key") != secret || same.Get("X-Raw-Key") != secret || same.Get("Referer") != "":
		t.Errorf("same host got %v", same)
	case fmt.Sprint(away) != "map[Accept:[application/json] Accept-Encoding:[gzip] Connection:[close] User-Agent:[Go-http-client/1.1] X-Request-Id:[r1]]":
		t.Errorf("other host got %v", away)
	}
}

// TestRedirectBody checks that a 307 keeps the body on the same host and is
// refused when it would send the body to another host.
func TestRedirectBody(t *testing.T) {
	var bodies []string
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		bodies = append(bodies, r.Host+r.URL.Path+"="+string(b))
		switch r.URL.Path {
		case "/same":
			http.Redirect(w, r, "/end", http.StatusTemporaryRedirect)
		case "/away":
			http.Redirect(w, r, "https://other.test/end", http.StatusPermanentRedirect)
		case "/see":
			http.Redirect(w, r, "https://other.test/end", http.StatusSeeOther)
		}
	})

	c := memClient(t, httpclient.DefaultConfig(), h)
	for path, ok := range map[string]bool{"/same": true, "/away": false, "/see": true} {
		bodies = nil
		req, _ := httpclient.NewJSON(t.Context(), http.MethodPost, "https://api.test"+path, map[string]string{"card": "4242"})
		resp, err := c.Do(req)
		if ok != (err == nil) || !ok && !errors.Is(err, httpclient.ErrRedirects) {
			t.Errorf("%s: %v, bodies %q", path, err, bodies)
		}

		if err == nil {
			resp.Body.Close()
		}

		if strings.Contains(strings.Join(bodies, ","), "other.test/end={") {
			t.Errorf("%s: body reached another host: %q", path, bodies)
		}
	}
}

// TestRequestIDRawKey checks that a caller's id under a raw lowercase key is
// kept, and no second id is added.
func TestRequestIDRawKey(t *testing.T) {
	rec := &recorder{statuses: []int{200}}
	cfg := httpclient.DefaultConfig()
	rid := func(context.Context) string { return "app-id" }
	c := memClientWith(t, cfg, nil, rid, rec)
	req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://api.test/", nil)
	req.Header["x-request-id"] = []string{"caller-id"}
	resp, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}

	resp.Body.Close()
	if strings.Join(rec.ids, ",") != "caller-id" {
		t.Errorf("ids = %q", rec.ids)
	}
}

// TestMaxHeaderBytes checks that response headers past 1 MiB fail the call,
// with a fixed text.
func TestMaxHeaderBytes(t *testing.T) {
	h := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		for i := range 300 {
			w.Header().Set(fmt.Sprintf("X-Pad-%d", i), strings.Repeat("x", 4096))
		}
	})

	c := memClient(t, httpclient.DefaultConfig(), h)
	if _, err := c.Get(t.Context(), "http://api.test/"); err == nil || err.Error() != `Get "http://api.test": httpclient: bad response` {
		t.Errorf("Get = %v", err)
	}
}

// TestRedactPath checks that a secret in a Slack-style webhook path shows in
// no error, log line or StatusError: on a refused address, a refused
// redirect, a cancel, a bad status and a failed GetBody.
func TestRedactPath(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const hook = "https://hooks.example.com/services/T01/B02/SECRET"
		var out bytes.Buffer
		cfg := httpclient.DefaultConfig()
		lg := lineLog(t, "json", &out)
		cfg.MaxRedirects = 0
		var errs []error

		// A redirect to another secret path, refused.
		c := memClientWith(t, cfg, lg, nil, http.RedirectHandler("/services/T01/B02/SECRET2", http.StatusFound))
		_, err := c.Get(t.Context(), hook)
		errs = append(errs, err)

		// A status that is not 2xx, through JSON.
		c = memClientWith(t, cfg, lg, nil, http.NotFoundHandler())
		req, _ := httpclient.NewJSON(t.Context(), http.MethodPost, hook, 1)
		_, err = httpclient.JSON[struct{}](c, req)
		errs = append(errs, err)

		// A cancel during a backoff wait.
		c = memClientWith(t, cfg, lg, nil, &recorder{statuses: []int{503}, header: http.Header{"Retry-After": {"5"}}})
		ctx, cancel := context.WithCancel(t.Context())
		time.AfterFunc(time.Second, cancel)
		req, _ = http.NewRequestWithContext(ctx, http.MethodGet, hook, nil)
		_, err = c.Do(req)
		errs = append(errs, err)

		// A GetBody that fails on the retry.
		c = memClientWith(t, cfg, lg, nil, &recorder{statuses: []int{503}})
		req, _ = http.NewRequestWithContext(t.Context(), http.MethodPut, hook, bytes.NewReader([]byte("x")))
		req.GetBody = func() (io.ReadCloser, error) { return nil, io.ErrUnexpectedEOF }
		_, err = c.Do(req)
		errs = append(errs, err)

		for i, err := range errs {
			if err == nil || strings.Contains(err.Error(), "SECRET") || strings.Contains(err.Error(), "/services") {
				t.Errorf("error %d = %v", i, err)
			}
		}

		if out.Len() == 0 || strings.Contains(out.String(), "SECRET") || strings.Contains(out.String(), "/services") {
			t.Errorf("log = %s", out.String())
		}
	})
}

// TestRedactRelativeRedirect checks that a refused relative redirect after a
// hop to another host names the host it was refused at.
func TestRedactRelativeRedirect(t *testing.T) {
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Host == "a.test" {
			http.Redirect(w, r, "http://b.test/one", http.StatusFound)
			return
		}

		w.Header().Set("Location", "/services/T01/B02/SECRET")
		w.WriteHeader(http.StatusFound)
	})

	cfg := httpclient.DefaultConfig()
	cfg.MaxRedirects = 1
	c := memClient(t, cfg, h)
	_, err := c.Get(t.Context(), "http://a.test/start")
	if err == nil || err.Error() != `Get "http://b.test": httpclient: redirect refused: more than 1` {
		t.Errorf("Get = %v", err)
	}
}

// TestRedactMalformed checks that a malformed Location or status line, which
// Go quotes whole, shows in no error or log line.
func TestRedactMalformed(t *testing.T) {
	var out bytes.Buffer
	cfg := httpclient.DefaultConfig()
	cfg.Retries = 0
	lg := lineLog(t, "text", &out)
	h := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header()["Location"] = []string{"http://b.test/a\x7fSECRET"}
		w.WriteHeader(http.StatusFound)
	})

	c := memClientWith(t, cfg, lg, nil, h)
	_, err := c.Get(t.Context(), "https://a.test/services/T/B/SECRET")
	if err == nil || err.Error() != `Get "https://a.test": httpclient: bad response` || strings.Contains(out.String(), "SECRET") {
		t.Errorf("Get = %v, log %s", err, out.String())
	}
}

// TestLogHostAfterRedirect checks that a call that fails after a redirect, or
// is cancelled in a wait after one, names the host it reached in the error
// and the log line.
func TestLogHostAfterRedirect(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var out bytes.Buffer
		cfg := httpclient.DefaultConfig()
		cfg.MaxRedirects = 1
		lg := lineLog(t, "text", &out)
		h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.Host {
			case "a.test":
				http.Redirect(w, r, "http://b.test/services/T/B/SECRET", http.StatusFound)
			case "b.test":
				if r.URL.Path == "/wait" {
					w.Header().Set("Retry-After", "5")
					w.WriteHeader(http.StatusServiceUnavailable)
					return
				}

				http.Redirect(w, r, "http://c.test/x", http.StatusFound)
			}
		})

		// A redirect refused at b.test names b.test, not the target it gave.
		c := memClientWith(t, cfg, lg, nil, h)
		_, err := c.Get(t.Context(), "http://a.test/")
		if err == nil || err.Error() != `Get "http://b.test": httpclient: redirect refused: more than 1` || !strings.Contains(out.String(), "host=b.test") {
			t.Errorf("Get = %v, log %s", err, out.String())
		}

		// A cancel in the wait after b.test's 503.
		out.Reset()
		h2 := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Host == "a.test" {
				http.Redirect(w, r, "http://b.test/wait", http.StatusFound)
				return
			}

			h.ServeHTTP(w, r)
		})

		c = memClientWith(t, cfg, lg, nil, h2)
		ctx, cancel := context.WithCancel(t.Context())
		time.AfterFunc(time.Second, cancel)
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "http://a.test/", nil)
		_, err = c.Do(req)
		if err == nil || err.Error() != `Get "http://b.test": context canceled` || !strings.Contains(out.String(), "host=b.test") {
			t.Errorf("Do = %v, log %s", err, out.String())
		}
	})
}

// TestBodyReadRedacted checks that a body read error that could quote the
// server's bytes, such as bad chunked framing, gets a fixed text.
func TestBodyReadRedacted(t *testing.T) {
	h := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		conn, rw, _ := w.(http.Hijacker).Hijack()
		defer conn.Close()

		rw.WriteString("HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\n\r\n/services/T/B/SECRET\r\n")
		rw.Flush()
	})

	c := memClient(t, httpclient.DefaultConfig(), h)
	_, _, err := get(t, c, "http://api.test/")
	if err == nil || err.Error() != "httpclient: response body read failed" {
		t.Errorf("read = %v", err)
	}
}

// TestCancelAfterDroppedHop checks that a cancel during the backoff after a
// hop to another host dropped the connection names that host.
func TestCancelAfterDroppedHop(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Host == "a.test" {
				http.Redirect(w, r, "http://b.test/services/T/B/SECRET", http.StatusFound)
				return
			}

			time.AfterFunc(time.Nanosecond, cancel)
			panic(http.ErrAbortHandler)
		})

		c := memClient(t, httpclient.DefaultConfig(), h)
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "http://a.test/", nil)
		_, err := c.Do(req)
		if err == nil || err.Error() != `Get "http://b.test": context canceled` {
			t.Errorf("Do = %v", err)
		}
	})
}

// TestLogOddHost checks that a hand-built URL whose host does not parse
// again is logged without a panic.
func TestLogOddHost(t *testing.T) {
	var out bytes.Buffer
	cfg := httpclient.DefaultConfig()
	lg := lineLog(t, "text", &out)
	cfg.Retries = 0
	c := memClientWith(t, cfg, lg, nil, http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }))
	req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://api.test/", nil)
	req.URL = &url.URL{Scheme: "http", Host: "a b", Path: "/services/T/B/SECRET"}
	if _, err := c.Do(req); err == nil || strings.Contains(err.Error()+out.String(), "SECRET") {
		t.Errorf("Do = %v, log %s", err, out.String())
	}
}

// TestRedirectOtherScheme checks that a redirect from http or https to a
// scheme that is not http or https is refused, naming the hop that answered,
// not the server's scheme or host.
func TestRedirectOtherScheme(t *testing.T) {
	var out bytes.Buffer
	cfg := httpclient.DefaultConfig()
	lg := lineLog(t, "text", &out)
	c := memClientWith(t, cfg, lg, nil, http.RedirectHandler("tokenSECRETabc://hooks.example.com/services/T/B/SECRET", http.StatusFound))
	for _, scheme := range []string{"http", "https"} {
		_, err := c.Get(t.Context(), scheme+"://a.test/")
		if err == nil || err.Error() != `Get "`+scheme+`://a.test": httpclient: redirect refused: to another scheme` {
			t.Errorf("Get = %v", err)
		}
	}

	if strings.Contains(strings.ToLower(out.String()), "secret") || strings.Contains(out.String(), "hooks.example.com") {
		t.Errorf("log = %s", out.String())
	}
}

// TestCancelCause checks that a cause the caller gives its cancel comes back
// as it is, from the attempt and from the body read.
func TestCancelCause(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		stop := errors.New("shutting down")
		h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/body" {
				io.WriteString(w, "start")
				w.(http.Flusher).Flush()
			}

			<-r.Context().Done()
		})

		cfg := httpclient.DefaultConfig()
		cfg.Retries = 0
		c := memClient(t, cfg, h)

		// During the attempt.
		ctx, cancel := context.WithCancelCause(t.Context())
		time.AfterFunc(time.Second, func() { cancel(stop) })
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "http://api.test/wait", nil)
		if _, err := c.Do(req); !errors.Is(err, stop) {
			t.Errorf("Do = %v", err)
		}

		// During the body read.
		ctx, cancel = context.WithCancelCause(t.Context())
		req, _ = http.NewRequestWithContext(ctx, http.MethodGet, "http://api.test/body", nil)
		resp, err := c.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()

		time.AfterFunc(time.Second, func() { cancel(stop) })
		if _, err := io.ReadAll(resp.Body); !errors.Is(err, stop) {
			t.Errorf("read = %v", err)
		}
	})
}

// TestHeaderCap checks that response headers over 256 KiB fail the call and
// that headers under it are read.
func TestHeaderCap(t *testing.T) {
	for _, tt := range []struct {
		size int
		ok   bool
	}{{200 << 10, true}, {300 << 10, false}} {
		c := memClient(t, httpclient.DefaultConfig(), http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("X-Big", strings.Repeat("a", tt.size))
		}))
		resp, err := c.Get(t.Context(), "http://api.test/")
		if err == nil {
			resp.Body.Close()
		}

		if (err == nil) != tt.ok {
			t.Errorf("%d byte header: %v", tt.size, err)
		}
	}
}
