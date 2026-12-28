package config

import (
	"cmp"
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
)

// stderr gets the line Load writes when it makes an app key. Tests replace
// it.
var stderr io.Writer = os.Stderr

// makeAppKey writes a new key for key, the app key, to the .env at path and
// sets it in the environment, in a source checkout when key has no value and
// the file exists.
// preset says the environment set key itself, before .env: an empty value
// there hides a key the file holds, which is left as it is. Another
// process's key, written first, is taken instead.
func makeAppKey(path, key string, preset bool) error {
	// Only an empty key with a .env to write, in a source checkout, is made.
	if !Checkout() || os.Getenv(key) != "" || !exists(path) {
		return nil
	}

	// Leave a key the file holds behind an empty environment value. setEnv
	// has read the file already, so a second read that fails leaves putEnv
	// to report it.
	if preset {
		data, _ := readEnv(path)
		if vars, _ := parseEnv(path, string(data)); vars[key] != "" {
			return nil
		}
	}

	// Write a new key, or take the one another process wrote first.
	made := newKey()
	value, err := putEnv(path, key, made, true)
	if err != nil {
		return fmt.Errorf("%w: %s: write %s: %w; set %s or make the file writable", ErrFile, path, key, err, key)
	}

	// Use it for this run; key is a valid name, so Setenv takes it.
	_ = os.Setenv(key, value)

	// Say so once, in the process that wrote it, without the value.
	if value == made {
		abs, _ := filepath.Abs(path)
		fmt.Fprintf(stderr, "config: %s was not set; wrote a new key to %s\n", key, cmp.Or(abs, path))
	}

	return nil
}

// appKey returns the key of t's AppKey field, and whether Load may make it:
// a field of t itself, a Secret, with an env tag and no default.
func appKey(t reflect.Type) (string, bool) {
	if t.Kind() != reflect.Struct {
		return "", false
	}

	f, ok := t.FieldByName("AppKey")
	key, tagged := f.Tag.Lookup("env")
	_, hasDef := f.Tag.Lookup("default")
	return key, ok && len(f.Index) == 1 && tagged && isKey(key) && !hasDef && f.Type == reflect.TypeFor[Secret]()
}

// newKey returns a new app key: 32 random bytes in standard base64, the form
// crypt takes.
func newKey() string {
	b := make([]byte, 32)
	rand.Read(b)

	return base64.StdEncoding.EncodeToString(b)
}
