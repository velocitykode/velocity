package websocket

import (
	"bufio"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"go.vel.build/velocity/internal/authctx"
	"go.vel.build/velocity/internal/probe"
	"go.vel.build/velocity/problem"
	"go.vel.build/velocity/ratelimit"
	"go.vel.build/velocity/sse"
)

// Why a connection closed, as the Closed event names it.
const (
	reasonClient   = "client"
	reasonShutdown = "shutdown"
	reasonAge      = "age"
	reasonExpired  = "expired"
	reasonLimit    = "limit"
	reasonRate     = "rate"
	reasonProtocol = "protocol"
	reasonIdle     = "idle"
	reasonSlow     = "slow"
	reasonWrite    = "write"
	reasonPanic    = "panic"
)

// maxEvent is the longest event name, maxChannel the longest channel name
// and maxRef the longest ref a browser may send.
const (
	maxEvent   = 64
	maxChannel = 128
	maxRef     = 64
)

// chunk is the most bytes of frames written at once, and the most of a
// replay queued as one write.
const chunk = 64 << 10

// pingFrame is the ping the server sends.
var pingFrame = []byte{0x80 | opPing, 0}

// envelope is one message on the wire, either way.
type envelope struct {
	Type    string `json:"type"`
	Channel string `json:"channel,omitzero"`
	Event   string `json:"event,omitzero"`
	ID      string `json:"id,omitzero"`
	Data    string `json:"data,omitzero"`
	Ref     string `json:"ref,omitzero"`
	Last    string `json:"last,omitzero"`
	Status  int    `json:"status,omitzero"`
	Title   string `json:"title,omitzero"`
	Class   string `json:"class,omitzero"`
}

// conn is one open connection.
type conn struct {
	hub  *Hub
	s    Socket
	r    *http.Request
	nc   net.Conn
	rd   *reader
	user string
	// addr is an anonymous connection's client address, as counted.
	addr string
	// out holds the frames to write, up to Buffer frames, and pending
	// counts their bytes, up to maxPending.
	out     chan []byte
	pending atomic.Int64
	// replays is when each channel's last join with last ran, for
	// replayGap; rtat is the connection's replay budget's state.
	replays map[string]time.Time
	rtat    int64
	// ctx holds the upgrade request's values and is cancelled when the
	// connection ends, once, with the close code to send, 0 for none,
	// its text and the reason; closeBy is when the server stops waiting
	// for the browser's close. Only end cancels it: net/http cancels the
	// request's own context when a read through its reader fails, as the
	// hub's reads go, which must not end the writer before end has set
	// the code.
	ctx     context.Context
	cancel  context.CancelFunc
	once    sync.Once
	code    int
	text    string
	reason  string
	closeBy time.Time
	// dmu orders the read deadline the reader sets against the one the
	// writer sets once it sent the close.
	dmu sync.Mutex
	// tat is the frame rate's state and btat the byte rate's; received
	// and sent count messages.
	tat      int64
	btat     int64
	received int
	sent     int
	// joins are the joined channels; the hub's mu guards them.
	joins map[string]*join
}

// join is one joined channel. While its replay is read, the live events
// for it are held, then sent after the replay. The store may still pass a
// replayed event live after that, so replayed keeps their ids until the
// last one, last, has passed.
type join struct {
	replaying bool
	held      []held
	replayed  map[string]bool
	last      string
}

// held is a live event held during a replay.
type held struct {
	id string
	b  []byte
}

// newConn returns the connection on nc, read through br.
func newConn(h *Hub, s Socket, r *http.Request, nc net.Conn, br *bufio.Reader, user string) *conn {
	c := &conn{hub: h, s: s, r: r, nc: nc, user: user, out: make(chan []byte, h.cfg.Buffer), joins: map[string]*join{}}
	c.ctx, c.cancel = context.WithCancel(context.WithoutCancel(r.Context()))
	c.rd = &reader{br: br, max: h.cfg.MaxMessage, frame: c.frame, control: c.control}

	return c
}

