// Package jwt is the auth driver that reads "Authorization: Bearer" tokens,
// signed with EdDSA over Ed25519. Build one with New and pass it to
// auth.Middleware:
//
//	tokens, err := jwt.New(jwt.Config{Key: cfg.JWTKey, Issuer: "shop", Audience: "shop-api", TTL: 15 * time.Minute})
//	api.Use(auth.Middleware(tokens))
//	token, err := tokens.Issue(userID)
package jwt

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
	"unicode"

	"go.vel.build/velocity/auth"
	"go.vel.build/velocity/config"
	"go.vel.build/velocity/internal/authctx"
	"go.vel.build/velocity/internal/httphead"
	"go.vel.build/velocity/internal/jose"
)

// maxToken is the longest token, in bytes, Authenticate reads: jose refuses
// a longer one before it is decoded.
const maxToken = jose.MaxToken

// maxTTL is the longest TTL New takes: a token cannot be revoked, so it
// must end.
const maxTTL = 24 * time.Hour

// leeway is the clock skew allowed on exp, nbf and iat. RFC 7519, section
// 4.1.4, says it should be small, "usually no more than a few minutes".
const leeway = 30 * time.Second

// The reasons Authenticate refuses a token. Each wraps auth.ErrNoUser.
var (
	errMalformed = fmt.Errorf("%w: malformed token", auth.ErrNoUser)
	errSignature = fmt.Errorf("%w: bad signature", auth.ErrNoUser)
	errHeader    = fmt.Errorf("%w: bad header", auth.ErrNoUser)
	errClaims    = fmt.Errorf("%w: bad claims", auth.ErrNoUser)
	errExpired   = fmt.Errorf("%w: token expired", auth.ErrNoUser)
	errNotYet    = fmt.Errorf("%w: token not valid yet", auth.ErrNoUser)
	errIssuer    = fmt.Errorf("%w: wrong issuer", auth.ErrNoUser)
	errAudience  = fmt.Errorf("%w: wrong audience", auth.ErrNoUser)
	errSubject   = fmt.Errorf("%w: no subject", auth.ErrNoUser)
)

// Config is the JWT driver's settings.
type Config struct {
	// Key is the standard base64, with padding, of a 32-byte Ed25519 seed. It
	// signs and verifies tokens.
	Key config.Secret
	// Issuer and Audience must match each token.
	Issuer   string
	Audience string
	// TTL is how long a token lives, 1s to 24h, in whole seconds: Issue
	// drops a part second, so 90.5s gives tokens that end after 90s.
	TTL time.Duration
}

// DefaultConfig returns a 15 minute TTL and no key, issuer or audience.
func DefaultConfig() Config { return Config{TTL: 15 * time.Minute} }

// Driver reads "Authorization: Bearer" tokens and checks each signature, and
// issues tokens. Many goroutines can use one at once.
type Driver struct {
	// priv signs and pub verifies.
	priv ed25519.PrivateKey
	pub  ed25519.PublicKey
	// iss and aud are the issuer and audience every token must name.
	iss, aud string
	// ttl is how long an issued token lives.
	ttl time.Duration
	// now is the clock; tests replace it.
	now func() time.Time
}

// New returns the JWT driver for cfg. It fails on a missing, malformed or
// all-zero key, one with whitespace, an empty issuer or audience, or a TTL
// under one second or over 24 hours.
func New(cfg Config) (*Driver, error) {
	// Refuse a key with spaces or line breaks, which the decoder would skip,
	// then decode the seed.
	var errs []error
	seed, err := base64.StdEncoding.Strict().DecodeString(cfg.Key.Reveal())
	switch {
	case strings.ContainsFunc(cfg.Key.Reveal(), unicode.IsSpace):
		errs = append(errs, config.Invalid("auth", "Key", cfg.Key, "contains whitespace"))
	case err != nil || len(seed) != ed25519.SeedSize:
		errs = append(errs, config.Invalid("auth", "Key", cfg.Key, fmt.Sprintf("must be the base64 of %d bytes", ed25519.SeedSize)))
	case [ed25519.SeedSize]byte(seed) == [ed25519.SeedSize]byte{}:
		errs = append(errs, config.Invalid("auth", "Key", cfg.Key, "is all zeros"))
	}

	// Check the claims every token must carry.
	if cfg.Issuer == "" {
		errs = append(errs, config.Invalid("auth", "Issuer", cfg.Issuer, "must be set"))
	}

	if cfg.Audience == "" {
		errs = append(errs, config.Invalid("auth", "Audience", cfg.Audience, "must be set"))
	}

	switch {
	case cfg.TTL < time.Second:
		errs = append(errs, config.Invalid("auth", "TTL", cfg.TTL, "must be at least 1s"))
	case cfg.TTL > maxTTL:
		errs = append(errs, config.Invalid("auth", "TTL", cfg.TTL, "must be at most 24h"))
	}

	if err := errors.Join(errs...); err != nil {
		return nil, err
	}

	priv := ed25519.NewKeyFromSeed(seed)

	return &Driver{priv: priv, pub: priv.Public().(ed25519.PublicKey), iss: cfg.Issuer, aud: cfg.Audience, ttl: cfg.TTL, now: time.Now}, nil
}

