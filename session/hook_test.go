package session

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"go.vel.build/velocity/internal/sessionhook"
	"go.vel.build/velocity/internal/userkey"
)

func TestLiveCheck(t *testing.T) {
	ctx := t.Context()
	if sessionhook.Live(ctx, "u1") != nil {
		t.Fatal("a check without a session")
	}

	fresh := func(user string) data {
		return data{created: now(), seen: now(), values: map[string]string{userkey.Key: user}}
	}

	check := func(m *Manager, d data, user string) (bool, error) {
		s := &Session{m: m, id: "id1", data: d}

		return sessionhook.Live(context.WithValue(ctx, sessionKey{}, s), user)(ctx)
	}

	// The cookie driver: its own data, until it expires.
	cookie := &Manager{idle: time.Hour, absolute: 8 * time.Hour}
	old := fresh("u1")
	old.seen = now().Add(-2 * time.Hour)
	for _, c := range []struct {
		d    data
		user string
		want bool
	}{{fresh("u1"), "u1", true}, {fresh("u1"), "u2", false}, {old, "u1", false}} {
		if ok, err := check(cookie, c.d, c.user); ok != c.want || err != nil {
			t.Errorf("cookie %v for %s = %v %v", c.d.values, c.user, ok, err)
		}
	}

	// A store: the record must be there, a session, unexpired, the user's.
	store := newMemStore()
	m := &Manager{store: store, idle: time.Hour, absolute: 8 * time.Hour}
	d := fresh("u1")
	for _, c := range []struct {
		name string
		raw  []byte
		user string
		want bool
	}{
		{"live", encode(&d), "u1", true},
		{"another user", encode(&d), "u2", false},
		{"expired", encode(&old), "u1", false},
		{"marker", marker("id1", true), "u1", false},
		{"bad record", []byte("x"), "u1", false},
		{"missing", nil, "u1", false},
	} {
		delete(store.m, "id1")
		if c.raw != nil {
			store.m["id1"], store.v["id1"] = c.raw, 1
		}

		if ok, err := check(m, data{}, c.user); ok != c.want || err != nil {
			t.Errorf("%s = %v %v", c.name, ok, err)
		}
	}

	store.loadErr = errors.New("disk")
	if _, err := check(m, data{}, "u1"); err == nil {
		t.Fatal("a store error passed")
	}
}

// TestLiveCheckRace checks that the cookie driver's check reads the user
// under the lock while Put writes the same map; run it with -race.
func TestLiveCheckRace(t *testing.T) {
	m := &Manager{idle: time.Hour, absolute: 8 * time.Hour}
	s := &Session{m: m, id: "id1", data: data{created: now(), seen: now(), values: map[string]string{userkey.Key: "u1"}}}
	ctx := context.WithValue(t.Context(), sessionKey{}, s)
	check := sessionhook.Live(ctx, "u1")

	// Check and write at once.
	var wg sync.WaitGroup
	wg.Go(func() {
		for range 2000 {
			_, _ = check(ctx)
		}
	})
	wg.Go(func() {
		for i := range 2000 {
			s.Put("k", string(rune('a'+i%26)))
		}
	})
	wg.Wait()
}

// TestHasUser checks which store records count as signed in: data naming a
// user and a signed-in marker, not a guest's data, a guest marker or bytes
// that do not decode.
func TestHasUser(t *testing.T) {
	user := data{created: now(), seen: now(), values: map[string]string{userkey.Key: "u1"}}
	guest := data{created: now(), seen: now(), values: map[string]string{"cart": "3"}}
	for _, c := range []struct {
		name   string
		record []byte
		want   bool
	}{
		{"user data", encode(&user), true},
		{"guest data", encode(&guest), false},
		{"signed-in marker", marker(testID('a'), true), true},
		{"guest marker", marker(testID('a'), false), false},
		{"garbage", []byte("x"), false},
		{"empty", nil, false},
	} {
		if got := sessionhook.HasUser(c.record); got != c.want {
			t.Errorf("%s = %v, want %v", c.name, got, c.want)
		}
	}
}
