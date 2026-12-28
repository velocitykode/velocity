package mcp

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
)

// listCache keeps the lists of one client and its copies, each under its
// credential's key, within a byte budget, and coalesces fetches. Its
// fetches run under ctx, which close ends, and wg waits for them.
type listCache struct {
	mu      sync.Mutex
	max     int
	size    int
	entries map[string]*cached
	flights map[string]*flight
	ctx     context.Context
	stop    context.CancelFunc
	wg      sync.WaitGroup
}

// cached is one list kept.
type cached struct {
	items   []jsontext.Value
	size    int
	expires time.Time
	used    time.Time
}

// flight is one fetch its callers wait for; panic holds what a fetch that
// panicked panicked with.
type flight struct {
	done  chan struct{}
	items []jsontext.Value
	err   error
	panic any
}

// newListCache returns a cache of at most max bytes; 0 keeps nothing.
func newListCache(max int) *listCache {
	ctx, stop := context.WithCancel(context.Background())

	return &listCache{max: max, entries: map[string]*cached{}, flights: map[string]*flight{}, ctx: ctx, stop: stop}
}

// close ends the fetches running and waits for them; a fetch after it
// fails with ErrClosed.
func (lc *listCache) close() {
	lc.mu.Lock()
	lc.stop()
	lc.mu.Unlock()

	lc.wg.Wait()
}

// get returns the list under key while fresh.
func (lc *listCache) get(key string) ([]jsontext.Value, bool) {
	lc.mu.Lock()
	defer lc.mu.Unlock()

	e := lc.entries[key]
	if e == nil || !time.Now().Before(e.expires) {
		return nil, false
	}

	e.used = time.Now()

	return e.items, true
}

// put keeps items under key until expires, the least recently used lists
// leaving to make room; a list bigger than the budget is not kept.
func (lc *listCache) put(key string, items []jsontext.Value, expires time.Time) {
	size := len(key)
	for _, it := range items {
		size += len(it)
	}

	lc.mu.Lock()
	defer lc.mu.Unlock()

	if size > lc.max {
		return
	}

	lc.remove(key)
	for lc.size+size > lc.max {
		oldest := ""
		for k, e := range lc.entries {
			if oldest == "" || e.used.Before(lc.entries[oldest].used) {
				oldest = k
			}
		}

		lc.remove(oldest)
	}

	lc.entries[key] = &cached{items: items, size: size, expires: expires, used: time.Now()}
	lc.size += size
}

// remove drops key; lc.mu is held.
func (lc *listCache) remove(key string) {
	if e := lc.entries[key]; e != nil {
		lc.size -= e.size
		delete(lc.entries, key)
	}
}

// drop forgets the list under key.
func (lc *listCache) drop(key string) {
	lc.mu.Lock()
	defer lc.mu.Unlock()

	lc.remove(key)
}

// dropToken forgets every list of a credential, and the shared public
// ones, which a listen's end makes stale too.
func (lc *listCache) dropToken(tk string) {
	lc.mu.Lock()
	defer lc.mu.Unlock()

	for k := range lc.entries {
		if strings.HasPrefix(k, tk+"\x00") || strings.HasPrefix(k, "public\x00") {
			lc.remove(k)
		}
	}
}

// errFetch is what waiters get when the fetch they waited for panicked.
var errFetch = errors.New("mcp: the list fetch failed")

