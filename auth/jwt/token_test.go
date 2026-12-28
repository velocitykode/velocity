package jwt

import (
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"errors"
	"fmt"
	"hash"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"go.vel.build/velocity/auth"
)

// Tokens a client crafts by hand: each test names the trick it tries.

// refused fails unless err is a refusal that wraps auth.ErrNoUser.
func refused(t *testing.T, what string, id string, err error) {
	t.Helper()

	if err == nil || !errors.Is(err, auth.ErrNoUser) || id != "" {
		t.Errorf("%s: accepted as %q (err %v)", what, id, err)
	}
}

// algSpellings are spellings of "none" and near misses of EdDSA.
var algSpellings = []string{
	"none", "None", "NONE", "nOnE", "none ", " none", "none\u0000", `\u006eone`, `\u004eONE`, "",
	"EdDSA ", " EdDSA", "EDDSA", "eddsa", "Ed25519", "EdDSA\u0000", `\u0045dDSA`,
}

func TestTokenAlgNoneRefused(t *testing.T) {
	j := newTestJWT(t)
	p := enc(claimsAt(""))

	for _, a := range algSpellings {
		h := fmt.Sprintf(`{"alg":"%s","typ":"JWT"}`, a)

		// Unsigned, as RFC 7519, section 6.1, describes: empty signature.
		id, err := j.verify(t.Context(), enc(h)+"."+p+".")
		refused(t, "unsigned "+h, id, err)

		// Unsigned, with a real signature copied from another token.
		_, _, s := splitToken(sign(j.priv, goodHeader, claimsAt("")))
		id, err = j.verify(t.Context(), enc(h)+"."+p+"."+s)
		refused(t, "copied signature "+h, id, err)

		// Signed with the real key: only the header rule stops it, except
		// the escaped spelling of EdDSA itself, which is the same string.
		id, err = j.verify(t.Context(), sign(j.priv, h, claimsAt("")))
		if a == `\u0045dDSA` {
			if err != nil {
				t.Errorf("escaped EdDSA: %v", err)
			}

			continue
		}

		if !errors.Is(err, errHeader) {
			t.Errorf("signed %s: %q, %v; want errHeader", h, id, err)
		}
	}
}

func TestTokenAlgSwitchRefused(t *testing.T) {
	j := newTestJWT(t)
	p := enc(claimsAt(""))

	// macToken returns an HMAC token keyed with key (RFC 8725, section
	// 2.1: the public key used as an HMAC secret).
	macToken := func(alg string, h func() hash.Hash, key []byte) string {
		input := enc(`{"alg":"`+alg+`","typ":"JWT"}`) + "." + p
		m := hmac.New(h, key)
		m.Write([]byte(input))

		return input + "." + base64.RawURLEncoding.EncodeToString(m.Sum(nil))
	}

	pubB64 := []byte(base64.StdEncoding.EncodeToString(j.pub))
	cases := map[string]string{
		"HS256 raw public key":    macToken("HS256", sha256.New, j.pub),
		"HS256 base64 public key": macToken("HS256", sha256.New, pubB64),
		"HS384 raw public key":    macToken("HS384", sha512.New384, j.pub),
		"HS512 raw public key":    macToken("HS512", sha512.New, j.pub),
		"HS512 private seed":      macToken("HS512", sha512.New, testSeed),
	}

	// RS256 and ES256 shapes: random 256- and 64-byte signatures.
	for _, c := range []struct {
		alg  string
		size int
	}{{"RS256", 256}, {"ES256", 64}, {"ES512", 132}, {"PS256", 256}} {
		sig := make([]byte, c.size)
		rand.Read(sig)
		cases[c.alg] = enc(`{"alg":"`+c.alg+`"}`) + "." + p + "." + base64.RawURLEncoding.EncodeToString(sig)
	}

	for name, tok := range cases {
		id, err := j.verify(t.Context(), tok)
		refused(t, name, id, err)

		if !errors.Is(err, errSignature) {
			t.Errorf("%s: %v, want errSignature", name, err)
		}
	}

	// A valid EdDSA signature under another alg name is still refused
	// (RFC 8725, section 3.1: one algorithm per key).
	for _, a := range []string{"HS256", "RS256", "ES256", "EdDSA25519"} {
		if _, err := j.verify(t.Context(), sign(j.priv, `{"alg":"`+a+`"}`, claimsAt(""))); !errors.Is(err, errHeader) {
			t.Errorf("signed %s: %v", a, err)
		}
	}
}

