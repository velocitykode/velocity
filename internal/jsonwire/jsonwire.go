// Package jsonwire encodes and decodes JSON with encoding/json/v2 under the
// options of encoding/json, for output whose bytes must not change.
package jsonwire

import (
	jsonv1 "encoding/json"
	"encoding/json/v2"
	"io"
)

// Options are the encoding/json defaults, as v2 options.
var Options = jsonv1.DefaultOptionsV1()

// Marshal returns v as encoding/json's Marshal does.
func Marshal(v any) ([]byte, error) { return json.Marshal(v, Options) }

// Unmarshal reads b into v as encoding/json's Unmarshal does.
func Unmarshal(b []byte, v any) error { return json.Unmarshal(b, v, Options) }

// Write writes v and a newline to w in one write, as encoding/json's
// Encoder.Encode does. Nothing is written when v cannot be encoded.
func Write(w io.Writer, v any) error {
	b, err := Marshal(v)
	if err != nil {
		return err
	}

	_, err = w.Write(append(b, '\n'))

	return err
}
