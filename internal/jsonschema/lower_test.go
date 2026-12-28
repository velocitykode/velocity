package jsonschema

import (
	"encoding/json/jsontext"
	"strings"
	"testing"
)

// docd has docs and limits a dialect may drop, in an order that is not sorted.
type docd struct {
	Z    string  `json:"z" doc:"Last letter." schema:"minlen=1,maxlen=3,pattern=^[a-z]+$"`
	A    *string `json:"a" doc:"Maybe." schema:"email"`
	M    []int8  `json:"m" schema:"minlen=1,maxlen=4"`
	Site string  `json:"site" schema:"url"`
	E    string  `json:"e" schema:"oneof=x|y"`
}

// anthropic is a dialect that enforces patterns and formats only.
var anthropic = Dialect{Pattern: true, Formats: []string{"date-time", "email", "uri"}}

func TestLower(t *testing.T) {
	tests := []struct {
		name string
		s    *Schema
		d    Dialect
		want string
	}{
		{"order full", mustFrom[order](t), Full, `{"type":"object","properties":{"id":{"type":"string","pattern":"^o-[0-9]+$"},"email":{"type":"string","format":"email"},"site":{"type":"string","format":"uri"},"color":{"type":"string","enum":["Red","Green"]},"size":{"type":"integer","enum":[1,2,3],"minimum":-9223372036854775808,"maximum":9223372036854775807},"price":{"type":"number","minimum":0.5,"maximum":100},"ok":{"type":"boolean"},"at":{"type":"string","format":"date-time"},"note":{"anyOf":[{"type":"string"},{"type":"null"}]},"tags":{"type":"array","items":{"type":"string"},"minItems":1,"maxItems":2},"items":{"type":"array","items":{"type":"object","properties":{"name":{"type":"string","minLength":2,"maxLength":5},"qty":{"type":"integer","minimum":1,"maximum":9}},"required":["name","qty"],"additionalProperties":false}},"big":{"type":"integer","minimum":-9223372036854775808,"maximum":9223372036854775807},"ubig":{"type":"integer","minimum":0,"maximum":18446744073709551615},"small":{"type":"integer","minimum":-128,"maximum":127}},"required":["id","email","site","color","size","price","ok","at","note","tags","items","big","ubig","small"],"additionalProperties":false}`},
		{"docd full", mustFrom[docd](t), Full, `{"type":"object","properties":{"z":{"type":"string","minLength":1,"maxLength":3,"pattern":"^[a-z]+$","description":"Last letter."},"a":{"anyOf":[{"type":"string","format":"email"},{"type":"null"}],"description":"Maybe."},"m":{"type":"array","items":{"type":"integer","minimum":-128,"maximum":127},"minItems":1,"maxItems":4},"site":{"type":"string","format":"uri"},"e":{"type":"string","enum":["x","y"]}},"required":["z","a","m","site","e"],"additionalProperties":false}`},
		{"docd anthropic", mustFrom[docd](t), anthropic, `{"type":"object","properties":{"z":{"type":"string","pattern":"^[a-z]+$","description":"Last letter. At least 1 characters. At most 3 characters."},"a":{"anyOf":[{"type":"string","format":"email"},{"type":"null"}],"description":"Maybe."},"m":{"type":"array","items":{"type":"integer","description":"At least -128. At most 127."},"description":"At least 1 items. At most 4 items."},"site":{"type":"string","format":"uri"},"e":{"type":"string","enum":["x","y"]}},"required":["z","a","m","site","e"],"additionalProperties":false}`},
		{"docd none", mustFrom[docd](t), Dialect{}, `{"type":"object","properties":{"z":{"type":"string","description":"Last letter. At least 1 characters. At most 3 characters. Matches the regular expression ^[a-z]+$."},"a":{"anyOf":[{"type":"string","description":"Format: email."},{"type":"null"}],"description":"Maybe."},"m":{"type":"array","items":{"type":"integer","description":"At least -128. At most 127."},"description":"At least 1 items. At most 4 items."},"site":{"type":"string","description":"Format: uri."},"e":{"type":"string","enum":["x","y"]}},"required":["z","a","m","site","e"],"additionalProperties":false}`},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := tt.s.Lower(tt.d)
			if string(got) != tt.want {
				t.Errorf("got  %s\nwant %s", got, tt.want)
			}

			// The output is valid JSON.
			if !jsontext.Value(got).IsValid() {
				t.Error("not valid JSON")
			}
		})
	}
}

func TestLowerOrder(t *testing.T) {
	// Properties keep the field order, not sorted.
	got := string(mustFrom[docd](t).Lower(Full))
	last := -1
	for _, name := range []string{`"z":`, `"a":`, `"m":`, `"site":`, `"e":`} {
		i := strings.Index(got, name)
		if i <= last {
			t.Fatalf("%s out of order in %s", name, got)
		}

		last = i
	}
}

func TestLowerEdges(t *testing.T) {
	tests := []struct {
		name string
		s    *Schema
		want string
	}{
		{"zero lengths", &Schema{kind: stringKind, maxLen: 0}, `{"type":"string","maxLength":0}`},
		{"doc only", &Schema{kind: booleanKind, doc: "  Yes or no.  ", maxLen: -1}, `{"type":"boolean","description":"Yes or no."}`},
		{"optional prop", &Schema{kind: objectKind, props: []prop{{name: "a\"b", schema: &Schema{kind: numberKind, maxLen: -1}}}}, `{"type":"object","properties":{"a\"b":{"type":"number"}},"required":[],"additionalProperties":false}`},
		{"nullable object", &Schema{kind: objectKind, null: true, doc: "D."}, `{"anyOf":[{"type":"object","properties":{},"required":[],"additionalProperties":false},{"type":"null"}],"description":"D."}`},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := string(tt.s.Lower(Dialect{Lengths: true})); got != tt.want {
				t.Errorf("got  %s\nwant %s", got, tt.want)
			}
		})
	}
}
