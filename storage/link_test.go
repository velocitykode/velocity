package storage_test

import (
	"encoding/binary"
	"errors"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"go.vel.build/velocity/storage"
)

func TestServeLinkSealedBadKey(t *testing.T) {
	for _, driver := range drivers {
		t.Run(driver, func(t *testing.T) {
			// Seal a link that opens and has not expired, but holds a key
			// CheckKey refuses, as a leaked app key could make.
			keys := newKeys(t, testKey)
			f := newFiles(t, driver, keys)
			for _, key := range []string{"../secret", "a//b", "Up"} {
				plain := binary.BigEndian.AppendUint64(nil, uint64(time.Now().Add(time.Hour).UnixNano()))
				token, err := keys.Encrypt(storage.Purpose(f), append(plain, key...))
				if err != nil {
					t.Fatal(err)
				}

				// ServeLink refuses it as not found and writes nothing.
				w := httptest.NewRecorder()
				err = f.ServeLink(w, httptest.NewRequest("GET", "/files?t="+url.QueryEscape(token), nil))
				if !errors.Is(err, storage.ErrNotFound) || !strings.Contains(err.Error(), "bad key") || w.Body.Len() != 0 {
					t.Errorf("ServeLink(%q) = %v, body %q; want ErrNotFound for a bad key", key, err, w.Body)
				}
			}
		})
	}
}

// placedStore is a fakeStore holding one file, named by its place.
type placedStore struct {
	*fakeStore
	place string
}

// Place returns place.
func (s placedStore) Place() string { return s.place }

// TestLinksNeedPlace checks that only a Placer gets sealed links, and that a
// link opens only a store in the same place, though two stores share the
// Driver and Bucket.
func TestLinksNeedPlace(t *testing.T) {
	keys := newKeys(t, testKey)
	file := func() *fakeStore {
		return &fakeStore{data: []byte("x"), info: storage.Info{Key: "a", Size: 1, Type: "image/png"}}
	}

	open := func(s storage.Store) *storage.Files {
		f, err := storage.NewStore(storage.DefaultConfig(), s, keys)
		if err != nil {
			t.Fatal(err)
		}

		return f
	}

	// A store that is not a Placer gets no link, and opens none.
	plain := open(file())
	if _, err := plain.URL(t.Context(), "a", time.Minute); !errors.Is(err, storage.ErrNoLinks) {
		t.Errorf("URL on a store without a place = %v, want ErrNoLinks", err)
	}

	err := plain.ServeLink(httptest.NewRecorder(), httptest.NewRequest("GET", "/files?t=x", nil))
	if !errors.Is(err, storage.ErrNotFound) || !strings.Contains(err.Error(), "not a Placer") {
		t.Errorf("ServeLink on a store without a place = %v", err)
	}

	// A link opens a store in the same place, and not one in another.
	a, same, b := open(placedStore{file(), "a"}), open(placedStore{file(), "a"}), open(placedStore{file(), "b"})
	link, err := a.URL(t.Context(), "a", time.Minute)
	if err != nil {
		t.Fatal(err)
	}

	for _, tt := range []struct {
		name string
		f    *storage.Files
		ok   bool
	}{{"same place", same, true}, {"other place", b, false}} {
		err := tt.f.ServeLink(httptest.NewRecorder(), httptest.NewRequest("GET", link, nil))
		if (err == nil) != tt.ok || !tt.ok && !errors.Is(err, storage.ErrNotFound) {
			t.Errorf("%s: ServeLink = %v, want opens %v", tt.name, err, tt.ok)
		}
	}
}
