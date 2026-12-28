// Package apikey is the auth driver for per-user API keys: a user, a
// service or an agent acting for a user sends one as
// "Authorization: Bearer <key>". Open opens the keys on app.DB, Create
// makes one, and the Keys go to auth.Middleware like any driver:
//
//	keys, err := apikey.Open(ctx, app)
//	key, plain, err := keys.Create(ctx, app.DB, userID, apikey.Options{Name: "ci deploy", Scopes: []string{"orders:read"}})
//	api := r.Group("/api", auth.Middleware(keys), auth.Required)
//	api.Handle("GET /orders", orders, apikey.Scope("orders:read"))
//
// A key looks like shop_k_3QZP7TJ4WLMR5XNV_HN4YQ3CKDM2E7RJXUPA6T5BS2Z_1XQ7KWA:
// the app's prefix, the marker _k_, a public 16-character id, a
// 26-character secret from crypto/rand.Text (130 bits) and a CRC32 of the
// rest, all base32. The prefix and checksum let a secret scanner find a
// leaked key with few false positives; the checksum is no security control.
// The plain key exists once, in what Create returns: show it to the user and
// keep it nowhere.
//
// The api_keys table holds the SHA-256 of the secret, never the key. A
// request's key is found by its public id and its secret compared in
// constant time; an unknown id still runs a compare, so a wrong secret and
// a wrong id take the same work. Revoke deletes the row, so the next request
// with that key gets 401. ./app apikey table writes the table's migration
// files; see Commands.
//
// Each key acts as a user and has a kind. A User key is the user's own; a
// Service key belongs to a service account, a user row the app makes for a
// service; an Agent key lets a named agent act for the user. auth.User
// returns the user whose rights apply, and auth.CallerOf who acted, which
// auth.Middleware writes on every log line of the request:
//
//	caller=agent:triage-bot for=u_7Q2M via=apikey:3QZP7TJ4WLMR5XNV
//
// Pass an opaque user ID, never an email: it is written in the log.
//
// Open reads its settings from the app's config struct, as velocity.New
// reads the core services': APIKeyPrefix sets Prefix and APIKeyLastUsed
// sets LastUsed. Keys made under one prefix fail under another, so set the
// prefix in the field's default tag, not in each environment:
//
//	APIKeyPrefix string `env:"APIKEY_PREFIX" default:"shop"`
//
// Scopes cut what a key may do: Scope refuses a key that lacks the route's
// scope with 403 and Bearer error="insufficient_scope" (RFC 6750, section
// 3.1). A request with no key, such as a signed-in browser, passes Scope:
// scopes limit keys only, and policies still run on the user. Scope is
// any-of. Identify also puts the key's scopes on its auth.Identity, so
// auth.Need, which is all-of, checks them; a key with no scopes holds none.
//
// With LastUsed set, the key's last_used_at is written at most once per
// LastUsed: a window kept in memory skips the write for a key seen inside
// it, and the SQL skips it for a row written inside it, so several app
// instances write about once a window each. A failed write is a warning
// line; the request goes on.
package apikey

import (
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"fmt"
	"hash/crc32"
	"net/http"
	"strings"
	"time"

	velocity "go.vel.build/velocity"
	"go.vel.build/velocity/auth"
	"go.vel.build/velocity/config"
	"go.vel.build/velocity/db"
	"go.vel.build/velocity/internal/appconfig"
	"go.vel.build/velocity/internal/authctx"
	"go.vel.build/velocity/internal/httphead"
	"go.vel.build/velocity/internal/probe"
	"go.vel.build/velocity/internal/tablefile"
	"go.vel.build/velocity/log"
	"go.vel.build/velocity/problem"
)

// The parts of a key after the prefix, in base32 characters.
const (
	// marker follows the prefix in every key.
	marker = "_k_"
	// idLen is the public id's length: 80 bits.
	idLen = 16
	// secretLen is the secret's length, all of crypto/rand.Text: 130 bits.
	secretLen = 26
	// sumLen is the CRC32's length.
	sumLen = 7
)

// alphabet is base32 as crypto/rand.Text writes it (RFC 4648, section 6).
const alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZ234567"

// The limits on what Create stores.
const (
	// maxUser is the longest user ID, in bytes.
	maxUser = 255
	// maxName is the longest key name, in bytes.
	maxName = 100
	// maxActor is the longest agent name, in bytes.
	maxActor = 64
	// maxScopes is the most scopes one key has.
	maxScopes = 64
	// maxScope is the longest scope, in bytes.
	maxScope = 128
)

