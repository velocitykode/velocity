package apikey

import (
	"sync"
	"time"
)

// maxSeen is the most key ids the window keeps, over its two maps: about
// 5 MB at most, 16-byte ids and a time each. A key that falls out costs one
// UPDATE that matches no row.
const maxSeen = 100_000

// window keeps when this process last wrote each key's last_used_at. It
// holds two maps: when the current one fills, it becomes the previous one,
// and the old previous one goes, so the keys used most stay.
type window struct {
	// mu guards the maps.
	mu sync.Mutex
	// cur and prev map a key id to its last write.
	cur, prev map[string]time.Time
	// half is how many ids cur holds before it turns over.
	half int
}

// newWindow returns a window of at most size ids.
func newWindow(size int) *window {
	return &window{cur: map[string]time.Time{}, prev: map[string]time.Time{}, half: size / 2}
}

// due reports whether id was not written inside the window w before now,
// and if so marks it written at now, so one request in a burst writes.
func (s *window) due(id string, now time.Time, w time.Duration) bool {
	s.mu.Lock()
	defer s.mu.Unlock()

	// A write inside the window: not due.
	last, ok := s.cur[id]
	if !ok {
		last, ok = s.prev[id]
	}

	if ok && now.Sub(last) < w {
		return false
	}

	// Mark it, turning the maps over when cur is full.
	if len(s.cur) >= s.half {
		s.prev, s.cur = s.cur, make(map[string]time.Time, s.half)
	}

	s.cur[id] = now

	return true
}
