package httpclient_test

import (
	"bufio"
	"errors"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"go.vel.build/velocity/httpclient"
)

// trickle writes chunk every gap until it has written n chunks, or forever
// when n is below zero, and ends when the client drops the connection.
func trickle(chunk string, gap time.Duration, n int) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		for i := 0; n < 0 || i < n; i++ {
			if _, err := io.WriteString(w, chunk); err != nil {
				return
			}

			w.(http.Flusher).Flush()
			select {
			case <-time.After(gap):
			case <-r.Context().Done():
				return
			}
		}
	}
}

// silent writes first, then sends nothing until the client drops the
// connection, which it reports on dropped.
func silent(first string, dropped chan<- struct{}) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, first)
		w.(http.Flusher).Flush()
		<-r.Context().Done()
		close(dropped)
	}
}

// getStream sends a GET to c given Stream with idle and total.
func getStream(t *testing.T, c *httpclient.Client, idle, total time.Duration) (*http.Response, error) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://api.test/v1/tokens", nil)
	if err != nil {
		t.Fatal(err)
	}

	return c.Do(req, httpclient.Stream(idle, total))
}

// TestStreamOutlivesTimeout checks that a stream that keeps sending bytes
// reads past Timeout, up to its own total.
func TestStreamOutlivesTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg := httpclient.DefaultConfig()
		cfg.Timeout = time.Second
		c := memClient(t, cfg, trickle("tok ", 500*time.Millisecond, 20))

		// With Stream, the whole reply arrives.
		start := time.Now()
		resp, err := getStream(t, c, 2*time.Second, time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()

		b, err := io.ReadAll(resp.Body)
		if err != nil || string(b) != strings.Repeat("tok ", 20) || time.Since(start) < 9*time.Second {
			t.Errorf("ReadAll = %d bytes, %v after %v", len(b), err, time.Since(start))
		}

		// Without it, the same reply is cut at Timeout.
		resp, err = c.Get(t.Context(), "http://api.test/v1/tokens")
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()

		if _, err := io.ReadAll(resp.Body); err == nil || errors.Is(err, httpclient.ErrIdle) {
			t.Errorf("without Stream, ReadAll = %v; want the Timeout error", err)
		}
	})
}

// TestStreamIdle checks that a read waiting longer than idle fails with
// ErrIdle, mid-stream and before the first byte, that later reads fail the
// same way, and that the connection is dropped.
func TestStreamIdle(t *testing.T) {
	for _, first := range []string{"tok ", ""} {
		synctest.Test(t, func(t *testing.T) {
			dropped := make(chan struct{})
			c := memClient(t, httpclient.DefaultConfig(), silent(first, dropped))
			resp, err := getStream(t, c, 3*time.Second, time.Hour)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()

			// Read what came, then wait on the silence.
			p := make([]byte, 64)
			if first != "" {
				if n, err := resp.Body.Read(p); string(p[:n]) != first || err != nil {
					t.Fatalf("first Read = %q, %v", p[:n], err)
				}
			}

			start := time.Now()
			n, err := resp.Body.Read(p)
			if n != 0 || !errors.Is(err, httpclient.ErrIdle) || time.Since(start) != 3*time.Second {
				t.Errorf("first %q: Read = %d, %v after %v; want ErrIdle after 3s", first, n, err, time.Since(start))
			}

			if err != nil && err.Error() != httpclient.ErrIdle.Error() {
				t.Errorf("error %q is not the fixed text", err)
			}

			// The server sees the connection go, and every later read fails.
			<-dropped
			if n, err := resp.Body.Read(p); n != 0 || !errors.Is(err, httpclient.ErrIdle) {
				t.Errorf("later Read = %d, %v; want ErrIdle", n, err)
			}
		})
	}
}

// TestStreamTotal checks that total ends a stream that keeps trickling
// bytes, each within idle.
func TestStreamTotal(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := memClient(t, httpclient.DefaultConfig(), trickle("tok ", 500*time.Millisecond, -1))
		start := time.Now()
		resp, err := getStream(t, c, time.Second, 5*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()

		_, err = io.ReadAll(resp.Body)
		if err == nil || errors.Is(err, httpclient.ErrIdle) || time.Since(start) != 5*time.Second {
			t.Errorf("ReadAll = %v after %v; want the total's error after 5s", err, time.Since(start))
		}
	})
}

