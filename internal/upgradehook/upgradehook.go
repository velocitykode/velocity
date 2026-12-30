// Package upgradehook lets package websocket open a connection through an
// *httpclient.Client, with its guard, limits and events, and no exported
// httpclient name for it.
package upgradehook

import (
	"net"
	"net/http"
)

// Upgrade sends req, a GET that asks to switch protocols, once through
// client, an *httpclient.Client, and returns the connection of a 101 answer
// check takes; check must refuse one that names no upgrade. Closing raw, the
// connection under TLS, ends conn at once, with no TLS goodbye. No limit of
// client applies to them any more. httpclient sets it in init.
var Upgrade func(client any, req *http.Request, check func(*http.Response) error) (conn, raw net.Conn, err error)
