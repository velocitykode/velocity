// Package session remembers things for one browser between requests: who
// logged in, a one-time message, the last form's errors.
//
//	import _ "go.vel.build/velocity/session/cookie"
//
//	cfg := session.DefaultConfig()
//	cfg.Driver = "cookie"
//	sessions, err := session.New(cfg, keys)
//	r.Use(sessions.Middleware)
//	r.Handle("POST /settings", func(w http.ResponseWriter, req *http.Request) error {
//		session.From(req).Flash("status", "Saved.")
//		return pages.Redirect(w, req, "/settings")
//	})
//
// The cookie driver keeps the whole session in the cookie, encrypted with
// the crypt Keyring under the purpose cookie:session. The file driver keeps
// one file per session, and the cookie holds the session ID, encrypted under
// cookie:session-id. Each driver lives in its own package; the app imports
// the ones it uses and Config.Driver picks one, with no default. Another
// driver plugs in through Register, or a Store through NewStore.
// A new app key ends every session: the keyring holds one key, so a cookie
// sealed with the old one no longer opens and the browser starts afresh.
//
// The cookie is __Host-session with Path=/, HttpOnly, Secure and
// SameSite=Lax, and no Max-Age. The session ends after Idle without a request
// and Absolute after its start or last Renew, by times inside the encrypted
// data. A request that only reads the session saves its idle clock once it
// is a minute old, or Idle/2 when that is shorter, so a session can end up to
// that much before Idle after its last request. A Set-Cookie line over MaxCookie bytes (RFC 6265, section 6.1), or a
// Store record over 16 KiB, fails the save with ErrTooLarge, and web answers
// 500. A response that sets the cookie gets Cache-Control: no-store, and one
// to a request that brought a session gets Vary: Cookie.
//
// The cookie driver keeps no server state, so Destroy clears the cookie in
// this browser only: a copy taken before stays valid until Idle or Absolute
// ends it, and a request in flight at logout can send a fresh logged-in
// cookie. Use the file driver or a Store when sessions must be revocable.
//
// A Store saves a record only over the version it loaded, so a request that
// races Destroy or Renew never writes the old record back, and of two Renews
// only one wins; the loser's save fails with ErrConflict. Renew leaves a
// short-lived marker to the new ID, and Destroy follows the markers on its
// path, so a logout that loaded the old ID ends the renewed session too. With
// the old cookie it does so only when the replaced session was signed in, so
// a cookie from before login never ends the session login made. The file
// driver is atomic within one process, not across processes sharing a folder.
package session

import (
	"cmp"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"go.vel.build/velocity/config"
	"go.vel.build/velocity/crypt"
	"go.vel.build/velocity/internal/httphead"
	"go.vel.build/velocity/internal/registry"
	"go.vel.build/velocity/internal/userkey"
	"go.vel.build/velocity/problem"
	"go.vel.build/velocity/web"
)

// Config is the session's settings.
type Config struct {
	// Driver names the driver New picks, such as cookie or file. Use the
	// file driver or a Store when sessions must be revocable.
	Driver string
	// Dir is the folder the file driver writes to.
	Dir string
	// Idle ends a session nobody used for this long. The saved idle clock
	// can lag the last request by up to a minute, or Idle/2 when that is
	// shorter.
	Idle time.Duration
	// Absolute ends a session this long after it started or was renewed.
	Absolute time.Duration
}

// DefaultConfig returns the folder storage/sessions, 30 minutes idle and 8
// hours absolute, and no driver.
func DefaultConfig() Config {
	return Config{Dir: "storage/sessions", Idle: 30 * time.Minute, Absolute: 8 * time.Hour}
}

// Store keeps session data on the server for any driver but cookie.
type Store interface {
	// Load returns the data for id and its version, or ErrNotFound.
	Load(ctx context.Context, id string) (data []byte, version uint64, err error)
	// Save writes data for id until expires if the stored version is still
	// version, and returns the new version. Version 0 means create: the id
	// must not exist. A missing record or another version is ErrConflict.
	Save(ctx context.Context, id string, data []byte, version uint64, expires time.Time) (uint64, error)
	// Delete removes id if its version is still version; version 0 removes
	// whatever is there. Deleting a missing id with version 0 is not an
	// error; with another version it is ErrConflict.
	Delete(ctx context.Context, id string, version uint64) error
}

