// Package websocket carries two-way live features over WebSockets (RFC
// 6455): chat, presence, collaborative editing, a page that sends actions
// with low latency. It also dials other WebSocket servers.
//
// A Hub rides on the app's sse hub: events published with sse's
// Hub.Publish, from any process, reach the WebSocket connections on that
// channel as they reach the event streams, and the store's replay serves
// both. Open opens it with the settings of the app's WS fields, such as
// WSMaxConns or WSPing; a setting without a field keeps its default.
//
//	ws, err := websocket.Open(ctx, app, hub)
//	app.OnClose(ws.Close)
//
// Register ws.Close after hub.Close, so it runs first. Every connection
// closes with 1001 when ctx is done, so open the hub with the context the
// server's setup gets: the connections close at the first SIGTERM, and the
// server's drain does not wait for them.
//
// Handler is the route's handler. The route's middleware, such as
// auth.Required, runs on the upgrade as on any request, and the upgrade is
// refused with 403 when another site's page sends it, by the rules of
// web.CrossOrigin. The browser joins channels over the connection, each
// one asked of Join, and sends messages on the channels it joined, each
// one handed to Receive with the upgrade request:
//
//	r.Handle("GET /ws", ws.Handler(websocket.Socket{
//		Join: func(r *http.Request, channel string) error {
//			return auth.Allow(r, canRead, channel)
//		},
//		Receive: func(ctx context.Context, r *http.Request, m websocket.Message) error {
//			return hub.Publish(ctx, nil, m.Channel, sse.Event{Name: "said", Data: m.Data})
//		},
//	}), auth.Required)
//
// Every message is one JSON object in a text frame. The browser sends
// {"type":"join","channel":"chat","last":"<id>"}, {"type":"leave",...} and
// {"type":"send","channel":"chat","event":"say","data":"...","ref":"7"};
// the server sends joined, event (with the event's id), reset, ack and
// error. A join with last gets what the channel missed since that id, or
// a reset, as an event stream's reconnect does.
//
// The browser's WebSocket does not reconnect by itself: the close code
// says why the server closed, such as 1001 at shutdown or at WSMaxAge, and
// 1013 over a connection limit, so the page knows when to come back.
//
// Dial is the other direction: it opens a connection to another server
// through the app's httpclient, whose dial guard and time limits hold for
// the start. The connection lives until Close, the other side's close, or
// the end of ctx:
//
//	conn, err := websocket.Dial(ctx, client, "wss://chat.example.com/ws", websocket.DialConfig{
//		Header:    http.Header{"Authorization": {"Bearer " + token}},
//		Protocols: []string{"chat"},
//	})
//	defer conn.Close(websocket.CloseNormal, "")
//	err = conn.Write(ctx, websocket.Text, []byte("hello"))
//	kind, p, err := conn.Read(ctx)
package websocket

import (
	"context"
	"errors"
	"sync"
	"time"

	velocity "go.vel.build/velocity"
	"go.vel.build/velocity/config"
	"go.vel.build/velocity/internal/appconfig"
	"go.vel.build/velocity/internal/probe"
	"go.vel.build/velocity/ratelimit"
	"go.vel.build/velocity/sse"
)

// closeWait is how long the side that sent a close waits for the other
// side's, which a browser sends at once, before it closes TCP.
var closeWait = 2 * time.Second

// settings is the hub's settings, which Open reads from the app's WS fields.
type settings struct {
	// MaxMessage is the largest message a browser may send, in bytes, at
	// most sse.MaxData; a bigger one closes the connection with 1009.
	MaxMessage int
	// Ping is the wait between pings. A connection that sends nothing,
	// pongs included, for twice Ping is closed.
	Ping time.Duration
	// Write bounds each write to a connection.
	Write time.Duration
	// Buffer is the frames a connection may fall behind by before it is
	// dropped.
	Buffer int
	// MaxConns bounds the connections open on this process.
	MaxConns int
	// MaxPerUser bounds the connections of one user on this process. One
	// client address opens at most 20 anonymous connections.
	MaxPerUser int
	// MaxAge closes a connection with 1001 once it is open this long,
	// at most 15 minutes for a signed-in user, plus a random part up to a
	// tenth of it. The browser reconnects, so auth and Join run again: it
	// bounds how long a connection outlives a sign-out. A connection also
	// closes with 1001 when its credential expires, such as a JWT's exp.
	MaxAge time.Duration
	// Rate is the frames a browser may send each second, pings included,
	// on average, and Burst how many at once; past them the connection
	// closes with 1008.
	Rate  int
	Burst int
	// MaxJoins bounds the channels one connection joins.
	MaxJoins int
}

