// Package resp speaks the Redis protocol (RESP2) to a Redis OSS or Valkey
// server: it writes commands and reads replies, with limits on what it reads.
package resp

import (
	"bufio"
	"errors"
	"io"
	"math"
	"strconv"
)

// Reply is one reply from the server.
type Reply struct {
	// Kind is the reply's type byte: + - : $ or *.
	Kind byte
	// Str is a simple string, an error or a bulk string.
	Str []byte
	// Int is an integer reply.
	Int int64
	// Array is the elements of an array reply.
	Array []Reply
	// Null is set for a null bulk string or a null array.
	Null bool
}

// Error is an error reply. It keeps the reply's first word only, such as ERR
// or WRONGTYPE: the rest can quote a key.
type Error string

// Error returns the error word after "resp: server error".
func (e Error) Error() string { return "resp: server error " + string(e) }

// ErrProtocol is the error for a reply that breaks the protocol or a limit.
var ErrProtocol = errors.New("resp: bad reply")

// Limits on what Read accepts.
const (
	// maxArray is the most elements an array reply may have, unless the
	// Reader sets its own.
	maxArray = 16
	// maxDepth is how deep arrays may nest.
	maxDepth = 2
	// maxWord is the longest error word kept.
	maxWord = 32
)

// Err returns the reply as an Error if it is an error reply, else nil.
func (r Reply) Err() error {
	if r.Kind != '-' {
		return nil
	}

	return Error(word(r.Str))
}

// word returns the first word of an error reply, or ERR if it is not a short
// run of capital letters.
func word(b []byte) string {
	n := 0
	for n < len(b) && b[n] >= 'A' && b[n] <= 'Z' {
		n++
	}

	if n == 0 || n > maxWord || (n < len(b) && b[n] != ' ') {
		return "ERR"
	}

	return string(b[:n])
}

// AppendArray appends the header of a command of n arguments.
func AppendArray(dst []byte, n int) []byte {
	dst = append(dst, '*')
	dst = strconv.AppendInt(dst, int64(n), 10)

	return append(dst, '\r', '\n')
}

// AppendBulk appends one argument as a bulk string. Any bytes are safe: the
// length comes first.
func AppendBulk[T string | []byte](dst []byte, b T) []byte {
	dst = append(dst, '$')
	dst = strconv.AppendInt(dst, int64(len(b)), 10)
	dst = append(dst, '\r', '\n')
	dst = append(dst, b...)

	return append(dst, '\r', '\n')
}

// AppendCommand appends a command made of args.
func AppendCommand(dst []byte, args ...string) []byte {
	dst = AppendArray(dst, len(args))
	for _, a := range args {
		dst = AppendBulk(dst, a)
	}

	return dst
}

// Reader reads replies.
type Reader struct {
	// r is the buffered connection; its size bounds a line.
	r *bufio.Reader
	// maxBulk is the longest bulk string accepted.
	maxBulk int
	// maxArray is the most elements an array accepted may have.
	maxArray int
	// maxDepth is how deep arrays accepted may nest.
	maxDepth int
}

// NewReader returns a Reader of r that refuses a bulk string over maxBulk.
func NewReader(r *bufio.Reader, maxBulk int) *Reader {
	return &Reader{r: r, maxBulk: maxBulk, maxArray: maxArray, maxDepth: maxDepth}
}

// WithMaxArray makes r accept arrays of up to n elements in place of 16,
// and returns r.
func (r *Reader) WithMaxArray(n int) *Reader {
	r.maxArray = n

	return r
}

// withMaxDepth makes r accept arrays nested n deep in place of 2, such as
// the 5 of an XREAD reply, and returns r.
func (r *Reader) withMaxDepth(n int) *Reader {
	r.maxDepth = n

	return r
}

// Read reads one reply. It returns io.EOF only when the stream ends before
// the reply starts.
func (r *Reader) Read() (Reply, error) { return r.read(0) }

// read reads one reply at nesting depth.
func (r *Reader) read(depth int) (Reply, error) {
	line, err := r.line()
	if err != nil {
		return Reply{}, err
	}

	// Read the rest by the type byte.
	kind, rest := line[0], line[1:]
	switch kind {
	case '+', '-':
		return Reply{Kind: kind, Str: append([]byte(nil), rest...)}, nil
	case ':':
		n, ok := parseInt(rest)
		if !ok {
			return Reply{}, ErrProtocol
		}

		return Reply{Kind: kind, Int: n}, nil
	case '$':
		return r.bulk(rest)
	case '*':
		return r.array(rest, depth)
	}

	return Reply{}, ErrProtocol
}

// bulk reads a bulk string whose length is n.
func (r *Reader) bulk(n []byte) (Reply, error) {
	size, ok := parseInt(n)
	switch {
	case !ok || size < -1 || size > int64(r.maxBulk):
		return Reply{}, ErrProtocol
	case size == -1:
		return Reply{Kind: '$', Null: true}, nil
	}

	// Read the bytes and the CRLF after them.
	buf := make([]byte, size+2)
	if _, err := io.ReadFull(r.r, buf); err != nil {
		return Reply{}, unexpected(err)
	}

	if buf[size] != '\r' || buf[size+1] != '\n' {
		return Reply{}, ErrProtocol
	}

	return Reply{Kind: '$', Str: buf[:size:size]}, nil
}

// array reads an array of n replies at depth.
func (r *Reader) array(n []byte, depth int) (Reply, error) {
	size, ok := parseInt(n)
	switch {
	case !ok || size < -1 || size > int64(r.maxArray) || depth >= r.maxDepth:
		return Reply{}, ErrProtocol
	case size == -1:
		return Reply{Kind: '*', Null: true}, nil
	}

	// Read each element.
	elems := make([]Reply, size)
	for i := range elems {
		e, err := r.read(depth + 1)
		if err != nil {
			return Reply{}, unexpected(err)
		}

		elems[i] = e
	}

	return Reply{Kind: '*', Array: elems}, nil
}

// line reads one line and returns it without its CRLF. A line longer than
// the buffer, or one without a type byte or a CR before its LF, is refused.
func (r *Reader) line() ([]byte, error) {
	b, err := r.r.ReadSlice('\n')
	switch {
	case err == io.EOF && len(b) == 0:
		return nil, io.EOF
	case err != nil:
		return nil, unexpected(err)
	case len(b) < 3 || b[len(b)-2] != '\r':
		return nil, ErrProtocol
	}

	return b[:len(b)-2], nil
}

// unexpected turns an end of stream inside a reply into io.ErrUnexpectedEOF,
// and a line over the buffer into ErrProtocol.
func unexpected(err error) error {
	switch {
	case err == io.EOF:
		return io.ErrUnexpectedEOF
	case errors.Is(err, bufio.ErrBufferFull):
		return ErrProtocol
	}

	return err
}

// parseInt parses a decimal int64 with an optional minus sign and nothing
// else, and reports whether it could.
func parseInt(b []byte) (int64, bool) {
	neg := len(b) > 0 && b[0] == '-'
	if neg {
		b = b[1:]
	}

	if len(b) == 0 {
		return 0, false
	}

	// Add each digit toward the sign, refusing a step past the int64 range.
	var n int64
	for _, c := range b {
		if c < '0' || c > '9' {
			return 0, false
		}

		d := int64(c - '0')
		switch {
		case neg && n < (math.MinInt64+d)/10, !neg && n > (math.MaxInt64-d)/10:
			return 0, false
		case neg:
			n = n*10 - d
		default:
			n = n*10 + d
		}
	}

	return n, true
}