// refuse sends the close frame of code and closes the connection.
func (c *conn) refuse(code int) {
	reason := reasonLimit
	if code == codeGoingAway {
		reason = reasonShutdown
	}

	_ = c.nc.SetWriteDeadline(time.Now().Add(c.hub.cfg.Write))
	_, _ = c.nc.Write(closeFrame(code, reason))
	_ = c.nc.Close()
	c.hub.closed(c.r.Context(), Closed{Code: code, Reason: reason})
}

// end ends the connection with close code, 0 for none, and reason, which
// is the close frame's text too.
func (c *conn) end(code int, reason string) { c.endWith(code, reason, reason) }

// endWith ends the connection with close code, the close frame's text and
// reason, once.
func (c *conn) endWith(code int, reason, text string) {
	c.once.Do(func() {
		c.code, c.reason, c.text, c.closeBy = code, reason, text, time.Now().Add(closeWait)
		c.cancel()
	})
}

// drop ends the connection with no close frame and closes it, which stops
// a write or a read in progress.
func (c *conn) drop(reason string) {
	c.end(0, reason)
	_ = c.nc.Close()
}

// The caps on one connection: the bytes waiting to be written and the
// bytes a browser may send each second.
const (
	maxPending = 1 << 20
	byteRate   = 256 << 10
)

// replayGap is the least time between two joins of one channel that ask
// for a replay; tests shorten it.
var replayGap = time.Second

// queue queues frame b, or drops a connection whose buffer is full in
// frames or in maxPending bytes; the caller holds the hub's mu or is the
// reader.
func (c *conn) queue(b []byte) {
	if c.pending.Load()+int64(len(b)) > maxPending {
		c.drop(reasonSlow)
		return
	}

	select {
	case c.out <- b:
		c.pending.Add(int64(len(b)))
	default:
		c.drop(reasonSlow)
	}
}

// take counts frame b as taken off out by the writer.
func (c *conn) take(b []byte) { c.pending.Add(-int64(len(b))) }

// deliver queues the event frame b of id on channel ch, or holds it while
// the channel's replay is read; the caller holds the hub's mu.
func (c *conn) deliver(ch, id string, b []byte) {
	j := c.joins[ch]
	switch {
	case j.replayed[id]:
		if id == j.last {
			j.replayed = nil
		}

		return
	case !j.replaying:
		c.queue(b)
		return
	}

	if len(j.held) >= c.hub.cfg.Buffer {
		c.drop(reasonSlow)
		return
	}

	j.held = append(j.held, held{id, b})
}

// run reads the connection's messages, with a writer beside, until it
// ends, then closes it and takes it out of the hub.
func (c *conn) run() {
	if opened.On() {
		opened.Emit(c.r.Context(), Opened{})
	}

	// Write beside the reader; the reader ends first, or panics in
	// Receive, which ends the connection with 1011.
	var wg sync.WaitGroup
	defer c.finish(time.Now(), &wg)
	wg.Go(c.write)
	c.read()
}

// finish ends the connection, waits for its writer, closes it, and takes
// it out of the hub and every joined channel.
func (c *conn) finish(start time.Time, wg *sync.WaitGroup) {
	c.end(codeInternal, reasonPanic)
	wg.Wait()
	_ = c.nc.Close()
	for _, ch := range c.hub.remove(c) {
		c.leaveApp(ch)
	}

	c.hub.wg.Done()

	// Report the close.
	ctx := c.r.Context()
	if c.reason == reasonSlow {
		c.hub.app.Log.Info(ctx, "websocket: connection dropped: it fell behind", "buffer", c.hub.cfg.Buffer)
	}

	c.hub.closed(ctx, Closed{Code: c.code, Reason: c.reason, Duration: time.Since(start), Received: c.received, Sent: c.sent})
}

// leaveApp runs the app's Leave for ch; a panic in it is logged, so the
// connection still leaves the hub.
func (c *conn) leaveApp(ch string) {
	if c.s.Leave == nil {
		return
	}

	defer func() {
		if p := recover(); p != nil {
			c.hub.app.Log.Error(c.r.Context(), "websocket: Leave panicked", "channel", ch, "panic", fmt.Sprint(p))
		}
	}()

	c.s.Leave(c.r, ch)
}

