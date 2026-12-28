package sse

import (
	"context"
	"errors"
	"slices"
)

// watcher is a func Watch added.
type watcher struct{ fn func(Message) }

// Watch gives fn each event that reaches this process, on any channel,
// until stop is called. fn runs while the hub delivers, so it must not
// block or call the hub. Package websocket uses it.
func (h *Hub) Watch(fn func(Message)) (stop func()) {
	if fn == nil {
		panic("sse: Watch with a nil func")
	}

	w := &watcher{fn: fn}
	h.mu.Lock()
	h.watchers = append(h.watchers, w)
	h.mu.Unlock()

	return func() {
		h.mu.Lock()
		defer h.mu.Unlock()

		h.watchers = slices.DeleteFunc(h.watchers, func(x *watcher) bool { return x == w })
	}
}

// Since returns the events on chs after the one with id last, oldest
// first, or ErrGone when a reconnect cannot get them: replay is off, last
// is not kept, or more than ReplayMax came since. Package websocket uses
// it.
func (h *Hub) Since(ctx context.Context, last string, chs []string) ([]Message, error) {
	msgs, err := h.replay(ctx, last, chs)
	if errors.Is(err, errReset) {
		return nil, ErrGone
	}

	return msgs, err
}