// TestStreamPause checks that a caller's pause between reads is not charged
// to idle.
func TestStreamPause(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := memClient(t, httpclient.DefaultConfig(), trickle("tok ", 0, 3))
		resp, err := getStream(t, c, time.Second, time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()

		// Read a byte, pause past idle, then read the rest.
		p := make([]byte, 1)
		if _, err := resp.Body.Read(p); err != nil {
			t.Fatal(err)
		}

		time.Sleep(5 * time.Second)
		rest, err := io.ReadAll(resp.Body)
		if err != nil || string(p)+string(rest) != "tok tok tok " {
			t.Errorf("after a pause: %q, %v", rest, err)
		}
	})
}

// TestStreamCheck checks that Do refuses an idle or total not above zero,
// with the option's error, before anything is sent.
func TestStreamCheck(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var sent atomic.Int64
		h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { sent.Add(1) })
		c := memClient(t, httpclient.DefaultConfig(), h)
		tests := []struct {
			idle, total time.Duration
			want        string
		}{
			{0, time.Hour, "httpclient: bad Stream: idle 0s, want above zero"},
			{-time.Second, time.Hour, "httpclient: bad Stream: idle -1s, want above zero"},
			{time.Second, 0, "httpclient: bad Stream: total 0s, want above zero"},
			{time.Second, -time.Minute, "httpclient: bad Stream: total -1m0s, want above zero"},
		}
		for _, tt := range tests {
			resp, err := getStream(t, c, tt.idle, tt.total)
			if resp != nil || !errors.Is(err, httpclient.ErrStream) || err.Error() != tt.want {
				t.Errorf("Stream(%v, %v) = %v; want %q", tt.idle, tt.total, err, tt.want)
			}
		}

		if sent.Load() != 0 {
			t.Errorf("%d requests sent", sent.Load())
		}

		// Idle above total is allowed: total ends the call first.
		resp, err := getStream(t, c, time.Hour, time.Second)
		if err != nil {
			t.Fatal(err)
		}

		resp.Body.Close()
	})
}

// TestStreamLastWins checks that a second Stream option replaces the
// first.
func TestStreamLastWins(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := memClient(t, httpclient.DefaultConfig(), trickle("tok ", 0, 1))
		req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://api.test/", nil)
		resp, err := c.Do(req, httpclient.Stream(0, 0), httpclient.Stream(time.Second, time.Hour))
		if err != nil {
			t.Fatalf("a good Stream after a bad one = %v", err)
		}

		resp.Body.Close()
		if _, err := c.Do(req, httpclient.Stream(time.Second, time.Hour), httpclient.Stream(0, time.Hour)); !errors.Is(err, httpclient.ErrStream) {
			t.Errorf("a bad Stream after a good one = %v; want ErrStream", err)
		}
	})
}

// TestStreamCloseDuringRead checks that Close from another goroutine ends a
// waiting read without a race, and that the idle clock does not fire after.
func TestStreamCloseDuringRead(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dropped := make(chan struct{})
		c := memClient(t, httpclient.DefaultConfig(), silent("tok ", dropped))
		resp, err := getStream(t, c, 3*time.Second, time.Hour)
		if err != nil {
			t.Fatal(err)
		}

		// Read in the background; close the body before idle runs out.
		var wg sync.WaitGroup
		var readErr error
		wg.Go(func() { _, readErr = io.ReadAll(resp.Body) })
		time.Sleep(time.Second)
		resp.Body.Close()
		wg.Wait()
		<-dropped

		// The read ends with the close, not with ErrIdle, even past idle.
		time.Sleep(5 * time.Second)
		if readErr == nil || errors.Is(readErr, httpclient.ErrIdle) {
			t.Errorf("read = %v; want the close's error", readErr)
		}

		if _, err := resp.Body.Read(make([]byte, 1)); errors.Is(err, httpclient.ErrIdle) {
			t.Errorf("Read after Close = %v; want no ErrIdle", err)
		}
	})
}