// Kind is what acts with a key.
type Kind string

// The kinds of key.
const (
	// User is a user's own key.
	User Kind = auth.KindUser
	// Service is a service account's key.
	Service Kind = auth.KindService
	// Agent is a key a named agent uses to act for a user.
	Agent Kind = auth.KindAgent
)

// Config is the API key settings, which Open reads from the app's APIKey
// fields.
type Config struct {
	// Prefix starts every key, such as shop: 2 to 12 of a-z and 0-9. Keys
	// made under one prefix fail under another, so it belongs in the
	// field's default tag.
	Prefix string
	// LastUsed is how often a key's last_used_at is written; 0 never.
	LastUsed time.Duration
}

// DefaultConfig returns a one minute LastUsed and no prefix.
func DefaultConfig() Config { return Config{LastUsed: time.Minute} }

// The errors Create, Revoke and List return.
var (
	// ErrNotFound is the error for a key the user does not have.
	ErrNotFound = problem.New(problem.NotFound, "apikey: no such key")
	// ErrUser is the error for an empty or too long user ID.
	ErrUser = problem.New(problem.Invalid, "apikey: the user ID must be 1 to 255 bytes")
	// ErrName is the error for an empty or too long key name.
	ErrName = problem.New(problem.Invalid, "apikey: the name must be 1 to 100 bytes of text")
	// ErrKind is the error for a kind that is not User, Service or Agent.
	ErrKind = problem.New(problem.Invalid, "apikey: the kind must be user, service or agent")
	// ErrActor is the error for an agent key without a valid actor, or
	// another key with one.
	ErrActor = problem.New(problem.Invalid, "apikey: an agent key needs an actor of 1 to 64 of a-z, A-Z, 0-9, '.', '_' and '-'; other keys take none")
	// ErrScope is the error for a scope that is empty, too long, repeated or
	// not a scope token (RFC 6749, section 3.3), or too many scopes.
	ErrScope = problem.New(problem.Invalid, "apikey: each scope must be 1 to 128 visible ASCII characters other than \" and \\, at most 64 of them, none twice")
	// ErrExpires is the error for an expiry that is not in the future.
	ErrExpires = problem.New(problem.Invalid, "apikey: the expiry must be in the future")
)

// The reasons Identify refuses a key. Each wraps auth.ErrNoUser.
var (
	errNotKey    = fmt.Errorf("apikey: %w", auth.ErrNoUser)
	errMalformed = fmt.Errorf("apikey: %w: malformed key", auth.ErrNoUser)
	errChecksum  = fmt.Errorf("apikey: %w: bad checksum", auth.ErrNoUser)
	errUnknown   = fmt.Errorf("apikey: %w: unknown key", auth.ErrNoUser)
	errSecret    = fmt.Errorf("apikey: %w: wrong secret", auth.ErrNoUser)
	errExpired   = fmt.Errorf("apikey: %w: key expired", auth.ErrNoUser)
)

// dummy is the hash an unknown id's secret is compared with, so it takes
// the work a known one does.
var dummy = sha256.Sum256([]byte("apikey: no such key"))

// columns reads every column a key has; Open runs it to check the table.
const columns = `SELECT id, user_id, name, hash, kind, actor, scopes, created_at, last_used_at, expires_at FROM api_keys WHERE 1 = 0`

// Key is one stored key, never its secret.
type Key struct {
	// ID is the key's public id, the part after the prefix and marker.
	ID string
	// UserID is the user the key acts as.
	UserID string
	// Name is the key's name, such as ci deploy.
	Name string
	// Kind is what acts with it.
	Kind Kind
	// Actor is the agent's name for an Agent key, else "".
	Actor string
	// Scopes are what the key may do.
	Scopes []string
	// CreatedAt is when it was made.
	CreatedAt time.Time
	// LastUsedAt is when it was last written as used; zero for never.
	LastUsedAt time.Time
	// ExpiresAt is when it stops working; zero for never.
	ExpiresAt time.Time
}

