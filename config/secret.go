package config

import "fmt"

// Secret is a string that prints as [secret]. string(s) gives its value. fmt
// still prints the value of an unexported Secret field.
type Secret string

// masked is what a Secret prints.
const masked = "[secret]"

// Format prints [secret] for every fmt verb.
func (Secret) Format(f fmt.State, _ rune) { f.Write([]byte(masked)) }

// MarshalText returns [secret], for encoding/json and log/slog.
func (Secret) MarshalText() ([]byte, error) { return []byte(masked), nil }