// MaxCookie is the most bytes the Set-Cookie value may hold, name and
// attributes included. A request cookie longer than a save could write is
// not read.
const MaxCookie = 4096

// Driver opens a store for New, such as the file driver.
type Driver interface {
	// Name returns the name Config.Driver picks it by, such as file.
	Name() string
	// Open returns the store for cfg, or nil to keep the whole session in
	// the cookie, as the cookie driver does.
	Open(cfg Config) (Store, error)
}

// ErrNoDriver means no driver is registered under Config.Driver.
var ErrNoDriver = errors.New("session: no driver")

// drivers is the drivers Register keeps.
var drivers = registry.New[Driver]("session", "cookie", "file")

// Register makes d available to New under its name; a driver package calls
// it in init. It panics when another driver has the name.
func Register(d Driver) { drivers.Add(d.Name(), d) }

// ErrTooLarge is the error when the cookie passes MaxCookie or a Store record
// passes 16 KiB.
var ErrTooLarge = errors.New("session: too large")

// ErrSent is the error for a change made after the response's first write,
// which never reaches the client.
var ErrSent = errors.New("session: changed after the response started")

// ErrConflict is the error a Store returns when a save is stale.
var ErrConflict = errors.New("session: record changed or deleted")

// ErrNotFound is the error a Store returns for an unknown id.
var ErrNotFound = errors.New("session: not found")

// The cookie.
const (
	// cookieName is the cookie's name. The __Host- prefix makes browsers
	// refuse it without Secure and Path=/ or with a Domain.
	cookieName = "__Host-session"
	// cookieAttrs follow the value of every cookie set.
	cookieAttrs = "; Path=/; HttpOnly; Secure; SameSite=Lax"
	// cookieExpired is the Set-Cookie value that deletes the cookie.
	cookieExpired = cookieName + "=; Path=/; Max-Age=0; HttpOnly; Secure; SameSite=Lax"
)

// The crypt purposes. A value made for one never decrypts under the other.
const (
	// purposeData encrypts the whole session for the cookie driver.
	purposeData = "cookie:session"
	// purposeID encrypts the session ID for a Store.
	purposeID = "cookie:session-id"
)

// maxRecord is the most bytes of encoded data a Store record may hold.
const maxRecord = 16 << 10

// maxValue is the longest cookie value whose Set-Cookie line fits in
// MaxCookie: what a save can write, and so the most load reads.
const maxValue = MaxCookie - len(cookieName) - 1 - len(cookieAttrs)

// sealOverhead is what crypt adds to the data before base64: a version
// byte, a 4-byte key id, a 12-byte nonce and a 16-byte tag (go doc crypt).
const sealOverhead = 1 + 4 + 12 + 16

// touchEvery is how old the idle clock gets before a session that was only
// read is saved again, or Idle/2 when that is shorter.
const touchEvery = time.Minute

// now is the clock, a variable so tests can move it.
var now = time.Now

// Manager loads and saves the session around each request.
type Manager struct {
	// keys encrypt the cookie.
	keys *crypt.Keyring
	// store holds the data, or is nil when the cookie holds it.
	store Store
	// closer is the store New opened, when it is an io.Closer, for Close.
	closer io.Closer
	// idle and absolute are the timeouts.
	idle, absolute time.Duration
}

// New returns a manager for the driver registered under cfg.Driver that
// encrypts the cookie with keys, which crypt.New must have made. It fails
// with ErrNoDriver when there is no such driver.
func New(cfg Config, keys *crypt.Keyring) (*Manager, error) {
	// Check keys and the timeouts before a driver touches the disk.
	m, err := newManager(cfg, keys)
	if err != nil {
		return nil, err
	}

	// Find the driver Config.Driver names, and open its store.
	d, err := drivers.Find(cfg.Driver, ErrNoDriver)
	if err != nil {
		return nil, err
	}

	store, err := d.Open(cfg)
	if err != nil {
		return nil, drivers.OpenError(cfg.Driver, err)
	}

	// Keep the store, and close it in Close when it can be closed.
	m.store = store
	m.closer, _ = store.(io.Closer)

	return m, nil
}

