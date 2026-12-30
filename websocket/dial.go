package websocket

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"go.vel.build/velocity/config"
	"go.vel.build/velocity/httpclient"
	"go.vel.build/velocity/internal/httphead"
	"go.vel.build/velocity/internal/upgradehook"
)

// The defaults of a DialConfig: the largest message is httpclient's largest
// body, and the ping is under the 60s idle timeout of common proxies.
const (
	defaultMaxMessage = 1 << 20
	defaultWrite      = 10 * time.Second
	defaultPing       = 30 * time.Second
)

// maxMaxMessage is the upper bound of MaxMessage, as of httpclient's MaxBody.
const maxMaxMessage = 256 << 20

// DialConfig is the settings of one connection Dial opens. A zero value
// means the default.
//
// Printed or logged, it shows how many headers and protocols it has and none
// of them, as either can hold a token. That does not reach one in an
// unexported field of another type, which fmt prints field by field. Best
// keep a token in a config.Secret and build the DialConfig where Dial is
// called.
type DialConfig struct {
	// Header is sent with the opening request, such as an Authorization. It
	// may not hold Host, Connection, Upgrade or a Sec-WebSocket header.
	Header http.Header
	// Protocols are the subprotocols to offer, the best first. The server
	// must pick one of them, or none when there are none.
	Protocols []string
	// MaxMessage is the largest message Read takes, in bytes; 1 MiB by
	// default, at most 256 MiB. A bigger message ends the connection with
	// 1009.
	MaxMessage int
	// Write bounds each Write, the wait for its turn included; 10s by
	// default. Ping is the wait between pings, 30s by default: a connection
	// that brings nothing, answers to pings included, for twice Ping is
	// dead, whatever the app writes meanwhile. A ping has to wait for the
	// messages before it, so while these move on the connection stays open,
	// and for one Ping after that.
	//
	// A server that takes longer than one Ping to read what is on its way to
	// it counts as dead too: for a slow server or a slow network raise Ping,
	// and Write with it.
	Write, Ping time.Duration
}

// text returns cfg without its headers and protocols.
func (cfg DialConfig) text() string {
	return fmt.Sprintf("{Header:[%d hidden] Protocols:[%d hidden] MaxMessage:%d Write:%v Ping:%v}", len(cfg.Header), len(cfg.Protocols), cfg.MaxMessage, cfg.Write, cfg.Ping)
}

// Format prints cfg without its headers and protocols, for every fmt verb
// but two: fmt does not call it for %p and %w, which show them. A type made
// from DialConfig shows them too, as it does not have this method.
func (cfg DialConfig) Format(f fmt.State, _ rune) { io.WriteString(f, cfg.text()) }

// MarshalText returns cfg without its headers and protocols, for
// encoding/json and log/slog.
func (cfg DialConfig) MarshalText() ([]byte, error) { return []byte(cfg.text()), nil }

// filled returns cfg with its defaults, or an error for each value it
// cannot use.
func (cfg DialConfig) filled() (DialConfig, error) {
	var errs []error
	switch {
	case cfg.MaxMessage < 0:
		errs = append(errs, config.Invalid("websocket", "MaxMessage", cfg.MaxMessage, "must not be below zero"))
	case cfg.MaxMessage > maxMaxMessage:
		errs = append(errs, config.Invalid("websocket", "MaxMessage", cfg.MaxMessage, fmt.Sprintf("must be at most %d", maxMaxMessage)))
	}

	if cfg.Write < 0 {
		errs = append(errs, config.Invalid("websocket", "Write", cfg.Write, "must not be below zero"))
	}

	if cfg.Ping < 0 {
		errs = append(errs, config.Invalid("websocket", "Ping", cfg.Ping, "must not be below zero"))
	}

	// Fill in what is left out.
	if cfg.MaxMessage == 0 {
		cfg.MaxMessage = defaultMaxMessage
	}

	if cfg.Write == 0 {
		cfg.Write = defaultWrite
	}

	if cfg.Ping == 0 {
		cfg.Ping = defaultPing
	}

	return cfg, errors.Join(errs...)
}

// Dial opens a WebSocket connection to url through client and returns it
// once the server agreed. The scheme is ws or wss; http and https mean the
// same.
//
// client's dial guard, Allow, RootCAs and time limits hold for the start,
// and its Call and Called events, span and log line report it. The start is
// one request over HTTP/1.1: no redirect is followed and nothing is sent
// again. A server that refuses, such as with 403, gives an
// *httpclient.StatusError with its status and none of its text, found with
// errors.AsType. Once open, no limit of client touches the connection, its
// Timeout neither, and it does not count toward the client's connections
// per host. So nothing limits how many are open to one host: an app that
// dials for its users sets a limit of its own.
//
// ctx covers the connection's whole life, as a request's does. Ending it is
// the way to cut a connection now, such as when a user loses the right to
// it: TCP closes at once, without a close frame, and every Read, Write and
// Close that waits returns, also behind a server that does not read. Read
// returns no message any more. Close the connection, or end ctx, or it stays
// open.
//
// No error holds a header, a protocol, or the path, query or user of url.
func Dial(ctx context.Context, client *httpclient.Client, url string, cfg DialConfig) (*Conn, error) {
	if client == nil {
		return nil, errors.New("websocket: Dial with a nil client")
	}

	// Make the opening request.
	cfg, err := cfg.filled()
	if err != nil {
		return nil, err
	}

	req, key, err := opening(ctx, url, cfg)
	if err != nil {
		return nil, err
	}

	// Send it, and check the answer.
	protocol := ""
	nc, raw, err := upgradehook.Upgrade(client, req, func(resp *http.Response) error {
		var err error
		protocol, err = answered(resp.Header, key, cfg.Protocols)

		return err
	})
	if err != nil {
		return nil, fmt.Errorf("websocket: dial: %w", err)
	}

	return open(ctx, nc, raw, protocol, cfg), nil
}