// Options are what Create needs besides the user.
type Options struct {
	// Kind is User, Service or Agent; empty is User.
	Kind Kind
	// Name is the key's name, such as ci deploy.
	Name string
	// Actor is the agent's name, such as triage-bot: required for an Agent
	// key and refused for any other.
	Actor string
	// Scopes are what the key may do: scope tokens the app names.
	Scopes []string
	// Expires is when the key stops working; zero for never.
	Expires time.Time
}

// Keys makes, checks and revokes API keys in the api_keys table. It is an
// auth.Identifier. Many goroutines can use one at once.
type Keys struct {
	// d holds the table.
	d *db.DB
	// log is the app's, and takes the warning of a failed last-used write.
	log *log.Logger
	// prefix starts every key, before the marker.
	prefix string
	// window is Config.LastUsed, and seen the keys written inside it.
	window time.Duration
	seen   *window
	// now is the clock; tests replace it.
	now func() time.Time
}

// Open returns the keys on app.DB, with the settings of the app's APIKey
// fields, logging through app: a failed last-used write is a warning on
// app.Log. The api_keys table is checked when the app serves, or at once
// when it does already. It fails on a nil app,
// app.Log or app.DB, a bad prefix or a negative LastUsed; an error about a
// setting names the app field and its key.
func Open(ctx context.Context, app *velocity.App) (*Keys, error) {
	// Read the settings from the app's APIKey fields.
	cfg := DefaultConfig()
	if err := appconfig.Read(app, "APIKey", &cfg); err != nil {
		return nil, err
	}

	// Check the settings.
	var errs []error
	if app == nil || app.Log == nil {
		errs = append(errs, errors.New("apikey: Open with a nil app or app.Log"))
	}

	var d *db.DB
	if app != nil {
		d = app.DB
	}

	if d == nil {
		errs = append(errs, errors.New("apikey: the app has no database: set DB_URL"))
	}

	if !validPrefix(cfg.Prefix) {
		errs = append(errs, config.Invalid("apikey", "Prefix", cfg.Prefix, "must be 2 to 12 of a-z and 0-9"))
	}

	if cfg.LastUsed < 0 {
		errs = append(errs, config.Invalid("apikey", "LastUsed", cfg.LastUsed, "must not be negative"))
	}

	if err := errors.Join(errs...); err != nil {
		return nil, appconfig.Err(app, err)
	}

	// Check the table when the server starts.
	if err := tablefile.AtStart(ctx, app, func(ctx context.Context) error { return checkTable(ctx, d) }); err != nil {
		return nil, err
	}

	return &Keys{d: d, log: app.Log, prefix: cfg.Prefix, window: cfg.LastUsed, seen: newWindow(maxSeen), now: time.Now}, nil
}

// checkTable reads every column of the api_keys table.
func checkTable(ctx context.Context, d *db.DB) error {
	return tablefile.Check(ctx, d, "apikey: table api_keys is missing or lacks a column; run ./app apikey table, then ./app db migrate", func(ctx context.Context) error {
		_, err := db.Exec(ctx, d, columns)
		return err
	})
}

// validPrefix reports whether p is 2 to 12 of a-z and 0-9.
func validPrefix(p string) bool {
	if len(p) < 2 || len(p) > 12 {
		return false
	}

	for _, c := range []byte(p) {
		if (c < 'a' || c > 'z') && (c < '0' || c > '9') {
			return false
		}
	}

	return true
}

// Create makes a key for userID and returns it with its plain text, the one
// time the plain text exists. q lets the app make it inside its own
// transaction. Its KeyCreated event names the request's caller as By when
// ctx is a request's.
func (k *Keys) Create(ctx context.Context, q db.Querier, userID string, o Options) (Key, string, error) {
	// Check what the key will hold.
	now := k.now().UTC().Truncate(time.Microsecond)
	o.Kind = cmp.Or(o.Kind, User)
	if err := check(userID, o, now); err != nil {
		return Key{}, "", err
	}

	// Make the id and secret, and store the secret's hash.
	id, secret := rand.Text()[:idLen], rand.Text()
	sum := sha256.Sum256([]byte(secret))
	var expires *time.Time
	if !o.Expires.IsZero() {
		expires = &o.Expires
	}

	_, err := db.Exec(ctx, q, `INSERT INTO api_keys (id, user_id, name, hash, kind, actor, scopes, created_at, expires_at) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)`,
		id, userID, o.Name, sum[:], string(o.Kind), o.Actor, strings.Join(o.Scopes, " "), now, expires)
	if err != nil {
		return Key{}, "", fmt.Errorf("apikey: create: %w", err)
	}

	// Tell the KeyCreated listeners.
	if keyCreated.On() {
		keyCreated.Emit(ctx, KeyCreated{UserID: userID, KeyID: id, Kind: o.Kind, Actor: o.Actor, By: callerOf(ctx)})
	}

	key := Key{ID: id, UserID: userID, Name: o.Name, Kind: o.Kind, Actor: o.Actor, Scopes: o.Scopes, CreatedAt: now}
	if expires != nil {
		key.ExpiresAt = expires.UTC().Truncate(time.Microsecond)
	}

	return key, k.format(id, secret), nil
}

