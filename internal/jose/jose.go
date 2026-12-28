// Package jose checks and signs compact JWTs for auth/jwt and oauth: one
// parser, one set of header and claim rules (RFC 7515, RFC 7519, RFC 8725).
package jose

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"math"
	"math/big"
	"slices"
	"strconv"
	"strings"
	"time"
)

// The algorithms a key may be used with. Each key is used with one of them
// (RFC 8725, section 3.1).
const (
	EdDSA = "EdDSA"
	RS256 = "RS256"
	ES256 = "ES256"
)

// MaxToken is the longest token, in bytes, Verify reads and Sign makes.
const MaxToken = 8 << 10

// MinRSABits is the smallest RSA modulus Verify takes (RFC 7518, section
// 3.3).
const MinRSABits = 2048

// ErrToken is the error every refusal wraps; each reason below wraps it.
var ErrToken = errors.New("jose: refused token")

// The reasons Verify refuses a token.
var (
	ErrMalformed = fmt.Errorf("%w: malformed token", ErrToken)
	ErrSignature = fmt.Errorf("%w: bad signature", ErrToken)
	ErrHeader    = fmt.Errorf("%w: bad header", ErrToken)
	ErrClaims    = fmt.Errorf("%w: bad claims", ErrToken)
	ErrExpired   = fmt.Errorf("%w: token expired", ErrToken)
	ErrNotYet    = fmt.Errorf("%w: token not valid yet", ErrToken)
	ErrIssuer    = fmt.Errorf("%w: wrong issuer", ErrToken)
	ErrAudience  = fmt.Errorf("%w: wrong audience", ErrToken)
	ErrSubject   = fmt.Errorf("%w: no subject", ErrToken)
)

// b64 is the token's base64url without padding (RFC 7515, section 2).
var b64 = base64.RawURLEncoding.Strict()

// Key is one verification key and the one algorithm it is used with.
type Key struct {
	// ID is the key's kid, as a JWKS names it.
	ID string
	// Alg is EdDSA, RS256 or ES256.
	Alg string
	// Public is an ed25519.PublicKey, *rsa.PublicKey or *ecdsa.PublicKey
	// on P-256.
	Public crypto.PublicKey
}

// Rules are what a token must meet.
type Rules struct {
	// Keys returns the keys that may have signed a token with header kid,
	// "" for none; a key whose Alg is not the token's is skipped. It may
	// fetch, so it takes no lock.
	Keys func(kid string) ([]Key, error)
	// Types are the typ values accepted, compared without case, "" for a
	// token with none; nil accepts JWT, application/jwt and none.
	Types []string
	// Issuer must equal iss; Audience must be in aud.
	Issuer, Audience string
	// Leeway is the clock skew allowed on exp, nbf and iat.
	Leeway time.Duration
	// Now is the clock; nil is time.Now.
	Now func() time.Time
	// Access reads client_id, scope and sid, refusing a token where one is
	// not a string (RFC 9068, section 2.2); else they are ignored.
	Access bool
}

// Claims are the registered claims and the members oauth reads.
type Claims struct {
	// Issuer, Subject and ID are iss, sub and jti.
	Issuer, Subject, ID string
	// Expiry is exp; IssuedAt is iat, zero when absent.
	Expiry, IssuedAt time.Time
	// ClientID and Scope are client_id and scope (RFC 9068, section 2.2);
	// Grant is sid. Each is "" when absent.
	ClientID, Scope, Grant string
}

// Head is what a token's header and iss say before its signature is
// checked: only to pick the keys and rules to check it with.
type Head struct {
	Alg, Kid, Issuer string
}

// Peek returns the token's alg, kid and iss, unchecked, so a caller can
// refuse a token by its shape before it fetches any key.
func Peek(token string) (Head, error) {
	// Split and decode the header and payload.
	hb, pb, _, _, err := split(token)
	if err != nil {
		return Head{}, err
	}

	// Read alg and kid, then iss.
	var h header
	if json.Unmarshal(hb, &h) != nil {
		return Head{}, ErrHeader
	}

	var c tokenClaims
	if json.Unmarshal(pb, &c) != nil {
		return Head{}, ErrClaims
	}

	alg, _ := stringValue(h.Alg)
	kid, _ := stringValue(h.Kid)
	iss, _ := stringValue(c.Iss)

	return Head{Alg: alg, Kid: kid, Issuer: iss}, nil
}