// TestRetryDrainWait checks that a retried response whose body stalls or
// trickles is dropped after drainWait, 1s, or a stream's idle when shorter,
// so the retry comes then and not at the deadline.
func TestRetryDrainWait(t *testing.T) {
	tests := []struct {
		name string
		// idle and total give the call Stream when idle is set.
		idle, total time.Duration
		// timeout is Config.Timeout.
		timeout time.Duration
		// status, size and gap shape the first answer: a byte every gap of
		// a body that says it holds size, or 10 bytes and a stall when gap
		// is 0.
		status int
		size   int
		gap    time.Duration
		// want is the time from the first attempt to the second.
		want time.Duration
	}{
		{"stall, no Stream", 0, 0, 2 * time.Second, 503, 1000, 0, time.Second},
		{"trickle within idle", 300 * time.Millisecond, 3 * time.Second, 30 * time.Second, 429, 100000, 100 * time.Millisecond, 300 * time.Millisecond},
	}
	for _, tt := range tests {
		synctest.Test(t, func(t *testing.T) {
			var mu sync.Mutex
			var times []time.Time
			h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				times = append(times, time.Now())
				n := len(times)
				mu.Unlock()

				if n > 1 {
					io.WriteString(w, "ok")
					return
				}

				// Send part of the body, then stall or trickle.
				w.Header().Set("Retry-After", "0")
				w.Header().Set("Content-Length", strconv.Itoa(tt.size))
				w.WriteHeader(tt.status)
				if tt.gap == 0 {
					io.WriteString(w, strings.Repeat("x", 10))
					w.(http.Flusher).Flush()
					<-r.Context().Done()
					return
				}

				trickle("x", tt.gap, -1)(w, r)
			})

			cfg := httpclient.DefaultConfig()
			cfg.Timeout = tt.timeout
			c := memClient(t, cfg, h)
			req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://api.test/", nil)
			var opts []httpclient.Option
			if tt.idle > 0 {
				opts = append(opts, httpclient.Stream(tt.idle, tt.total))
			}

			resp, err := c.Do(req, opts...)
			if err != nil {
				t.Fatalf("%s: %v", tt.name, err)
			}
			defer resp.Body.Close()

			b, err := io.ReadAll(resp.Body)
			mu.Lock()
			defer mu.Unlock()

			if err != nil || string(b) != "ok" || len(times) != 2 || times[1].Sub(times[0]) != tt.want {
				t.Errorf("%s: %q, %v after %d attempts, %v; want the retry after %v", tt.name, b, err, len(times), times, tt.want)
			}
		})
	}
}

// TestRetryDrainFits checks that the drain of a retried response counts in
// the fit check: a Retry-After wait that fits Timeout alone, but not with the
// drain's time on top, keeps the response instead of ending at Timeout.
func TestRetryDrainFits(t *testing.T) {
	tests := []struct {
		name    string
		timeout time.Duration
		// after is the first answer's Retry-After, in seconds.
		after string
		// status and sends are the answer and the attempts the call ends with.
		status, sends int
	}{
		{"wait and drain past Timeout", 1500 * time.Millisecond, "1", 503, 1},
		{"wait and drain fit", 2500 * time.Millisecond, "1", 200, 2},
	}
	for _, tt := range tests {
		synctest.Test(t, func(t *testing.T) {
			var sends atomic.Int32
			h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if sends.Add(1) > 1 {
					io.WriteString(w, "ok")
					return
				}

				// Send part of the body, then stall.
				w.Header().Set("Retry-After", tt.after)
				w.Header().Set("Content-Length", "1000")
				w.WriteHeader(http.StatusServiceUnavailable)
				io.WriteString(w, strings.Repeat("x", 10))
				w.(http.Flusher).Flush()
				<-r.Context().Done()
			})

			cfg := httpclient.DefaultConfig()
			cfg.Timeout = tt.timeout
			c := memClient(t, cfg, h)
			start := time.Now()
			resp, err := c.Get(t.Context(), "http://api.test/")
			took := time.Since(start)
			if err != nil {
				t.Fatalf("%s: %v after %d sends in %v", tt.name, err, sends.Load(), took)
			}
			resp.Body.Close()

			if resp.StatusCode != tt.status || int(sends.Load()) != tt.sends || took >= tt.timeout {
				t.Errorf("%s: %d after %d sends in %v; want %d after %d sends within %v", tt.name, resp.StatusCode, sends.Load(), took, tt.status, tt.sends, tt.timeout)
			}
		})
	}
}