// defaultSettings returns 64 KiB messages, a 15s ping, a 10s write, a
// 64-frame buffer, 5000 connections per process and 10 per user, a 1h max
// age, 20 frames a second with a burst of 40, and 50 joins.
//
// The message size is sse.MaxData, so a message the app publishes again
// fits. The ping is under the 60s idle timeout of common proxies, as sse's
// heartbeat. 5000 connections use about 170 MB, at the 34 KiB per idle
// connection measured through the router. The max age matches sse's.
func defaultSettings() settings {
	return settings{MaxMessage: sse.MaxData, Ping: 15 * time.Second, Write: 10 * time.Second, Buffer: 64, MaxConns: 5000, MaxPerUser: 10, MaxAge: time.Hour, Rate: 20, Burst: 40, MaxJoins: 50}
}

// check returns a SettingError for each value of cfg it cannot use.
func check(cfg settings) error {
	var errs []error
	for _, d := range []struct {
		field string
		v     time.Duration
	}{{"Ping", cfg.Ping}, {"Write", cfg.Write}, {"MaxAge", cfg.MaxAge}} {
		if d.v <= 0 {
			errs = append(errs, config.Invalid("websocket", d.field, d.v, "must be above zero"))
		}
	}

	for _, n := range []struct {
		field string
		v     int
	}{{"MaxMessage", cfg.MaxMessage}, {"Buffer", cfg.Buffer}, {"MaxConns", cfg.MaxConns}, {"MaxPerUser", cfg.MaxPerUser}, {"Rate", cfg.Rate}, {"Burst", cfg.Burst}, {"MaxJoins", cfg.MaxJoins}} {
		if n.v < 1 {
			errs = append(errs, config.Invalid("websocket", n.field, n.v, "must be at least 1"))
		}
	}

	if cfg.MaxMessage > sse.MaxData {
		errs = append(errs, config.Invalid("websocket", "MaxMessage", cfg.MaxMessage, "must be at most sse.MaxData, 65536"))
	}

	return errors.Join(errs...)
}

// Hub carries the sse hub's events to the connections open on this
// process, and their messages to the app. Make one with Open. Many
// goroutines can use one at once.
type Hub struct {
	// app logs; hub carries the events; src traces each message.
	app *velocity.App
	hub *sse.Hub
	src *probe.Source
	// cfg is the settings, and limit the frame rate of each connection.
	cfg   settings
	limit ratelimit.Limit
	// stop ends the watch of the sse hub.
	stop func()
	// mu guards the connections, their joins and their counts.
	mu sync.Mutex
	// conns are the open connections, channels the joined ones by
	// channel, users their counts by user and anon the anonymous ones'
	// counts by client address.
	conns    map[*conn]struct{}
	channels map[string]map[*conn]struct{}
	users    map[string]int
	anon     map[string]int
	// draining is true once ctx is done or Close started: none opens.
	draining bool
	// wg waits for the connections; once closes the hub once.
	wg   sync.WaitGroup
	once sync.Once
}

