package websocket

import (
	"bufio"
	"encoding/binary"
	"io"
	"slices"
	"unicode/utf8"
)

// The opcodes (RFC 6455, 5.2).
const (
	opCont   = 0x0
	opText   = 0x1
	opBinary = 0x2
	opClose  = 0x8
	opPing   = 0x9
	opPong   = 0xA
)

// The close codes the hub sends or checks (RFC 6455, 7.4.1, and the IANA
// registry).
const (
	codeNormal      = 1000
	codeGoingAway   = 1001
	codeProtocol    = 1002
	codeUnsupported = 1003
	codeNoStatus    = 1005
	codeInvalid     = 1007
	codePolicy      = 1008
	codeTooBig      = 1009
	codeInternal    = 1011
	codeTryLater    = 1013
)

// maxControl is the largest control frame payload (RFC 6455, 5.5).
const maxControl = 125

// keepBuffer is the largest message buffer a connection keeps between
// messages; a bigger one goes back to the garbage collector.
const keepBuffer = 4 << 10

// closeError is a client's breach of the protocol, and the code that
// closes its connection.
type closeError struct {
	code int
	why  string
}

// Error returns the breach.
func (e *closeError) Error() string { return "websocket: " + e.why }

// breach returns the closeError of code and why.
func breach(code int, why string) error { return &closeError{code, why} }

// peerClose is a close frame the client sent, with its code.
type peerClose struct{ code int }

// Error says the client closed.
func (peerClose) Error() string { return "websocket: the client closed" }

// reader reads a client's frames.
type reader struct {
	br *bufio.Reader
	// max is the largest message; buf holds the one being read.
	max int
	buf []byte
	// frame runs before each frame is read, and control on each ping,
	// pong or close read between data frames.
	frame   func() error
	control func(op byte, p []byte) error
}

// next reads the next data message, its fragments joined and unmasked. p
// is valid until the next call.
func (r *reader) next() (op byte, p []byte, err error) {
	// Drop a big buffer the last message grew.
	if cap(r.buf) > keepBuffer {
		r.buf = nil
	}

	p = r.buf[:0]
	for {
		fin, fop, n, key, err := r.header()
		if err != nil {
			return 0, nil, err
		}

		// Read a control frame whole and hand it on (5.5).
		if fop >= opClose {
			if !fin || n > maxControl {
				return 0, nil, breach(codeProtocol, "a control frame is fragmented or over 125 bytes")
			}

			var c [maxControl]byte
			if _, err := io.ReadFull(r.br, c[:n]); err != nil {
				return 0, nil, err
			}

			mask(c[:n], key)
			if err := r.control(fop, c[:n]); err != nil {
				return 0, nil, err
			}

			continue
		}

		// Take a data frame: a start, or a continuation of one (5.4).
		switch {
		case fop == opCont && op == 0:
			return 0, nil, breach(codeProtocol, "a continuation with no message to continue")
		case fop != opCont && op != 0:
			return 0, nil, breach(codeProtocol, "a new message inside a fragmented one")
		case fop != opCont:
			op = fop
		}

		// Refuse a message over max before reading it (10.4).
		if n > int64(r.max-len(p)) {
			return 0, nil, breach(codeTooBig, "a message over the limit")
		}

		start := len(p)
		p = slices.Grow(p, int(n))[:start+int(n)]
		r.buf = p
		if _, err := io.ReadFull(r.br, p[start:]); err != nil {
			return 0, nil, err
		}

		mask(p[start:], key)
		if !fin {
			continue
		}

		// Check a text message is UTF-8 (8.1).
		if op == opText && !utf8.Valid(p) {
			return 0, nil, breach(codeInvalid, "a text message that is not UTF-8")
		}

		return op, p, nil
	}
}

// header reads one frame's header, refusing what a server must (5.2).
func (r *reader) header() (fin bool, op byte, n int64, key [4]byte, err error) {
	if err = r.frame(); err != nil {
		return
	}

	// Read the first two bytes: FIN, RSV, opcode, MASK and length.
	var h [8]byte
	if _, err = io.ReadFull(r.br, h[:2]); err != nil {
		return
	}

	fin, op, n = h[0]&0x80 != 0, h[0]&0x0F, int64(h[1]&0x7F)
	switch {
	case h[0]&0x70 != 0:
		err = breach(codeProtocol, "a reserved bit is set")
	case op > opBinary && op < opClose, op > opPong:
		err = breach(codeProtocol, "an unknown opcode")
	case h[1]&0x80 == 0:
		err = breach(codeProtocol, "a client frame that is not masked")
	}

	if err != nil {
		return
	}

	// Read the 16 or 64-bit length.
	switch n {
	case 126:
		if _, err = io.ReadFull(r.br, h[:2]); err != nil {
			return
		}

		n = int64(binary.BigEndian.Uint16(h[:2]))
		if n < 126 {
			err = breach(codeProtocol, "a length not in its shortest form")
			return
		}
	case 127:
		if _, err = io.ReadFull(r.br, h[:]); err != nil {
			return
		}

		u := binary.BigEndian.Uint64(h[:])
		switch {
		case u>>63 != 0:
			err = breach(codeProtocol, "a length with the top bit set")
			return
		case u <= 0xffff:
			err = breach(codeProtocol, "a length not in its shortest form")
			return
		}

		n = int64(u)
	}

	// Read the masking key.
	_, err = io.ReadFull(r.br, key[:])

	return
}

// mask applies key to p (5.3).
func mask(p []byte, key [4]byte) {
	for i := range p {
		p[i] ^= key[i&3]
	}
}

// frame appends a server frame of op with payload p, unmasked (5.1).
func frame(b []byte, op byte, p []byte) []byte {
	b = append(b, 0x80|op)
	switch n := len(p); {
	case n < 126:
		b = append(b, byte(n))
	case n <= 0xFFFF:
		b = binary.BigEndian.AppendUint16(append(b, 126), uint16(n))
	default:
		b = binary.BigEndian.AppendUint64(append(b, 127), uint64(n))
	}

	return append(b, p...)
}

// closeFrame returns a close frame with code and reason, or with no
// payload for codeNoStatus (5.5.1).
func closeFrame(code int, reason string) []byte {
	if code == codeNoStatus {
		return frame(nil, opClose, nil)
	}

	return frame(nil, opClose, append(binary.BigEndian.AppendUint16(nil, uint16(code)), reason...))
}

// parseClose returns the code of a client's close payload p, codeNoStatus
// for none, or the breach (5.5.1, 7.4).
func parseClose(p []byte) (int, error) {
	switch {
	case len(p) == 0:
		return codeNoStatus, nil
	case len(p) == 1:
		return 0, breach(codeProtocol, "a close payload of 1 byte")
	}

	code := int(binary.BigEndian.Uint16(p))
	if !sendable(code) {
		return 0, breach(codeProtocol, "a close code a client may not send")
	}

	if !utf8.Valid(p[2:]) {
		return 0, breach(codeInvalid, "a close reason that is not UTF-8")
	}

	return code, nil
}

// sendable reports whether a client may send code in a close frame
// (7.4.1, 7.4.2, and the IANA registry up to 1014).
func sendable(code int) bool {
	return code >= 1000 && code <= 1003 || code >= 1007 && code <= 1014 || code >= 3000 && code <= 4999
}