// read handles each message until the connection ends: by the browser, a
// breach, a read that fails or times out, or the server's close answered.
func (c *conn) read() {
	for {
		op, p, err := c.rd.next()
		if err != nil {
			c.failed(err)
			return
		}

		// Once the connection ended, data is read and dropped.
		if c.ctx.Err() != nil {
			continue
		}

		// Take a JSON envelope in a text frame, within the byte rate.
		var in envelope
		switch {
		case !c.bytes(len(p)):
			c.endWith(codePolicy, reasonRate, reasonRate)
			return
		case op != opText:
			c.endWith(codeUnsupported, reasonProtocol, "binary messages are refused")
			return
		case json.Unmarshal(p, &in) != nil:
			c.endWith(codeInvalid, reasonProtocol, "a message that is not a JSON envelope")
			return
		}

		c.received++
		if !c.handle(c.ctx, in) {
			c.endWith(codeInvalid, reasonProtocol, "an envelope of unknown type")
			return
		}
	}
}

// deadline sets the read deadline: twice Ping from now, so any frame,
// a pong too, keeps the connection, or the close wait once it ended.
func (c *conn) deadline() {
	c.dmu.Lock()
	defer c.dmu.Unlock()

	dl := time.Now().Add(2 * c.hub.cfg.Ping)
	if c.ctx.Err() != nil {
		dl = c.closeBy
	}

	_ = c.nc.SetReadDeadline(dl)
}

// failed ends the connection for the read error err: with the close the
// browser sent or the breach's code, or with none, closed at once so a
// write in progress stops.
func (c *conn) failed(err error) {
	pc, isClose := errors.AsType[peerClose](err)
	be, isBreach := errors.AsType[*closeError](err)
	ne, isNet := errors.AsType[net.Error](err)
	switch {
	case isClose:
		c.endWith(pc.code, reasonClient, "")
	case isBreach && be.why == reasonRate:
		c.end(be.code, reasonRate)
	case isBreach:
		c.endWith(be.code, reasonProtocol, be.why)
	case isNet && ne.Timeout():
		c.drop(reasonIdle)
	default:
		c.drop(reasonClient)
	}
}

// frame runs before each frame is read: it moves the read deadline and
// counts the frame against Rate and Burst.
// bytes counts a message of n bytes against byteRate, with a second of it
// as the burst, and reports whether it fits.
func (c *conn) bytes(n int) bool {
	now := time.Now().UnixNano()
	t := max(c.btat, now) + int64(n)*int64(time.Second)/byteRate
	if t-now > int64(time.Second) {
		return false
	}

	c.btat = t

	return true
}

func (c *conn) frame() error {
	c.deadline()
	tat, wait, _ := c.hub.limit.Step(c.tat, time.Now().UnixNano())
	if wait > 0 {
		return breach(codePolicy, reasonRate)
	}

	c.tat = tat

	return nil
}

// control answers a ping with a pong and takes a close; a pong needs
// nothing, as any frame moves the read deadline.
func (c *conn) control(op byte, p []byte) error {
	switch op {
	case opPing:
		c.queue(frame(nil, opPong, p))
	case opClose:
		code, err := parseClose(p)
		if err != nil {
			return err
		}

		return peerClose{code}
	}

	return nil
}

