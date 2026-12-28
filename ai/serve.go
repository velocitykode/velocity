package ai

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"net/http"
	"sync"
	"time"

	"go.vel.build/velocity/internal/ssewire"
	"go.vel.build/velocity/problem"
)

// writeWait bounds one write to the client: sse's default SSEWrite, so a
// client that stops reading holds no turn past it.
const writeWait = 10 * time.Second

// item is one event or error on its way from the turn to Serve's writer.
type item struct {
	ev  Event
	err error
}

// Serve writes the turn to w as an event stream and returns the turn once
// it ends. A client that goes away cancels the turn; at shutdown it ends
// with a 503 error event and ErrShutdown.
func (s *Streamed[T]) Serve(w http.ResponseWriter, r *http.Request) (*Result[T], error) {
	// Start the event stream.
	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	out := ssewire.NewWriter(w, r, writeWait)

	// Run the turn in a goroutine Serve owns, so the heartbeat goes on while
	// the turn waits on the model or a tool; Serve stops it and waits.
	s.detach = true
	ctx, cancel := context.WithCancel(s.ctx)
	s.ctx = ctx
	items := make(chan item)
	var wg sync.WaitGroup
	var panicked any
	wg.Go(func() {
		defer close(items)
		defer func() { panicked = recover() }()
		for ev, err := range s.Events() {
			select {
			case items <- item{ev, err}:
			case <-ctx.Done():
				return
			}
		}
	})

	err := s.write(out, items)
	cancel()
	wg.Wait()

	// A panic in the turn goes on in the handler, where web recovers it.
	if panicked != nil {
		panic(panicked)
	}

	return s.res, errors.Join(s.err, err)
}

// write writes each item, and a heartbeat while none comes, from this
// goroutine alone, until the turn ends or a write fails.
func (s *Streamed[T]) write(out *ssewire.Writer, items <-chan item) error {
	tick := time.NewTicker(s.c.cfg.Heartbeat)
	defer tick.Stop()
	for {
		var b []byte
		select {
		case it, ok := <-items:
			switch {
			case !ok:
				return nil
			case it.err != nil:
				b = errorFrame(it.err)
			default:
				data, _ := it.ev.MarshalJSON()
				b = ssewire.Encode(nil, "", ssewire.Event{Name: string(it.ev.Kind), Data: string(data)})
			}
		case <-tick.C:
			b = ssewire.Heartbeat
		}

		// A client that reads too slowly ends the stream, as sse's does.
		if err := out.Write(b); err != nil {
			return err
		}
	}
}

// errorFrame is the error event of err: its problem status and title,
// never its text.
func errorFrame(err error) []byte {
	status, title := http.StatusInternalServerError, "internal server error"
	if c, ok := errors.AsType[*problem.Class](err); ok {
		status, title = c.Status(), c.Error()
	}

	data, _ := json.Marshal(struct {
		Status int    `json:"status"`
		Title  string `json:"title"`
	}{status, title})

	return ssewire.Encode(nil, "", ssewire.Event{Name: string(KindError), Data: string(data)})
}

// MarshalJSON returns the event's data as Serve sends it: no tool
// arguments, results or history.
func (e Event) MarshalJSON() ([]byte, error) {
	switch e.Kind {
	case KindText:
		return json.Marshal(struct {
			Text string `json:"text"`
		}{e.Text})
	case KindCall:
		return json.Marshal(struct {
			ID   string `json:"id"`
			Name string `json:"name"`
		}{e.Call.ID, e.Call.Name})
	case KindResult:
		return json.Marshal(struct {
			ID    string `json:"id"`
			Error bool   `json:"error"`
		}{e.Result.Call, e.Result.Error})
	case KindApproval:
		type call struct {
			ID    string         `json:"id"`
			Name  string         `json:"name"`
			Input jsontext.Value `json:"input"`
		}
		var calls []call
		for _, c := range e.Pause.Calls {
			calls = append(calls, call{c.ID, c.Name, c.Input})
		}

		type pause struct {
			ID      string    `json:"id"`
			Calls   []call    `json:"calls"`
			Expires time.Time `json:"expires"`
		}

		return json.Marshal(struct {
			Pause pause `json:"pause"`
		}{pause{e.Pause.ID, calls, e.Pause.Expires}})
	case KindDone:
		return json.Marshal(struct {
			Stop  Stop  `json:"stop"`
			Usage Usage `json:"usage"`
		}{e.Stop, e.Usage})
	}

	return []byte("{}"), nil
}