// NewStore returns a manager that keeps the data in store, whatever
// cfg.Driver says. The app closes store; Close leaves it open.
func NewStore(cfg Config, keys *crypt.Keyring, store Store) (*Manager, error) {
	m, err := newManager(cfg, keys)
	if err != nil {
		return nil, err
	}

	if store == nil {
		return nil, errors.New("session: Store is nil")
	}

	m.store = store

	return m, nil
}

// newManager returns a manager with no store, refusing a timeout that is
// not above zero and a keyring that cannot encrypt, such as a nil one or
// one crypt.New did not make.
func newManager(cfg Config, keys *crypt.Keyring) (*Manager, error) {
	// Refuse what cannot work, every problem at once.
	var errs []error
	if cfg.Idle <= 0 {
		errs = append(errs, config.Invalid("session", "Idle", cfg.Idle, "must be above zero"))
	}

	if cfg.Absolute <= 0 {
		errs = append(errs, config.Invalid("session", "Absolute", cfg.Absolute, "must be above zero"))
	}

	// Refuse a keyring that cannot seal, so no save fails later for it.
	if keys == nil {
		errs = append(errs, errors.New("session: Keyring is nil"))
	} else if _, err := keys.Encrypt(purposeID, nil); err != nil {
		errs = append(errs, fmt.Errorf("session: Keyring: %w", err))
	}

	if err := errors.Join(errs...); err != nil {
		return nil, err
	}

	return &Manager{keys: keys, idle: cfg.Idle, absolute: cfg.Absolute}, nil
}

// Close closes the store New opened when it is an io.Closer, such as the
// file driver's folder. A Store given to NewStore stays open.
func (m *Manager) Close() error {
	if m.closer == nil {
		return nil
	}

	return m.closer.Close()
}

// sessionKey is the context key of the request's session.
type sessionKey struct{}

// Middleware loads the session before next and saves it at next's first
// write, or after next. A failed save answers 500, and a change after the
// first write returns an error wrapping ErrSent.
func (m *Manager) Middleware(next web.Handler) web.Handler {
	return func(w http.ResponseWriter, r *http.Request) error {
		// Leave a session an outer middleware of this manager loaded alone;
		// one from another manager would be saved by that one only.
		if s := From(r); s != nil {
			if s.m != m {
				return errNested
			}

			return next(w, r)
		}

		// Load the session.
		s, err := m.load(r)
		if err != nil {
			return err
		}

		// Run next with a writer that saves before the first write. The
		// headers are kept to put back if saving fails.
		s.w = writer{ResponseWriter: w, s: s}
		if h := w.Header(); len(h) > 0 {
			s.w.before = h.Clone()
		}

		err = next(&s.w, r.WithContext(context.WithValue(r.Context(), sessionKey{}, s)))

		// Save, if next wrote nothing. A save error wins over next's, and
		// the headers are put back again, so none next set after the failed
		// write reaches web's 500.
		late, serr := s.commit()
		if serr != nil {
			s.w.restore()
			return saveFailed(serr, err)
		}

		// Report a change made after the save, which the client never got.
		if late && !errors.Is(err, ErrSent) {
			return errors.Join(err, fmt.Errorf("session: a change after the first write was lost: %w", ErrSent))
		}

		return err
	}
}

// errNested is the error for Middleware inside another Manager's.
var errNested = errors.New("session: Middleware of two managers on one route")

// saveFailed returns the save error with the handler's text but not its
// class, so web answers 500.
func saveFailed(save, handler error) error {
	// Add the handler's text, unless it is the save error itself.
	if handler == nil || errors.Is(handler, save) {
		return save
	}

	return fmt.Errorf("%w; handler: %v", save, handler)
}

