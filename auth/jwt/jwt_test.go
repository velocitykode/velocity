package jwt

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"go.vel.build/velocity/auth"
	"go.vel.build/velocity/config"
	"go.vel.build/velocity/internal/authctx"
)

// testSeed is the Ed25519 seed the tests sign with.
var testSeed = []byte("0123456789abcdef0123456789abcdef")

// testNow is the fixed clock of the tests.
var testNow = time.Unix(1_800_000_000, 0)

// testConfig returns a valid JWT config.
func testConfig() Config {
	cfg := DefaultConfig()
	cfg.Key = config.NewSecret(base64.StdEncoding.EncodeToString(testSeed))
	cfg.Issuer, cfg.Audience = "https://shop.test", "shop-api"

	return cfg
}

// newTestJWT returns a JWT on the test key with the clock at testNow.
func newTestJWT(t *testing.T) *Driver {
	t.Helper()

	j, err := New(testConfig())
	if err != nil {
		t.Fatal(err)
	}

	j.now = func() time.Time { return testNow }

	return j
}

// enc is base64url without padding.
func enc(s string) string { return base64.RawURLEncoding.EncodeToString([]byte(s)) }

// sign returns a token of the raw header and claims JSON, signed with priv.
func sign(priv ed25519.PrivateKey, header, claims string) string {
	input := enc(header) + "." + enc(claims)

	return input + "." + base64.RawURLEncoding.EncodeToString(ed25519.Sign(priv, []byte(input)))
}

// goodHeader is a valid header.
const goodHeader = `{"alg":"EdDSA","typ":"JWT"}`

// claimsAt returns valid claims JSON for testNow, with extra members added.
func claimsAt(extra string) string {
	n := testNow.Unix()
	s := fmt.Sprintf(`{"iss":"https://shop.test","sub":"u1","aud":"shop-api","exp":%d,"iat":%d`, n+900, n)
	if extra != "" {
		s += "," + extra
	}

	return s + "}"
}

// bearer returns a request with the Authorization header set to v.
func bearer(v string) *http.Request {
	r := httptest.NewRequest("GET", "/", nil)
	r.Header.Set("Authorization", v)

	return r
}

func TestNewRefusesBadConfig(t *testing.T) {
	cases := map[string]func(*Config){
		"empty key":  func(c *Config) { c.Key = config.Secret{} },
		"not base64": func(c *Config) { c.Key = config.NewSecret("!!!!") },
		"url alphabet": func(c *Config) {
			c.Key = config.NewSecret(base64.URLEncoding.EncodeToString([]byte("\xff\xff\xfe" + string(testSeed[3:]))))
		},
		"line break": func(c *Config) {
			k := base64.StdEncoding.EncodeToString(testSeed)
			c.Key = config.NewSecret(k[:20] + "\n" + k[20:])
		},
		"no padding": func(c *Config) { c.Key = config.NewSecret(base64.RawStdEncoding.EncodeToString(testSeed)) },
		"16 bytes":   func(c *Config) { c.Key = config.NewSecret(base64.StdEncoding.EncodeToString(testSeed[:16])) },
		"64 bytes": func(c *Config) {
			c.Key = config.NewSecret(base64.StdEncoding.EncodeToString(append(testSeed, testSeed...)))
		},
		"all zeros":    func(c *Config) { c.Key = config.NewSecret(base64.StdEncoding.EncodeToString(make([]byte, 32))) },
		"no issuer":    func(c *Config) { c.Issuer = "" },
		"no audience":  func(c *Config) { c.Audience = "" },
		"zero ttl":     func(c *Config) { c.TTL = 0 },
		"negative ttl": func(c *Config) { c.TTL = -time.Minute },
		"ttl under 1s": func(c *Config) { c.TTL = 500 * time.Millisecond },
		"ttl over 24h": func(c *Config) { c.TTL = 24*time.Hour + time.Second },
	}

	for name, change := range cases {
		t.Run(name, func(t *testing.T) {
			cfg := testConfig()
			change(&cfg)

			j, err := New(cfg)
			if _, ok := errors.AsType[*config.SettingError](err); !ok || j != nil {
				t.Fatalf("New = %v, %v; want a *config.SettingError", j, err)
			}

			// The error never shows the key.
			if cfg.Key.Reveal() != "" && strings.Contains(err.Error(), cfg.Key.Reveal()) {
				t.Fatalf("error %q shows the key", err)
			}
		})
	}
}