// write writes the queued frames, a ping every Ping and, once the
// connection ends with a code, what is still queued and its close frame.
func (c *conn) write() {
	ping := time.NewTicker(c.hub.cfg.Ping)
	defer ping.Stop()
	old := time.NewTimer(age(maxAge(c.hub.cfg, c.user)))
	defer old.Stop()

	// End the connection when its credential stops working.
	var expired <-chan time.Time
	if exp := authctx.Expiry(c.r.Context()); !exp.IsZero() {
		t := time.NewTimer(time.Until(exp))
		defer t.Stop()
		expired = t.C
	}

	buf := make([]byte, 0, 512)

	for {
		select {
		case b := <-c.out:
			// Write it with what else is queued, up to a chunk.
			c.take(b)
			buf = c.queued(append(buf[:0], b...))
			c.sent++
			if !c.put(buf) {
				return
			}

			if cap(buf) > keepBuffer {
				buf = make([]byte, 0, 512)
			}
		case <-ping.C:
			if !c.put(pingFrame) {
				return
			}
		case <-old.C:
			c.end(codeGoingAway, reasonAge)
		case <-expired:
			c.end(codeGoingAway, reasonExpired)
		case <-c.ctx.Done():
			// Send what is queued, then the close frame, in one write.
			if c.code != 0 && c.put(append(c.queued(buf[:0]), closeFrame(c.code, c.text)...)) {
				c.dmu.Lock()
				_ = c.nc.SetReadDeadline(c.closeBy)
				c.dmu.Unlock()
			}

			return
		}
	}
}

// queued appends the frames still queued to b, up to a chunk.
func (c *conn) queued(b []byte) []byte {
	for len(b) < chunk {
		select {
		case f := <-c.out:
			c.take(f)
			b = append(b, f...)
			c.sent++
		default:
			return b
		}
	}

	return b
}

// put writes b within Write, or drops the connection.
func (c *conn) put(b []byte) bool {
	_ = c.nc.SetWriteDeadline(time.Now().Add(c.hub.cfg.Write))
	if _, err := c.nc.Write(b); err != nil {
		c.drop(reasonWrite)
		return false
	}

	return true
}

// handle acts on the envelope in, and reports whether its type is known.
func (c *conn) handle(ctx context.Context, in envelope) bool {
	switch in.Type {
	case "join":
		c.join(ctx, in)
	case "leave":
		c.leave(in.Channel)
	case "send":
		c.send(ctx, in)
	default:
		return false
	}

	return true
}

// reply queues e.
func (c *conn) reply(e envelope) {
	b, _ := json.Marshal(e)
	c.queue(frame(nil, opText, b))
}

// refused queues the error of err for the envelope in.
func (c *conn) refused(in envelope, err error) {
	status, class := classify(err)
	c.reply(envelope{Type: "error", Channel: in.Channel, Ref: in.Ref, Status: status, Title: http.StatusText(status), Class: class})
}