// From returns the request's session, or nil when Middleware did not run.
func From(r *http.Request) *Session {
	// Take it from the context Middleware set.
	s, _ := r.Context().Value(sessionKey{}).(*Session)

	return s
}

// load returns the request's session, or a new one when its cookie is
// missing, bad or expired.
func (m *Manager) load(r *http.Request) (*Session, error) {
	// Start with a new session.
	t := now()
	s := &Session{m: m, ctx: r.Context(), data: data{created: t, seen: t}, isNew: true}

	// Read the cookie; a missing one, or one longer than a save writes,
	// starts a new session.
	c, err := r.Cookie(cookieName)
	if err != nil || len(c.Value) > maxValue {
		return s, nil
	}

	// Decode the session from the cookie or the store, and start over when
	// there is nothing.
	d, id, version, ok, err := m.read(r.Context(), c.Value)
	if err != nil {
		return nil, err
	}

	if !ok {
		s.marked = id
		return s, nil
	}

	// Start over when it expired, deleting its record.
	if t.Sub(d.seen) >= m.idle || t.Sub(d.created) >= m.absolute {
		if id != "" {
			if err := m.store.Delete(r.Context(), id, 0); err != nil {
				return nil, err
			}
		}

		return s, nil
	}

	// Keep it. The one-time entries it brought are for this request only:
	// they leave the saved data, and a zero idle clock makes that save due.
	s.data, s.id, s.loadedID, s.version, s.isNew = d, id, id, version, false
	s.loadedExpires = m.expires(d)
	_, s.signedIn = d.values[userkey.Key]
	s.cur, s.data.flash = d.flash, nil
	if len(s.cur) > 0 {
		s.data.seen = time.Time{}
	}

	return s, nil
}

// read returns the session the cookie's value holds: the data itself for the
// cookie driver, else the ID of a Store record and that record. It reports
// false for a bad cookie, a missing record or a marker, with the ID of a
// signed marker, and returns an error only when the store fails.
func (m *Manager) read(ctx context.Context, value string) (data, string, uint64, bool, error) {
	// Decrypt and decode the cookie driver's data.
	if m.store == nil {
		b, err := m.keys.Decrypt(purposeData, value)
		if err != nil {
			return data{}, "", 0, false, nil
		}

		d, err := decode(b)

		return d, "", 0, err == nil, nil
	}

	// Decrypt the ID and check its shape.
	b, err := m.keys.Decrypt(purposeID, value)
	if err != nil || !ValidID(string(b)) {
		return data{}, "", 0, false, nil
	}

	id := string(b)

	// Load the record.
	raw, version, err := m.store.Load(ctx, id)
	if errors.Is(err, ErrNotFound) {
		return data{}, "", 0, false, nil
	}

	if err != nil {
		return data{}, "", 0, false, err
	}

	// A marker Renew left is no session, and stays for a logout to follow
	// when the session it replaced was signed in.
	if _, ok := isMarker(raw); ok {
		if raw[0] != markerSigned {
			id = ""
		}

		return data{}, id, 0, false, nil
	}

	// Decode it, deleting one that is bad.
	d, err := decode(raw)
	if err != nil {
		return data{}, "", 0, false, m.store.Delete(ctx, id, 0)
	}

	return d, id, version, true, nil
}

// Session is one browser's data for the current request, safe for
// concurrent use.
type Session struct {
	// m is the manager that loaded it.
	m *Manager
	// ctx is the request's context.
	ctx context.Context
	// w is the writer next gets.
	w writer
	// mu guards everything below.
	mu sync.Mutex
	// data is what is saved: the values and the one-time entries for the
	// next request.
	data data
	// cur holds the one-time entries the request brought.
	cur map[fkey]string
	// id is the store ID, or "" until one is made.
	id string
	// loadedID is the store ID the request brought, or "".
	loadedID string
	// marked is the ID of the signed marker the request brought instead of
	// a session, or "". It grants nothing; only Destroy uses it.
	marked string
	// signedIn is true when the loaded session held the user's ID.
	signedIn bool
	// loadedExpires is when the loaded record expires.
	loadedExpires time.Time
	// version is the store record's version when it was loaded, or 0 after
	// Destroy, so the record then goes whatever version it has.
	version uint64
	// isNew is true when the request brought no session.
	isNew bool
	// dirty is true once the data changed.
	dirty bool
	// destroyed is true after Destroy.
	destroyed bool
	// sent is true once the session was saved, at the first write.
	sent bool
	// err is the save error.
	err error
	// late is true once a change came after the save.
	late bool
}

