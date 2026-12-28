package db

import (
	"encoding/binary"
	"errors"
	"math"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestVectorScan(t *testing.T) {
	good := map[string]struct {
		src  any
		want Vector
	}{
		"nil":      {nil, nil},
		"text":     {"[1,2.5,-3]", Vector{1, 2.5, -3}},
		"spaces":   {"[ 1 , 2 ]", Vector{1, 2}},
		"exponent": {"[1e-05,3.4028235e+38]", Vector{1e-5, math.MaxFloat32}},
		"blob":     {[]byte{0, 0, 0x80, 0x3f, 0, 0, 0, 0x40}, Vector{1, 2}},
	}
	for name, tt := range good {
		t.Run(name, func(t *testing.T) {
			v := Vector{9}
			if err := v.Scan(tt.src); err != nil || !slices.Equal(v, tt.want) || (tt.want == nil) != (v == nil) {
				t.Fatalf("Scan(%v) = %v, %v", tt.src, v, err)
			}
		})
	}

	bad := map[string]any{
		"no brackets":  "1,2",
		"no close":     "[1,2",
		"no open":      "1,2]",
		"empty":        "[]",
		"bad number":   "[1,x]",
		"empty blob":   []byte{},
		"odd blob":     []byte{1, 2, 3},
		"big blob":     make([]byte, 4*MaxDims+4),
		"another type": 42,
		"nan text":     "[1,NaN]",
		"inf text":     "[Inf]",
		"long text":    "[" + strings.Repeat("1,", MaxDims) + "1]",
		"nan blob":     []byte{0, 0, 0xc0, 0x7f},
		"inf blob":     []byte{0, 0, 0x80, 0x7f},
	}
	for name, src := range bad {
		t.Run(name, func(t *testing.T) {
			var v Vector
			if err := v.Scan(src); !errors.Is(err, ErrVector) {
				t.Fatalf("Scan(%v) = %v", src, err)
			}
		})
	}
	// Text with too many elements is refused by its count, before any is
	// read.
	var v Vector
	if err := v.Scan("[" + strings.Repeat(",", 1<<20) + "]"); !errors.Is(err, ErrVector) || !strings.Contains(err.Error(), "1048577 dimensions, the most is 16000") {
		t.Fatalf("Scan(commas) = %v", err)
	}
}

func TestVectorBind(t *testing.T) {
	// SQLite gets little-endian float32s.
	v := Vector{1, float32(math.Copysign(0, -1)), math.SmallestNonzeroFloat32, math.MaxFloat32, -0.1}
	b, err := v.bind(SQLite)
	if err != nil {
		t.Fatal(err)
	}

	blob := b.([]byte)
	if len(blob) != 20 || binary.LittleEndian.Uint32(blob) != math.Float32bits(1) {
		t.Fatalf("blob = %x", blob)
	}

	// Postgres gets the text form, which reads back to the same bits.
	s, err := v.bind(Postgres)
	if err != nil {
		t.Fatal(err)
	}

	var back Vector
	if err := back.Scan(s); err != nil {
		t.Fatal(err)
	}

	for i := range v {
		if math.Float32bits(back[i]) != math.Float32bits(v[i]) {
			t.Fatalf("text %q element %d = %v, want %v", s, i, back[i], v[i])
		}
	}

	var fromBlob Vector
	if err := fromBlob.Scan(blob); err != nil || !slices.Equal(fromBlob, v) {
		t.Fatalf("blob back = %v, %v", fromBlob, err)
	}

	// nil is NULL; bad vectors fail on both engines.
	if got, err := Vector(nil).bind(Postgres); got != nil || err != nil {
		t.Fatalf("nil = %v, %v", got, err)
	}

	for _, bad := range []Vector{{}, make(Vector, MaxDims+1), {float32(math.NaN())}, {float32(math.Inf(-1))}} {
		for _, e := range []Engine{Postgres, SQLite} {
			if _, err := bad.bind(e); !errors.Is(err, ErrVector) {
				t.Fatalf("bind of %d on %v = %v", len(bad), e, err)
			}
		}
	}

	if _, err := make(Vector, MaxDims).bind(SQLite); err != nil {
		t.Fatalf("MaxDims = %v", err)
	}
}

func TestBindArgs(t *testing.T) {
	at := time.Date(2026, 1, 2, 3, 4, 5, 6789, time.FixedZone("x", 3600))
	v := Vector{1}
	var nilV *Vector
	var nilT *time.Time
	got, err := bindArgs(SQLite, []any{at, &at, nilT, v, &v, nilV, "s"})
	if err != nil {
		t.Fatal(err)
	}

	want := at.UTC().Truncate(time.Microsecond)
	if got[0] != want || got[1] != want || got[2] != nil || len(got[3].([]byte)) != 4 || len(got[4].([]byte)) != 4 || got[5] != nil || got[6] != "s" {
		t.Fatalf("bindArgs = %#v", got)
	}

	// At most 65535 arguments, as Postgres takes.
	if _, err := bindArgs(SQLite, make([]any, 65535)); err != nil {
		t.Errorf("65535 arguments = %v, want nil", err)
	}

	if _, err := bindArgs(SQLite, make([]any, 65536)); err == nil || err.Error() != "db: 65536 arguments, the most is 65535" {
		t.Errorf("65536 arguments = %v", err)
	}

	// A bad vector names its argument.
	_, err = bindArgs(Postgres, []any{1, Vector{}})
	if !errors.Is(err, ErrVector) || !strings.Contains(err.Error(), "$2") {
		t.Fatalf("bad = %v", err)
	}
}