// check returns the first rule o or userID breaks, or nil.
func check(userID string, o Options, now time.Time) error {
	switch {
	case userID == "" || len(userID) > maxUser:
		return ErrUser
	case strings.TrimSpace(o.Name) == "" || len(o.Name) > maxName || strings.ContainsFunc(o.Name, isControl):
		return ErrName
	case o.Kind != User && o.Kind != Service && o.Kind != Agent:
		return ErrKind
	case (o.Kind == Agent) != (o.Actor != "") || o.Actor != "" && !validActor(o.Actor):
		return ErrActor
	case !validScopes(o.Scopes):
		return ErrScope
	case !o.Expires.IsZero() && !o.Expires.After(now):
		return ErrExpires
	}

	return nil
}

// isControl reports whether r is a control character, which a name never
// holds: it would break a list or a log line.
func isControl(r rune) bool { return r < 0x20 || r == 0x7f }

// validActor reports whether a is 1 to 64 of a-z, A-Z, 0-9, '.', '_' and
// '-': it is written in log lines as it is.
func validActor(a string) bool {
	if len(a) > maxActor {
		return false
	}

	for _, c := range []byte(a) {
		if (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && (c < '0' || c > '9') && c != '.' && c != '_' && c != '-' {
			return false
		}
	}

	return true
}

// validScopes reports whether scopes are at most 64 scope tokens, none
// twice.
func validScopes(scopes []string) bool {
	if len(scopes) > maxScopes {
		return false
	}

	seen := make(map[string]bool, len(scopes))
	for _, s := range scopes {
		if !scopeToken(s) || seen[s] {
			return false
		}

		seen[s] = true
	}

	return true
}

// scopeToken reports whether s is 1 to 128 bytes of %x21, %x23-5B and
// %x5D-7E (RFC 6749, section 3.3).
func scopeToken(s string) bool {
	if s == "" || len(s) > maxScope {
		return false
	}

	for _, c := range []byte(s) {
		if c < 0x21 || c > 0x7e || c == '"' || c == '\\' {
			return false
		}
	}

	return true
}

// format returns the plain key of id and secret.
func (k *Keys) format(id, secret string) string {
	body := k.prefix + marker + id + "_" + secret

	return body + "_" + checksum(body)
}

// checksum returns the CRC32 (IEEE) of s as 7 base32 characters, the high
// bits first.
func checksum(s string) string {
	v := crc32.ChecksumIEEE([]byte(s))
	var b [sumLen]byte
	for i := sumLen - 1; i >= 0; i-- {
		b[i] = alphabet[v&31]
		v >>= 5
	}

	return string(b[:])
}

// parse returns the id and secret of a key under k's prefix, or the reason
// it is refused: errMalformed or errChecksum.
func (k *Keys) parse(token string) (id, secret string, err error) {
	// Check the length and the separators.
	head := len(k.prefix) + len(marker)
	if len(token) != head+idLen+1+secretLen+1+sumLen || token[head+idLen] != '_' || token[head+idLen+1+secretLen] != '_' {
		return "", "", errMalformed
	}

	// Check every character is base32.
	id, secret = token[head:head+idLen], token[head+idLen+1:head+idLen+1+secretLen]
	sum := token[len(token)-sumLen:]
	if !base32(id) || !base32(secret) || !base32(sum) {
		return "", "", errMalformed
	}

	// Check the checksum.
	if subtle.ConstantTimeCompare([]byte(checksum(token[:len(token)-sumLen-1])), []byte(sum)) != 1 {
		return "", "", errChecksum
	}

	return id, secret, nil
}

// base32 reports whether s holds only characters of alphabet.
func base32(s string) bool {
	for _, c := range []byte(s) {
		if (c < 'A' || c > 'Z') && (c < '2' || c > '7') {
			return false
		}
	}

	return true
}

// row is a key's row as the table holds it.
type row struct {
	ID         string     `db:"id"`
	UserID     string     `db:"user_id"`
	Name       string     `db:"name"`
	Hash       []byte     `db:"hash"`
	Kind       string     `db:"kind"`
	Actor      string     `db:"actor"`
	Scopes     string     `db:"scopes"`
	CreatedAt  time.Time  `db:"created_at"`
	LastUsedAt *time.Time `db:"last_used_at"`
	ExpiresAt  *time.Time `db:"expires_at"`
}

// key returns the row as a Key.
func (r row) key() Key {
	k := Key{ID: r.ID, UserID: r.UserID, Name: r.Name, Kind: Kind(r.Kind), Actor: r.Actor, Scopes: strings.Fields(r.Scopes), CreatedAt: r.CreatedAt}
	if r.LastUsedAt != nil {
		k.LastUsedAt = *r.LastUsedAt
	}

	if r.ExpiresAt != nil {
		k.ExpiresAt = *r.ExpiresAt
	}

	return k
}

// Challenge returns Bearer (RFC 6750, section 3).
func (*Keys) Challenge() string { return "Bearer" }

// Authenticate returns the key's user ID, or an error that wraps
// auth.ErrNoUser.
func (k *Keys) Authenticate(r *http.Request) (string, error) {
	id, err := k.Identify(r)

	return id.User, err
}

// Identify returns the identity of the request's key: its user, its caller
// and the Key as the detail. A request with no Bearer token, or one that is
// not a key under this prefix, gets an error that wraps auth.ErrNoUser and
// no event, so another driver can take it. A refused key gets one that
// wraps auth.ErrNoUser and a KeyRefused event; a database error fails the
// request.
func (k *Keys) Identify(r *http.Request) (auth.Identity, error) {
	// Take a Bearer token that is a key under this prefix.
	token, _, ok := httphead.Bearer(r.Header)
	if !ok || !strings.HasPrefix(token, k.prefix+marker) {
		return auth.Identity{}, errNotKey
	}

	ctx := r.Context()
	id, secret, err := k.parse(token)
	if err != nil {
		return auth.Identity{}, k.refuse(ctx, "", err)
	}

	// Find the key by its public id.
	rows, err := db.Query[row](ctx, k.d, `SELECT id, user_id, name, hash, kind, actor, scopes, created_at, last_used_at, expires_at FROM api_keys WHERE id = $1`, id)
	if err != nil {
		return auth.Identity{}, fmt.Errorf("apikey: find key: %w", err)
	}

	// Compare the secret's hash in constant time; an unknown id compares
	// with dummy, so it takes the same work.
	want, found := dummy[:], len(rows) == 1
	if found {
		want = rows[0].Hash
	}

	sum := sha256.Sum256([]byte(secret))
	match := subtle.ConstantTimeCompare(sum[:], want) == 1
	switch {
	case !found:
		return auth.Identity{}, k.refuse(ctx, id, errUnknown)
	case !match:
		return auth.Identity{}, k.refuse(ctx, id, errSecret)
	}

	// Refuse an expired key.
	now := k.now()
	key := rows[0].key()
	if !key.ExpiresAt.IsZero() && !now.Before(key.ExpiresAt) {
		return auth.Identity{}, k.refuse(ctx, id, errExpired)
	}

	// Note the use and the expiry, so a stream the key opens ends with it,
	// then name the caller.
	k.used(ctx, id, now)
	if !key.ExpiresAt.IsZero() {
		authctx.Expires(ctx, key.ExpiresAt)
	}

	return auth.Identity{User: key.UserID, Caller: callerFor(key), Detail: key, Scopes: key.Scopes}, nil
}

// callerFor returns who acts with key.
func callerFor(key Key) auth.Caller {
	c := auth.Caller{Kind: string(key.Kind), ID: key.UserID, Via: "apikey:" + key.ID}
	if key.Kind == Agent {
		c.ID, c.For = key.Actor, key.UserID
	}

	return c
}

// refuse emits KeyRefused for the key id, "" when it did not parse, and
// returns err.
func (k *Keys) refuse(ctx context.Context, id string, err error) error {
	if keyRefused.On() {
		keyRefused.Emit(ctx, KeyRefused{KeyID: id, Reason: reasons[err]})
	}

	return err
}

// reasons names each refusal in KeyRefused.
var reasons = map[error]string{
	errMalformed: "malformed",
	errChecksum:  "checksum",
	errUnknown:   "unknown",
	errSecret:    "secret",
	errExpired:   "expired",
}

// used writes the key's last_used_at when the window is on and the key was
// not written inside it. A failed write is a warning line.
func (k *Keys) used(ctx context.Context, id string, now time.Time) {
	// Skip a key written inside the window, by this process.
	if k.window <= 0 || !k.seen.due(id, now, k.window) {
		return
	}

	// Write it unless another process did inside the window; the request
	// going away does not stop the write.
	_, err := db.Exec(context.WithoutCancel(ctx), k.d, `UPDATE api_keys SET last_used_at = $1 WHERE id = $2 AND (last_used_at IS NULL OR last_used_at < $3)`, now, id, now.Add(-k.window))
	if err != nil {
		k.log.Warn(ctx, "apikey: last used not written", "key_id", id, "error", probe.ErrorKind(err))
	}
}

// List returns userID's keys, newest first.
func (k *Keys) List(ctx context.Context, userID string) ([]Key, error) {
	rows, err := db.Query[row](ctx, k.d, `SELECT id, user_id, name, hash, kind, actor, scopes, created_at, last_used_at, expires_at FROM api_keys WHERE user_id = $1 ORDER BY created_at DESC, id DESC`, userID)
	if err != nil {
		return nil, fmt.Errorf("apikey: list: %w", err)
	}

	keys := make([]Key, len(rows))
	for i, r := range rows {
		keys[i] = r.key()
	}

	return keys, nil
}

// Revoke deletes userID's key id, so the next request with it gets 401. It
// returns ErrNotFound when userID has no such key. Its KeyRevoked event
// names the request's caller as By when ctx is a request's.
func (k *Keys) Revoke(ctx context.Context, userID, id string) error {
	// Delete the key, only the user's own.
	n, err := db.Exec(ctx, k.d, `DELETE FROM api_keys WHERE id = $1 AND user_id = $2`, id, userID)
	if err != nil {
		return fmt.Errorf("apikey: revoke: %w", err)
	}

	if n == 0 {
		return ErrNotFound
	}

	k.revoked(ctx, userID, id)

	return nil
}

// Live reports whether the key with id still works: false for a key that
// was revoked, has expired or never existed, an error only when the store
// fails. A check that must answer for a key it cannot see, such as an
// approval run from a job, uses it with the key's id.
func (k *Keys) Live(ctx context.Context, id string) (bool, error) {
	// Find the key by its id.
	rows, err := db.Query[row](ctx, k.d, `SELECT id, user_id, name, hash, kind, actor, scopes, created_at, last_used_at, expires_at FROM api_keys WHERE id = $1`, id)
	if err != nil {
		return false, fmt.Errorf("apikey: live: %w", err)
	}

	// A missing key is revoked; an expired one no longer works.
	if len(rows) != 1 {
		return false, nil
	}

	exp := rows[0].key().ExpiresAt

	return exp.IsZero() || k.now().Before(exp), nil
}

// RevokeAll deletes every key of userID, such as when the user is deleted,
// with a KeyRevoked event for each.
func (k *Keys) RevokeAll(ctx context.Context, userID string) error {
	// Delete them, reading back each id for its event.
	ids, err := db.Query[string](ctx, k.d, `DELETE FROM api_keys WHERE user_id = $1 RETURNING id`, userID)
	if err != nil {
		return fmt.Errorf("apikey: revoke all: %w", err)
	}

	for _, id := range ids {
		k.revoked(ctx, userID, id)
	}

	return nil
}

// revoked emits KeyRevoked.
func (k *Keys) revoked(ctx context.Context, userID, id string) {
	if keyRevoked.On() {
		keyRevoked.Emit(ctx, KeyRevoked{UserID: userID, KeyID: id, By: callerOf(ctx)})
	}
}

// callerOf returns the caller auth put in ctx, or the zero Caller.
func callerOf(ctx context.Context) auth.Caller {
	c, _ := authctx.Caller(ctx).(auth.Caller)

	return c
}

// From returns the key the request came in with.
func From(r *http.Request) (Key, bool) {
	k, ok := auth.Detail(r).(Key)

	return k, ok
}
