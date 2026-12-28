package ai

import (
	"cmp"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"reflect"
	"strings"

	"go.vel.build/velocity/internal/aihook"
	"go.vel.build/velocity/internal/jsonschema"
	"go.vel.build/velocity/problem"
	"go.vel.build/velocity/validate"
)

// Schema is the shape and limits of a JSON value the model reads or writes.
// Run returns a schema's build error before any model call.
type Schema struct {
	s   *jsonschema.Schema
	err error
	// lease has the schema in place of s, when package mcp lends it.
	lease aihook.Lease
}

// SchemaOf returns the schema of T, a struct, from its json, doc and schema
// tags. Err reports a type the model cannot be told about, such as a map.
func SchemaOf[T any]() Schema {
	s, err := jsonschema.From(reflect.TypeFor[T]())

	return Schema{s: s, err: err}
}

// RawSchema reads a schema given as JSON, such as a tool's from an MCP
// server. Err reports a keyword the framework cannot check or a size limit.
func RawSchema(b []byte) Schema {
	s, err := jsonschema.Parse(b)

	return Schema{s: s, err: err}
}

// hold holds the leased schemas of tools for a turn, until release.
func hold(ctx context.Context, tools []Tool) (release func(), err error) {
	var leases []aihook.Lease
	for _, t := range tools {
		if t.Input.lease != nil {
			leases = append(leases, t.Input.lease)
		}
	}

	if len(leases) == 0 {
		return func() {}, nil
	}

	return leases[0].Hold(ctx, leases)
}

// errLetGo is the error of a remote tool's schema the client let go.
var errLetGo = errors.New("ai: the tool's schema is held only while a turn uses it")

// read returns the schema and its built patterns, or why there is none.
func (s Schema) read() (*jsonschema.Schema, jsonschema.Patterns, error) {
	if s.lease == nil {
		return s.s, nil, s.err
	}

	sc, built := s.lease.Schema()
	if sc == nil {
		return nil, nil, errLetGo
	}

	return sc, built, nil
}

// Err returns why the schema could not be built, or nil. A tool from
// mcp's AgentTools may have one while no turn uses it.
func (s Schema) Err() error {
	_, _, err := s.read()

	return err
}

// empty is the zero Schema as JSON: an object with no fields.
const empty = `{"type":"object","properties":{},"additionalProperties":false}`

// MarshalJSON returns the schema with every keyword the framework checks.
func (s Schema) MarshalJSON() ([]byte, error) {
	if err := s.Err(); err != nil {
		return nil, err
	}

	return s.JSON(Dialect(jsonschema.Full)), nil
}

// Dialect says which schema keywords a provider enforces. A driver holds
// its own; the keywords it leaves out go into the description, so the
// model is still told every limit.
type Dialect struct {
	// Bounds is minimum and maximum.
	Bounds bool
	// Lengths is minLength and maxLength.
	Lengths bool
	// Items is minItems and maxItems of any value.
	Items bool
	// Pattern is pattern.
	Pattern bool
	// Formats are the format values the provider takes.
	Formats []string
}

// JSON returns the schema as the provider of d takes it, or nil when Err
// is set.
func (s Schema) JSON(d Dialect) []byte {
	sc, _, err := s.read()
	switch {
	case err != nil:
		return nil
	case sc == nil:
		return []byte(empty)
	}

	return sc.Lower(jsonschema.Dialect(d))
}

// Check reports whether b, a value the model wrote, fits s. The error is a
// *problem.Fields naming each value that does not.
func (s Schema) Check(b []byte) error {
	_, err := s.check(b)

	return err
}

// check checks b against s and returns it as checked: compacted,
// each enum value as the schema writes it. The zero Schema takes an empty
// object.
func (s Schema) check(b []byte) (jsontext.Value, error) {
	sc, built, err := s.read()
	if err != nil {
		return nil, err
	}

	var errs validate.Errors
	if sc == nil {
		if len(b) > 0 && strings.TrimSpace(string(b)) != "{}" {
			errs.Add("", "Takes no arguments.")
		}

		return jsontext.Value("{}"), errs.Err()
	}

	out := sc.CheckWith(b, &errs, built)

	return out, errs.Err()
}

// ErrOutput is what errors.Is matches for every *OutputError.
var ErrOutput = errors.New("ai: reply does not fit the schema after a retry")

// OutputError is a reply that still breaks the schema after the one retry.
// Its text never quotes the reply, and web answers it with 500.
type OutputError struct {
	// Fields are what was wrong with the last reply.
	Fields *problem.Fields
}

// Error returns the fields and rules the reply broke.
func (e *OutputError) Error() string {
	return ErrOutput.Error() + ": " + strings.TrimPrefix(e.Fields.Error(), "invalid input: ")
}

// Is reports whether target is ErrOutput.
func (e *OutputError) Is(target error) bool { return target == ErrOutput }

// decode checks raw against s, decodes it into a T and runs T's Validate.
// A broken rule is fields; any other failure is err.
func decode[T any](s Schema, raw []byte) (out T, fields *problem.Fields, err error) {
	// Check the shape and limits the model was told.
	var errs validate.Errors
	raw = s.s.Check(raw, &errs)
	if f, ok := errors.AsType[*problem.Fields](errs.Err()); ok {
		return out, f, nil
	}

	// Decode the checked value; it fits T, so this fails only on a bug.
	if err := json.Unmarshal(raw, &out); err != nil {
		return out, nil, err
	}

	// Run the app's own rules, the ones web input runs too.
	if v, ok := any(&out).(interface{ Validate() error }); ok {
		verr := v.Validate()
		if f, ok := errors.AsType[*problem.Fields](verr); ok {
			return out, f, nil
		}

		if verr != nil {
			return out, nil, verr
		}
	}

	return out, nil, nil
}

// repairText is the message that asks the model to fix its reply.
func repairText(f *problem.Fields) string {
	var b strings.Builder
	b.WriteString("Your reply does not fit the required JSON schema:\n")
	for _, fd := range f.List {
		b.WriteString("- ")
		b.WriteString(cmp.Or(fd.Key(), "(the reply)"))
		b.WriteString(": ")
		b.WriteString(fd.Detail)
		b.WriteByte('\n')
	}

	b.WriteString("Reply again with the whole corrected JSON value and nothing else.")

	return b.String()
}
