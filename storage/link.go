package storage

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"net/http"
	"time"

	"go.vel.build/velocity/problem"
)

// URL returns a link to key that works for ttl, above zero and at most MaxTTL:
// presigned on s3, else a sealed LinkPath?t= token, which needs a Placer and a
// Signer or fails with ErrNoLinks. An s3 link signed with temporary
// credentials stops when they expire.
func (f *Files) URL(ctx context.Context, key string, ttl time.Duration) (string, error) {
	if f == nil {
		return "", errNoFiles
	}

	if err := CheckKey(key); err != nil {
		return "", err
	}

	if ttl <= 0 || ttl > MaxTTL {
		return "", fmt.Errorf("storage: link ttl %s is not above zero and at most %s: %w", ttl, MaxTTL, problem.Invalid)
	}

	// Use the driver's own links when it has them.
	u, err := f.store.URL(ctx, key, ttl)
	if !errors.Is(err, ErrNoLinks) {
		return u, err
	}

	switch {
	case f.links == nil:
		return "", ErrNoLinks
	case f.place == "":
		return "", fmt.Errorf("%w: the store is not a Placer", ErrNoLinks)
	}

	// Seal the expiry and the key.
	plain := binary.BigEndian.AppendUint64(make([]byte, 0, expirySize+len(key)), uint64(time.Now().Add(ttl).UnixNano()))
	token, err := f.links.Encrypt(f.purpose(), append(plain, key...))
	if err != nil {
		return "", fmt.Errorf("storage: seal link: %w", err)
	}

	return f.linkPath + "?t=" + token, nil
}

// purpose is the Signer purpose of this storage's links. It names LinkPath
// and the store's place, so a link opens only the storage that made it.
func (f *Files) purpose() string { return "storage:link:" + f.linkPath + ":" + f.place }

// ServeLink answers a link URL made: it opens the token in the query
// parameter t, checks its expiry and serves the file. Route it at LinkPath.
func (f *Files) ServeLink(w http.ResponseWriter, r *http.Request) error {
	if f == nil {
		return errNoFiles
	}

	// Any fault in the token is ErrNotFound, so a caller learns nothing.
	switch {
	case f.links == nil:
		return fmt.Errorf("%w: no link signer", ErrNotFound)
	case f.place == "":
		return fmt.Errorf("%w: the store is not a Placer", ErrNotFound)
	}

	plain, err := f.links.Decrypt(f.purpose(), r.URL.Query().Get("t"))
	if err != nil || len(plain) <= expirySize {
		return fmt.Errorf("%w: link does not open", ErrNotFound)
	}

	expiry := time.Unix(0, int64(binary.BigEndian.Uint64(plain)))
	if !time.Now().Before(expiry) {
		return fmt.Errorf("%w: link expired at %s", ErrNotFound, expiry.UTC().Format(time.RFC3339))
	}

	key := string(plain[expirySize:])
	if CheckKey(key) != nil {
		return fmt.Errorf("%w: link holds a bad key", ErrNotFound)
	}

	return f.Serve(w, r, key)
}
