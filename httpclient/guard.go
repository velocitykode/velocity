package httpclient

import (
	"context"
	"net/netip"
	"syscall"

	"go.vel.build/velocity/internal/netguard"
)

// guard returns the net.Dialer ControlContext that refuses an address that is
// not public and not in allow. Go calls it with the resolved IP, before the
// connect, for every connection. The error leaves the address out, so it is
// no map of the names the app resolves.
func guard(allow []netip.Prefix) func(context.Context, string, string, syscall.RawConn) error {
	return func(_ context.Context, _, address string, _ syscall.RawConn) error {
		ap, err := netip.ParseAddrPort(address)
		if err != nil || !netguard.Allowed(ap.Addr(), allow) {
			return ErrBlocked
		}

		return nil
	}
}