// Verify checks token against rules and returns its claims. The signature
// is checked before any claim is read, so only text a key signed is
// parsed past its header.
func Verify(token string, rules Rules) (Claims, error) {
	// Split and decode the three parts.
	hb, pb, sig, input, err := split(token)
	if err != nil {
		return Claims{}, err
	}

	// Take the keys for the header's kid, then check the signature by a
	// key of its alg; a header that does not parse names no kid.
	var h header
	herr := json.Unmarshal(hb, &h)
	kid, _ := stringValue(h.Kid)
	keys, err := rules.Keys(kid)
	if err != nil {
		return Claims{}, err
	}

	alg, _ := stringValue(h.Alg)
	if err := verified(keys, alg, input, sig); err != nil {
		return Claims{}, err
	}

	if herr != nil {
		return Claims{}, ErrHeader
	}

	// Check the header, then the claims.
	if err := checkHeader(h, rules.Types); err != nil {
		return Claims{}, err
	}

	return checkClaims(pb, rules)
}

// split returns the decoded header, payload and signature of token, and
// the signed input, header.payload (RFC 7515, section 7.1).
func split(token string) (hb, pb, sig []byte, input string, err error) {
	// Refuse a long token before decoding it.
	if len(token) > MaxToken {
		return nil, nil, nil, "", ErrMalformed
	}

	// Split the three parts.
	h, rest, _ := strings.Cut(token, ".")
	p, s, ok := strings.Cut(rest, ".")
	if !ok || strings.Contains(s, ".") {
		return nil, nil, nil, "", ErrMalformed
	}

	// Decode each part: base64url, no padding, no whitespace.
	hb, err1 := decode(h)
	pb, err2 := decode(p)
	sig, err3 := decode(s)
	if errors.Join(err1, err2, err3) != nil {
		return nil, nil, nil, "", ErrMalformed
	}

	return hb, pb, sig, token[:len(h)+1+len(p)], nil
}

// decode returns the bytes of one base64url part. It refuses an empty part,
// padding, and any byte outside the base64url alphabet: b64 refuses all but
// the CR and LF it would skip, so those are refused first.
func decode(s string) ([]byte, error) {
	if s == "" || strings.ContainsAny(s, "\r\n") {
		return nil, ErrMalformed
	}

	return b64.DecodeString(s)
}

// verified returns nil when one of keys of alg signed input with sig. A
// signature one of keys made under another alg, such as none or HS256
// named in the header, is ErrHeader; any other, ErrSignature.
func verified(keys []Key, alg, input string, sig []byte) error {
	for _, k := range keys {
		if k.Alg == alg && verifyOne(k, input, sig) {
			return nil
		}
	}

	for _, k := range keys {
		if k.Alg != alg && verifyOne(k, input, sig) {
			return ErrHeader
		}
	}

	return ErrSignature
}

// verifyOne reports whether k signed input with sig. A key whose type does
// not fit its Alg, an RSA key under MinRSABits or an EC key off P-256
// verifies nothing.
func verifyOne(k Key, input string, sig []byte) bool {
	switch pub := k.Public.(type) {
	case ed25519.PublicKey:
		return k.Alg == EdDSA && len(pub) == ed25519.PublicKeySize && len(sig) == ed25519.SignatureSize && ed25519.Verify(pub, []byte(input), sig)
	case *rsa.PublicKey:
		sum := sha256.Sum256([]byte(input))
		return k.Alg == RS256 && pub.N.BitLen() >= MinRSABits && rsa.VerifyPKCS1v15(pub, crypto.SHA256, sum[:], sig) == nil
	case *ecdsa.PublicKey:
		// The signature is R and S, 32 bytes each (RFC 7518, section 3.4).
		if k.Alg != ES256 || pub.Curve != elliptic.P256() || len(sig) != 64 {
			return false
		}

		sum := sha256.Sum256([]byte(input))
		r, s := new(big.Int).SetBytes(sig[:32]), new(big.Int).SetBytes(sig[32:])

		return ecdsa.Verify(pub, sum[:], r, s)
	}

	return false
}

// header holds the header members Verify reads. Other names are ignored
// (RFC 7515, section 4).
type header struct {
	Alg jsontext.Value `json:"alg"`
	Kid jsontext.Value `json:"kid"`
	Typ jsontext.Value `json:"typ"`
	// Refused when present: critical extensions (RFC 7515, section 4.1.11),
	// a key or key URL carried in the token (RFC 8725, section 3.10), and
	// nested tokens (RFC 7519, section 5.2).
	Crit jsontext.Value `json:"crit"`
	Jku  jsontext.Value `json:"jku"`
	Jwk  jsontext.Value `json:"jwk"`
	X5u  jsontext.Value `json:"x5u"`
	X5c  jsontext.Value `json:"x5c"`
	Cty  jsontext.Value `json:"cty"`
}

