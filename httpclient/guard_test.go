package httpclient

import (
	"testing"
)

// TestGuard checks the ControlContext on the address strings Go passes it,
// and that one it cannot parse is refused.
func TestGuard(t *testing.T) {
	g := guard(nil)
	for address, ok := range map[string]bool{
		"93.184.215.14:443": true, "[2606:4700::1111]:443": true, "127.0.0.1:80": false,
		"[::1]:80": false, "[fe80::1%en0]:80": false, "localhost:80": false, "": false, "1.2.3.4": false,
	} {
		if err := g(t.Context(), "tcp", address, nil); (err == nil) != ok {
			t.Errorf("guard(%q) = %v", address, err)
		}
	}
}
