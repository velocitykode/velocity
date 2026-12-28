package config

import (
	"cmp"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"go.vel.build/velocity/problem"
)

// ErrFile means the .env file cannot be read, has a bad line, or cannot be
// written.
var ErrFile = problem.New(problem.Invalid, "config: bad env file")

// maxEnv is the largest .env read, and maxLine the longest line in it, in
// bytes.
const (
	maxEnv  = 1 << 20
	maxLine = 64 << 10
)

// findEnv returns the path of the nearest .env, from the current folder up to
// the one with go.mod, and whether there is a go.mod: a source checkout. It
// returns .env, the path in the current folder, when there is none or no
// folder has a go.mod.
func findEnv() (string, bool) {
	// Start with the .env in the current folder, if there is one. Without a
	// known folder the climb looks only at the current one.
	const name = ".env"
	dir, _ := os.Getwd()
	found := ""
	if exists(name) {
		found = name
	}

	// Climb to go.mod, keeping the first .env on the way.
	for !exists(filepath.Join(dir, "go.mod")) {
		parent := filepath.Dir(dir)
		if parent == dir {
			return name, false
		}

		dir = parent
		if path := filepath.Join(dir, name); found == "" && exists(path) {
			found = path
		}
	}

	return cmp.Or(found, name), true
}

// exists reports whether path is there, even if it cannot be read.
func exists(path string) bool {
	_, err := os.Stat(path)
	return !errors.Is(err, fs.ErrNotExist)
}

// setEnv sets each key of the env file at path in the process environment. A
// key that is already set keeps its value, even an empty one. A missing file
// sets nothing.
func setEnv(path string) error {
	// Read the file, if there is one.
	data, err := readEnv(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}

	if err != nil {
		return fmt.Errorf("%w: %s: %w", ErrFile, path, err)
	}

	// Turn its lines into keys and values.
	vars, err := parseEnv(path, string(data))
	if err != nil {
		return err
	}

	// Set the keys the environment does not have.
	for key, value := range vars {
		if _, set := os.LookupEnv(key); set {
			continue
		}

		if err := os.Setenv(key, value); err != nil {
			return fmt.Errorf("%w: %s: %q: %w", ErrFile, path, key, err)
		}
	}

	return nil
}

// readEnv returns the text of the env file at path. It refuses a file that
// is not a regular one, such as a named pipe, one a user other than the
// process's or root owns, one the group or others may write, and one over
// 1 MiB.
func readEnv(path string) ([]byte, error) {
	// Open the file without waiting, so a named pipe is refused below
	// instead of holding the call.
	f, err := os.OpenFile(path, os.O_RDONLY|openNow, 0)
	if err != nil {
		return nil, err
	}

	defer f.Close()

	// Check it is a regular file, who owns it and who may write it.
	info, err := f.Stat()
	switch {
	case err != nil:
	case !info.Mode().IsRegular():
		err = errors.New("not a regular file")
	default:
		err = checkOwner(info)
	}

	if err != nil {
		return nil, err
	}

	// Read it, one byte past the most to see a file that is longer.
	data, err := io.ReadAll(io.LimitReader(f, maxEnv+1))
	if err == nil && len(data) > maxEnv {
		err = errors.New("file is over 1 MiB")
	}

	if err != nil {
		return nil, err
	}

	return data, nil
}

// WriteEnv sets key to value in the .env file Load reads and returns its path,
// replacing the file whole, under a flock lock where there is one, so readers
// see the old or new file. It keeps a link, leaves the file readable and
// writable by its owner alone (0600), and fails with ErrFile on a file it cannot
// read or write, a key not shaped like MAIL_PORT, or a value with a line
// break or NUL.
func WriteEnv(key, value string) (string, error) {
	// Refuse a key that is not one and a value that would add a line.
	path, _ := findEnv()
	switch {
	case !isKey(key):
		return path, fmt.Errorf("%w: %s: %q is not a key such as MAIL_PORT", ErrFile, path, key)
	case strings.ContainsAny(value, "\r\n\x00"):
		return path, fmt.Errorf("%w: %s: the value for %s has a line break or NUL", ErrFile, path, key)
	}

	// Write the line.
	if _, err := putEnv(path, key, value, false); err != nil {
		return path, fmt.Errorf("%w: %s: %w", ErrFile, path, err)
	}

	return path, nil
}