// Get returns the value for key.
func (s *Session) Get(key string) (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()

	// Read the value.
	v, ok := s.data.values[key]

	return v, ok
}

// Put sets key to value.
func (s *Session) Put(key, value string) {
	s.mu.Lock()
	defer s.mu.Unlock()

	// Set the value and mark the change.
	s.data.values = setValue(s.data.values, key, value)
	s.change()
}

// Delete removes key.
func (s *Session) Delete(key string) {
	s.mu.Lock()
	defer s.mu.Unlock()

	// Delete the value, a change only when it was there.
	if _, ok := s.data.values[key]; ok {
		delete(s.data.values, key)
		s.change()
	}
}

// Flash sets key to value for the next request only.
func (s *Session) Flash(key, value string) {
	s.mu.Lock()
	defer s.mu.Unlock()

	// Keep it for the next request.
	s.setFlash(kindFlash, key, value)
}

// Flashed returns a value flashed on the last request or this one, once.
func (s *Session) Flashed(key string) (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()

	// Take it from what the last request flashed, then from this one.
	k := fkey{kindFlash, key}
	if v, ok := s.cur[k]; ok {
		delete(s.cur, k)
		return v, true
	}

	v, ok := s.data.flash[k]
	if ok {
		delete(s.data.flash, k)
		s.change()
	}

	return v, ok
}

// FlashErrors keeps err's field errors and the old input for the next
// request's Inertia errors prop. Over the size caps the save drops them, old
// input first, so it never fails for them.
func (s *Session) FlashErrors(err error, old map[string]string) {
	s.mu.Lock()
	defer s.mu.Unlock()

	// Drop what an earlier call flashed.
	maps.DeleteFunc(s.data.flash, func(k fkey, _ string) bool { return k.kind == kindError || k.kind == kindOld })

	// Keep each field's first detail, by its Inertia key.
	if f, ok := errors.AsType[*problem.Fields](err); ok && f != nil {
		for _, fd := range f.List[:min(len(f.List), problem.MaxFields)] {
			if _, dup := s.data.flash[fkey{kindError, fd.Key()}]; !dup {
				s.setFlash(kindError, fd.Key(), fd.Detail)
			}
		}
	}

	// Keep the old input, the shortest values when there are too many.
	for _, k := range shortest(old, problem.MaxFields) {
		s.setFlash(kindOld, k, old[k])
	}
}

// shortest returns the keys of at most n entries of m, the smallest by key
// and value length together, between equals the smaller key.
func shortest(m map[string]string, n int) []string {
	// Sort the keys by entry size, then key, and keep the first n.
	keys := slices.SortedFunc(maps.Keys(m), func(a, b string) int {
		return cmp.Or(cmp.Compare(len(a)+len(m[a]), len(b)+len(m[b])), strings.Compare(a, b))
	})

	return keys[:min(len(keys), n)]
}

// Errors returns the flashed field errors once, keyed by field, or an empty
// map.
func (s *Session) Errors() map[string]string {
	s.mu.Lock()
	defer s.mu.Unlock()

	// Take every field error.
	return s.takeKind(kindError)
}

// Old returns the flashed old input once, or an empty map.
func (s *Session) Old() map[string]string {
	s.mu.Lock()
	defer s.mu.Unlock()

	// Take every old input value.
	return s.takeKind(kindOld)
}

// Renew gives the session a new ID with the same data, at login. After the
// response's first write it changes nothing and returns ErrSent.
func (s *Session) Renew() error {
	s.mu.Lock()
	defer s.mu.Unlock()

	// Refuse once the session was saved.
	if s.sent {
		s.late = true
		return ErrSent
	}

	// Drop the ID, so the save makes a new one, and restart the absolute
	// clock.
	s.id = ""
	s.data.created = now()
	s.dirty = true

	return nil
}

