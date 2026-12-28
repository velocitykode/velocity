//go:build !unix

package resp

import "net"

// idleClosed reports false: without a way to peek at the socket, a closed
// idle connection shows as an error on its next call.
func idleClosed(net.Conn) bool { return false }
