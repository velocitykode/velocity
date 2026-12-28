package session

import (
	"context"
	"errors"

	"go.vel.build/velocity/internal/sessionhook"
	"go.vel.build/velocity/internal/userkey"
)

// init lets mcp check that a request's session still holds its user, and
// a store driver tell a signed-in record from an anonymous one.
func init() {
	sessionhook.Live = liveCheck
	sessionhook.HasUser = hasUser
}

// hasUser reports whether record belongs to a signed-in user: its data
// names one, or it is a marker a signed-in session left.
func hasUser(record []byte) bool {
	if len(record) > 0 && record[0] == markerSigned {
		return true
	}

	d, err := decode(record)

	return err == nil && d.values[userkey.Key] != ""
}

// liveCheck returns the check of the session of ctx for user, or nil when
// ctx has none: its record still there, not a marker, not expired, naming
// user. The cookie driver keeps no record, so only its expiry counts.
func liveCheck(ctx context.Context, user string) func(context.Context) (bool, error) {
	s, _ := ctx.Value(sessionKey{}).(*Session)
	if s == nil {
		return nil
	}

	return func(ctx context.Context) (bool, error) {
		// Read what the request left under the lock: the record's ID, its
		// data and its user, since Put writes the same values map.
		s.mu.Lock()
		id, d, holder := s.id, s.data, s.data.values[userkey.Key]
		s.mu.Unlock()

		// The cookie driver's session ends only by expiring.
		m := s.m
		if m.store == nil {
			return now().Before(m.expires(d)) && holder == user, nil
		}

		// A store's record must still be there and name the user.
		raw, _, err := m.store.Load(ctx, id)
		switch {
		case errors.Is(err, ErrNotFound):
			return false, nil
		case err != nil:
			return false, err
		}

		if _, ok := isMarker(raw); ok {
			return false, nil
		}

		rec, err := decode(raw)
		if err != nil {
			return false, nil
		}

		return rec.values[userkey.Key] == user && now().Before(m.expires(rec)), nil
	}
}