// TestNewMessages checks that each refusal names its field and never the
// key.
func TestNewMessages(t *testing.T) {
	for _, tt := range []struct {
		change func(*Config)
		want   string
	}{
		{func(c *Config) { *c = DefaultConfig() }, "auth: Key=\"\" must be the base64 of 32 bytes\nauth: Issuer=\"\" must be set\nauth: Audience=\"\" must be set"},
		{func(c *Config) { c.Key, c.TTL = config.Secret{}, 0 }, "auth: Key=\"\" must be the base64 of 32 bytes\nauth: TTL=0s must be at least 1s"},
		{func(c *Config) { c.Key = config.NewSecret("!!!!") }, "auth: Key=[secret] must be the base64 of 32 bytes"},
		{func(c *Config) { c.Key = config.NewSecret(base64.StdEncoding.EncodeToString(make([]byte, 32))) }, "auth: Key=[secret] is all zeros"},
		{func(c *Config) { c.Key = config.NewSecret(" " + c.Key.Reveal()) }, "auth: Key=[secret] contains whitespace"},
		{func(c *Config) { c.Issuer = "" }, `auth: Issuer="" must be set`},
		{func(c *Config) { c.Audience = "" }, `auth: Audience="" must be set`},
		{func(c *Config) { c.TTL = 500 * time.Millisecond }, "auth: TTL=500ms must be at least 1s"},
		{func(c *Config) { c.TTL = 25 * time.Hour }, "auth: TTL=25h0m0s must be at most 24h"},
	} {
		cfg := testConfig()
		tt.change(&cfg)
		if _, err := New(cfg); err == nil || err.Error() != tt.want {
			t.Errorf("New = %v, want %s", err, tt.want)
		}
	}
}

func TestIssueAndAuthenticate(t *testing.T) {
	j := newTestJWT(t)

	tok, err := j.Issue("user-42")
	if err != nil {
		t.Fatal(err)
	}

	// The header is exactly the one alg this driver uses.
	h, _, _ := strings.Cut(tok, ".")
	if got, _ := base64.RawURLEncoding.DecodeString(h); string(got) != goodHeader {
		t.Fatalf("header = %s", got)
	}

	// The claims name the issuer, audience and subject, and end after TTL.
	var m map[string]jsontext.Value
	if err := json.Unmarshal(mustPart(t, tok, 1), &m); err != nil {
		t.Fatal(err)
	}

	want := map[string]string{
		"iss": `"https://shop.test"`, "aud": `"shop-api"`, "sub": `"user-42"`,
		"exp": "1800000900", "nbf": "1800000000", "iat": "1800000000",
	}
	for k, v := range want {
		if string(m[k]) != v {
			t.Errorf("claim %s = %s, want %s", k, m[k], v)
		}
	}

	// The token authenticates as its subject.
	id, err := j.Authenticate(bearer("Bearer " + tok))
	if err != nil || id != "user-42" {
		t.Fatalf("Authenticate = %q, %v", id, err)
	}
}

// mustPart returns the decoded part i of tok.
func mustPart(t *testing.T, tok string, i int) []byte {
	t.Helper()

	b, err := base64.RawURLEncoding.DecodeString(strings.Split(tok, ".")[i])
	if err != nil {
		t.Fatal(err)
	}

	return b
}

func TestIssueRefusesBadUser(t *testing.T) {
	// Empty, or bytes JSON would turn into U+FFFD.
	for _, id := range []string{"", "u\xff"} {
		if tok, err := newTestJWT(t).Issue(id); err == nil || tok != "" {
			t.Fatalf("Issue(%q) = %q, %v", id, tok, err)
		}
	}
}

