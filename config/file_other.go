//go:build !(darwin || dragonfly || freebsd || linux || netbsd || openbsd)

package config

import "os"

// openNow adds no flag: named pipes here are not files in a folder.
const openNow = 0

// checkOwner refuses nothing: files here have no Unix owner and mode bits.
func checkOwner(os.FileInfo) error {
	return nil
}

// lockFile takes no lock on systems without flock. It closes f at once, so
// the rename after it can replace the file.
func lockFile(f *os.File) func() error {
	_ = f.Close()

	return func() error { return nil }
}

// keepOwner does nothing: files here have no Unix owner and group to keep.
func keepOwner(*os.File, os.FileInfo) {}
