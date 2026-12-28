package db

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
)

// MaxDims is the most dimensions a Vector may have, pgvector's limit for
// its vector type, so a value both engines accept is the same.
const MaxDims = 16000

// ErrVector means a Vector cannot be stored: it is empty, longer than
// MaxDims, or holds a NaN or an infinity.
var ErrVector = errors.New("db: bad vector")

// Vector is an embedding, stored in a pgvector vector or halfvec column on
// Postgres and in a BLOB of little-endian float32s on SQLite. A nil Vector
// is NULL.
type Vector []float32

// Scan reads a Vector from pgvector's text form, such as [1,2,3], or from
// SQLite's BLOB, and NULL as nil. It fails with ErrVector for a value a
// Vector cannot hold.
func (v *Vector) Scan(src any) error {
	switch s := src.(type) {
	case nil:
		*v = nil

		return nil
	case string:
		return v.parse(s)
	case []byte:
		return v.decode(s)
	}

	return fmt.Errorf("%w: cannot read %T", ErrVector, src)
}

// parse reads pgvector's text form, [1,2,3].
func (v *Vector) parse(s string) error {
	// Strip the brackets.
	body, ok := strings.CutPrefix(s, "[")
	if ok {
		body, ok = strings.CutSuffix(body, "]")
	}

	if !ok || body == "" {
		return fmt.Errorf("%w: %.20q is not [x,y,...]", ErrVector, s)
	}

	// Count the elements before making room for them.
	n := strings.Count(body, ",") + 1
	if n > MaxDims {
		return fmt.Errorf("%w: %d dimensions, the most is %d", ErrVector, n, MaxDims)
	}

	// Read each element as a float32.
	out := make(Vector, 0, n)
	for part := range strings.SplitSeq(body, ",") {
		f, err := strconv.ParseFloat(strings.TrimSpace(part), 32)
		if err != nil {
			return fmt.Errorf("%w: %w", ErrVector, err)
		}

		out = append(out, float32(f))
	}

	// Keep it only when it could be stored.
	if err := out.check(); err != nil {
		return err
	}

	*v = out

	return nil
}

// decode reads a BLOB of little-endian float32s.
func (v *Vector) decode(b []byte) error {
	if len(b) == 0 || len(b)%4 != 0 || len(b) > 4*MaxDims {
		return fmt.Errorf("%w: a BLOB of %d bytes is not 1 to %d float32s", ErrVector, len(b), MaxDims)
	}

	out := make(Vector, len(b)/4)
	for i := range out {
		out[i] = math.Float32frombits(binary.LittleEndian.Uint32(b[i*4:]))
	}

	// Keep it only when it could be stored.
	if err := out.check(); err != nil {
		return err
	}

	*v = out

	return nil
}

// check returns ErrVector unless v has 1 to MaxDims finite elements.
func (v Vector) check() error {
	if len(v) == 0 || len(v) > MaxDims {
		return fmt.Errorf("%w: %d dimensions, want 1 to %d", ErrVector, len(v), MaxDims)
	}

	for i, f := range v {
		if math.IsNaN(float64(f)) || math.IsInf(float64(f), 0) {
			return fmt.Errorf("%w: element %d is %v", ErrVector, i, f)
		}
	}

	return nil
}

// bind returns v as engine e stores it: text on Postgres, a BLOB on SQLite.
func (v Vector) bind(e Engine) (any, error) {
	// NULL stays NULL.
	if v == nil {
		return nil, nil
	}

	if err := v.check(); err != nil {
		return nil, err
	}

	// SQLite keeps the raw float32s.
	if e == SQLite {
		b := make([]byte, 4*len(v))
		for i, f := range v {
			binary.LittleEndian.PutUint32(b[i*4:], math.Float32bits(f))
		}

		return b, nil
	}

	// Postgres reads the text form into vector or halfvec.
	var sb strings.Builder
	sb.Grow(len(v) * 10)
	sb.WriteByte('[')
	for i, f := range v {
		if i > 0 {
			sb.WriteByte(',')
		}

		sb.WriteString(strconv.FormatFloat(float64(f), 'g', -1, 32))
	}

	sb.WriteByte(']')

	return sb.String(), nil
}
