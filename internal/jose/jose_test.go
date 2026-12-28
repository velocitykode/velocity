package jose

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"errors"
	"io"
	"math/big"
	"strings"
	"testing"
	"time"
)

// now is the tests' clock.
var now = time.Unix(1_800_000_000, 0)

// keys holds one key of each algorithm.
type keys struct {
	ed  ed25519.PrivateKey
	rsa *rsa.PrivateKey
	ec  *ecdsa.PrivateKey
}

// newKeys makes one key of each algorithm.
func newKeys(t *testing.T) keys {
	t.Helper()
	_, ed, _ := ed25519.GenerateKey(rand.Reader)
	rk, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}

	ek, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)

	return keys{ed, rk, ek}
}

// public returns the verification keys of k, each with its kid.
func (k keys) public() []Key {
	return []Key{
		{ID: "ed", Alg: EdDSA, Public: k.ed.Public()},
		{ID: "rsa", Alg: RS256, Public: &k.rsa.PublicKey},
		{ID: "ec", Alg: ES256, Public: &k.ec.PublicKey},
	}
}

// rules returns rules that take any of ks for the kid they name.
func rules(ks []Key) Rules {
	return Rules{
		Keys: func(kid string) ([]Key, error) {
			var out []Key
			for _, k := range ks {
				if kid == "" || k.ID == kid {
					out = append(out, k)
				}
			}

			return out, nil
		},
		Issuer:   "https://as.test",
		Audience: "https://api.test/mcp",
		Leeway:   30 * time.Second,
		Now:      func() time.Time { return now },
		Access:   true,
	}
}

// claims are the claims the tests sign by default.
func claims(extra map[string]any) map[string]any {
	c := map[string]any{
		"iss": "https://as.test", "sub": "u1", "aud": "https://api.test/mcp",
		"exp": now.Add(time.Minute).Unix(), "iat": now.Unix(), "nbf": now.Unix(),
		"jti": "t1", "client_id": "c1", "scope": "a b", "sid": "g1",
	}
	for k, v := range extra {
		if v == nil {
			delete(c, k)
			continue
		}

		c[k] = v
	}

	return c
}

// rawSign signs header and payload JSON as given with the Ed25519 key.
func rawSign(key ed25519.PrivateKey, header, payload string) string {
	input := b64.EncodeToString([]byte(header)) + "." + b64.EncodeToString([]byte(payload))

	return input + "." + b64.EncodeToString(ed25519.Sign(key, []byte(input)))
}

// TestEachAlg checks a token of each algorithm verifies, with its claims,
// by kid and with no kid.
func TestEachAlg(t *testing.T) {
	k := newKeys(t)
	r := rules(k.public())
	for kid, key := range map[string]crypto.Signer{"ed": k.ed, "rsa": k.rsa, "ec": k.ec} {
		for _, id := range []string{kid, ""} {
			tok, err := Sign(key, id, "at+jwt", claims(nil))
			if err != nil {
				t.Fatal(err)
			}

			r.Types = []string{"at+jwt"}
			c, err := Verify(tok, r)
			want := Claims{Issuer: "https://as.test", Subject: "u1", ID: "t1", Expiry: now.Add(time.Minute), IssuedAt: now, ClientID: "c1", Scope: "a b", Grant: "g1"}
			if err != nil || c != want {
				t.Errorf("%s kid %q = %+v, %v", kid, id, c, err)
			}
		}
	}
}