// Destroy deletes the data and the cookie, at logout. After the response's
// first write it returns ErrSent, and only a Store's record is still deleted.
func (s *Session) Destroy() error {
	s.mu.Lock()
	defer s.mu.Unlock()

	// After the save the cookie driver has nothing left to end.
	if s.sent && s.m.store == nil {
		s.late = true
		return ErrSent
	}

	// Drop the data and the ID. A signed marker the request brought goes
	// too, with the session it points at, so a logout with the old cookie
	// ends the renewed session.
	id, marked, t := s.id, s.marked, now()
	s.data, s.cur, s.id, s.marked = data{created: t, seen: t}, nil, "", ""
	if !s.sent {
		s.destroyed, s.dirty, s.version = true, false, 0
		s.loadedID = cmp.Or(s.loadedID, marked)
		return nil
	}

	// After the save the cookie stays, but the records still go.
	s.late = true
	for _, id := range [...]string{id, marked} {
		if id == "" {
			continue
		}

		if err := s.m.destroy(s.storeCtx(), id); err != nil {
			return errors.Join(ErrSent, err)
		}
	}

	return ErrSent
}

// storeCtx returns the request's context without its cancel, so a store call
// outlives a client that went away.
func (s *Session) storeCtx() context.Context { return context.WithoutCancel(s.ctx) }

// change marks the data changed, and late when the session was already
// saved.
func (s *Session) change() {
	// Mark both.
	s.dirty = true
	s.late = s.late || s.sent
}

// setFlash sets a one-time entry for the next request.
func (s *Session) setFlash(kind byte, key, value string) {
	// Make the map, then set the entry.
	if s.data.flash == nil {
		s.data.flash = make(map[fkey]string)
	}

	s.data.flash[fkey{kind, key}] = value
	s.change()
}

// takeKind returns and deletes every one-time entry of kind, keyed by name.
func (s *Session) takeKind(kind byte) map[string]string {
	// Take the entries the request brought. They are already left out of
	// what is saved, so taking them is no change.
	out := make(map[string]string)
	for k, v := range s.cur {
		if k.kind == kind {
			out[k.key] = v
			delete(s.cur, k)
		}
	}

	// Take the entries set on this request, each a change.
	for k, v := range s.data.flash {
		if k.kind == kind {
			out[k.key] = v
			delete(s.data.flash, k)
			s.change()
		}
	}

	return out
}

// commit saves the session once and returns whether a change came after the
// save, and the save error.
func (s *Session) commit() (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	// Save the first time; on an error put the headers back as they were
	// before next ran.
	if !s.sent {
		s.sent = true
		if s.err = s.save(s.w.ResponseWriter.Header()); s.err != nil {
			s.w.restore()
		}
	}

	return s.late, s.err
}

// save writes the session and adds its Set-Cookie to h.
func (s *Session) save(h http.Header) error {
	m := s.m

	// A response to a request that brought a session depends on its cookie.
	if !s.isNew {
		httphead.AddVary(h, "Cookie")
	}

	// After Destroy with nothing put or renewed since, delete the record and
	// the cookie.
	if s.destroyed && !s.dirty {
		if s.loadedID != "" {
			if err := m.destroy(s.storeCtx(), s.loadedID); err != nil {
				return err
			}
		}

		setCookie(h, cookieExpired)

		return nil
	}

	// Skip a new session that did not change, and an unchanged one whose
	// idle clock is younger than touchEvery or Idle/2, so any Idle keeps an
	// active session alive.
	t := now()
	if !s.dirty && (s.isNew || t.Sub(s.data.seen) < min(touchEvery, m.idle/2)) {
		return nil
	}

	// Encode it, with a new ID for a new, renewed or destroyed session in a
	// store, trimming what FlashErrors kept until it fits.
	s.data.seen = t
	if m.store != nil && s.id == "" {
		s.id = newID()
	}

	b, line, err := s.encodeFit(m.seal)
	if err != nil {
		return err
	}

	// A store gets the data.
	if m.store != nil {
		kept, err := s.saveRecord(b)
		if err != nil || !kept {
			return err
		}
	}

	setCookie(h, line)

	return nil
}

