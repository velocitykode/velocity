package mcp

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"

	"go.vel.build/velocity/ai"
	"go.vel.build/velocity/internal/aihook"
)

// ErrDeclined is what Elicit returns when the user declines or dismisses.
var ErrDeclined = errors.New("mcp: the user declined")

// errNoRequest is the error of asking the user outside a request, such as
// in a call Decide runs.
var errNoRequest = errors.New("mcp: asking the user needs a request a client sent")

// formDialect is what an elicitation form schema may say: bounds, lengths
// and the specification's string formats.
var formDialect = ai.Dialect{Bounds: true, Lengths: true, Pattern: true, Formats: []string{"email", "uri", "date", "date-time"}}

// formKeys are the keywords a form field keeps, in the order written.
var formKeys = []string{"type", "description", "enum", "minimum", "maximum", "minLength", "maxLength", "format"}

// Elicit returns the user's answer, of type T, a flat struct, to the
// question key. On the first try it returns an error that the server turns
// into a question to the client; the call runs again from the top with the
// answer. It returns ErrDeclined when the user says no.
func Elicit[T any](ctx context.Context, key, message string) (T, error) {
	var v T

	// T must make a form schema, which also checks the answer.
	form, err := formSchema(reflect.TypeFor[T](), ai.SchemaOf[T]())
	if err != nil {
		return v, fmt.Errorf("mcp: Elicit of %s: %w", reflect.TypeFor[T](), err)
	}

	s := ai.RawSchema(form)

	// Ask, unless this or an earlier round has the answer.
	a, ok, err := answerOf(ctx, key)
	switch {
	case err != nil:
		return v, err
	case !ok:
		params, _ := json.Marshal(struct {
			Mode   string         `json:"mode"`
			Text   string         `json:"message"`
			Schema jsontext.Value `json:"requestedSchema"`
		}{"form", message, form})

		return v, ask(ctx, key, params)
	case a.Action != "accept":
		return v, ErrDeclined
	}

	// The answer is untrusted: check it against the form, then read it.
	content := a.Content
	if content == nil {
		content = jsontext.Value("{}")
	}

	// Decode the answer as checked, enum values as the form writes them,
	// as a tool's input is.
	checked, err := aihook.Check(&ai.Tool{Input: s}, content)
	if err != nil {
		return v, err
	}

	if err := json.Unmarshal(checked, &v); err != nil {
		return v, invalid("the answer does not fit the form: " + cutText(err.Error(), maxErrorText))
	}

	return v, nil
}

// ElicitURL asks the user to open url, a page of the app's, and returns nil
// once they agreed to. It does not say they finished there: the call checks
// its own records for that.
func ElicitURL(ctx context.Context, key, message, url string) error {
	a, ok, err := answerOf(ctx, key)
	switch {
	case err != nil:
		return err
	case !ok:
		params, _ := json.Marshal(struct {
			Mode string `json:"mode"`
			Text string `json:"message"`
			URL  string `json:"url"`
			ID   string `json:"elicitationId"`
		}{"url", message, url, rand.Text()})

		return ask(ctx, key, params)
	case a.Action != "accept":
		return ErrDeclined
	}

	return nil
}

// answer is the client's answer to an elicitation.
type answer struct {
	Action  string         `json:"action"`
	Content jsontext.Value `json:"content"`
}

// answerOf returns the answer to key in the request of ctx: from this
// round's responses, else carried in the sealed state from an earlier one.
func answerOf(ctx context.Context, key string) (answer, bool, error) {
	if exchangeOf(ctx) == nil {
		return answer{}, false, errNoRequest
	}

	// This round, then the earlier ones.
	responses, data := roundOf(ctx)
	raw, ok := responses[key]
	if !ok {
		raw, ok = carried(data)[key]
	}

	if !ok {
		return answer{}, false, nil
	}

	var a answer
	if json.Unmarshal(raw, &a) != nil {
		return answer{}, false, invalid("the input response to " + spanText(key) + " is not an elicitation result")
	}

	return a, true, nil
}

// carried returns the answers an earlier round sealed into data.
func carried(data []byte) map[string]jsontext.Value {
	m := map[string]jsontext.Value{}
	if data != nil {
		_ = json.Unmarshal(data, &m)
	}

	return m
}

// ask returns the error that asks the client key with params, carrying
// every answer so far into the sealed state, so the next round has them
// all.
func ask(ctx context.Context, key string, params jsontext.Value) error {
	responses, data := roundOf(ctx)
	all := carried(data)
	maps.Copy(all, responses)
	var keep []byte
	if len(all) > 0 {
		keep, _ = json.Marshal(all, json.Deterministic(true))
	}

	return askInput(map[string]inputRequest{key: {Method: "elicitation/create", Params: params}}, keep)
}