func TestIssuedTokenExpiresAfterTTL(t *testing.T) {
	j := newTestJWT(t)
	tok, _ := j.Issue("u1")

	// Valid until TTL plus leeway has passed (RFC 7519, section 4.1.4).
	j.now = func() time.Time { return testNow.Add(15*time.Minute + leeway - time.Second) }
	if _, err := j.Authenticate(bearer("Bearer " + tok)); err != nil {
		t.Fatalf("inside leeway: %v", err)
	}

	j.now = func() time.Time { return testNow.Add(15*time.Minute + leeway) }
	if _, err := j.Authenticate(bearer("Bearer " + tok)); !errors.Is(err, errExpired) {
		t.Fatalf("at exp+leeway: %v, want errExpired", err)
	}
}

func TestAuthenticateHeader(t *testing.T) {
	j := newTestJWT(t)
	tok, _ := j.Issue("u1")

	// No header is no user, and not a malformed token.
	r := httptest.NewRequest("GET", "/", nil)
	if _, err := j.Authenticate(r); err != auth.ErrNoUser {
		t.Fatalf("no header: %v, want auth.ErrNoUser itself", err)
	}

	// The scheme is case-insensitive (RFC 9110, section 11.1).
	// RFC 6750, section 2.1: one or more spaces follow it.
	for _, prefix := range []string{"Bearer ", "bearer ", "BEARER ", "Bearer   "} {
		if id, err := j.Authenticate(bearer(prefix + tok)); err != nil || id != "u1" {
			t.Fatalf("%q: %q, %v", prefix, id, err)
		}
	}

	// Anything else is refused.
	bad := map[string]string{
		"basic":         "Basic " + tok,
		"no scheme":     tok,
		"no token":      "Bearer",
		"empty token":   "Bearer ",
		"tab":           "Bearer\t" + tok,
		"trailing text": "Bearer " + tok + " extra",
		"token twice":   "Bearer " + tok + "," + tok,
	}
	for name, v := range bad {
		if _, err := j.Authenticate(bearer(v)); !errors.Is(err, auth.ErrNoUser) || err == auth.ErrNoUser {
			t.Errorf("%s: %v, want a refusal", name, err)
		}
	}

	// Two Authorization headers are refused, even when one is good.
	r = bearer("Bearer " + tok)
	r.Header.Add("Authorization", "Bearer garbage")
	if _, err := j.Authenticate(r); !errors.Is(err, errMalformed) {
		t.Fatalf("two headers: %v", err)
	}
}

func TestVerifyLength(t *testing.T) {
	j := newTestJWT(t)

	// A signed token up to maxToken bytes passes.
	var tok string
	for pad := 5000; ; pad++ {
		next := sign(j.priv, goodHeader, claimsAt(`"jti":"`+strings.Repeat("a", pad)+`"`))
		if len(next) > maxToken {
			break
		}

		tok = next
	}

	if len(tok) < maxToken-3 {
		t.Fatalf("longest token %d bytes, want near %d", len(tok), maxToken)
	}

	if _, err := j.verify(t.Context(), tok); err != nil {
		t.Fatalf("%d bytes: %v", len(tok), err)
	}

	// One past maxToken is refused before decoding, even when signed.
	long := sign(j.priv, goodHeader, claimsAt(`"jti":"`+strings.Repeat("a", 6200)+`"`))
	if len(long) <= maxToken {
		t.Fatalf("long token is %d bytes", len(long))
	}

	if _, err := j.verify(t.Context(), long); !errors.Is(err, errMalformed) {
		t.Fatalf("over maxToken: %v", err)
	}
}

func TestVerifyRefusesMalformed(t *testing.T) {
	j := newTestJWT(t)
	tok := sign(j.priv, goodHeader, claimsAt(""))
	h, p, s := splitToken(tok)

	// RFC 7515, section 7.1: three base64url parts split by dots. Section
	// 2: no padding and no other characters, whitespace included.
	cases := map[string]string{
		"empty":           "",
		"one part":        h,
		"two parts":       h + "." + p,
		"four parts":      tok + "." + s,
		"empty header":    "." + p + "." + s,
		"empty payload":   h + ".." + s,
		"empty signature": h + "." + p + ".",
		"padding":         h + "." + p + "." + s + "==",
		"padded header":   h + "=." + p + "." + s,
		"newline":         h + "." + p[:5] + "\n" + p[5:] + "." + s,
		"carriage return": h + "\r." + p + "." + s,
		"space":           h + "." + p + " ." + s,
		"std alphabet +":  h + "." + p + "." + s[:10] + "+" + s[11:],
		"std alphabet /":  h + "." + p + "." + s[:10] + "/" + s[11:],
		"non-ascii":       h + "." + p + "é." + s,
		"bad length":      h + "." + p + "." + s[:len(s)-3],
	}
	for name, tok := range cases {
		if _, err := j.verify(t.Context(), tok); !errors.Is(err, errMalformed) {
			t.Errorf("%s: %v, want errMalformed", name, err)
		}
	}

	// Non-zero trailing bits are a second spelling of the same bytes;
	// Strict refuses them. The last signature character carries 4 spare
	// bits: "A" has them zero, "B" does not.
	if _, err := j.verify(t.Context(), h+"."+p+"."+s[:len(s)-1]+"B"); !errors.Is(err, errMalformed) {
		t.Fatalf("trailing bits: %v, want errMalformed", err)
	}
}