// join joins the channel in names, after Join allows it, and sends what it
// missed since in.Last, then joined.
func (c *conn) join(ctx context.Context, in envelope) {
	h, ch := c.hub, in.Channel
	if !name(ch, maxChannel) {
		c.refused(in, problem.New(problem.Invalid, "websocket: a channel is 1 to 128 of a-z, 0-9, _, ., : and -"))
		return
	}

	// A channel already joined is joined; past MaxJoins, none is.
	h.mu.Lock()
	_, joined := c.joins[ch]
	full := len(c.joins) >= h.cfg.MaxJoins
	h.mu.Unlock()
	switch {
	case joined:
		c.reply(envelope{Type: "joined", Channel: ch})
		return
	case full:
		c.refused(in, problem.New(problem.TooManyRequests, "websocket: too many channels joined"))
		return
	}

	// A join of a channel that asks for a replay waits replayGap after the
	// last one of that channel, so a reconnect can rejoin many at once.
	if in.Last != "" {
		// The connection also has a budget of MaxJoins replays at once,
		// one more each second, so new channel names buy no more.
		now := time.Now()
		budget := ratelimit.Limit{Rate: 1, Per: replayGap, Burst: h.cfg.MaxJoins}
		tat, wait, _ := budget.Step(c.rtat, now.UnixNano())
		if now.Sub(c.replays[ch]) < replayGap || wait > 0 {
			c.refused(in, problem.New(problem.TooManyRequests, "websocket: one replay of a channel a second"))
			return
		}

		c.rtat = tat

		// Forget the joins past the gap, so the map stays small.
		if c.replays == nil {
			c.replays = map[string]time.Time{}
		}

		maps.DeleteFunc(c.replays, func(_ string, at time.Time) bool { return now.Sub(at) >= replayGap })
		c.replays[ch] = now
	}

	// Ask the app.
	err := errNoJoin
	if c.s.Join != nil {
		err = c.s.Join(c.r, ch)
	}

	if err != nil {
		c.failure(ctx, in, err)
		return
	}

	// Join, holding live events while the replay is read.
	j := &join{replaying: in.Last != ""}
	h.mu.Lock()
	c.joins[ch] = j
	if h.channels[ch] == nil {
		h.channels[ch] = map[*conn]struct{}{}
	}

	h.channels[ch][c] = struct{}{}
	if !j.replaying {
		c.reply(envelope{Type: "joined", Channel: ch})
		h.mu.Unlock()

		return
	}

	h.mu.Unlock()
	msgs, err := h.hub.Since(ctx, in.Last, []string{ch})
	var b []byte
	switch {
	case errors.Is(err, sse.ErrGone), err == nil && !fitsReplay(msgs):
		b, _ = json.Marshal(envelope{Type: "reset", Channel: ch})
		b = frame(nil, opText, b)
		msgs = nil
	case err != nil:
		h.mu.Lock()
		h.unjoin(c, ch)
		h.mu.Unlock()
		h.app.Log.Warn(ctx, "websocket: replay failed", "error", err)
		c.refused(in, problem.New(problem.Unavailable, "websocket: replay failed"))

		return
	}

	// Queue the replay in chunks, waiting on a full buffer; once the
	// connection ended, each wait returns at once.
	replayed := make(map[string]bool, len(msgs))
	for _, m := range msgs {
		b = append(b, eventFrame(m)...)
		replayed[m.ID] = true
		if len(b) < chunk {
			continue
		}

		c.wait(b)
		b = nil
	}

	// Send joined, then the events held meanwhile and not replayed, each
	// round waiting on a full buffer, and go live once none is held,
	// skipping the replayed events the store passes until the last one.
	jb, _ := json.Marshal(envelope{Type: "joined", Channel: ch})
	b = append(b, frame(nil, opText, jb)...)
	last := ""
	if len(msgs) > 0 {
		last = msgs[len(msgs)-1].ID
	}

	for {
		h.mu.Lock()
		for _, e := range j.held {
			switch {
			case e.id == last:
				replayed = nil
			case !replayed[e.id]:
				b = append(b, e.b...)
			}
		}

		j.held = nil
		if len(b) == 0 {
			j.replaying, j.replayed, j.last = false, replayed, last
			h.mu.Unlock()

			return
		}

		h.mu.Unlock()
		if !c.wait(b) {
			return
		}

		b = nil
	}
}

// The most one replay sends: past either, the browser gets reset and
// fetches the state again, so one small join frame cannot make the server
// load and send tens of MiB.
const (
	maxReplay      = 100
	maxReplayBytes = 4 << 20
)

// fitsReplay reports whether msgs fit in one replay.
func fitsReplay(msgs []sse.Message) bool {
	if len(msgs) > maxReplay {
		return false
	}

	n := 0
	for _, m := range msgs {
		n += len(m.Data)
	}

	return n <= maxReplayBytes
}

// wait queues b, waiting while the buffer is full, and reports false when
// the connection ends first.
func (c *conn) wait(b []byte) bool {
	select {
	case c.out <- b:
		c.pending.Add(int64(len(b)))
		return true
	case <-c.ctx.Done():
		return false
	}
}

// leave leaves channel ch, when joined.
func (c *conn) leave(ch string) {
	h := c.hub
	h.mu.Lock()
	_, joined := c.joins[ch]
	if joined {
		h.unjoin(c, ch)
	}
	h.mu.Unlock()

	if joined && c.s.Leave != nil {
		c.s.Leave(c.r, ch)
	}
}