// saveRecord writes b to the store under s.id and reports whether it did. A
// new ID then consumes the record it replaces, so only one request ever
// moves a session on.
func (s *Session) saveRecord(b []byte) (bool, error) {
	m, ctx := s.m, s.storeCtx()

	// Save over the version loaded, or create a new ID's record. A stale
	// save that only pushed the idle clock or dropped one-time entries loses
	// nothing, so it is dropped without a cookie; one with a change fails.
	expires := m.expires(s.data)
	fresh := s.id != s.loadedID
	version := s.version
	if fresh {
		version = 0
	}

	// After Destroy, even when a Renew followed, end the old record and
	// every record its markers point at first, so the logout holds even
	// when the new record cannot be saved.
	destroyed := fresh && s.loadedID != "" && s.version == 0
	if destroyed {
		if err := m.destroy(ctx, s.loadedID); err != nil {
			return false, err
		}
	}

	v, err := m.store.Save(ctx, s.id, b, version, expires)
	if errors.Is(err, ErrConflict) && !s.dirty {
		return false, nil
	}

	if err != nil {
		return false, fmt.Errorf("session: save: %w", err)
	}

	// Consume the record a renewed ID replaces: a marker to the new ID
	// replaces it at the version loaded, so a logout that loaded the old ID
	// still ends the new one. When a racing Destroy or Renew got there
	// first, take the new record back and fail; the old session stays as
	// that request left it.
	if fresh && s.loadedID != "" && !destroyed {
		var err error
		switch s.version {
		case math.MaxUint64:
			// The last version cannot take a marker; delete it instead.
			err = m.store.Delete(ctx, s.loadedID, s.version)
		default:
			// A marker lasts markerTTL, never past the old record's expiry.
			_, err = m.store.Save(ctx, s.loadedID, marker(s.id, s.signedIn), s.version, earlier(now().Add(markerTTL), s.loadedExpires))
		}

		if err != nil {
			return false, errors.Join(fmt.Errorf("session: renew: %w", err), m.store.Delete(ctx, s.id, v))
		}
	}

	s.version = v

	return true, nil
}

// encodeFit returns the encoded data and its Set-Cookie line from seal. Over
// a cap it drops what FlashErrors kept, longest first, in one pass sized by
// arithmetic, then seals once more; one further entry goes as a guard.
func (s *Session) encodeFit(seal func(id string, b []byte) (string, error)) ([]byte, string, error) {
	// Encode and seal; most saves end at the first try. Over a cap, drop
	// entries until the size fits and try again, at most twice.
	for try := 0; ; try++ {
		b := encode(&s.data)
		line, err := seal(s.id, b)
		if !errors.Is(err, ErrTooLarge) || try == 2 || !s.trim(len(b)-s.m.maxData()) {
			return b, line, err
		}
	}
}

// maxData returns the most encoded bytes that fit: the record cap for a
// store, else what fits the cookie line after encryption and base64.
func (m *Manager) maxData() int {
	// A store's cap is on the data itself.
	if m.store != nil {
		return maxRecord
	}

	// The cookie value is base64url without padding of the crypt text.
	return base64.RawURLEncoding.DecodedLen(maxValue) - sealOverhead
}

// seal returns the Set-Cookie line for data b: b itself for the cookie
// driver, else the ID, after checking b against the record cap.
func (m *Manager) seal(id string, b []byte) (string, error) {
	// The cookie driver carries the data.
	if m.store == nil {
		return m.cookie(purposeData, b)
	}

	// A store record has its own cap; the cookie carries the ID.
	if len(b) > maxRecord {
		return "", fmt.Errorf("%w: record over %d bytes", ErrTooLarge, maxRecord)
	}

	return m.cookie(purposeID, []byte(id))
}

