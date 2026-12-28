package sqlite

import (
	sqldriver "database/sql/driver"
	"encoding/binary"
	"fmt"
	"math"

	"modernc.org/sqlite"

	"go.vel.build/velocity/db"
)

// init gives every connection pgvector's distance functions, by the same
// names, over db.Vector BLOBs: cosine_distance, l2_distance, inner_product
// and vector_dims. Each scans every row it is given; SQLite has no vector
// index.
func init() {
	sqlite.MustRegisterDeterministicScalarFunction("cosine_distance", 2, pair(cosine))
	sqlite.MustRegisterDeterministicScalarFunction("l2_distance", 2, pair(l2))
	sqlite.MustRegisterDeterministicScalarFunction("inner_product", 2, pair(inner))
	sqlite.MustRegisterDeterministicScalarFunction("vector_dims", 1, dims)
}

// blob returns arg as the BLOB of a db.Vector: 1 to db.MaxDims float32s.
func blob(arg sqldriver.Value) ([]byte, error) {
	b, ok := arg.([]byte)
	if !ok {
		return nil, fmt.Errorf("vector argument is %T, want a db.Vector BLOB", arg)
	}

	if len(b) == 0 || len(b)%4 != 0 || len(b) > 4*db.MaxDims {
		return nil, fmt.Errorf("vector BLOB of %d bytes, want 4 to %d in steps of 4", len(b), 4*db.MaxDims)
	}

	return b, nil
}

// at returns element i of a vector BLOB as a float64.
func at(b []byte, i int) float64 {
	return float64(math.Float32frombits(binary.LittleEndian.Uint32(b[4*i:])))
}

// pair returns the SQL function that reads two vector BLOBs and gives f of
// them. A NULL argument gives NULL, as in pgvector.
func pair(f func(a, b []byte) any) func(*sqlite.FunctionContext, []sqldriver.Value) (sqldriver.Value, error) {
	return func(_ *sqlite.FunctionContext, args []sqldriver.Value) (sqldriver.Value, error) {
		// NULL in, NULL out.
		if args[0] == nil || args[1] == nil {
			return nil, nil
		}

		// Read both vectors, which must be the same length.
		a, err := blob(args[0])
		if err != nil {
			return nil, err
		}

		b, err := blob(args[1])
		if err != nil {
			return nil, err
		}

		if len(a) != len(b) {
			return nil, fmt.Errorf("different vector dimensions %d and %d", len(a)/4, len(b)/4)
		}

		return f(a, b), nil
	}
}

// dims returns the length of a vector, or NULL for NULL.
func dims(_ *sqlite.FunctionContext, args []sqldriver.Value) (sqldriver.Value, error) {
	if args[0] == nil {
		return nil, nil
	}

	b, err := blob(args[0])
	if err != nil {
		return nil, err
	}

	return int64(len(b) / 4), nil
}

// cosine returns 1 minus the cosine of the angle between a and b, or NULL
// when either has no length, since no angle exists.
func cosine(a, b []byte) any {
	var dot, na, nb float64
	for i := range len(a) / 4 {
		x, y := at(a, i), at(b, i)
		dot += x * y
		na += x * x
		nb += y * y
	}

	if na == 0 || nb == 0 {
		return nil
	}

	// Keep the cosine in range, as pgvector does.
	return 1 - max(-1, min(1, dot/math.Sqrt(na*nb)))
}

// l2 returns the Euclidean distance between a and b.
func l2(a, b []byte) any {
	var sum float64
	for i := range len(a) / 4 {
		d := at(a, i) - at(b, i)
		sum += d * d
	}

	return math.Sqrt(sum)
}

// inner returns the inner product of a and b.
func inner(a, b []byte) any {
	var sum float64
	for i := range len(a) / 4 {
		sum += at(a, i) * at(b, i)
	}

	return sum
}