// send hands the message in to Receive in its own trace, and answers its
// ref with ack or error.
func (c *conn) send(ctx context.Context, in envelope) {
	// Check the message, and that its channel is joined.
	h := c.hub
	h.mu.Lock()
	_, joined := c.joins[in.Channel]
	h.mu.Unlock()
	switch {
	case !name(in.Event, maxEvent):
		c.refused(in, problem.New(problem.Invalid, "websocket: an event is 1 to 64 of a-z, 0-9, _, ., : and -"))
		return
	case len(in.Ref) > maxRef:
		in.Ref = ""
		c.refused(in, problem.New(problem.Invalid, "websocket: a ref is at most 64 bytes"))
		return
	case !joined:
		c.refused(in, problem.New(problem.Forbidden, "websocket: send on a channel not joined"))
		return
	case c.s.Receive == nil:
		c.refused(in, errNoReceive)
		return
	}

	// Run Receive in the message's own trace.
	mctx, root := probe.Begin(ctx, h.src, probe.Message, "", "")
	if root.Valid() {
		root.Message(in.Channel, in.Event)
	}

	err := c.receive(mctx, root, Message{Channel: in.Channel, Event: in.Event, Data: in.Data})
	if err != nil {
		c.failure(mctx, in, err)
		return
	}

	if in.Ref != "" {
		c.reply(envelope{Type: "ack", Ref: in.Ref})
	}
}

// receive runs Receive on m and ends root with its outcome, a panic too.
func (c *conn) receive(ctx context.Context, root probe.Root, m Message) (err error) {
	defer func() {
		if p := recover(); p != nil {
			root.End("", http.StatusInternalServerError, probe.Panic)
			panic(p)
		}

		status, _ := classify(err)
		root.End("", status, probe.CodeOf(err))
	}()

	return c.s.Receive(ctx, c.r, m)
}

// failure logs err, the app's answer to the envelope in, and sends its
// error: at the error level for a 5xx, as web logs a request.
func (c *conn) failure(ctx context.Context, in envelope, err error) {
	status, _ := classify(err)
	write := c.hub.app.Log.Info
	if status >= 500 {
		write = c.hub.app.Log.Error
	}

	write(ctx, "websocket: message failed", "type", in.Type, "channel", in.Channel, "event", in.Event, "status", status, "error", err.Error())
	c.refused(in, err)
}

// errNoJoin and errNoReceive refuse a join or a message the Socket has no
// func for.
var (
	errNoJoin    = problem.New(problem.Forbidden, "websocket: this socket has no Join")
	errNoReceive = problem.New(problem.Forbidden, "websocket: this socket takes no messages")
)

// classify returns the status and class of err, as web answers it: 200
// for nil, 504 and 499 for a context's end, the problem class's, or 500.
func classify(err error) (int, string) {
	switch {
	case err == nil:
		return http.StatusOK, ""
	case errors.Is(err, context.DeadlineExceeded):
		return http.StatusGatewayTimeout, "timeout"
	case errors.Is(err, context.Canceled):
		return 499, "canceled"
	}

	if cl, ok := errors.AsType[*problem.Class](err); ok {
		return cl.Status(), cl.Error()
	}

	return http.StatusInternalServerError, "internal"
}

// name reports whether s is 1 to max bytes of a-z, 0-9, _, ., : and -, the
// rule of sse's channel names.
func name(s string, max int) bool {
	if s == "" || len(s) > max {
		return false
	}

	for i := range len(s) {
		c := s[i]
		if ('a' > c || c > 'z') && ('0' > c || c > '9') && c != '_' && c != '.' && c != ':' && c != '-' {
			return false
		}
	}

	return true
}

// eventFrame returns the text frame of the sse hub's event m.
func eventFrame(m sse.Message) []byte {
	b, _ := json.Marshal(envelope{Type: "event", Channel: m.Channel, Event: m.Name, ID: m.ID, Data: m.Data})

	return frame(nil, opText, b)
}

// maxSignedIn is the longest a signed-in connection stays open, so a
// sign-out reaches it within that time.
const maxSignedIn = 15 * time.Minute

// maxAge returns how long a connection of user stays open before the jitter:
// MaxAge, at most maxSignedIn for a signed-in user.
func maxAge(cfg settings, user string) time.Duration {
	if user != "" {
		return min(cfg.MaxAge, maxSignedIn)
	}

	return cfg.MaxAge
}

// age returns d plus a random part up to a tenth of it, so connections
// opened together do not all reconnect together.
func age(d time.Duration) time.Duration {
	return d + rand.N(d/10+1)
}