func TestTokenKeyConfusionRefused(t *testing.T) {
	j := newTestJWT(t)
	evilPub, evilPriv, _ := ed25519.GenerateKey(rand.Reader)
	x := base64.RawURLEncoding.EncodeToString(evilPub)

	// Headers that point at the attacker's key (RFC 8725, section 3.10).
	headers := map[string]string{
		"kid":      `{"alg":"EdDSA","kid":"attacker"}`,
		"kid path": `{"alg":"EdDSA","kid":"../../../dev/null"}`,
		"jwk":      `{"alg":"EdDSA","jwk":{"kty":"OKP","crv":"Ed25519","x":"` + x + `"}}`,
		"jku":      `{"alg":"EdDSA","jku":"https://evil.test/jwks.json"}`,
		"x5u":      `{"alg":"EdDSA","x5u":"https://evil.test/cert.pem"}`,
		"x5c":      `{"alg":"EdDSA","x5c":["MIIB"]}`,
	}

	for name, h := range headers {
		// Signed by the attacker: the configured key refuses it.
		id, err := j.verify(t.Context(), sign(evilPriv, h, claimsAt("")))
		if !errors.Is(err, errSignature) {
			t.Errorf("attacker-signed %s: %q, %v", name, id, err)
		}

		// Signed by the real key: key-carrying names are still refused;
		// kid is ignored (RFC 7515, section 4).
		_, err = j.verify(t.Context(), sign(j.priv, h, claimsAt("")))
		wantOK := strings.HasPrefix(name, "kid")
		if wantOK != (err == nil) {
			t.Errorf("real-signed %s: %v", name, err)
		}
	}
}

func TestTokenBitFlipRefused(t *testing.T) {
	j := newTestJWT(t)
	tok, _ := j.Issue("u1")
	parts := strings.Split(tok, ".")

	// Flip every bit of every decoded byte of each part.
	for i, part := range parts {
		raw, _ := base64.RawURLEncoding.DecodeString(part)
		for k := range raw {
			for bit := range 8 {
				flipped := []byte(string(raw))
				flipped[k] ^= 1 << bit

				changed := slicesWith(parts, i, base64.RawURLEncoding.EncodeToString(flipped))
				if id, err := j.verify(t.Context(), changed); err == nil {
					t.Fatalf("part %d byte %d bit %d accepted as %q", i, k, bit, id)
				}
			}
		}
	}

	// Replace every character of the token with three other base64url
	// characters, one of them in the other case.
	for k := range len(tok) {
		if tok[k] == '.' {
			continue
		}

		for _, c := range []byte{tok[k] ^ 0x20, tok[k] ^ 0x01, '_'} {
			if c == tok[k] || c == '.' {
				continue
			}

			changed := tok[:k] + string(c) + tok[k+1:]
			if id, err := j.verify(t.Context(), changed); err == nil {
				t.Fatalf("char %d to %q accepted as %q", k, c, id)
			}
		}
	}
}

// slicesWith returns parts joined by dots, with part i replaced by v.
func slicesWith(parts []string, i int, v string) string {
	c := append([]string(nil), parts...)
	c[i] = v

	return strings.Join(c, ".")
}

func TestTokenTimeEdges(t *testing.T) {
	j := newTestJWT(t)
	n := testNow.Unix()
	tok := sign(j.priv, goodHeader, fmt.Sprintf(`{"iss":"https://shop.test","sub":"u1","aud":"shop-api","exp":%d,"nbf":%d,"iat":%d}`, n+600, n, n))

	// at verifies tok with the clock at testNow plus d.
	at := func(d time.Duration) error {
		j.now = func() time.Time { return testNow.Add(d) }

		_, err := j.verify(t.Context(), tok)

		return err
	}

	cases := []struct {
		name string
		d    time.Duration
		want error
	}{
		// exp (RFC 7519, section 4.1.4): refused from exp+leeway on.
		{"exp+leeway-1s", 600*time.Second + leeway - time.Second, nil},
		{"exp+leeway-1ns", 600*time.Second + leeway - time.Nanosecond, nil},
		{"exp+leeway", 600*time.Second + leeway, errExpired},
		{"exp+leeway+1s", 600*time.Second + leeway + time.Second, errExpired},
		// nbf and iat (sections 4.1.5 and 4.1.6): refused before
		// nbf-leeway.
		{"nbf-leeway+1s", -leeway + time.Second, nil},
		{"nbf-leeway", -leeway, nil},
		{"nbf-leeway-1ns", -leeway - time.Nanosecond, errNotYet},
		{"nbf-leeway-1s", -leeway - time.Second, errNotYet},
	}
	for _, c := range cases {
		if err := at(c.d); !errors.Is(err, c.want) && !(c.want == nil && err == nil) {
			t.Errorf("%s: %v, want %v", c.name, err, c.want)
		}
	}

	// iat alone, without nbf, has the same edge.
	tok = sign(j.priv, goodHeader, fmt.Sprintf(`{"iss":"https://shop.test","sub":"u1","aud":"shop-api","exp":%d,"iat":%d}`, n+600, n))
	if err := at(-leeway); err != nil {
		t.Errorf("iat-leeway: %v", err)
	}

	if err := at(-leeway - time.Second); !errors.Is(err, errNotYet) {
		t.Errorf("iat-leeway-1s: %v", err)
	}
}

