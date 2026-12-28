package session

import (
	"context"
	"errors"
	"slices"
	"time"
)

// A marker is the record Renew leaves under the old ID, so a logout that
// loaded the old ID still ends the session under its new one:
//
//	markerGuest or markerSigned (1 byte) | new ID (64 bytes)
//
// The first byte is never the session format's version, so a marker never
// decodes as session data.

// The first byte of a marker. markerGuest marks one Renew left for a guest
// session, markerSigned one left for a signed-in session: a logout with the
// old cookie follows it too.
const (
	markerGuest  = 0x80
	markerSigned = 0x81
)

// markerTTL is how long a marker outlives the Renew that left it, at most
// until the old record would have expired.
const markerTTL = 5 * time.Minute

// maxHops is how many markers Destroy follows from the ID it loaded.
const maxHops = 4

// maxRetries is how often Destroy reads a record again after a save moved it
// on between its read and its delete.
const maxRetries = 3

// marker returns the marker record that points at id, signed when the
// session it replaces was signed in.
func marker(id string, signed bool) []byte {
	// Write the byte, then the ID.
	b := byte(markerGuest)
	if signed {
		b = markerSigned
	}

	return append([]byte{b}, id...)
}

// isMarker reports whether b is a marker record, and returns its target ID
// when it holds a valid one.
func isMarker(b []byte) (string, bool) {
	// Check the first byte, then the target.
	if len(b) == 0 || b[0] != markerGuest && b[0] != markerSigned {
		return "", false
	}

	if id := string(b[1:]); ValidID(id) {
		return id, true
	}

	return "", true
}

// destroy deletes the record id and every record the markers on its path
// point at, at most maxHops of them and none twice.
func (m *Manager) destroy(ctx context.Context, id string) error {
	// Walk the path from id, deleting as it goes.
	var seen [maxHops + 1]string
	for hop := 0; id != "" && hop <= maxHops && !slices.Contains(seen[:hop], id); hop++ {
		seen[hop] = id

		// Delete the record and go where its marker pointed.
		next, err := m.deleteRead(ctx, id)
		if err != nil {
			return err
		}

		id = next
	}

	return nil
}

// deleteRead deletes the record id at the version it reads, and returns the
// ID its marker pointed at. When a save moves the record on in between, it
// reads again; after maxRetries it deletes whatever is there, so a writer
// cannot keep a session alive by racing a logout.
func (m *Manager) deleteRead(ctx context.Context, id string) (string, error) {
	// Read and delete at that version, while saves let it.
	for try := 0; ; try++ {
		// Read the record; a missing one is nothing to delete.
		raw, version, err := m.store.Load(ctx, id)
		if errors.Is(err, ErrNotFound) {
			return "", nil
		}

		if err != nil {
			return "", err
		}

		// Delete exactly what was read, or on the last try whatever is
		// there.
		if try == maxRetries {
			version = 0
		}

		err = m.store.Delete(ctx, id, version)
		if try < maxRetries && errors.Is(err, ErrConflict) {
			continue
		}

		next, _ := isMarker(raw)

		return next, err
	}
}