// splitToken returns the three parts of tok.
func splitToken(tok string) (h, p, s string) {
	parts := strings.Split(tok, ".")

	return parts[0], parts[1], parts[2]
}

func TestVerifyRefusesBadSignature(t *testing.T) {
	j := newTestJWT(t)
	tok := sign(j.priv, goodHeader, claimsAt(""))
	h, p, s := splitToken(tok)

	// Another key, same claims.
	other := ed25519.NewKeyFromSeed([]byte("ffffffffffffffffffffffffffffffff"))

	// A changed payload, keeping the signature.
	evil := enc(strings.Replace(claimsAt(""), `"u1"`, `"admin"`, 1))

	// A 63-byte and a 65-byte signature.
	sig, _ := base64.RawURLEncoding.DecodeString(s)
	short := base64.RawURLEncoding.EncodeToString(sig[:63])
	long := base64.RawURLEncoding.EncodeToString(append(sig, 0))

	// A signature over another header with the same payload.
	swapped := sign(j.priv, `{"alg":"EdDSA"}`, claimsAt(""))
	_, _, swappedSig := splitToken(swapped)

	cases := map[string]string{
		"other key":         sign(other, goodHeader, claimsAt("")),
		"changed payload":   h + "." + evil + "." + s,
		"short signature":   h + "." + p + "." + short,
		"long signature":    h + "." + p + "." + long,
		"zero signature":    h + "." + p + "." + base64.RawURLEncoding.EncodeToString(make([]byte, 64)),
		"swapped signature": h + "." + p + "." + swappedSig,
		// RFC 8725, section 2.1: an unsigned "none" token with a
		// signature part from elsewhere.
		"alg none": enc(`{"alg":"none"}`) + "." + p + "." + s,
		// RFC 8725, section 2.1: an HMAC token keyed with the public key.
		"hs256 with public key": enc(`{"alg":"HS256","typ":"JWT"}`) + "." + p + "." + s,
	}
	for name, tok := range cases {
		if _, err := j.verify(t.Context(), tok); !errors.Is(err, errSignature) {
			t.Errorf("%s: %v, want errSignature", name, err)
		}
	}

	// alg none with the empty signature RFC 7519, section 6.1, describes.
	if _, err := j.verify(t.Context(), enc(`{"alg":"none"}`)+"."+p+"."); !errors.Is(err, auth.ErrNoUser) {
		t.Fatalf("unsecured JWT: %v", err)
	}
}