// TestWrongKey checks a key of another alg, a key the token did not sign,
// a key whose type does not fit its alg, short RSA and an EC key off P-256
// verify nothing.
func TestWrongKey(t *testing.T) {
	k := newKeys(t)
	other := newKeys(t)
	tok, _ := Sign(k.rsa, "", "", claims(nil))

	// Another key of the same alg: bad signature.
	if _, err := Verify(tok, rules(other.public())); !errors.Is(err, ErrSignature) {
		t.Errorf("other key = %v", err)
	}

	// The right key under another alg's name: the header names the wrong
	// alg for it.
	if _, err := Verify(tok, rules([]Key{{Alg: ES256, Public: &k.rsa.PublicKey}})); !errors.Is(err, ErrSignature) {
		t.Errorf("rsa key as ES256 = %v", err)
	}

	rs := rawSign(k.ed, `{"alg":"HS256"}`, `{}`)
	if _, err := Verify(rs, rules(k.public())); !errors.Is(err, ErrHeader) {
		t.Errorf("HS256 signed by the Ed25519 key = %v", err)
	}

	// Key types that do not fit their alg, or a wrong size.
	ed, _ := Sign(k.ed, "", "", claims(nil))
	ec, _ := Sign(k.ec, "", "", claims(nil))
	for name, tc := range map[string]struct {
		tok string
		key Key
	}{
		"ed key as RS256":  {ed, Key{Alg: EdDSA, Public: ed25519.PublicKey(make([]byte, 31))}},
		"ed type as RS256": {tok, Key{Alg: RS256, Public: k.ed.Public()}},
		"rsa as EdDSA":     {ed, Key{Alg: EdDSA, Public: &k.rsa.PublicKey}},
		"ec as EdDSA":      {ed, Key{Alg: EdDSA, Public: &k.ec.PublicKey}},
		"unknown type":     {ed, Key{Alg: EdDSA, Public: "key"}},
		"ec P-384":         {ec, Key{Alg: ES256, Public: &mustEC(t, elliptic.P384()).PublicKey}},
	} {
		if _, err := Verify(tc.tok, rules([]Key{tc.key})); !errors.Is(err, ErrSignature) {
			t.Errorf("%s = %v", name, err)
		}
	}

	// RSA under 2048 bits verifies nothing, even its own signature.
	small, err := rsa.GenerateKey(rand.Reader, 2047)
	if err != nil {
		t.Fatal(err)
	}

	st, _ := Sign(small, "", "", claims(nil))
	if _, err := Verify(st, rules([]Key{{Alg: RS256, Public: &small.PublicKey}})); !errors.Is(err, ErrSignature) {
		t.Errorf("RSA 2047 = %v", err)
	}

	// An ES256 signature of the wrong length.
	cut := ec[:strings.LastIndexByte(ec, '.')+1] + b64.EncodeToString(make([]byte, 63))
	if _, err := Verify(cut, rules(k.public())); !errors.Is(err, ErrSignature) {
		t.Errorf("short ES256 = %v", err)
	}

	// The Keys func's error comes back as it is.
	bad := errors.New("keys down")
	if _, err := Verify(ed, Rules{Keys: func(string) ([]Key, error) { return nil, bad }}); err != bad {
		t.Errorf("keys error = %v", err)
	}
}

// mustEC makes an EC key on curve.
func mustEC(t *testing.T, curve elliptic.Curve) *ecdsa.PrivateKey {
	t.Helper()
	k, err := ecdsa.GenerateKey(curve, rand.Reader)
	if err != nil {
		t.Fatal(err)
	}

	return k
}

// TestMalformed checks the token's shape is refused before any key.
func TestMalformed(t *testing.T) {
	k := newKeys(t)
	r := rules(k.public())
	for name, tok := range map[string]string{
		"long":       strings.Repeat("A", MaxToken+1),
		"two parts":  "e30.e30",
		"four parts": "e30.e30.AA.AA",
		"empty part": "e30..AAAA",
		"padding":    "e30=.e30.AAAA",
		"newline":    "e30.e3\n0.AAAA",
		"not base64": "e30.e30.!!!!",
	} {
		if _, err := Verify(tok, r); !errors.Is(err, ErrMalformed) {
			t.Errorf("%s = %v", name, err)
		}

		if _, err := Peek(tok); !errors.Is(err, ErrMalformed) {
			t.Errorf("peek %s = %v", name, err)
		}
	}
}

