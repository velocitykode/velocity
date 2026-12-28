package httpclient_test

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"time"

	"go.vel.build/velocity/httpclient"
)

// A model's reply streams as server-sent events; the loop reads them as
// they come.
func ExampleEvents() {
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "event: delta\ndata: Hel\n\n: ping\n\nevent: delta\ndata: lo\n\nevent: stop\ndata: {}\n\n")
	})

	c, err := httpclient.NewTest(httpclient.DefaultConfig(), nil, nil, h)
	if err != nil {
		panic(err)
	}

	req, err := httpclient.NewJSON(context.Background(), http.MethodPost, "https://api.example.com/v1/messages", map[string]any{"stream": true})
	if err != nil {
		panic(err)
	}

	resp, err := c.Do(req, httpclient.Stream(time.Minute, time.Hour), httpclient.MaxBody(32<<20))
	if err != nil {
		panic(err)
	}

	for e, err := range httpclient.Events(resp, 1<<20) {
		if err != nil {
			panic(err)
		}

		fmt.Printf("%s %q\n", e.Name, e.Data)
	}
	// Output:
	// delta "Hel"
	// delta "lo"
	// stop "{}"
}
