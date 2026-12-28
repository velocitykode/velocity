package storage

import (
	"errors"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"
)

// TestNil checks every exported method of a nil Files, the storage of an app
// without a StorageDriver: none panics or writes a response, Close does
// nothing, and each other call fails with an ErrNoDriver that says what to
// add.
func TestNil(t *testing.T) {
	const want = "storage: no driver: add StorageDriver to the config, set STORAGE_DRIVER and import the driver's package"

	var f *Files
	ctx, w, r := t.Context(), httptest.NewRecorder(), httptest.NewRequest("POST", "/files?t=x", strings.NewReader("x"))
	calls := map[string]func() error{
		"Put": func() error {
			_, err := f.Put(ctx, "k", strings.NewReader("x"))

			return err
		},
		"Open": func() error {
			rc, _, err := f.Open(ctx, "k")
			if rc != nil {
				t.Errorf("Open = %v, want no file", rc)
			}

			return err
		},
		"Delete": func() error { return f.Delete(ctx, "k") },
		"Serve":  func() error { return f.Serve(w, r, "k") },
		"URL": func() error {
			_, err := f.URL(ctx, "k", time.Minute)

			return err
		},
		"ServeLink": func() error { return f.ServeLink(w, r) },
		"Upload": func() error {
			_, err := f.Upload(w, r, "file", "avatars")

			return err
		},
	}
	for name, call := range calls {
		if err := call(); !errors.Is(err, ErrNoDriver) || err.Error() != want {
			t.Errorf("%s = %v, want %s", name, err, want)
		}
	}

	if w.Body.Len() != 0 || len(w.Header()) != 0 {
		t.Errorf("the response holds %q and %v, want nothing", w.Body, w.Header())
	}

	if err := f.Close(); err != nil {
		t.Errorf("Close = %v, want nil", err)
	}

	// A method added later must join this test.
	for m := range reflect.TypeFor[*Files]().Methods() {
		if m.Name != "Close" && calls[m.Name] == nil {
			t.Errorf("Files.%s is not tested on a nil Files", m.Name)
		}
	}
}