// TestHeader checks each refused header member, kid and typ.
func TestHeader(t *testing.T) {
	k := newKeys(t)
	r := rules(k.public())
	body := `{"iss":"https://as.test","sub":"u1","aud":"https://api.test/mcp","exp":1800000060}`
	for _, h := range []string{
		`{"alg":"EdDSA","crit":["x"]}`,
		`{"alg":"EdDSA","jku":"https://x"}`,
		`{"alg":"EdDSA","jwk":{}}`,
		`{"alg":"EdDSA","x5u":"https://x"}`,
		`{"alg":"EdDSA","x5c":[]}`,
		`{"alg":"EdDSA","cty":"JWT"}`,
		`{"alg":"EdDSA","kid":1}`,
		`{"alg":"EdDSA","typ":"at+jwt"}`,
		`{"alg":"EdDSA","typ":1}`,
		`{"alg":"EdDSA","alg":"EdDSA"}`,
		`{"alg":"none"}`,
		`[]`,
	} {
		if _, err := Verify(rawSign(k.ed, h, body), r); !errors.Is(err, ErrHeader) {
			t.Errorf("%s = %v", h, err)
		}
	}

	// typ: the default list, either case, or none; Types replaces it, ""
	// for none.
	for _, h := range []string{`{"alg":"EdDSA"}`, `{"alg":"EdDSA","typ":"jwt"}`, `{"alg":"EdDSA","typ":"application/JWT"}`} {
		if _, err := Verify(rawSign(k.ed, h, body), r); err != nil {
			t.Errorf("%s = %v", h, err)
		}
	}

	r.Types = []string{"at+jwt"}
	if _, err := Verify(rawSign(k.ed, `{"alg":"EdDSA"}`, body), r); !errors.Is(err, ErrHeader) {
		t.Errorf("no typ with Types = %v", err)
	}

	r.Types = []string{"at+jwt", ""}
	if _, err := Verify(rawSign(k.ed, `{"alg":"EdDSA"}`, body), r); err != nil {
		t.Errorf("no typ with Types and \"\" = %v", err)
	}

	// A kid picks its keys: an unknown one has none.
	if _, err := Verify(rawSign(k.ed, `{"alg":"EdDSA","kid":"rsa"}`, body), rules(k.public())); !errors.Is(err, ErrSignature) {
		t.Errorf("kid of another key = %v", err)
	}
}

// TestClaims checks every claim path and the leeway.
func TestClaims(t *testing.T) {
	k := newKeys(t)
	r := rules(k.public())
	for name, tc := range map[string]struct {
		extra map[string]any
		err   error
	}{
		"aud array":        {map[string]any{"aud": []string{"x", "https://api.test/mcp"}}, nil},
		"exp in leeway":    {map[string]any{"exp": now.Add(-29 * time.Second).Unix()}, nil},
		"nbf in leeway":    {map[string]any{"nbf": now.Add(29 * time.Second).Unix()}, nil},
		"fraction":         {map[string]any{"exp": float64(now.Unix()) + 60.5}, nil},
		"no optional":      {map[string]any{"nbf": nil, "iat": nil, "jti": nil, "client_id": nil, "scope": nil, "sid": nil}, nil},
		"wrong iss":        {map[string]any{"iss": "https://other.test"}, ErrIssuer},
		"no iss":           {map[string]any{"iss": nil}, ErrIssuer},
		"wrong aud":        {map[string]any{"aud": "https://other.test"}, ErrAudience},
		"aud array miss":   {map[string]any{"aud": []string{"x"}}, ErrAudience},
		"aud array number": {map[string]any{"aud": []any{"https://api.test/mcp", 1}}, ErrClaims},
		"aud number":       {map[string]any{"aud": 1}, ErrAudience},
		"no aud":           {map[string]any{"aud": nil}, ErrAudience},
		"expired":          {map[string]any{"exp": now.Add(-30 * time.Second).Unix()}, ErrExpired},
		"no exp":           {map[string]any{"exp": nil}, ErrClaims},
		"exp string":       {map[string]any{"exp": "1"}, ErrClaims},
		"exp huge":         {map[string]any{"exp": 1e300}, nil},
		"nbf future":       {map[string]any{"nbf": now.Add(31 * time.Second).Unix()}, ErrNotYet},
		"iat future":       {map[string]any{"iat": now.Add(31 * time.Second).Unix()}, ErrNotYet},
		"iat string":       {map[string]any{"iat": "x"}, ErrClaims},
		"jti number":       {map[string]any{"jti": 1}, ErrClaims},
		"scope array":      {map[string]any{"scope": []string{"a"}}, ErrClaims},
		"client_id number": {map[string]any{"client_id": 1}, ErrClaims},
		"sid null":         {map[string]any{"sid": false}, ErrClaims},
		"no sub":           {map[string]any{"sub": nil}, ErrSubject},
		"empty sub":        {map[string]any{"sub": ""}, ErrSubject},
	} {
		tok, err := Sign(k.ed, "", "", claims(tc.extra))
		if err != nil {
			t.Fatal(err)
		}

		if _, err := Verify(tok, r); !errors.Is(err, tc.err) || (tc.err == nil) != (err == nil) {
			t.Errorf("%s = %v, want %v", name, err, tc.err)
		}
	}

	// A claims object that is not one, or repeats a name.
	for _, body := range []string{`[]`, `{"sub":"a","sub":"b"}`, `{"iss":"https://as.test","aud":"https://api.test/mcp","exp":1e999}`} {
		if _, err := Verify(rawSign(k.ed, `{"alg":"EdDSA"}`, body), r); !errors.Is(err, ErrToken) {
			t.Errorf("%s = %v", body, err)
		}
	}

	// Without Access, client_id, scope and sid are ignored.
	r.Access = false
	tok, _ := Sign(k.ed, "", "", claims(map[string]any{"scope": []string{"a"}}))
	if c, err := Verify(tok, r); err != nil || c.Scope != "" || c.ClientID != "" || c.Grant != "" {
		t.Errorf("not access = %+v, %v", c, err)
	}

	// A nil clock is the time now: a token that ended long ago is refused.
	r.Now = nil
	if _, err := Verify(tok, r); !errors.Is(err, ErrToken) {
		t.Errorf("nil clock = %v", err)
	}
}