// checkHeader checks typ against types and refuses the members header
// lists as refused. alg was matched to a key already, so it is never none.
func checkHeader(h header, types []string) error {
	// kid is optional, a string when present (RFC 7515, section 4.1.4).
	if _, err := stringValue(h.Kid); h.Kid != nil && err != nil {
		return ErrHeader
	}

	// typ is optional, but one of types when present, compared without
	// case (RFC 7515, section 4.1.9).
	if h.Typ != nil {
		t, err := stringValue(h.Typ)
		if types == nil {
			types = []string{"JWT", "application/jwt"}
		}

		if err != nil || !slices.ContainsFunc(types, func(v string) bool { return strings.EqualFold(v, t) }) {
			return ErrHeader
		}
	} else if types != nil && !slices.Contains(types, "") {
		return ErrHeader
	}

	// Refuse the members header lists as refused.
	for _, v := range []jsontext.Value{h.Crit, h.Jku, h.Jwk, h.X5u, h.X5c, h.Cty} {
		if v != nil {
			return ErrHeader
		}
	}

	return nil
}

// tokenClaims holds the claims as they came (RFC 7519, section 4.1; RFC
// 9068, section 2.2). Other names are ignored.
type tokenClaims struct {
	Iss      jsontext.Value `json:"iss"`
	Sub      jsontext.Value `json:"sub"`
	Aud      jsontext.Value `json:"aud"`
	Exp      jsontext.Value `json:"exp"`
	Nbf      jsontext.Value `json:"nbf"`
	Iat      jsontext.Value `json:"iat"`
	Jti      jsontext.Value `json:"jti"`
	ClientID jsontext.Value `json:"client_id"`
	Scope    jsontext.Value `json:"scope"`
	Sid      jsontext.Value `json:"sid"`
}

// checkClaims checks the claims against rules and returns them. The JSON
// must be one object with no repeated name (RFC 7519, section 4).
func checkClaims(data []byte, rules Rules) (Claims, error) {
	// Read the claims.
	var c tokenClaims
	if json.Unmarshal(data, &c) != nil {
		return Claims{}, ErrClaims
	}

	// iss must equal the rules' issuer (section 4.1.1).
	if iss, err := stringValue(c.Iss); err != nil || iss != rules.Issuer {
		return Claims{}, ErrIssuer
	}

	// aud is a string or an array of strings, and must hold the audience
	// (section 4.1.3).
	if err := checkAudience(c.Aud, rules.Audience); err != nil {
		return Claims{}, err
	}

	// exp is required, and the time must be before it (section 4.1.4).
	now := time.Now
	if rules.Now != nil {
		now = rules.Now
	}

	at := now()
	exp, err := numericDate(c.Exp)
	if err != nil {
		return Claims{}, ErrClaims
	}

	if !at.Before(exp.Add(rules.Leeway)) {
		return Claims{}, ErrExpired
	}

	// nbf (section 4.1.5) and iat (section 4.1.6) are optional; the time
	// must not be before either, so a token issued in the future is refused.
	var iat time.Time
	for i, raw := range []jsontext.Value{c.Nbf, c.Iat} {
		if raw == nil {
			continue
		}

		t, err := numericDate(raw)
		if err != nil {
			return Claims{}, ErrClaims
		}

		if at.Add(rules.Leeway).Before(t) {
			return Claims{}, ErrNotYet
		}

		if i == 1 {
			iat = t
		}
	}

	// jti, and for an access token client_id, scope and sid, are optional,
	// strings when present.
	var opt [4]string
	for i, raw := range []jsontext.Value{c.Jti, c.ClientID, c.Scope, c.Sid} {
		if raw == nil || i > 0 && !rules.Access {
			continue
		}

		if opt[i], err = stringValue(raw); err != nil {
			return Claims{}, ErrClaims
		}
	}

	// sub is required and not empty (section 4.1.2).
	sub, err := stringValue(c.Sub)
	if err != nil || sub == "" {
		return Claims{}, ErrSubject
	}

	return Claims{Issuer: rules.Issuer, Subject: sub, ID: opt[0], Expiry: exp, IssuedAt: iat, ClientID: opt[1], Scope: opt[2], Grant: opt[3]}, nil
}