// shared runs fetch once for key, apart from every caller's cancel, and
// each caller, the one that started it included, waits for it with its
// own ctx. A fetch that panicked panics in the caller that started it,
// while it waits; the others get errFetch.
func (lc *listCache) shared(ctx context.Context, key string, fetch func(ctx context.Context) ([]jsontext.Value, error)) ([]jsontext.Value, error) {
	lc.mu.Lock()
	f, lead := lc.flights[key], false
	if f == nil {
		// A fetch that ended just now kept what it got.
		if e := lc.entries[key]; e != nil && time.Now().Before(e.expires) {
			lc.mu.Unlock()

			return e.items, nil
		}

		if lc.ctx.Err() != nil {
			lc.mu.Unlock()

			return nil, ErrClosed
		}

		// Start it, ended by close too.
		f, lead = &flight{done: make(chan struct{})}, true
		lc.flights[key] = f
		fctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
		stop := context.AfterFunc(lc.ctx, cancel)
		lc.wg.Go(func() {
			defer cancel()
			defer stop()

			lc.run(fctx, key, f, fetch)
		})
	}
	lc.mu.Unlock()

	// Wait for it with the caller's own ctx.
	select {
	case <-f.done:
		if lead && f.panic != nil {
			panic(f.panic)
		}

		return f.items, f.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// run runs fetch for f and tells its callers, a panic included.
func (lc *listCache) run(ctx context.Context, key string, f *flight, fetch func(ctx context.Context) ([]jsontext.Value, error)) {
	defer func() {
		if v := recover(); v != nil {
			f.items, f.err, f.panic = nil, errFetch, v
		}

		lc.mu.Lock()
		delete(lc.flights, key)
		lc.mu.Unlock()
		close(f.done)
	}()

	f.items, f.err = fetch(ctx)
}

// listKey is the cache key of method for this copy's credential.
func (c *Client) listKey(ctx context.Context, method string) (string, error) {
	tok, err := c.token(ctx)
	if err != nil {
		return "", err
	}

	return tokenKey(tok) + "\x00" + method, nil
}

// maxCursor bounds a list's cursor, in bytes.
const maxCursor = 1 << 10

// list returns every item of a list, from the cache while fresh: the
// credential's own, or a public one with SharePublic. A miss fetches once
// for every caller of the same credential and method. A legacy server's
// lists are never kept.
func (c *Client) list(ctx context.Context, method, field string) ([]jsontext.Value, error) {
	legacy, err := c.isLegacy(ctx)
	if err != nil {
		return nil, err
	}

	if legacy {
		ctx, cancel := context.WithTimeout(ctx, c.sh.cfg.Timeout)
		defer cancel()

		items, _, _, err := c.fetch(ctx, method, field, notices{})

		return items, err
	}

	return c.cached(ctx, method, func(ctx context.Context, key string) ([]jsontext.Value, error) {
		items, ttl, scope, err := c.fetch(ctx, method, field, notices{})
		if err != nil {
			return nil, err
		}

		c.keep(key, method, items, ttl, scope)

		return items, nil
	})
}

// cached returns what method gives this copy's credential, from the cache
// while fresh, the credential's own or a public one with SharePublic. A
// miss runs fetch once, within Timeout, for every caller of the same
// credential and method; fetch keeps what it got under key.
func (c *Client) cached(ctx context.Context, method string, fetch func(ctx context.Context, key string) ([]jsontext.Value, error)) ([]jsontext.Value, error) {
	tok, err := c.token(ctx)
	if err != nil {
		return nil, err
	}

	// The credential's own, then a public one.
	key := tokenKey(tok) + "\x00" + method
	if items, ok := c.sh.cache.get(key); ok {
		return items, nil
	}

	if items, ok := c.sh.cache.get("public\x00" + method); ok && c.sh.sharePublic {
		return items, nil
	}

	return c.sh.cache.shared(ctx, key, func(ctx context.Context) ([]jsontext.Value, error) {
		ctx, cancel := context.WithTimeout(ctx, c.sh.cfg.Timeout)
		defer cancel()

		return fetch(ctx, key)
	})
}

// fetch reads every page of a list and returns its items and the first
// page's ttlMs and cacheScope. It refuses a list over MaxItems items, over
// MaxItems+1 pages, over MaxResult bytes of items and cursors in all, a
// cursor over 1 KiB, or one that repeats. Its replies count against n's
// budget.
func (c *Client) fetch(ctx context.Context, method, field string, n notices) (items []jsontext.Value, ttl int64, scope string, err error) {
	seen := map[string]bool{}
	cursor := ""
	size := 0
	for page := 0; ; page++ {
		if page > c.sh.cfg.MaxItems {
			return nil, 0, "", fmt.Errorf("%w: %s has over %d pages", ErrList, method, c.sh.cfg.MaxItems+1)
		}

		var params any
		if cursor != "" {
			params = map[string]string{"cursor": cursor}
		}

		res, err := c.request(ctx, method, "", params, nil, n)
		if err != nil {
			return nil, 0, "", err
		}

		var w map[string]jsontext.Value
		if err := json.Unmarshal(res, &w); err != nil {
			return nil, 0, "", fmt.Errorf("mcp: %s result does not read: %w", method, err)
		}

		// A list is complete, never input_required or anything else.
		var kind string
		_ = json.Unmarshal(w["resultType"], &kind)
		if kind != "" && kind != "complete" {
			return nil, 0, "", fmt.Errorf("mcp: %s result of type %s", method, quote(kind))
		}

		// Take the page's items, within the item and byte bounds.
		var got []jsontext.Value
		_ = json.Unmarshal(w[field], &got)
		if items = append(items, got...); len(items) > c.sh.cfg.MaxItems {
			return nil, 0, "", fmt.Errorf("%w: %s has over %d items", ErrList, method, c.sh.cfg.MaxItems)
		}

		if page == 0 {
			_ = json.Unmarshal(w["ttlMs"], &ttl)
			_ = json.Unmarshal(w["cacheScope"], &scope)
		}

		cursor = ""
		_ = json.Unmarshal(w["nextCursor"], &cursor)
		for _, it := range got {
			size += len(it)
		}

		if size += len(cursor); size > c.sh.cfg.MaxResult {
			return nil, 0, "", fmt.Errorf("%w: %s is over %d bytes", ErrList, method, c.sh.cfg.MaxResult)
		}

		// Follow the cursor: short, and never one seen before.
		switch {
		case cursor == "":
			return items, ttl, scope, nil
		case len(cursor) > maxCursor:
			return nil, 0, "", fmt.Errorf("%w: %s sent a cursor over %d bytes", ErrList, method, maxCursor)
		case seen[cursor]:
			return nil, 0, "", fmt.Errorf("%w: %s repeats a cursor", ErrList, method)
		}

		seen[cursor] = true
	}
}