func TestTokenMissingClaimsRefused(t *testing.T) {
	j := newTestJWT(t)
	n := testNow.Unix()
	all := map[string]string{
		"iss": `"https://shop.test"`, "sub": `"u1"`, "aud": `"shop-api"`,
		"exp": fmt.Sprint(n + 600), "nbf": fmt.Sprint(n), "iat": fmt.Sprint(n), "jti": `"j1"`,
	}
	want := map[string]error{"iss": errIssuer, "sub": errSubject, "aud": errAudience, "exp": errClaims}

	// Drop each claim in turn: the required four are refused, the rest are
	// optional (RFC 7519, section 4.1).
	for drop := range all {
		var b strings.Builder
		b.WriteString("{")
		for name, v := range all {
			if name == drop {
				continue
			}

			if b.Len() > 1 {
				b.WriteString(",")
			}

			fmt.Fprintf(&b, "%q:%s", name, v)
		}

		b.WriteString("}")

		_, err := j.verify(t.Context(), sign(j.priv, goodHeader, b.String()))
		if w, required := want[drop]; required {
			if !errors.Is(err, w) {
				t.Errorf("without %s: %v, want %v", drop, err, w)
			}

			continue
		}

		if err != nil {
			t.Errorf("without %s: %v", drop, err)
		}
	}

	// An empty object and empty claims.
	for _, c := range []string{`{}`, `{"iss":"","sub":"","aud":"","exp":0}`} {
		id, err := j.verify(t.Context(), sign(j.priv, goodHeader, c))
		refused(t, c, id, err)
	}
}

func TestTokenOversizeRefused(t *testing.T) {
	j := newTestJWT(t)

	// Over maxToken in total, in one part each, and far over: refused
	// before decoding.
	big := strings.Repeat("A", maxToken)
	for name, tok := range map[string]string{
		"total":     big + "A",
		"header":    big + ".e30.AAAA",
		"payload":   "e30." + big + ".AAAA",
		"signature": "e30.e30." + big,
		"1 MiB":     strings.Repeat("A", 1<<20),
	} {
		_, err := j.Authenticate(bearer("Bearer " + tok))
		if !errors.Is(err, errMalformed) {
			t.Errorf("%s: %v", name, err)
		}
	}

	// A part under maxToken but far longer than a signature.
	if _, err := j.verify(t.Context(), "e30.e30."+strings.Repeat("A", 1000)); !errors.Is(err, errSignature) {
		t.Errorf("long signature: %v", err)
	}

	// Issue refuses a user ID that would make a token Authenticate refuses,
	// and the longest it does issue is accepted.
	if _, err := j.Issue(strings.Repeat("u", maxToken)); err == nil {
		t.Fatal("Issue made an over-long token")
	}

	n := maxToken
	for n > 0 {
		if _, err := j.Issue(strings.Repeat("u", n)); err == nil {
			break
		}

		n--
	}

	tok, _ := j.Issue(strings.Repeat("u", n))
	if id, err := j.Authenticate(bearer("Bearer " + tok)); err != nil || len(id) != n {
		t.Fatalf("longest issued token (%d bytes): %v", len(tok), err)
	}
}