// putEnv sets key to value in the env file at path, under an exclusive lock,
// and returns the value the file holds for key after. With keep, a file that
// already gives key a value, as another process may have written, is left as
// it is and that value returned.
func putEnv(path, key, value string, keep bool) (string, error) {
	// Write through a link to the file it names; a missing file is made, the
	// owner's alone.
	file, err := filepath.EvalSymlinks(path)
	if err != nil {
		file = path
	}

	// Lock the file, so a second process waits, then reads what the first
	// wrote. Opening it for writing refuses a read-only file, and opening it
	// without waiting refuses a named pipe no one reads.
	f, err := os.OpenFile(file, os.O_WRONLY|os.O_CREATE|openNow, 0o600)
	if err != nil {
		return "", err
	}

	defer lockFile(f)()

	// Read the file by its path, as it is now, and who may read it.
	data, err := readEnv(file)
	if err != nil {
		return "", err
	}

	info, _ := os.Stat(file)

	// Keep a value another process wrote.
	if keep {
		vars, err := parseEnv(path, string(data))
		if err != nil {
			return "", err
		}

		if vars[key] != "" {
			return vars[key], nil
		}
	}

	// Write the lines to a new file beside it, the owner's alone until it has
	// the old file's owner and mode, then put it in the file's place.
	tmp := filepath.Join(filepath.Dir(file), ".env.tmp-"+rand.Text())
	err = writeFile(tmp, setLine(string(data), key, value), info)
	if err == nil {
		err = os.Rename(tmp, file)
	}

	if err != nil {
		_ = os.Remove(tmp)
		return "", err
	}

	return value, nil
}

// setLine returns text with key's line set to value, or one added, and every
// other line as it is.
func setLine(text, key, value string) string {
	// Replace the key's line; a repeat of it goes.
	var b strings.Builder
	found := false
	for line := range strings.Lines(text) {
		k, _, _ := strings.Cut(strings.TrimSpace(line), "=")
		if k != key {
			b.WriteString(line)
			continue
		}

		if !found {
			b.WriteString(key + "=" + value + "\n")
		}

		found = true
	}

	// Add the key when no line held it.
	if !found {
		if b.Len() > 0 && !strings.HasSuffix(b.String(), "\n") {
			b.WriteString("\n")
		}

		b.WriteString(key + "=" + value + "\n")
	}

	return b.String()
}

// writeFile makes the file name with text, gives it the owner and group of
// info, the file it replaces, and leaves it readable and writable by its
// owner alone, whatever info's mode was, so a key written into a .env copied
// with wide bits is not readable by others. It syncs the file to disk.
func writeFile(name, text string, info os.FileInfo) error {
	f, err := os.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}

	_, werr := f.WriteString(text)

	keepOwner(f, info)

	return errors.Join(werr, f.Chmod(0o600), f.Sync(), f.Close())
}

// parseEnv returns the keys in text and their values, or every problem it
// found. path names the file in errors, which never repeat a value. A line
// over 64 KiB is refused.
func parseEnv(path, text string) (map[string]string, error) {
	vars := map[string]string{}
	var errs []error
	n := 0
	for line := range strings.Lines(text) {
		// Count the line, refuse it if it is too long, and skip it if it is
		// blank or a comment.
		n++
		bad := func(detail string) {
			errs = append(errs, fmt.Errorf("%w: %s:%d: %s", ErrFile, path, n, detail))
		}

		if len(strings.TrimRight(line, "\r\n")) > maxLine {
			bad("line is over 64 KiB")
			continue
		}

		line = strings.TrimSpace(line)
		if line == "" || line[0] == '#' {
			continue
		}

		// Split the key from the value; a key has no spaces.
		key, raw, ok := strings.Cut(line, "=")
		if !ok || key == "" || strings.ContainsAny(key, " \t") {
			bad("not KEY=value")
			continue
		}

		// Unquote the value; a key may be listed once.
		value, ok := unquote(strings.TrimSpace(raw))
		_, twice := vars[key]
		switch {
		case !ok:
			bad(key + " has a bad quote")
		case twice:
			bad(key + " is listed twice")
		}

		vars[key] = value
	}

	if err := errors.Join(errs...); err != nil {
		return nil, err
	}

	return vars, nil
}

// unquote returns the value in s without its quotes and the comment after it.
// It reports false when a quote is not closed or text follows it.
func unquote(s string) (string, bool) {
	// Without quotes, the value ends at a # that starts a word.
	if s == "" || s[0] != '"' && s[0] != '\'' {
		for i := range len(s) {
			if s[i] == '#' && (i == 0 || s[i-1] == ' ' || s[i-1] == '\t') {
				return strings.TrimSpace(s[:i]), true
			}
		}

		return s, true
	}

	// With quotes, only a comment may follow the closing one.
	value, rest, ok := strings.Cut(s[1:], s[:1])
	rest = strings.TrimSpace(rest)

	return value, ok && (rest == "" || rest[0] == '#')
}