// TestRetryShortTimeout checks that a client with a short Timeout still
// retries a 503 whose body is drained at once.
func TestRetryShortTimeout(t *testing.T) {
	for _, timeout := range []time.Duration{500 * time.Millisecond, time.Second} {
		synctest.Test(t, func(t *testing.T) {
			var sends atomic.Int32
			h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if sends.Add(1) > 1 {
					io.WriteString(w, "ok")
					return
				}

				w.WriteHeader(http.StatusServiceUnavailable)
				io.WriteString(w, "busy")
			})

			cfg := httpclient.DefaultConfig()
			cfg.Timeout = timeout
			c := memClient(t, cfg, h)
			status, b, err := get(t, c, "http://api.test/")

			if err != nil || status != 200 || b != "ok" || sends.Load() != 2 {
				t.Errorf("Timeout %v: %d %q, %v after %d sends; want 200 after 2", timeout, status, b, err, sends.Load())
			}
		})
	}
}

// TestRetryDrainKept checks that when the drain leaves no time for the wait
// and another attempt, the response comes back with its whole body: the
// bytes the drain read, then the rest.
func TestRetryDrainKept(t *testing.T) {
	tests := []struct {
		name string
		// chunk is written every gap, n times, after a 10-byte start and a
		// pause of 700ms.
		chunk string
		n     int
		gap   time.Duration
	}{
		{"body ends", strings.Repeat("y", 990), 1, 0},
		{"body past the drain's bytes", strings.Repeat("y", 16<<10), 6, 100 * time.Millisecond},
	}
	for _, tt := range tests {
		synctest.Test(t, func(t *testing.T) {
			var sends atomic.Int32
			h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				sends.Add(1)
				w.Header().Set("Retry-After", "1")
				w.WriteHeader(http.StatusServiceUnavailable)
				io.WriteString(w, strings.Repeat("x", 10))
				w.(http.Flusher).Flush()
				time.Sleep(700 * time.Millisecond)
				trickle(tt.chunk, tt.gap, tt.n)(w, r)
			})

			cfg := httpclient.DefaultConfig()
			cfg.Timeout = 1500 * time.Millisecond
			cfg.MaxBody = 1 << 20
			c := memClient(t, cfg, h)
			status, b, err := get(t, c, "http://api.test/")

			want := 10 + len(tt.chunk)*tt.n
			if err != nil || status != 503 || len(b) != want || sends.Load() != 1 {
				t.Errorf("%s: %d, %d bytes, %v after %d sends; want 503, %d bytes after 1", tt.name, status, len(b), err, sends.Load(), want)
			}
		})
	}
}

// TestStreamHeaderIdle checks that a Stream call waits for headers up to idle
// in place of HeaderTimeout, and fails with ErrIdle past it.
func TestStreamHeaderIdle(t *testing.T) {
	tests := []struct {
		name string
		// idle is the stream's idle wait; first is when the server answers.
		idle, first time.Duration
		ok          bool
	}{
		{"first byte within idle", 5 * time.Second, 300 * time.Millisecond, true},
		{"first byte past idle", 200 * time.Millisecond, 300 * time.Millisecond, false},
	}
	for _, tt := range tests {
		synctest.Test(t, func(t *testing.T) {
			h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				select {
				case <-time.After(tt.first):
					io.WriteString(w, "tok")
				case <-r.Context().Done():
				}
			})

			cfg := httpclient.DefaultConfig()
			cfg.HeaderTimeout = 100 * time.Millisecond
			cfg.Retries = 0
			c := memClient(t, cfg, h)
			start := time.Now()
			resp, err := getStream(t, c, tt.idle, time.Minute)
			if err == nil {
				resp.Body.Close()
			}

			switch {
			case tt.ok && err != nil:
				t.Errorf("%s: %v; want the answer", tt.name, err)
			case !tt.ok && (!errors.Is(err, httpclient.ErrIdle) || time.Since(start) != tt.idle):
				t.Errorf("%s: %v after %v; want ErrIdle after %v", tt.name, err, time.Since(start), tt.idle)
			}
		})
	}
}

// TestStreamHeaderStall checks that idle bounds the wait for the final
// header, not for its first byte: one 103 then nothing, or a 103 every
// 100ms, fails with ErrIdle after idle.
func TestStreamHeaderStall(t *testing.T) {
	for _, gap := range []time.Duration{0, 100 * time.Millisecond} {
		synctest.Test(t, func(t *testing.T) {
			h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				for {
					w.WriteHeader(http.StatusEarlyHints)
					if gap == 0 {
						<-r.Context().Done()
						return
					}

					select {
					case <-time.After(gap):
					case <-r.Context().Done():
						return
					}
				}
			})

			cfg := httpclient.DefaultConfig()
			cfg.Retries = 0
			c := memClient(t, cfg, h)
			start := time.Now()
			_, err := getStream(t, c, 300*time.Millisecond, time.Minute)
			if !errors.Is(err, httpclient.ErrIdle) || time.Since(start) != 300*time.Millisecond {
				t.Errorf("103 every %v: %v after %v; want ErrIdle after 300ms", gap, err, time.Since(start))
			}
		})
	}
}

