//go:build darwin || dragonfly || freebsd || linux || netbsd || openbsd

package config

import (
	"fmt"
	"os"
	"syscall"
)

// chown sets an open file's owner and group, and getuid returns the
// process's user id. Tests replace them.
var (
	chown  = (*os.File).Chown
	getuid = os.Getuid
)

// openNow opens a named pipe without waiting for a writer.
const openNow = syscall.O_NONBLOCK

// checkOwner refuses an env file, described by info, that a user other than
// this process's or root owns, or that the group or others may write.
func checkOwner(info os.FileInfo) error {
	// Refuse a file another user owns; root's is taken, as an image copies
	// it.
	if uid := int(info.Sys().(*syscall.Stat_t).Uid); uid != getuid() && uid != 0 {
		return fmt.Errorf("owned by uid %d, not this process's uid %d or root", uid, getuid())
	}

	// Refuse a file the group or others may write.
	if mode := info.Mode().Perm(); mode&0o022 != 0 {
		return fmt.Errorf("group or others may write it (mode %v); run chmod go-w", mode)
	}

	return nil
}

// lockFile takes an exclusive lock on f, waiting while another process holds
// one, and returns the func that lets it go and closes f. On a file system
// without locks it goes on unlocked; the rename still keeps the file whole.
func lockFile(f *os.File) func() error {
	_ = syscall.Flock(int(f.Fd()), syscall.LOCK_EX)

	return f.Close
}

// keepOwner gives f the owner and group of info, the file it replaces, as
// far as the process may: a user may give only their own. Without info, as
// for a new file, it does nothing.
func keepOwner(f *os.File, info os.FileInfo) {
	if info == nil {
		return
	}

	st := info.Sys().(*syscall.Stat_t)
	_ = chown(f, int(st.Uid), int(st.Gid))
}
