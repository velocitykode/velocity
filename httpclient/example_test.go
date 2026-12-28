package httpclient_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"time"

	"go.vel.build/velocity/httpclient"
)

// A test hands every request to a handler in memory: no port, no network.
func Example() {
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"usd_eur":0.92}`)
	})

	c, err := httpclient.NewTest(httpclient.DefaultConfig(), nil, nil, h)
	if err != nil {
		panic(err)
	}

	// Ask the rates API and decode the answer.
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, "https://rates.example.com/latest", nil)
	if err != nil {
		panic(err)
	}

	r, err := httpclient.JSON[struct {
		USDEUR float64 `json:"usd_eur"`
	}](c, req)
	fmt.Println(r.USDEUR, err)
	// Output:
	// 0.92 <nil>
}

// A URL that reaches the metadata address fails before the connect, and the
// error leaves out the path and query.
func ExampleNew() {
	c, err := httpclient.New(httpclient.DefaultConfig(), nil, nil)
	if err != nil {
		panic(err)
	}

	_, err = c.Get(context.Background(), "http://169.254.169.254/latest/meta-data/?token=s3cr3t")
	fmt.Println(errors.Is(err, httpclient.ErrBlocked))
	fmt.Println(err)
	// Output:
	// true
	// Get "http://169.254.169.254": httpclient: address not allowed
}

// Private ranges open only when the app names them in Allow.
func ExampleConfig() {
	cfg := httpclient.DefaultConfig()
	cfg.Allow = []netip.Prefix{netip.MustParsePrefix("10.20.0.0/16")} // our VPC

	_, err := httpclient.New(cfg, nil, nil)
	fmt.Println(err)

	// A limit not above zero is refused.
	cfg.Timeout = 0
	_, err = httpclient.New(cfg, nil, nil)
	fmt.Println(err)
	// Output:
	// <nil>
	// httpclient: Timeout=0s must be above zero
}

// NewJSON makes a body Do can resend; JSON turns a status that is not 2xx
// into a *StatusError.
func ExampleJSON() {
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusPaymentRequired)
	})

	c, err := httpclient.NewTest(httpclient.DefaultConfig(), nil, nil, h)
	if err != nil {
		panic(err)
	}

	req, err := httpclient.NewJSON(context.Background(), http.MethodPost, "https://pay.example.com/v1/charges", map[string]any{"amount": 1200})
	if err != nil {
		panic(err)
	}

	_, err = httpclient.JSON[struct{ ID string }](c, req)
	if se, ok := errors.AsType[*httpclient.StatusError](err); ok {
		fmt.Println(se.Status, err)
	}
	// Output:
	// 402 httpclient: POST https://pay.example.com: status 402
}

// A POST the server refuses with 429 before doing any work can be sent
// again; the RetryOn option retries this call on 429 alone.
func ExampleRetryOn() {
	attempts := 0
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts++
		if attempts == 1 {
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}

		w.WriteHeader(http.StatusCreated)
	})

	c, err := httpclient.NewTest(httpclient.DefaultConfig(), nil, nil, h)
	if err != nil {
		panic(err)
	}

	req, err := httpclient.NewJSON(context.Background(), http.MethodPost, "https://pay.example.com/v1/charges", map[string]any{"amount": 1200})
	if err != nil {
		panic(err)
	}

	resp, err := c.Do(req, httpclient.RetryOn(http.StatusTooManyRequests))
	if err != nil {
		panic(err)
	}
	defer resp.Body.Close()

	fmt.Println(resp.StatusCode, "after", attempts, "attempts")
	// Output:
	// 201 after 2 attempts
}

// A model's reply streams for minutes: the Stream option gives the call its
// own total in place of Timeout, and fails a wait for headers or bytes
// longer than idle.
func ExampleStream() {
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for _, tok := range []string{"Hello", ", ", "world"} {
			io.WriteString(w, tok)
			w.(http.Flusher).Flush()
		}
	})

	c, err := httpclient.NewTest(httpclient.DefaultConfig(), nil, nil, h)
	if err != nil {
		panic(err)
	}

	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, "https://llm.example.com/v1/stream", nil)
	if err != nil {
		panic(err)
	}

	resp, err := c.Do(req, httpclient.Stream(30*time.Second, 10*time.Minute))
	if err != nil {
		panic(err)
	}
	defer resp.Body.Close()

	b, err := io.ReadAll(resp.Body)
	fmt.Println(string(b), err)
	// Output:
	// Hello, world <nil>
}

// An image is larger than the client's 1 MiB cap: the MaxBody option raises
// the cap for this call alone.
func ExampleMaxBody() {
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write(make([]byte, 3<<20))
	})

	c, err := httpclient.NewTest(httpclient.DefaultConfig(), nil, nil, h)
	if err != nil {
		panic(err)
	}

	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, "https://cdn.example.com/photo.png", nil)
	if err != nil {
		panic(err)
	}

	resp, err := c.Do(req, httpclient.MaxBody(8<<20))
	if err != nil {
		panic(err)
	}
	defer resp.Body.Close()

	b, err := io.ReadAll(resp.Body)
	fmt.Println(len(b), err)
	// Output:
	// 3145728 <nil>
}