func TestVerifyHeader(t *testing.T) {
	j := newTestJWT(t)

	// Each header is signed with the right key, so only the header rule can
	// refuse it.
	refused := map[string]string{
		// RFC 8725, section 3.1, and RFC 7515, section 4.1.1: alg is
		// exactly the configured one.
		"alg none":         `{"alg":"none"}`,
		"alg None":         `{"alg":"None"}`,
		"alg HS256":        `{"alg":"HS256"}`,
		"alg RS256":        `{"alg":"RS256"}`,
		"alg ES256":        `{"alg":"ES256"}`,
		"alg Ed25519":      `{"alg":"Ed25519"}`,
		"alg eddsa":        `{"alg":"eddsa"}`,
		"alg with space":   `{"alg":"EdDSA "}`,
		"alg missing":      `{"typ":"JWT"}`,
		"alg number":       `{"alg":1}`,
		"alg null":         `{"alg":null}`,
		"alg array":        `{"alg":["EdDSA"]}`,
		"alg escaped none": `{"alg":"\u006eone"}`,
		// RFC 7519, section 5.1: typ is JWT when present.
		"typ JOSE":               `{"alg":"EdDSA","typ":"JOSE"}`,
		"typ application/jose":   `{"alg":"EdDSA","typ":"application/jose"}`,
		"typ application/jwt+":   `{"alg":"EdDSA","typ":"application/jwt "}`,
		"typ application/at+jwt": `{"alg":"EdDSA","typ":"application/at+jwt"}`,
		"typ at+jwt":             `{"alg":"EdDSA","typ":"at+jwt"}`,
		"typ number":             `{"alg":"EdDSA","typ":1}`,
		"typ null":               `{"alg":"EdDSA","typ":null}`,
		// RFC 7515, section 4.1.11: no critical extension is understood.
		"crit":       `{"alg":"EdDSA","crit":["exp"],"exp":1}`,
		"crit empty": `{"alg":"EdDSA","crit":[]}`,
		"b64 false":  `{"alg":"EdDSA","b64":false,"crit":["b64"]}`,
		// RFC 8725, section 3.10: no key or key URL from the token.
		"jku": `{"alg":"EdDSA","jku":"https://evil.test/keys"}`,
		"jwk": `{"alg":"EdDSA","jwk":{"kty":"OKP","crv":"Ed25519","x":"AAAA"}}`,
		"x5u": `{"alg":"EdDSA","x5u":"https://evil.test/cert"}`,
		"x5c": `{"alg":"EdDSA","x5c":["AAAA"]}`,
		// RFC 7519, section 5.2: no nested tokens.
		"cty": `{"alg":"EdDSA","cty":"JWT"}`,
		// RFC 7515, section 5.2, and RFC 7519, section 4: no repeated names.
		"duplicate alg":      `{"alg":"none","alg":"EdDSA"}`,
		"duplicate alg same": `{"alg":"EdDSA","alg":"EdDSA"}`,
		// Not one JSON object.
		"array":          `["EdDSA"]`,
		"string":         `"EdDSA"`,
		"trailing data":  `{"alg":"EdDSA"}x`,
		"two objects":    `{"alg":"EdDSA"}{}`,
		"truncated":      `{"alg":"EdDSA"`,
		"number key":     `{1:"EdDSA"}`,
		"no value":       `{"alg":}`,
		"wrong close":    `{"alg":"EdDSA"]`,
		"trailing comma": `{"alg":"EdDSA",}`,
		"missing comma":  `{"alg":"EdDSA" "typ":"JWT"}`,
		"missing colon":  `{"alg" "EdDSA"}`,
		"bad utf8":       "{\"alg\":\"EdDSA\",\"x\":\"\xff\"}",
	}
	for name, h := range refused {
		_, err := j.verify(t.Context(), sign(j.priv, h, claimsAt("")))
		if !errors.Is(err, errHeader) {
			t.Errorf("%s: %v, want errHeader", name, err)
		}
	}

	// Allowed: typ in any case (RFC 7515, section 4.1.9), no typ, and
	// names this driver ignores (RFC 7515, section 4), kid included.
	allowed := []string{
		`{"alg":"EdDSA"}`,
		`{"alg":"EdDSA","typ":"jwt"}`,
		`{"alg":"EdDSA","typ":"application/jwt"}`,
		`{"alg":"EdDSA","typ":"Application/JWT"}`,
		`{"typ":"JWT","alg":"EdDSA"}`,
		`{"alg":"EdDSA","kid":"../../etc/passwd"}`,
		`{"alg":"EdDSA","x5t":"AAAA","extra":{"a":[1,2]}}`,
		` { "alg" : "EdDSA" } `,
	}
	for _, h := range allowed {
		if _, err := j.verify(t.Context(), sign(j.priv, h, claimsAt(""))); err != nil {
			t.Errorf("%s: %v", h, err)
		}
	}
}