// Open returns the websocket hub on hub, with the settings of the app's WS
// fields. Every connection closes with 1001 when ctx is done. It fails
// when hub is nil, or a setting has a value it cannot use, naming the app
// field and its key.
func Open(ctx context.Context, app *velocity.App, hub *sse.Hub) (*Hub, error) {
	if hub == nil {
		return nil, errors.New("websocket: Open with a nil sse hub")
	}

	// Read and check the settings.
	cfg := defaultSettings()
	if err := appconfig.Read(app, "WS", &cfg); err != nil {
		return nil, err
	}

	if err := check(cfg); err != nil {
		return nil, appconfig.Err(app, err)
	}

	// Watch the sse hub, and close the connections when ctx is done.
	h := &Hub{app: app, hub: hub, src: probe.AppSource(app), cfg: cfg, limit: ratelimit.Limit{Rate: cfg.Rate, Per: time.Second, Burst: cfg.Burst}, conns: map[*conn]struct{}{}, channels: map[string]map[*conn]struct{}{}, users: map[string]int{}, anon: map[string]int{}}
	h.stop = hub.Watch(h.deliver)
	context.AfterFunc(ctx, h.drain)

	return h, nil
}

// deliver gives the sse hub's event m to each connection joined to its
// channel, encoded once for all of them.
func (h *Hub) deliver(m sse.Message) {
	h.mu.Lock()
	defer h.mu.Unlock()

	cs := h.channels[m.Channel]
	if len(cs) == 0 {
		return
	}

	b := eventFrame(m)
	for c := range cs {
		c.deliver(m.Channel, m.ID, b)
	}
}

// drain closes every connection with 1001 and lets no new one open.
func (h *Hub) drain() {
	h.mu.Lock()
	defer h.mu.Unlock()

	h.draining = true
	for c := range h.conns {
		c.end(codeGoingAway, reasonShutdown)
	}
}

// Close closes every connection with 1001, waits for them up to twice the
// close wait, then drops the rest without waiting on an app callback that
// still runs, and stops watching the sse hub. It returns nil; a later
// Close does nothing.
func (h *Hub) Close() error {
	h.once.Do(func() {
		h.drain()

		// Wait for the connections, then drop the ones still open.
		done := make(chan struct{})
		go func() {
			h.wg.Wait()
			close(done)
		}()

		select {
		case <-done:
		case <-time.After(2 * closeWait):
			h.mu.Lock()
			for c := range h.conns {
				c.drop(reasonShutdown)
			}
			h.mu.Unlock()
		}

		h.stop()
	})

	return nil
}

// maxAnon is the most anonymous connections from one client address, so
// one client cannot take every slot of the process.
const maxAnon = 20

// add counts c in, or returns the close code that refuses it: 1001 while
// draining, 1013 over a limit.
func (h *Hub) add(c *conn) int {
	h.mu.Lock()
	defer h.mu.Unlock()

	// An anonymous connection counts by its client address.
	if c.user == "" {
		c.addr = ratelimit.ClientIP(c.r)
	}

	switch {
	case h.draining:
		return codeGoingAway
	case len(h.conns) >= h.cfg.MaxConns, c.user != "" && h.users[c.user] >= h.cfg.MaxPerUser, c.user == "" && h.anon[c.addr] >= maxAnon:
		return codeTryLater
	}

	h.conns[c] = struct{}{}
	if c.user != "" {
		h.users[c.user]++
	} else {
		h.anon[c.addr]++
	}

	h.wg.Add(1)

	return 0
}

// remove takes c and its joins out of the hub, and returns the channels it
// had joined.
func (h *Hub) remove(c *conn) []string {
	h.mu.Lock()
	defer h.mu.Unlock()

	delete(h.conns, c)
	switch {
	case c.user != "":
		if h.users[c.user]--; h.users[c.user] == 0 {
			delete(h.users, c.user)
		}
	default:
		if h.anon[c.addr]--; h.anon[c.addr] == 0 {
			delete(h.anon, c.addr)
		}
	}

	chs := make([]string, 0, len(c.joins))
	for ch := range c.joins {
		h.unjoin(c, ch)
		chs = append(chs, ch)
	}

	return chs
}

// unjoin takes c off channel ch; the caller holds mu.
func (h *Hub) unjoin(c *conn, ch string) {
	delete(c.joins, ch)
	if delete(h.channels[ch], c); len(h.channels[ch]) == 0 {
		delete(h.channels, ch)
	}
}
