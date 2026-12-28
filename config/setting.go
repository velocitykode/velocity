package config

import (
	"fmt"
	"strconv"
)

// SettingError is a Config value a package refuses, such as
// cache: MaxBytes=-1 must be above zero.
type SettingError struct {
	// Package is the package that refuses the value, such as cache.
	Package string
	// Field is the Config field, such as MaxBytes or Allow[1].
	Field string
	// Value is the value as the message shows it: quoted text, a number or
	// [secret].
	Value string
	// Reason says what is wrong, such as must be above zero.
	Reason string
	// Err is the condition it wraps, or nil.
	Err error
}

// Error returns pkg: Field=value reason, or pkg: driver "x" reason for a
// Driver.
func (e *SettingError) Error() string {
	if e.Field == "Driver" {
		return e.Package + ": driver " + e.Value + " " + e.Reason
	}

	return e.Package + ": " + e.Field + "=" + e.Value + " " + e.Reason
}

// Unwrap returns Err.
func (e *SettingError) Unwrap() error { return e.Err }

// Invalid returns the SettingError for value of field in pkg. Text prints
// quoted, a Secret as [secret] unless empty, anything else as fmt's %v.
func Invalid(pkg, field string, value any, reason string) *SettingError {
	// Write the value as the message shows it.
	var text string
	switch v := value.(type) {
	case Secret:
		text = `""`
		if v != (Secret{}) {
			text = masked
		}
	case string:
		text = strconv.Quote(v)
	default:
		text = fmt.Sprint(v)
	}

	return &SettingError{Package: pkg, Field: field, Value: text, Reason: reason}
}
