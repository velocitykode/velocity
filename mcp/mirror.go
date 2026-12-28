package mcp

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"slices"
	"strings"
)

// markKey is the schema keyword that marks a property for a header.
const markKey = "x-mcp-header"

// mark is one x-mcp-header mark: the header's name and the property's
// path in the arguments.
type mark struct {
	header string
	path   []string
}

// composition are the keywords under which a mark may not sit: its value
// would not be one property's.
var composition = []string{"items", "prefixItems", "additionalProperties", "anyOf", "oneOf", "allOf", "not", "if", "then", "else", "$ref", "$defs", "definitions", "patternProperties", "contains", "unevaluatedItems", "dependentSchemas", "propertyNames", "unevaluatedProperties", "dependencies", "$dynamicRef"}

// dataKeys are the keywords whose values are data, not schemas: a mark key
// inside one is a value as sent, never a mark.
var dataKeys = []string{"const", "default", "enum", "examples"}

// namedSchemas are the keywords whose values map names to schemas: the
// names are never keywords.
var namedSchemas = []string{"properties", "patternProperties", "$defs", "definitions", "dependentSchemas"}

// mirrorsOf returns the x-mcp-header marks of a tool's remote input
// schema. A mark must be a header token, unique without regard to case, on
// a property of a primitive type reached through properties alone, never
// under items, a composition keyword or $ref. Data, such as a default,
// is never read for marks.
func mirrorsOf(schema jsontext.Value) ([]mark, error) {
	var root any
	if schema != nil && json.Unmarshal(schema, &root) != nil {
		return nil, fmt.Errorf("the input schema is not JSON")
	}

	var marks []mark
	seen := map[string]bool{}
	var walk func(v any, path []string, plain bool) error
	walk = func(v any, path []string, plain bool) error {
		obj, isObj := v.(map[string]any)
		if arr, ok := v.([]any); ok {
			for _, e := range arr {
				if err := walk(e, path, false); err != nil {
					return err
				}
			}
		}

		if !isObj {
			return nil
		}

		// A mark here must be on a plain path, of a primitive type.
		if raw, ok := obj[markKey]; ok {
			name, _ := raw.(string)
			typ, _ := obj["type"].(string)
			switch {
			case !plain || len(path) == 0:
				return fmt.Errorf("%s at %s is not on a property reached through properties alone", markKey, quote(strings.Join(path, ".")))
			case !headerToken(name):
				return fmt.Errorf("%s %s is not a header token", markKey, quote(name))
			case !slices.Contains([]string{"string", "number", "integer", "boolean"}, typ):
				return fmt.Errorf("%s %s is on a property that is not a string, number, integer or boolean", markKey, quote(name))
			case seen[strings.ToLower(name)]:
				return fmt.Errorf("%s %s is used twice", markKey, quote(name))
			}

			seen[strings.ToLower(name)] = true
			marks = append(marks, mark{header: name, path: slices.Clone(path)})
		}

		// Walk on: properties keep the path plain; under a composition
		// keyword it is not.
		for k, child := range obj {
			if slices.Contains(dataKeys, k) {
				continue
			}

			if k == "properties" {
				props, _ := child.(map[string]any)
				for name, p := range props {
					if err := walk(p, append(slices.Clone(path), name), plain); err != nil {
						return err
					}
				}

				continue
			}

			if err := walk(child, path, plain && !slices.Contains(composition, k)); err != nil {
				return err
			}
		}

		return nil
	}

	if err := walk(root, nil, true); err != nil {
		return nil, err
	}

	return marks, nil
}

// headerToken reports whether s is an RFC 9110 token: one or more visible
// characters but delimiters.
func headerToken(s string) bool {
	if s == "" {
		return false
	}

	for i := range len(s) {
		if c := s[i]; c <= 0x20 || c >= 0x7f || strings.IndexByte(`"(),/:;<=>?@[\]{}`, c) >= 0 {
			return false
		}
	}

	return true
}

// headersOf returns the Mcp-Param values of args by marks: each marked
// property that args holds, not null, as its text, a number as written.
func headersOf(marks []mark, args jsontext.Value) map[string]string {
	if len(marks) == 0 {
		return nil
	}

	out := map[string]string{}
	for _, m := range marks {
		v := args
		for _, k := range m.path {
			var obj map[string]jsontext.Value
			_ = json.Unmarshal(v, &obj)
			v = obj[k]
		}

		switch v.Kind() {
		case '"':
			var s string
			_ = json.Unmarshal(v, &s)
			out[m.header] = s
		case '0', 't', 'f':
			out[m.header] = string(v)
		}
	}

	return out
}

// stripMarks returns schema without its x-mcp-header keywords, for a
// schema a model reads. Property names and data, such as a default, stay
// as sent, numbers exact; a schema that does not parse is returned as is.
func stripMarks(schema jsontext.Value) jsontext.Value {
	if !schema.IsValid() {
		return schema
	}

	return stripSchema(schema)
}

// stripSchema returns v, valid JSON, without its mark keywords, walking
// every value but data and the names of named schemas.
func stripSchema(v jsontext.Value) jsontext.Value {
	switch v.Kind() {
	case '{':
		var obj map[string]jsontext.Value
		_ = json.Unmarshal(v, &obj)
		delete(obj, markKey)
		for k, child := range obj {
			switch {
			case slices.Contains(dataKeys, k):
			case slices.Contains(namedSchemas, k) && child.Kind() == '{':
				var named map[string]jsontext.Value
				_ = json.Unmarshal(child, &named)
				for name, c := range named {
					named[name] = stripSchema(c)
				}

				obj[k], _ = json.Marshal(named, rawOpts)
			default:
				obj[k] = stripSchema(child)
			}
		}

		out, _ := json.Marshal(obj, rawOpts)

		return out
	case '[':
		var arr []jsontext.Value
		_ = json.Unmarshal(v, &arr)
		for i, child := range arr {
			arr[i] = stripSchema(child)
		}

		out, _ := json.Marshal(arr, rawOpts)

		return out
	}

	return v
}