func TestVerifyClaims(t *testing.T) {
	j := newTestJWT(t)
	n := testNow.Unix()
	l := int64(leeway / time.Second)

	// claims builds claims JSON from members.
	claims := func(members ...string) string { return "{" + strings.Join(members, ",") + "}" }
	iss := `"iss":"https://shop.test"`
	sub := `"sub":"u1"`
	aud := `"aud":"shop-api"`
	exp := fmt.Sprintf(`"exp":%d`, n+900)
	at := func(name string, v int64) string { return fmt.Sprintf(`"%s":%d`, name, v) }

	cases := []struct {
		name   string
		claims string
		want   error // nil for accepted
	}{
		{"minimal", claims(iss, sub, aud, exp), nil},
		// Section 4.1.1: iss matches exactly.
		{"iss missing", claims(sub, aud, exp), errIssuer},
		{"iss other", claims(`"iss":"https://evil.test"`, sub, aud, exp), errIssuer},
		{"iss case", claims(`"iss":"https://SHOP.test"`, sub, aud, exp), errIssuer},
		{"iss slash", claims(`"iss":"https://shop.test/"`, sub, aud, exp), errIssuer},
		{"iss number", claims(`"iss":1`, sub, aud, exp), errIssuer},
		{"iss null", claims(`"iss":null`, sub, aud, exp), errIssuer},
		{"iss array", claims(`"iss":["https://shop.test"]`, sub, aud, exp), errIssuer},
		// Section 4.1.3: aud is a string, or an array that holds it.
		{"aud missing", claims(iss, sub, exp), errAudience},
		{"aud other", claims(iss, sub, `"aud":"other-api"`, exp), errAudience},
		{"aud prefix", claims(iss, sub, `"aud":"shop-api-2"`, exp), errAudience},
		{"aud array", claims(iss, sub, `"aud":["a","shop-api"]`, exp), nil},
		{"aud array without", claims(iss, sub, `"aud":["a","b"]`, exp), errAudience},
		{"aud empty array", claims(iss, sub, `"aud":[]`, exp), errAudience},
		{"aud array number", claims(iss, sub, `"aud":["shop-api",1]`, exp), errClaims},
		{"aud array null", claims(iss, sub, `"aud":[null,"shop-api"]`, exp), errClaims},
		{"aud nested array", claims(iss, sub, `"aud":[["shop-api"]]`, exp), errClaims},
		{"aud number", claims(iss, sub, `"aud":1`, exp), errAudience},
		{"aud null", claims(iss, sub, `"aud":null`, exp), errAudience},
		{"aud object", claims(iss, sub, `"aud":{"shop-api":true}`, exp), errAudience},
		// Section 4.1.4: exp is required; the time must be before it.
		{"exp missing", claims(iss, sub, aud), errClaims},
		{"exp string", claims(iss, sub, aud, `"exp":"9999999999"`), errClaims},
		{"exp null", claims(iss, sub, aud, `"exp":null`), errClaims},
		{"exp bool", claims(iss, sub, aud, `"exp":true`), errClaims},
		{"exp huge", claims(iss, sub, aud, `"exp":1e400`), errClaims},
		{"exp past", claims(iss, sub, aud, at("exp", n-3600)), errExpired},
		{"exp at now plus leeway", claims(iss, sub, aud, at("exp", n-l)), errExpired},
		{"exp inside leeway", claims(iss, sub, aud, at("exp", n-l+1)), nil},
		{"exp negative", claims(iss, sub, aud, `"exp":-1`), errExpired},
		{"exp fraction", claims(iss, sub, aud, fmt.Sprintf(`"exp":%d.5`, n)), nil},
		{"exp exponent", claims(iss, sub, aud, `"exp":1.9e9`), nil},
		// Section 4.1.5: not before nbf.
		{"nbf now", claims(iss, sub, aud, exp, at("nbf", n)), nil},
		{"nbf inside leeway", claims(iss, sub, aud, exp, at("nbf", n+l)), nil},
		{"nbf future", claims(iss, sub, aud, exp, at("nbf", n+l+1)), errNotYet},
		{"nbf string", claims(iss, sub, aud, exp, `"nbf":"0"`), errClaims},
		{"nbf null", claims(iss, sub, aud, exp, `"nbf":null`), errClaims},
		// Section 4.1.6: not issued in the future.
		{"iat inside leeway", claims(iss, sub, aud, exp, at("iat", n+l)), nil},
		{"iat future", claims(iss, sub, aud, exp, at("iat", n+l+1)), errNotYet},
		{"iat string", claims(iss, sub, aud, exp, `"iat":"0"`), errClaims},
		// Section 4.1.7: jti is a string when present.
		{"jti string", claims(iss, sub, aud, exp, `"jti":"x"`), nil},
		{"jti number", claims(iss, sub, aud, exp, `"jti":1`), errClaims},
		// Section 4.1.2: sub is required and not empty.
		{"sub missing", claims(iss, aud, exp), errSubject},
		{"sub empty", claims(iss, `"sub":""`, aud, exp), errSubject},
		{"sub number", claims(iss, `"sub":42`, aud, exp), errSubject},
		{"sub null", claims(iss, `"sub":null`, aud, exp), errSubject},
		// Section 4: a repeated claim name is refused.
		{"duplicate sub", claims(iss, sub, `"sub":"admin"`, aud, exp), errClaims},
		{"duplicate exp", claims(iss, sub, aud, exp, at("exp", n+1e9)), errClaims},
		// Not one JSON object.
		{"array", `[1]`, errClaims},
		{"trailing data", claims(iss, sub, aud, exp) + "{}", errClaims},
		{"truncated", `{"iss":"https://shop.test"`, errClaims},
		{"bad utf8", claims(iss, sub, aud, exp, "\"x\":\"\xc3\""), errClaims},
		// Other names are ignored.
		{"extra claims", claims(iss, sub, aud, exp, `"role":"admin"`, `"scope":["a"]`), nil},
	}
	for _, c := range cases {
		id, err := j.verify(t.Context(), sign(j.priv, goodHeader, c.claims))
		if c.want == nil {
			if err != nil || id != "u1" {
				t.Errorf("%s: %q, %v; want u1", c.name, id, err)
			}

			continue
		}

		if !errors.Is(err, c.want) || id != "" {
			t.Errorf("%s: %q, %v; want %v", c.name, id, err, c.want)
		}
	}
}

