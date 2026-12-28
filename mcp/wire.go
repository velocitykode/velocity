// Package mcp serves an app's tools, resources and prompts to Model Context
// Protocol clients, over Streamable HTTP on the app's router and over
// stdio, and connects the app to other MCP servers. It speaks revision
// 2026-07-28, and serves 2025-11-25 and 2025-06-18 clients without a
// session while MCPLegacy is on.
package mcp

import (
	"bytes"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
)

// Latest is the newest protocol version the package speaks.
const Latest = "2026-07-28"

// MaxReply is the largest reply a server sends and a client takes, in
// bytes as encoded. A larger result is a server error.
const MaxReply = 4 << 20

// maxID is the longest id or method a message may have, in bytes.
const maxID = 128

// message is one JSON-RPC message.
type message struct {
	// ID is the id as its JSON text, echoed byte for byte; nil for a
	// notification.
	ID jsontext.Value
	// Method and Params are a request or a notification.
	Method string
	Params jsontext.Value
	// Result and Err are a response.
	Result jsontext.Value
	Err    *Error
}

// wire is a message as JSON.
type wire struct {
	JSONRPC string `json:"jsonrpc"`
	// ID is read here, but encode writes it itself.
	ID     jsontext.Value `json:"id,omitzero"`
	Method string         `json:"method,omitzero"`
	Params jsontext.Value `json:"params,omitzero"`
	Result jsontext.Value `json:"result,omitzero"`
	Error  *Error         `json:"error,omitzero"`
}

// decode reads one request or notification. It refuses what is not JSON,
// duplicate names and bad UTF-8 included, with -32700; and a batch, a
// response, a null or fractional id, an id or method over 128 bytes, or
// params that are not an object with -32600 or -32602. The message it
// returns with an error has the id when a reply may echo it, and the
// method when there was one: with no id it was a notification, which gets
// no reply.
func decode(b []byte) (message, *Error) {
	// A batch is an array: refuse it before reading it.
	if t := bytes.TrimLeft(b, " \t\r\n"); len(t) > 0 && t[0] == '[' {
		return message{}, refused("batches are not served")
	}

	// Read the message; bad JSON is a parse error, a bad shape a bad request.
	var w wire
	if err := json.Unmarshal(b, &w); err != nil {
		if _, ok := errors.AsType[*jsontext.SyntacticError](err); ok {
			return message{}, ErrParse
		}

		return message{}, ErrInvalidRequest
	}

	// Keep the id only when it is a string or an integer short enough to echo.
	m := message{Method: w.Method, Params: w.Params}
	if w.ID != nil {
		if !goodID(w.ID) {
			return message{}, refused("bad id")
		}

		m.ID = w.ID
	}

	// Check the rest.
	switch {
	case w.JSONRPC != "2.0":
		return m, refused("jsonrpc must be 2.0")
	case w.Method == "" || w.Result != nil || w.Error != nil:
		return m, refused("not a request")
	case len(w.Method) > maxID:
		return m, refused("method too long")
	case w.Params != nil && w.Params.Kind() != '{':
		return m, invalid("params must be an object")
	}

	return m, nil
}

// goodID reports whether id is a string or an integer of at most maxID
// bytes.
func goodID(id jsontext.Value) bool {
	switch {
	case len(id) > maxID:
		return false
	case id.Kind() == '"':
		return true
	case id.Kind() == '0':
		return !bytes.ContainsAny(id, ".eE")
	default:
		return false
	}
}

// encode returns m as JSON. A reply carries its id as the request wrote
// it, byte for byte, or null when the id could not be read; a
// notification has none. Every part of a message the server makes is
// valid JSON, so it cannot fail.
func encode(m message) []byte {
	// Encode the rest; the id goes in as written.
	b, _ := json.Marshal(wire{JSONRPC: "2.0", Method: m.Method, Params: m.Params, Result: m.Result, Error: m.Err})
	if m.Method != "" {
		return b
	}

	id := []byte(m.ID)
	if m.ID == nil {
		id = []byte("null")
	}

	head := len(`{"jsonrpc":"2.0"`)
	out := make([]byte, 0, len(b)+len(id)+6)
	out = append(out, b[:head]...)
	out = append(out, `,"id":`...)
	out = append(out, id...)

	return append(out, b[head:]...)
}

// errReply returns the error reply to the request with id; nil id is an
// id that could not be read, sent as null.
func errReply(id jsontext.Value, e *Error) message { return message{ID: id, Err: e} }

// idKey returns id in RFC 8785 form, so ids that differ only in how they
// are written match; integers stay exact, past 2^53 too.
func idKey(id jsontext.Value) string {
	c := id.Clone()
	_ = c.Canonicalize(jsontext.CanonicalizeRawInts(false))

	return string(c)
}
