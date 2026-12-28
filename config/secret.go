package config

import (
	"fmt"
	"unique"
)

// Secret holds a text that prints as [secret], such as a key or a password.
// NewSecret makes one and Reveal gives its text. The text is not in the
// Secret, so fmt, encoding/json and log/slog cannot show it, wherever the
// Secret is: in an unexported field, as a map key, or as a type made from
// it. Two are equal with == when their texts are, and the zero Secret is the
// empty text.
//
// It guards against printing, nothing more. What Reveal returns is a plain
// string, and the text stays readable in the memory of the process, for a
// debugger or code that follows its pointers.
type Secret struct {
	// text is where the text is, zero for "".
	text unique.Handle[string]
}

// masked is what a Secret prints.
const masked = "[secret]"

// NewSecret returns a Secret that holds s.
func NewSecret(s string) Secret {
	if s == "" {
		return Secret{}
	}

	return Secret{unique.Make(s)}
}

// Reveal returns the text s holds. Call it where the text is used, such as
// in the call that sends it.
func (s Secret) Reveal() string {
	if s == (Secret{}) {
		return ""
	}

	return s.text.Value()
}

// Format prints [secret] for every fmt verb.
func (Secret) Format(f fmt.State, _ rune) { f.Write([]byte(masked)) }

// MarshalText returns [secret], for encoding/json and log/slog.
func (Secret) MarshalText() ([]byte, error) { return []byte(masked), nil }
