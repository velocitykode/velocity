package mcp

import (
	"container/list"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"slices"
	"sync"
)

// session is a legacy server's session for one credential scope.
type session struct {
	id, version string
	info        ServerInfo
	scope       string
	elem        *list.Element
}

// sessions keeps at most max legacy sessions, one per credential scope,
// the least recently used ended first.
type sessions struct {
	mu    sync.Mutex
	max   int
	by    map[string]*session
	order *list.List
	// opening holds a scope's initialize while it runs, so one scope
	// opens one session; an entry lives while a caller holds or waits.
	opening map[string]*opener
}

// opener is one scope's initialize lock and how many hold or wait for it.
type opener struct {
	// held holds one token while a caller has the lock.
	held chan struct{}
	n    int
}

// newSessions returns a store of at most max sessions.
func newSessions(max int) *sessions {
	return &sessions{max: max, by: map[string]*session{}, order: list.New(), opening: map[string]*opener{}}
}

// get returns scope's session, marking it used.
func (ss *sessions) get(scope string) *session {
	ss.mu.Lock()
	defer ss.mu.Unlock()

	s := ss.by[scope]
	if s != nil {
		ss.order.MoveToFront(s.elem)
	}

	return s
}

// add keeps s and returns the sessions it pushed out.
func (ss *sessions) add(s *session) []*session {
	ss.mu.Lock()
	defer ss.mu.Unlock()

	s.elem = ss.order.PushFront(s)
	ss.by[s.scope] = s
	var out []*session
	for ss.order.Len() > ss.max {
		old := ss.order.Remove(ss.order.Back()).(*session)
		delete(ss.by, old.scope)
		out = append(out, old)
	}

	return out
}

// drop forgets s, when it is still scope's.
func (ss *sessions) drop(scope string, s *session) {
	ss.mu.Lock()
	defer ss.mu.Unlock()

	if ss.by[scope] == s {
		ss.order.Remove(s.elem)
		delete(ss.by, scope)
	}
}

// lock takes the lock of scope's initialize, waiting at most until ctx
// ends, and returns its unlock, which forgets the lock once no caller holds
// or waits for it.
func (ss *sessions) lock(ctx context.Context, scope string) (func(), error) {
	ss.mu.Lock()
	o := ss.opening[scope]
	if o == nil {
		o = &opener{held: make(chan struct{}, 1)}
		ss.opening[scope] = o
	}

	o.n++
	ss.mu.Unlock()

	// Let go of the lock, or of the wait, forgetting it after the last.
	leave := func() {
		ss.mu.Lock()
		if o.n--; o.n == 0 {
			delete(ss.opening, scope)
		}
		ss.mu.Unlock()
	}

	select {
	case o.held <- struct{}{}:
	case <-ctx.Done():
		leave()

		return nil, ctx.Err()
	}

	return func() {
		<-o.held
		leave()
	}, nil
}

// maxSessionID bounds a legacy server's Mcp-Session-Id, in bytes.
const maxSessionID = 256

// validSession reports whether id is a session id the client keeps: at
// most 256 bytes of visible ASCII.
func validSession(id string) bool {
	if len(id) > maxSessionID {
		return false
	}

	for i := range len(id) {
		if id[i] < 0x21 || id[i] > 0x7e {
			return false
		}
	}

	return true
}

// session returns this copy's legacy session, opening it first under the
// scope's lock. The sessions it pushed out are ended with a DELETE after
// the lock is let go.
func (c *Client) session(ctx context.Context) (*session, error) {
	unlock, err := c.sh.sessions.lock(ctx, c.scope)
	if err != nil {
		return nil, err
	}

	s, out, err := c.open(ctx)
	unlock()

	for _, old := range out {
		c.endSession(ctx, old.id)
	}

	return s, err
}

// endSession ends a legacy session with a DELETE, when the transport can.
func (c *Client) endSession(ctx context.Context, id string) {
	if e, ok := c.sh.t.(sessionEnder); ok && id != "" {
		e.endSession(context.WithoutCancel(ctx), id)
	}
}

// open returns this copy's session, or opens one within Timeout:
// initialize at the newest legacy version, elicitation declared only with
// Answer and never to a stdio server, then notifications/initialized. A
// session the server opened but the client cannot keep is ended. It
// returns the sessions the new one pushed out.
func (c *Client) open(ctx context.Context) (*session, []*session, error) {
	ss := c.sh.sessions
	if s := ss.get(c.scope); s != nil {
		return s, nil, nil
	}

	ctx, cancel := context.WithTimeout(ctx, c.sh.cfg.Timeout)
	defer cancel()

	// Initialize.
	caps := map[string]any{}
	if _, stdio := c.sh.t.(*process); c.sh.answer != nil && !stdio {
		caps["elicitation"] = map[string]any{}
	}

	params := map[string]any{"protocolVersion": legacy[0], "capabilities": caps, "clientInfo": wireOf(c.sh.info)}
	res, sid, err := c.send(ctx, Outgoing{Method: "initialize", Params: params, legacy: legacy[0]}, notices{})
	switch {
	case err != nil:
		return nil, nil, err
	case !validSession(sid):
		return nil, nil, fmt.Errorf("mcp: the server named a session id that is not up to %d bytes of visible ASCII", maxSessionID)
	}

	var w struct {
		Version      string         `json:"protocolVersion"`
		Caps         jsontext.Value `json:"capabilities"`
		Server       infoWire       `json:"serverInfo"`
		Instructions string         `json:"instructions"`
	}
	_ = json.Unmarshal(res, &w)
	if !slices.Contains(legacy, w.Version) {
		c.endSession(ctx, sid)

		return nil, nil, fmt.Errorf("%w: the server agreed version %s", ErrVersion, quote(w.Version))
	}

	s := &session{id: sid, version: w.Version, scope: c.scope, info: ServerInfo{Version: w.Version, Versions: []string{w.Version}, Server: cleanInfo(w.Server.info()), Caps: capsFrom(w.Caps), Instructions: clean(w.Instructions, MaxText)}}

	// Say so, then keep it; a session the server would not finish is
	// ended.
	if _, _, err := c.send(ctx, Outgoing{Method: "notifications/initialized", Session: sid, legacy: w.Version}, notices{}); err != nil {
		c.endSession(ctx, sid)

		return nil, nil, err
	}

	return s, ss.add(s), nil
}