// opening returns the opening request to target and its key (RFC 6455,
// 4.1).
func opening(ctx context.Context, target string, cfg DialConfig) (*http.Request, string, error) {
	// Read the URL. The parser's error would quote it.
	u, err := url.Parse(target)
	if err != nil {
		return nil, "", errors.New("websocket: a URL that cannot be read")
	}

	switch u.Scheme {
	case "ws":
		u.Scheme = "http"
	case "wss":
		u.Scheme = "https"
	case "http", "https":
	default:
		return nil, "", errors.New("websocket: a URL must start with ws, wss, http or https")
	}

	switch {
	case u.Hostname() == "":
		return nil, "", errors.New("websocket: a URL with no host")
	case strings.Contains(target, "#"):
		return nil, "", errors.New("websocket: a URL may have no fragment")
	}

	if err := checkHeader(cfg.Header); err != nil {
		return nil, "", err
	}

	if err := checkProtocols(cfg.Protocols); err != nil {
		return nil, "", err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, "", errors.New("websocket: a URL that cannot be requested")
	}

	// Add the caller's headers, then the handshake's, spelled as the RFC
	// spells them for a server that minds the case.
	if cfg.Header != nil {
		req.Header = cfg.Header.Clone()
	}

	nonce := make([]byte, 16)
	rand.Read(nonce)
	key := base64.StdEncoding.EncodeToString(nonce)
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", "websocket")
	req.Header["Sec-WebSocket-Version"] = []string{"13"}
	req.Header["Sec-WebSocket-Key"] = []string{key}
	if len(cfg.Protocols) > 0 {
		req.Header["Sec-WebSocket-Protocol"] = []string{strings.Join(cfg.Protocols, ", ")}
	}

	return req, key, nil
}

// owned are the headers Dial or net/http sets, so a caller's would be lost
// or break the request.
var owned = []string{"Host", "Connection", "Upgrade", "Content-Length", "Transfer-Encoding", "Trailer"}

// checkHeader returns an error for a header Dial cannot send.
func checkHeader(h http.Header) error {
	for name, values := range h {
		switch key := http.CanonicalHeaderKey(name); {
		case slices.Contains(owned, key), strings.HasPrefix(key, "Sec-Websocket-"):
			return errors.New("websocket: Header holds one that Dial sets, such as Host, Upgrade or Sec-WebSocket-Protocol")
		case !httphead.Token(name), slices.ContainsFunc(values, badValue):
			return errors.New("websocket: Header holds a name or value that HTTP does not allow")
		}
	}

	return nil
}

// badValue reports whether v holds a control character other than a tab,
// which no header value may (RFC 9110, 5.5).
func badValue(v string) bool {
	return strings.ContainsFunc(v, func(r rune) bool { return r < ' ' && r != '\t' || r == 0x7f })
}

// checkProtocols returns an error for protocols that are not all different
// tokens (RFC 6455, 4.1).
func checkProtocols(ps []string) error {
	for i, p := range ps {
		switch {
		case !httphead.Token(p):
			return errors.New("websocket: Protocols holds one that is not a token")
		case slices.Contains(ps[:i], p):
			return errors.New("websocket: Protocols holds one twice")
		}
	}

	return nil
}

// answered returns the protocol a 101 answer with headers h picked of
// offered, "" for none, or an error for one that does not answer key as RFC
// 6455 says (4.1). The errors quote nothing the server sent.
func answered(h http.Header, key string, offered []string) (string, error) {
	one := func(name string) string {
		if vs := h.Values(name); len(vs) == 1 {
			return vs[0]
		}

		return ""
	}

	switch {
	case !strings.EqualFold(one("Upgrade"), "websocket"):
		return "", errors.New("websocket: the server's answer does not upgrade to websocket")
	case !token(h, "Connection", "upgrade"):
		return "", errors.New("websocket: the server's answer has no Connection: Upgrade")
	case one("Sec-WebSocket-Accept") != accept(key):
		return "", errors.New("websocket: the server's answer has a wrong Sec-WebSocket-Accept")
	case len(h.Values("Sec-WebSocket-Extensions")) > 0:
		return "", errors.New("websocket: the server's answer has an extension nobody asked for")
	}

	// Check the protocol.
	p := one("Sec-WebSocket-Protocol")
	switch n := len(h.Values("Sec-WebSocket-Protocol")); {
	case n == 0 && len(offered) == 0:
		return "", nil
	case n == 0:
		return "", errors.New("websocket: the server picked none of the protocols")
	case !slices.Contains(offered, p):
		return "", errors.New("websocket: the server picked a protocol that was not offered")
	}

	return p, nil
}