// TestStreamStatusStall checks that part of a status line, then nothing, on
// a real connection fails with ErrIdle after idle.
func TestStreamStatusStall(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()

		br := bufio.NewReader(conn)
		for {
			line, err := br.ReadString('\n')
			if err != nil || line == "\r\n" {
				break
			}
		}

		io.WriteString(conn, "HTTP/1.1 2")
		io.Copy(io.Discard, conn)
	}()

	cfg := httpclient.DefaultConfig()
	cfg.Allow = loopback
	cfg.Retries = 0
	c, err := httpclient.New(cfg, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	start := time.Now()
	req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+ln.Addr().String()+"/", nil)
	_, err = c.Do(req, httpclient.Stream(300*time.Millisecond, 5*time.Second))
	if took := time.Since(start); !errors.Is(err, httpclient.ErrIdle) || took > 3*time.Second {
		t.Errorf("part of a status line: %v after %v; want ErrIdle after about 300ms", err, took)
	}
}

// TestStreamHeaderStallRetry checks that a header wait past idle ends that
// attempt alone: a GET is retried, as a plain GET is on HeaderTimeout, and
// the last attempt's ErrIdle is the error when none answers. A POST is not
// retried.
func TestStreamHeaderStallRetry(t *testing.T) {
	tests := []struct {
		name   string
		method string
		// stalls is how many attempts get no headers.
		stalls int32
		sends  int32
		ok     bool
	}{
		{"GET, one stall", http.MethodGet, 1, 2, true},
		{"GET, every attempt stalls", http.MethodGet, 9, 3, false},
		{"POST, one stall", http.MethodPost, 1, 1, false},
	}
	for _, tt := range tests {
		synctest.Test(t, func(t *testing.T) {
			var sends atomic.Int32
			h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if sends.Add(1) <= tt.stalls {
					<-r.Context().Done()
					return
				}

				io.WriteString(w, "ok")
			})

			c := memClient(t, httpclient.DefaultConfig(), h)
			req, _ := http.NewRequestWithContext(t.Context(), tt.method, "http://api.test/", nil)
			resp, err := c.Do(req, httpclient.Stream(200*time.Millisecond, 30*time.Second))
			if err == nil {
				resp.Body.Close()
			}

			switch {
			case sends.Load() != tt.sends:
				t.Errorf("%s: %d sends, %v; want %d", tt.name, sends.Load(), err, tt.sends)
			case tt.ok && err != nil:
				t.Errorf("%s: %v; want the answer", tt.name, err)
			case !tt.ok && !errors.Is(err, httpclient.ErrIdle):
				t.Errorf("%s: %v; want ErrIdle", tt.name, err)
			}
		})
	}
}

// TestStreamTrickleAfterDrain checks that a body handed back after a drain
// gives the caller bytes as they come: a byte every 50ms under an idle of
// 500ms reads to the end of total without ErrIdle.
func TestStreamTrickleAfterDrain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(http.StatusServiceUnavailable)
			w.(http.Flusher).Flush()
			trickle("x", 50*time.Millisecond, -1)(w, r)
		})

		c := memClient(t, httpclient.DefaultConfig(), h)
		resp, err := getStream(t, c, 500*time.Millisecond, 1300*time.Millisecond)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()

		// Every read gets bytes well within idle.
		total, slowest := 0, time.Duration(0)
		p := make([]byte, 16)
		for {
			start := time.Now()
			n, err := resp.Body.Read(p)
			total += n
			slowest = max(slowest, time.Since(start))
			if err != nil {
				if errors.Is(err, httpclient.ErrIdle) || total < 24 || slowest > 50*time.Millisecond {
					t.Errorf("read %d bytes, slowest read %v, then %v; want 24 or more, none slower than 50ms, no ErrIdle", total, slowest, err)
				}

				break
			}
		}
	})
}