// trim drops old input flashed on this request, largest first, then field
// errors, until at least over bytes are gone, and reports whether it dropped
// any.
func (s *Session) trim(over int) bool {
	// Order the candidates once: old input before errors (kindOld is the
	// greater kind), the largest entry (key and value together) first, and
	// between equals the greater key.
	var keys []fkey
	for k := range s.data.flash {
		if k.kind == kindOld || k.kind == kindError {
			keys = append(keys, k)
		}
	}

	slices.SortFunc(keys, func(a, b fkey) int {
		return cmp.Or(
			cmp.Compare(b.kind, a.kind),
			cmp.Compare(len(b.key)+len(s.data.flash[b]), len(a.key)+len(s.data.flash[a])),
			strings.Compare(b.key, a.key),
		)
	})

	// Drop them until the encoded size they free covers over.
	freed := 0
	for i, k := range keys {
		if i > 0 && freed >= over {
			break
		}

		freed += entrySize(k.key, s.data.flash[k])
		delete(s.data.flash, k)
	}

	return len(keys) > 0
}

// expires returns when d's record expires: Idle after it was seen, or
// Absolute after it started, whichever is first.
func (m *Manager) expires(d data) time.Time {
	// Take the earlier end.
	return earlier(d.seen.Add(m.idle), d.created.Add(m.absolute))
}

// earlier returns the earlier of a and b.
func earlier(a, b time.Time) time.Time {
	if b.Before(a) {
		return b
	}

	return a
}

// setCookie adds the Set-Cookie line and Cache-Control: no-store.
func setCookie(h http.Header, line string) {
	// Keep every cache from storing the cookie (OWASP Session Management
	// Cheat Sheet, Web Content Caching).
	h.Add("Set-Cookie", line)
	h.Set("Cache-Control", "no-store")
}

// cookie returns the Set-Cookie value that carries b encrypted for purpose,
// or ErrTooLarge when its line would pass MaxCookie.
func (m *Manager) cookie(purpose string, b []byte) (string, error) {
	// Check the whole line against the cap before encrypting (RFC 6265,
	// section 6.1).
	if base64.RawURLEncoding.EncodedLen(sealOverhead+len(b)) > maxValue {
		return "", fmt.Errorf("%w: cookie over %d bytes", ErrTooLarge, MaxCookie)
	}

	// Encrypt b.
	v, err := m.keys.Encrypt(purpose, b)
	if err != nil {
		return "", fmt.Errorf("session: seal: %w", err)
	}

	return cookieName + "=" + v + cookieAttrs, nil
}

// writer saves the session before the first write reaches the client.
type writer struct {
	http.ResponseWriter
	// s is the session to save.
	s *Session
	// before is a copy of the headers when the middleware started, or nil
	// when there were none.
	before http.Header
}

// WriteHeader saves the session, then writes the status unless saving failed.
// An informational status, such as 103 Early Hints, passes through unsaved.
func (w *writer) WriteHeader(status int) {
	// Pass a 1xx on: the final status comes later (RFC 9110, section 15.2).
	// 101 ends the exchange, so it saves like a final status.
	if status >= 100 && status < 200 && status != http.StatusSwitchingProtocols {
		w.ResponseWriter.WriteHeader(status)
		return
	}

	// Save first; write only after a good save.
	if _, err := w.s.commit(); err == nil {
		w.ResponseWriter.WriteHeader(status)
	}
}

// Write saves the session, then writes b, or returns the save error.
func (w *writer) Write(b []byte) (int, error) {
	// Save first; write only after a good save.
	if _, err := w.s.commit(); err != nil {
		return 0, err
	}

	return w.ResponseWriter.Write(b)
}

// Flush saves the session, then flushes unless saving failed.
func (w *writer) Flush() {
	// Save first; flush only after a good save.
	if _, err := w.s.commit(); err == nil {
		http.NewResponseController(w.ResponseWriter).Flush()
	}
}

// restore puts the headers back as they were before next ran.
func (w *writer) restore() {
	// Replace them with the copy.
	h := w.ResponseWriter.Header()
	clear(h)
	maps.Copy(h, w.before)
}

// Unwrap returns the underlying writer, for http.ResponseController.
func (w *writer) Unwrap() http.ResponseWriter { return w.ResponseWriter }
