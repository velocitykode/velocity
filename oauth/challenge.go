package oauth

import (
	"net/http"
	"strings"

	"go.vel.build/velocity/internal/httphead"
)

// Challenge is what a resource's 401 or 403 said in WWW-Authenticate.
type Challenge struct {
	// Resource is the URL that was called.
	Resource string
	// Metadata is the resource_metadata URL, or "".
	Metadata string
	// Scopes are the scopes the call needs.
	Scopes []string
	// Error is invalid_token, insufficient_scope or "".
	Error string
	// Issuer is the authorization server the user confirmed after
	// IssuerUnconfirmed, or "".
	Issuer string
}

// ReadChallenge returns the Bearer challenge of resp, a reply from
// resource, and false when it has none.
func ReadChallenge(resource string, resp *http.Response) (Challenge, bool) {
	if resp == nil {
		return Challenge{}, false
	}

	// Find the first Bearer challenge whose params parse.
	for _, v := range resp.Header.Values("WWW-Authenticate") {
		for _, c := range challenges(v) {
			params, ok := httphead.Params(c.params)
			if !strings.EqualFold(c.scheme, "Bearer") || !ok {
				continue
			}

			// Read the params the client acts on (RFC 6750, section 3;
			// RFC 9728, section 5.1).
			ch := Challenge{Resource: resource}
			for _, p := range params {
				switch p.Name {
				case "resource_metadata":
					ch.Metadata = p.Value
				case "scope":
					ch.Scopes = strings.Fields(p.Value)
				case "error":
					if p.Value == "invalid_token" || p.Value == "insufficient_scope" {
						ch.Error = p.Value
					}
				}
			}

			return ch, true
		}
	}

	return Challenge{}, false
}

// challenge is one challenge of a WWW-Authenticate value: its scheme and
// the text of its params.
type challenge struct{ scheme, params string }

// challenges splits v, a WWW-Authenticate value, into its challenges (RFC
// 9110, section 11.6.1). An element that starts with a token and a space,
// or is a lone token, starts a challenge; any other is a param of the one
// before. Commas inside quoted strings do not split.
func challenges(v string) []challenge {
	var out []challenge
	for _, el := range splitList(v) {
		el = strings.Trim(el, " \t")
		if el == "" {
			continue
		}

		// A first word with no "=" is a scheme.
		word, rest, _ := strings.Cut(el, " ")
		if !strings.Contains(word, "=") {
			out = append(out, challenge{scheme: word, params: rest})
			continue
		}

		// Else the element is a param of the challenge before.
		if n := len(out); n > 0 {
			out[n-1].params += "," + el
		}
	}

	return out
}

// splitList splits s on commas outside quoted strings, a backslash in one
// escaping the next byte.
func splitList(s string) []string {
	var parts []string
	start, quoted := 0, false
	for i := 0; i < len(s); i++ {
		switch c := s[i]; {
		case quoted && c == '\\':
			i++
		case c == '"':
			quoted = !quoted
		case !quoted && c == ',':
			parts = append(parts, s[start:i])
			start = i + 1
		}
	}

	return append(parts, s[start:])
}