// TestPeek checks Peek reads alg, kid and iss without a signature check,
// and refuses a header or payload that is not an object.
func TestPeek(t *testing.T) {
	k := newKeys(t)
	tok, _ := Sign(k.rsa, "rsa", "at+jwt", claims(nil))
	if h, err := Peek(tok); err != nil || h != (Head{Alg: RS256, Kid: "rsa", Issuer: "https://as.test"}) {
		t.Errorf("peek = %+v, %v", h, err)
	}

	if _, err := Peek(rawSign(k.ed, `[]`, `{}`)); !errors.Is(err, ErrHeader) {
		t.Errorf("header array = %v", err)
	}

	if _, err := Peek(rawSign(k.ed, `{}`, `[]`)); !errors.Is(err, ErrClaims) {
		t.Errorf("claims array = %v", err)
	}
}

// TestSign checks Sign's header and its refusals.
func TestSign(t *testing.T) {
	k := newKeys(t)

	// The header is alg, then typ and kid when set.
	tok, _ := Sign(k.ed, "", "JWT", map[string]string{"sub": "u1"})
	if h, _, _ := strings.Cut(tok, "."); h != b64.EncodeToString([]byte(`{"alg":"EdDSA","typ":"JWT"}`)) {
		t.Errorf("header = %s", h)
	}

	tok, _ = Sign(k.ec, "k1", "", map[string]string{})
	if h, _, _ := strings.Cut(tok, "."); h != b64.EncodeToString([]byte(`{"alg":"ES256","kid":"k1"}`)) {
		t.Errorf("header = %s", h)
	}

	// Keys it cannot sign with, claims that do not encode, a token too long.
	if _, err := Sign(mustEC(t, elliptic.P384()), "", "", nil); err == nil {
		t.Error("signed with P-384")
	}

	if _, err := Sign(otherSigner{}, "", "", nil); err == nil {
		t.Error("signed with an unknown key")
	}

	if _, err := Sign(k.ed, "", "", func() {}); err == nil {
		t.Error("signed a func")
	}

	if _, err := Sign(k.ed, "", "", map[string]string{"x": strings.Repeat("a", MaxToken)}); err == nil {
		t.Error("signed a token too long")
	}

	// A failed signer is the error.
	if _, err := Sign(&rsa.PrivateKey{N: k.rsa.N, E: 3}, "", "", map[string]string{}); err == nil {
		t.Error("signed with a broken RSA key")
	}

	if _, err := Sign(&ecdsa.PrivateKey{PublicKey: k.ec.PublicKey, D: big.NewInt(0)}, "", "", map[string]string{}); err == nil {
		t.Error("signed with a broken EC key")
	}
}

// otherSigner is a crypto.Signer Sign does not know.
type otherSigner struct{}

func (otherSigner) Public() crypto.PublicKey { return nil }

func (otherSigner) Sign(_ io.Reader, d []byte, _ crypto.SignerOpts) ([]byte, error) {
	s := sha256.Sum256(d)

	return s[:], nil
}