// formSchema returns s, the schema of t, as an elicitation form's
// requestedSchema: a flat object of strings, numbers, integers, booleans
// and enums, each field keeping only the keywords the specification
// allows. It carries every constraint of T, since the answer is checked
// against it: a field with a pattern is refused. A pointer to one of
// those kinds is optional, and so is a field with omitzero or omitempty
// when its zero value fits its constraints, since an absent field is its
// zero value; the rest are required.
func formSchema(t reflect.Type, s ai.Schema) (jsontext.Value, error) {
	if err := s.Err(); err != nil {
		return nil, err
	}

	// The optional fields, by JSON name: pointers, and fields that omit
	// their zero value.
	pointer, omits := map[string]bool{}, map[string]bool{}
	for f := range t.Fields() {
		name, opts, _ := strings.Cut(f.Tag.Get("json"), ",")
		opts = "," + opts + ","
		name = cmp.Or(name, f.Name)
		pointer[name] = f.Type.Kind() == reflect.Pointer
		omits[name] = strings.Contains(opts, ",omitzero,") || strings.Contains(opts, ",omitempty,")
	}

	// Read the object's fields in order.
	var obj struct {
		Props jsontext.Value `json:"properties"`
	}
	_ = json.Unmarshal(s.JSON(formDialect), &obj)
	dec := jsontext.NewDecoder(bytes.NewReader(obj.Props))
	_, _ = dec.ReadToken()

	// Keep each field's allowed keywords; any other kind is not flat. A
	// pointer's schema is anyOf the value and null: keep the value.
	var out bytes.Buffer
	required := []string{}
	out.WriteString(`{"type":"object","properties":{`)
	for n := 0; dec.PeekKind() == '"'; n++ {
		tok, _ := dec.ReadToken()
		name := tok.String()
		raw, _ := dec.ReadValue()
		var field map[string]jsontext.Value
		_ = json.Unmarshal(raw, &field)
		if alt := field["anyOf"]; alt != nil {
			var both []map[string]jsontext.Value
			_ = json.Unmarshal(alt, &both)
			desc := field["description"]
			field = both[0]
			if desc != nil {
				field["description"] = desc
			}
		}

		var kind string
		_ = json.Unmarshal(field["type"], &kind)
		switch {
		case !slices.Contains([]string{"string", "number", "integer", "boolean"}, kind):
			return nil, fmt.Errorf("field %s is not a string, number, integer, boolean or enum", name)
		case field["pattern"] != nil:
			// A form cannot carry a pattern, and the answer is checked
			// against the form: refuse it, so no constraint of T is lost.
			return nil, fmt.Errorf("field %s has a pattern, which a form cannot carry", name)
		}

		// The field's allowed keywords, in order.
		var one bytes.Buffer
		one.WriteByte('{')
		for _, k := range formKeys {
			if v, ok := field[k]; ok {
				if one.Len() > 1 {
					one.WriteByte(',')
				}

				one.WriteString(`"` + k + `":`)
				one.Write(v)
			}
		}

		one.WriteByte('}')

		// A field is required unless it may be absent and still fit.
		if !pointer[name] && !(omits[name] && zeroFits(name, kind, one.Bytes())) {
			required = append(required, name)
		}

		if n > 0 {
			out.WriteByte(',')
		}

		q, _ := jsontext.AppendQuote(nil, name)
		out.Write(q)
		out.WriteByte(':')
		out.Write(one.Bytes())
	}

	req, _ := json.Marshal(required)
	out.WriteString(`},"required":`)
	out.Write(req)
	out.WriteByte('}')

	return out.Bytes(), nil
}

// zeroFits reports whether the zero value of a field of kind fits field,
// its form schema: "" for a string, 0 for a number, false for a boolean.
func zeroFits(name, kind string, field []byte) bool {
	zero := map[string]string{"string": `""`, "boolean": "false"}[kind]
	q, _ := jsontext.AppendQuote(nil, name)
	in := `{` + string(q) + `:` + cmp.Or(zero, "0") + `}`
	schema := `{"type":"object","properties":{` + string(q) + `:` + string(field) + `},"required":[` + string(q) + `]}`
	_, err := aihook.Check(&ai.Tool{Input: ai.RawSchema([]byte(schema))}, jsontext.Value(in))

	return err == nil
}
