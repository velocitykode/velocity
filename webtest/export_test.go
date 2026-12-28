package webtest

import "time"

// SetWait sets the bound of each wait of a Stream for a test, and returns
// the func that puts it back.
func SetWait(d time.Duration) func() {
	old := wait
	wait = d

	return func() { wait = old }
}