// checkAudience checks the aud claim holds aud.
func checkAudience(raw jsontext.Value, aud string) error {
	// A single string.
	if s, err := stringValue(raw); err == nil {
		if s != aud {
			return ErrAudience
		}

		return nil
	}

	// Or an array of strings, one of them the audience.
	var list []jsontext.Value
	if len(raw) == 0 || raw[0] != '[' || json.Unmarshal(raw, &list) != nil {
		return ErrAudience
	}

	found := false
	for _, item := range list {
		s, err := stringValue(item)
		if err != nil {
			return ErrClaims
		}

		found = found || s == aud
	}

	if !found {
		return ErrAudience
	}

	return nil
}

// stringValue returns raw as a string. It refuses a missing value, null and
// any other JSON type.
func stringValue(raw jsontext.Value) (string, error) {
	var s string
	if len(raw) == 0 || raw[0] != '"' || json.Unmarshal(raw, &s) != nil {
		return "", ErrClaims
	}

	return s, nil
}

// maxDate bounds a NumericDate, in seconds either side of the epoch: about
// 31 million years, far inside what time.Time holds.
const maxDate = 1e15

// numericDate returns a NumericDate claim as a time (RFC 7519, section 2).
func numericDate(raw jsontext.Value) (time.Time, error) {
	// Take only a JSON number: raw is valid JSON, so a value that starts
	// with a digit or "-" is one. A missing value, null, any other type and
	// a number out of float64 range are refused.
	if len(raw) == 0 || (raw[0] != '-' && (raw[0] < '0' || raw[0] > '9')) {
		return time.Time{}, ErrClaims
	}

	f, err := strconv.ParseFloat(string(raw), 64)
	if err != nil {
		return time.Time{}, ErrClaims
	}

	// Clamp to maxDate either way, then split whole seconds, which convert
	// exactly, and nanoseconds; fractions are allowed.
	f = min(max(f, -maxDate), maxDate)
	sec := math.Floor(f)

	return time.Unix(int64(sec), int64((f-sec)*1e9)), nil
}

// signHeader is the header Sign writes, in this order.
type signHeader struct {
	Alg string `json:"alg"`
	Typ string `json:"typ,omitzero"`
	Kid string `json:"kid,omitzero"`
}

// Sign returns a compact JWT of claims, a value that encodes as a JSON
// object, with typ and kid in its header, "" for none, signed by key: an
// ed25519.PrivateKey (EdDSA), *rsa.PrivateKey (RS256) or *ecdsa.PrivateKey
// on P-256 (ES256). It fails past MaxToken.
func Sign(key crypto.Signer, kid, typ string, claims any) (string, error) {
	// Pick the algorithm by the key.
	var alg string
	switch k := key.(type) {
	case ed25519.PrivateKey:
		alg = EdDSA
	case *rsa.PrivateKey:
		alg = RS256
	case *ecdsa.PrivateKey:
		if k.Curve != elliptic.P256() {
			return "", errors.New("jose: Sign takes ECDSA keys on P-256 only")
		}

		alg = ES256
	default:
		return "", fmt.Errorf("jose: Sign cannot sign with a %T", key)
	}

	// Encode the header and claims.
	hb, _ := json.Marshal(signHeader{alg, typ, kid})
	pb, err := json.Marshal(claims)
	if err != nil {
		return "", err
	}

	input := b64.EncodeToString(hb) + "." + b64.EncodeToString(pb)

	// Sign header.payload (RFC 7515, section 5.1).
	var sig []byte
	switch k := key.(type) {
	case ed25519.PrivateKey:
		sig = ed25519.Sign(k, []byte(input))
	case *rsa.PrivateKey:
		sum := sha256.Sum256([]byte(input))
		if sig, err = rsa.SignPKCS1v15(nil, k, crypto.SHA256, sum[:]); err != nil {
			return "", err
		}
	case *ecdsa.PrivateKey:
		sum := sha256.Sum256([]byte(input))
		r, s, err := ecdsa.Sign(rand.Reader, k, sum[:])
		if err != nil {
			return "", err
		}

		sig = make([]byte, 64)
		r.FillBytes(sig[:32])
		s.FillBytes(sig[32:])
	}

	// Refuse a token Verify would refuse as too long.
	token := input + "." + b64.EncodeToString(sig)
	if len(token) > MaxToken {
		return "", fmt.Errorf("jose: token longer than %d bytes", MaxToken)
	}

	return token, nil
}