func TestSubjectWithEscapes(t *testing.T) {
	j := newTestJWT(t)

	// JSON escapes decode before sub is returned.
	tok := sign(j.priv, goodHeader, strings.Replace(claimsAt(""), `"sub":"u1"`, `"sub":"\u0075\u0031"`, 1))
	if id, err := j.verify(t.Context(), tok); err != nil || id != "u1" {
		t.Fatalf("verify = %q, %v", id, err)
	}
}

func TestConcurrent(t *testing.T) {
	j := newTestJWT(t)

	// Many goroutines issue and verify with one driver.
	var wg sync.WaitGroup
	errs := make([]error, 16)
	for i := range errs {
		wg.Go(func() {
			user := fmt.Sprint("u", i)
			tok, err := j.Issue(user)
			if err != nil {
				errs[i] = err
				return
			}

			id, err := j.Authenticate(bearer("Bearer " + tok))
			if err == nil && id != user {
				err = fmt.Errorf("got %q, want %q", id, user)
			}

			errs[i] = err
		})
	}

	wg.Wait()

	if err := errors.Join(errs...); err != nil {
		t.Fatal(err)
	}
}

// TestReasonOf checks each jose refusal maps to this driver's, and any
// other error to a malformed token.
func TestReasonOf(t *testing.T) {
	for _, r := range reasons {
		if got := reasonOf(fmt.Errorf("wrapped: %w", r.jose)); got != r.own {
			t.Errorf("reasonOf(%v) = %v", r.jose, got)
		}
	}

	if got := reasonOf(errors.New("other")); got != errMalformed {
		t.Errorf("reasonOf(other) = %v", got)
	}
}

func TestExpiryRecorded(t *testing.T) {
	// Middleware keeps the token's exp for what holds the request open.
	j := newTestJWT(t)
	tok, err := j.Issue("u1")
	if err != nil {
		t.Fatal(err)
	}

	var got time.Time
	h := auth.Middleware(j)(func(_ http.ResponseWriter, r *http.Request) error {
		got = authctx.Expiry(r.Context())

		return nil
	})
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	if err := h(httptest.NewRecorder(), req); err != nil || !got.Equal(testNow.Add(j.ttl)) {
		t.Fatalf("expiry = %v, %v, want %v", got, err, testNow.Add(j.ttl))
	}
}