// claims are the claims Issue writes (RFC 7519, section 4.1).
type claims struct {
	Iss string `json:"iss"`
	Sub string `json:"sub"`
	Aud string `json:"aud"`
	Exp int64  `json:"exp"`
	Nbf int64  `json:"nbf"`
	Iat int64  `json:"iat"`
}

// Issue returns a signed token for userID that ends after TTL, cut to whole
// seconds. It fails on an empty userID, one that is not UTF-8, or one that
// makes the token over 8 KiB.
func (j *Driver) Issue(userID string) (string, error) {
	// Encode the claims, refusing a token for nobody or for an ID that is
	// not UTF-8.
	now := j.now().Unix()
	payload, err := json.Marshal(claims{j.iss, userID, j.aud, now + int64(j.ttl/time.Second), now, now})
	if userID == "" || err != nil {
		return "", errors.New("auth: Issue needs a non-empty UTF-8 user ID")
	}

	// Sign it; a token past 8 KiB, which Authenticate would refuse, fails.
	token, err := jose.Sign(j.priv, "", "JWT", jsontext.Value(payload))
	if err != nil {
		return "", errors.New("auth: Issue: user ID makes the token longer than 8 KiB")
	}

	return token, nil
}

// Challenge returns Bearer, the scheme of auth's WWW-Authenticate challenge
// (RFC 6750, section 3).
func (j *Driver) Challenge() string { return "Bearer" }

// Authenticate returns the token's subject, or an error that wraps
// auth.ErrNoUser.
func (j *Driver) Authenticate(r *http.Request) (string, error) {
	// Take the bearer token of exactly one Authorization header; none
	// means no user.
	token, sent, ok := httphead.Bearer(r.Header)
	switch {
	case !sent:
		return "", auth.ErrNoUser
	case !ok:
		return "", errMalformed
	}

	return j.verify(r.Context(), token)
}

// verify checks token and returns its subject, through internal/jose: the
// signature is checked before any claim is read, so only text this key
// signed is parsed past its header. The token's kid is ignored: the key is
// always the configured one.
func (j *Driver) verify(ctx context.Context, token string) (string, error) {
	rules := jose.Rules{
		Keys:     func(string) ([]jose.Key, error) { return []jose.Key{{Alg: jose.EdDSA, Public: j.pub}}, nil },
		Issuer:   j.iss,
		Audience: j.aud,
		Leeway:   leeway,
		Now:      j.now,
	}

	c, err := jose.Verify(token, rules)
	if err != nil {
		return "", reasonOf(err)
	}

	// Record when it ends, for what holds the request open.
	authctx.Expires(ctx, c.Expiry)

	return c.Subject, nil
}

// reasons maps each jose refusal to this driver's, which wraps
// auth.ErrNoUser.
var reasons = []struct{ jose, own error }{
	{jose.ErrMalformed, errMalformed},
	{jose.ErrSignature, errSignature},
	{jose.ErrHeader, errHeader},
	{jose.ErrClaims, errClaims},
	{jose.ErrExpired, errExpired},
	{jose.ErrNotYet, errNotYet},
	{jose.ErrIssuer, errIssuer},
	{jose.ErrAudience, errAudience},
	{jose.ErrSubject, errSubject},
}

// reasonOf returns this driver's error for jose's err; any other error is
// a malformed token.
func reasonOf(err error) error {
	for _, r := range reasons {
		if errors.Is(err, r.jose) {
			return r.own
		}
	}

	return errMalformed
}
