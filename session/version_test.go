package session

import (
	"errors"
	"net/http"
	"sync"
	"testing"
	"time"

	"go.vel.build/velocity/internal/testkit"
	"go.vel.build/velocity/web"
)

func TestCraftedRecordThroughManager(t *testing.T) {
	m, dir := fileManager(t)
	h := newRouter(t, m, kv)
	v := login(t, m)
	id := records(t, dir)[0]

	// The store accepts the header; the manager refuses the data and
	// deletes the record.
	writeRecord(t, dir, id, now().Add(time.Hour), 9, []byte("not session data"))
	if got := get(t, h, v, "user"); got != "<none>" {
		t.Errorf("crafted record loaded %q", got)
	}

	if got := records(t, dir); len(got) != 0 {
		t.Errorf("records = %v", got)
	}
}

func TestConflictThroughR2(t *testing.T) {
	s := newMemStore()
	m, err := NewStore(testCfg, testkit.Keyring(t), s)
	if err != nil {
		t.Fatal(err)
	}

	h := newRouter(t, m, func(r *web.Router) {
		kv(r)
		r.Handle("POST /x", func(w http.ResponseWriter, req *http.Request) error {
			// Another request saved first.
			s.mu.Lock()
			for id := range s.v {
				s.v[id]++
			}
			s.mu.Unlock()

			From(req).Put("n", "1")
			http.Redirect(w, req, "/next", http.StatusSeeOther)
			w.Header().Set("X-After", "leak")

			return nil
		})
	})

	v := login(t, m)
	rec := send(h, "POST", "/x", v)
	hd := rec.Result().Header
	if rec.Code != http.StatusInternalServerError || hd.Get("Location") != "" || hd.Get("X-After") != "" || len(hd.Values("Set-Cookie")) != 0 {
		t.Errorf("got %d, Location %q, X-After %q, Set-Cookie %q; want a bare 500", rec.Code, hd.Get("Location"), hd.Get("X-After"), hd.Values("Set-Cookie"))
	}
}

func TestConflictErrorWrapsErrConflict(t *testing.T) {
	s := newMemStore()
	m, err := NewStore(testCfg, testkit.Keyring(t), s)
	if err != nil {
		t.Fatal(err)
	}

	sess := &Session{m: m, ctx: t.Context(), id: testID('a'), loadedID: testID('a'), version: 4, dirty: true}
	if err := sess.save(http.Header{}); !errors.Is(err, ErrConflict) {
		t.Errorf("save = %v; want ErrConflict", err)
	}

	// A touch only is dropped without a cookie.
	h := http.Header{}
	sess = &Session{m: m, ctx: t.Context(), id: testID('a'), loadedID: testID('a'), version: 4}
	if err := sess.save(h); err != nil || len(h.Values("Set-Cookie")) != 0 {
		t.Errorf("touch save = %v, Set-Cookie %q", err, h.Values("Set-Cookie"))
	}
}

func TestAgedFlashRaceDropsSilently(t *testing.T) {
	m, _ := fileManager(t)
	loaded, release := make(chan struct{}), make(chan struct{})
	h := newRouter(t, m, func(r *web.Router) {
		kv(r)
		r.Handle("POST /flash", func(w http.ResponseWriter, req *http.Request) error {
			From(req).Flash("f", "x")
			return nil
		})
		r.Handle("GET /slow", func(w http.ResponseWriter, req *http.Request) error {
			close(loaded)
			<-release

			return nil
		})
	})

	// A session that brought a flash: two requests read it at once.
	v := cookieValue(t, send(h, "POST", "/flash", login(t, m)))
	var wg sync.WaitGroup
	var slow *http.Response
	wg.Go(func() { slow = send(h, "GET", "/slow", v).Result() })
	<-loaded
	if rec := send(h, "GET", "/get?k=user", v); rec.Code != http.StatusOK {
		t.Fatalf("first reader = %d", rec.Code)
	}

	close(release)
	wg.Wait()

	// The second reader's save only dropped the flash, so its conflict is
	// silent.
	if slow.StatusCode != http.StatusOK || len(slow.Header.Values("Set-Cookie")) != 0 {
		t.Errorf("second reader = %d, Set-Cookie %q", slow.StatusCode, slow.Header.Values("Set-Cookie"))
	}
}

func TestRenewRollbackRemovesNewRecord(t *testing.T) {
	s := newMemStore()
	m, err := NewStore(testCfg, testkit.Keyring(t), s)
	if err != nil {
		t.Fatal(err)
	}

	// The old record moved on: the new one is taken back.
	sess := &Session{m: m, ctx: t.Context(), loadedID: testID('a'), version: 3, dirty: true}
	s.v[testID('a')] = 4
	ok, err := sess.saveRecord(nil)
	if ok || !errors.Is(err, ErrConflict) {
		t.Fatalf("saveRecord = %v, %v; want ErrConflict", ok, err)
	}

	if len(s.m) != 0 {
		t.Errorf("new record left: %d records", len(s.m))
	}
}