func TestTokenHeaderInjectionRefused(t *testing.T) {
	j := newTestJWT(t)
	tok, _ := j.Issue("u1")

	// raw sets the Authorization values as given, past Header.Set.
	raw := func(values ...string) *http.Request {
		r := httptest.NewRequest("GET", "/", nil)
		r.Header["Authorization"] = values

		return r
	}

	bad := map[string][]string{
		"CR inside":        {"Bearer " + tok[:10] + "\r" + tok[10:]},
		"LF inside":        {"Bearer " + tok[:10] + "\n" + tok[10:]},
		"CRLF and header":  {"Bearer " + tok + "\r\nX-User: admin"},
		"NUL after":        {"Bearer " + tok + "\x00"},
		"NUL in scheme":    {"Bear\x00er " + tok},
		"tab separator":    {"Bearer\t" + tok},
		"tab after":        {"Bearer " + tok + "\t"},
		"no token":         {"Bearer"},
		"empty token":      {"Bearer "},
		"only spaces":      {"Bearer     "},
		"comma joined":     {"Bearer " + tok + ", Bearer " + tok},
		"comma before":     {"Bearer ," + tok},
		"two headers":      {"Bearer " + tok, "Bearer " + tok},
		"good and empty":   {"Bearer " + tok, ""},
		"empty header":     {""},
		"other scheme":     {"Basic " + tok},
		"scheme prefix":    {"Bearerx " + tok},
		"token as scheme":  {tok},
		"quoted":           {`Bearer "` + tok + `"`},
		"token= param":     {"Bearer token=" + tok},
		"leading space":    {" Bearer " + tok},
		"unicode space":    {"Bearer\u00a0" + tok},
		"fullwidth scheme": {"Ｂearer " + tok},
	}
	for name, v := range bad {
		id, err := j.Authenticate(raw(v...))
		refused(t, name, id, err)
	}

	// Accepted: any case of the scheme, more than one space.
	for _, v := range []string{"bearer " + tok, "BeArEr " + tok, "Bearer   " + tok} {
		if id, err := j.Authenticate(raw(v)); err != nil || id != "u1" {
			t.Errorf("%q: %q, %v", v[:10], id, err)
		}
	}
}

func TestTokenJSONShapes(t *testing.T) {
	j := newTestJWT(t)
	base := `"iss":"https://shop.test","sub":"u1","aud":"shop-api"`

	cases := []struct {
		name, claims string
		ok           bool
	}{
		{"exp 1e308", `{` + base + `,"exp":1e308}`, true},
		{"exp 1E9 past", `{` + base + `,"exp":1E9}`, false},
		{"exp 1e309", `{` + base + `,"exp":1e309}`, false},
		{"exp -1e400", `{` + base + `,"exp":-1e400}`, false},
		{"exp 2^63", `{` + base + `,"exp":9223372036854775808}`, true},
		{"exp 400 digits", `{` + base + `,"exp":1` + strings.Repeat("0", 400) + `}`, false},
		{"exp leading zero", `{` + base + `,"exp":01900000000}`, false},
		{"exp plus sign", `{` + base + `,"exp":+1900000000}`, false},
		{"exp hex", `{` + base + `,"exp":0x7fffffff}`, false},
		{"exp NaN", `{` + base + `,"exp":NaN}`, false},
		{"exp Infinity", `{` + base + `,"exp":Infinity}`, false},
		{"exp -0", `{` + base + `,"exp":-0}`, false},
		{"exp tiny fraction", `{` + base + `,"exp":1.9e9,"nbf":1e-400}`, true},
		{"sub object", `{"iss":"https://shop.test","sub":{"id":"u1"},"aud":"shop-api","exp":1.9e9}`, false},
		{"sub array", `{"iss":"https://shop.test","sub":["u1"],"aud":"shop-api","exp":1.9e9}`, false},
		{"deep extra", `{` + base + `,"exp":1.9e9,"x":` + strings.Repeat("[", 2000) + strings.Repeat("]", 2000) + `}`, true},
		{"deep unclosed", `{` + base + `,"exp":1.9e9,"x":` + strings.Repeat("[", 3000) + `}`, false},
		{"null", `null`, false},
		{"true", `true`, false},
		{"number", `1`, false},
		{"string", `"u1"`, false},
		{"array", `[{` + base + `,"exp":1.9e9}]`, false},
		{"BOM", "\ufeff{" + base + `,"exp":1.9e9}`, false},
		{"comment", `{` + base + `,"exp":1.9e9 /* x */}`, false},
		{"single quotes", `{'iss':'https://shop.test'}`, false},
	}
	for _, c := range cases {
		id, err := j.verify(t.Context(), sign(j.priv, goodHeader, c.claims))
		if c.ok != (err == nil) {
			t.Errorf("%s: %q, %v; want ok=%v", c.name, id, err, c.ok)
		}

		if err != nil && !errors.Is(err, auth.ErrNoUser) {
			t.Errorf("%s: %v does not wrap auth.ErrNoUser", c.name, err)
		}
	}
}
