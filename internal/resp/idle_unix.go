//go:build unix

package resp

import (
	"crypto/tls"
	"errors"
	"net"
	"syscall"
	"time"
)

// tlsWait is how long a TLS connection with bytes waiting gets to show
// whether they close it.
const tlsWait = time.Millisecond

// idleClosed reports whether the server closed nc while it sat idle, or
// sent bytes nobody asked for. It peeks at the socket without waiting and
// without taking any bytes, except TLS records, which it reads to judge.
func idleClosed(nc net.Conn) bool {
	// Look at the socket under TLS: its records are not ours to judge.
	t, isTLS := nc.(*tls.Conn)
	if isTLS {
		nc = t.NetConn()
	}

	sc, ok := nc.(syscall.Conn)
	if !ok {
		return false
	}

	raw, err := sc.SyscallConn()
	if err != nil {
		return true
	}

	// Peek one byte: none waiting is a live connection, zero bytes is the
	// server's close.
	stale, waiting := false, false
	err = raw.Read(func(fd uintptr) bool {
		var b [1]byte
		n, _, err := syscall.Recvfrom(int(fd), b[:], syscall.MSG_PEEK|syscall.MSG_DONTWAIT)
		switch {
		case errors.Is(err, syscall.EAGAIN), errors.Is(err, syscall.EWOULDBLOCK):
		case err != nil, n == 0:
			stale = true
		default:
			waiting = true
		}

		return true
	})

	if err != nil || stale {
		return true
	}

	// Bytes waiting under TLS may be a session ticket, which keeps the
	// connection, or the server's close_notify, which ends it.
	if waiting && isTLS {
		return tlsClosed(t)
	}

	return waiting
}

// tlsClosed reads the records waiting on t until none is left. A ticket
// leaves t live; a close, an error or a byte of data spoils it.
func tlsClosed(t *tls.Conn) bool {
	// Judge only after the handshake: a Read before it would start one.
	if !t.ConnectionState().HandshakeComplete {
		return false
	}

	// Read under a short deadline: the records are already here, so the
	// timeout means only tickets came.
	var b [1]byte
	err := t.SetReadDeadline(time.Now().Add(tlsWait))
	if err == nil {
		_, err = t.Read(b[:])
	}

	if ne, ok := errors.AsType[net.Error](err); !ok || !ne.Timeout() {
		return true
	}

	return t.SetReadDeadline(time.Time{}) != nil
}
