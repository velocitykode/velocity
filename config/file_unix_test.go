//go:build darwin || dragonfly || freebsd || linux || netbsd || openbsd

package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// TestPutEnvWaits checks that putEnv waits while another holder has the
// file locked, then reads what that holder wrote and keeps it.
func TestPutEnvWaits(t *testing.T) {
	// Another holder locks the file.
	path := envFile(t, "A=1\n")
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()

	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}

	// putEnv waits for the lock.
	done := make(chan string)
	go func() {
		v, _ := putEnv(path, "APP_KEY", "mine", true)
		done <- v
	}()

	select {
	case v := <-done:
		t.Fatalf("putEnv = %q before the lock was let go", v)
	case <-time.After(100 * time.Millisecond):
	}

	// The holder writes its key, then lets the lock go; putEnv keeps that key.
	if err := os.WriteFile(path, []byte("A=1\nAPP_KEY=theirs\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_UN); err != nil {
		t.Fatal(err)
	}

	if v := <-done; v != "theirs" {
		t.Errorf("putEnv = %q, want theirs", v)
	}
}

// TestKeepOwner checks that a rewritten .env, readable by others before, is
// the owner's alone after, whether or not its owner and group can be kept.
func TestKeepOwner(t *testing.T) {
	// The owner keeps the group; the group and others lose their bits.
	path := envFile(t, "A=1\n")
	if err := os.Chmod(path, 0o640); err != nil {
		t.Fatal(err)
	}

	if _, err := putEnv(path, "APP_KEY", "new", false); err != nil {
		t.Fatal(err)
	}

	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("mode = %v, %v; want 0600", info, err)
	}

	// The group cannot be kept: the file is still the owner's alone.
	old := chown
	chown = func(*os.File, int, int) error { return errors.New("not permitted") }
	t.Cleanup(func() { chown = old })
	if _, err := putEnv(path, "APP_KEY", "newer", false); err != nil {
		t.Fatal(err)
	}

	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("mode = %v, %v; want 0600", info, err)
	}

	// A new file has no old owner to keep.
	keepOwner(nil, nil)
}

// TestEnvOwner checks that a .env another user owns, or that the group or
// others may write, is refused by Load's read and by WriteEnv, naming the
// path.
func TestEnvOwner(t *testing.T) {
	unset(t, "TEST_FILE")

	// Group or others may write it.
	for _, mode := range []os.FileMode{0o620, 0o602} {
		path := envFile(t, "TEST_FILE=1\n")
		if err := os.Chmod(path, mode); err != nil {
			t.Fatal(err)
		}

		want := path + ": group or others may write it (mode " + mode.String() + "); run chmod go-w"
		if err := setEnv(path); !errors.Is(err, ErrFile) || !strings.Contains(err.Error(), want) {
			t.Errorf("setEnv %v: %v, want ErrFile with %q", mode, err, want)
		}

		if _, err := putEnv(path, "APP_KEY", "new", false); err == nil || !strings.Contains(err.Error(), "run chmod go-w") {
			t.Errorf("putEnv %v: %v, want refused", mode, err)
		}
	}

	// Another user owns it.
	old := getuid
	getuid = func() int { return os.Getuid() + 1 }
	t.Cleanup(func() { getuid = old })
	dir := t.TempDir()
	t.Chdir(dir)
	if err := os.WriteFile(".env", []byte("TEST_FILE=1\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	want := fmt.Sprintf(".env: owned by uid %d, not this process's uid %d or root", os.Getuid(), os.Getuid()+1)
	if err := setEnv(".env"); !errors.Is(err, ErrFile) || !strings.Contains(err.Error(), want) {
		t.Errorf("setEnv: %v, want ErrFile with %q", err, want)
	}

	if _, err := WriteEnv("APP_KEY", "new"); !errors.Is(err, ErrFile) || !strings.Contains(err.Error(), "owned by uid") {
		t.Errorf("WriteEnv: %v, want ErrFile naming the owner", err)
	}

	if _, set := os.LookupEnv("TEST_FILE"); set {
		t.Error("TEST_FILE is set from a refused file")
	}

	// A file root owns is taken.
	info, err := os.Stat("/etc/hosts")
	if err != nil {
		t.Fatal(err)
	}

	if err := checkOwner(info); err != nil {
		t.Errorf("checkOwner(root's /etc/hosts) = %v, want nil", err)
	}
}

// TestEnvFIFO checks that a named pipe in place of .env is refused at once
// by Load's read and by WriteEnv, instead of holding them until the other
// end opens.
func TestEnvFIFO(t *testing.T) {
	path := filepath.Join(t.TempDir(), ".env")
	if err := syscall.Mkfifo(path, 0o600); err != nil {
		t.Fatal(err)
	}

	for name, call := range map[string]func() error{
		"putEnv": func() error { _, err := putEnv(path, "APP_KEY", "new", false); return err },
		"setEnv": func() error { return setEnv(path) },
	} {
		done := make(chan error, 1)
		go func() { done <- call() }()

		select {
		case err := <-done:
			if err == nil {
				t.Errorf("%s took a pipe as .env, want refused", name)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("%s(pipe) still waits after 5s", name)
		}
	}

	if err := setEnv(path); !errors.Is(err, ErrFile) || !strings.Contains(err.Error(), path+": not a regular file") {
		t.Errorf("setEnv(pipe) = %v, want ErrFile naming the path", err)
	}
}
