package websocket

import (
	"context"
	"crypto/sha1"
	"encoding/base64"
	"encoding/json/v2"
	"fmt"
	"net/http"
	"strings"

	"go.vel.build/velocity/auth"
	"go.vel.build/velocity/web"
)

// keyGUID is the GUID the accept key is made with (RFC 6455, 1.3).
const keyGUID = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"

// Socket is what a websocket route does with a connection's messages.
type Socket struct {
	// Join returns nil when the request's user may join channel: to get
	// its events and to send on it. Its error goes back to the browser,
	// as a handler's does. A nil Join lets no channel be joined.
	Join func(r *http.Request, channel string) error
	// Receive handles one message the browser sent on a joined channel.
	// r is the upgrade request, so auth.User and auth.Allow work on it.
	// Its error goes back to the browser with the error's status. A nil
	// Receive refuses every message.
	Receive func(ctx context.Context, r *http.Request, m Message) error
	// Leave, when set, runs for each joined channel when the browser
	// leaves it or the connection ends.
	Leave func(r *http.Request, channel string)
}

// Message is one message a browser sent.
type Message struct {
	// Channel is the joined channel it was sent on, and Event its name,
	// 1 to 64 bytes of a-z, 0-9, _, ., : and -.
	Channel, Event string
	// Data is its text.
	Data string
}

// JSON decodes m's data into v.
func (m Message) JSON(v any) error {
	if err := json.Unmarshal([]byte(m.Data), v); err != nil {
		return fmt.Errorf("websocket: message %s: %w", m.Event, err)
	}

	return nil
}

// Handler returns the handler of a websocket route. It answers a request
// that is not a WebSocket upgrade with 426, or 400 for a bad key, and one
// another site's page sent with 403. Over WSMaxConns or WSMaxPerUser the
// connection opens and closes at once with 1013, as a browser hides an
// HTTP status from the page.
func (h *Hub) Handler(s Socket) web.Handler {
	return func(w http.ResponseWriter, r *http.Request) error {
		// Check the opening handshake (RFC 6455, 4.2.1), then the origin.
		key, ok := handshake(w, r)
		if !ok {
			return nil
		}

		if err := web.CrossOrigin(r); err != nil {
			return err
		}

		// Switch protocols, which ends the request's trace, and take the
		// connection from the server.
		hd := w.Header()
		hd.Set("Upgrade", "websocket")
		hd.Set("Connection", "Upgrade")
		hd.Set("Sec-WebSocket-Accept", accept(key))
		w.WriteHeader(http.StatusSwitchingProtocols)
		nc, brw, err := http.NewResponseController(w).Hijack()
		if err != nil {
			return fmt.Errorf("websocket: hijack: %w", err)
		}

		// Join the hub, or close at once.
		user, _ := auth.User(r)
		c := newConn(h, s, r, nc, brw.Reader, user)
		if code := h.add(c); code != 0 {
			c.refuse(code)
			return nil
		}

		c.run()

		return nil
	}
}

// accept returns the Sec-WebSocket-Accept that answers key (4.2.2).
func accept(key string) string {
	sum := sha1.Sum([]byte(key + keyGUID))

	return base64.StdEncoding.EncodeToString(sum[:])
}

// handshake returns the key of the upgrade r, or answers it and returns
// false: 426 for a request that is not a WebSocket upgrade of version 13
// over HTTP/1.1 (RFC 6455, 4.2.2 and 4.4), 400 for a bad key.
func handshake(w http.ResponseWriter, r *http.Request) (string, bool) {
	if r.ProtoMajor != 1 || r.ProtoMinor < 1 || !token(r.Header, "Connection", "upgrade") || !token(r.Header, "Upgrade", "websocket") || r.Header.Get("Sec-WebSocket-Version") != "13" {
		w.Header().Set("Upgrade", "websocket")
		w.Header().Set("Sec-WebSocket-Version", "13")
		http.Error(w, "websocket: a WebSocket upgrade, version 13, over HTTP/1.1", http.StatusUpgradeRequired)

		return "", false
	}

	key := r.Header.Get("Sec-WebSocket-Key")
	if b, err := base64.StdEncoding.DecodeString(key); err != nil || len(b) != 16 {
		http.Error(w, "websocket: Sec-WebSocket-Key must be 16 bytes in base64", http.StatusBadRequest)
		return "", false
	}

	return key, true
}

// token reports whether the comma lists of header name hold tok, case
// ignored.
func token(h http.Header, name, tok string) bool {
	for _, v := range h.Values(name) {
		for t := range strings.SplitSeq(v, ",") {
			if strings.EqualFold(strings.TrimSpace(t), tok) {
				return true
			}
		}
	}

	return false
}
