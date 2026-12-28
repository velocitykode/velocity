package config

import (
	"errors"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.vel.build/velocity/problem"
)

// envFile writes text to a .env file and returns its path.
func envFile(t *testing.T, text string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), ".env")
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}

	return path
}

// unset removes key from the process environment until the test ends.
func unset(t *testing.T, key string) {
	t.Helper()
	t.Setenv(key, "")
	if err := os.Unsetenv(key); err != nil {
		t.Fatal(err)
	}
}

// TestParseEnv checks the keys and values each form of line gives.
func TestParseEnv(t *testing.T) {
	for _, tt := range []struct {
		name string
		text string
		want map[string]string
	}{
		{"empty file", "", nil},
		{"plain", "APP_NAME=shop\nAPP_PORT=9000\n", map[string]string{"APP_NAME": "shop", "APP_PORT": "9000"}},
		{"no newline at the end", "APP_NAME=shop", map[string]string{"APP_NAME": "shop"}},
		{"windows line ends", "APP_NAME=shop\r\nAPP_PORT=9000\r\n", map[string]string{"APP_NAME": "shop", "APP_PORT": "9000"}},
		{"blank lines and comments", "\n# the app\n  # indented\nAPP_NAME=shop\n\n", map[string]string{"APP_NAME": "shop"}},
		{"comment after a value", "APP_NAME=shop # the name\n", map[string]string{"APP_NAME": "shop"}},
		{"# inside a value", "APP_NAME=shop#1\n", map[string]string{"APP_NAME": "shop#1"}},
		{"= inside a value", "APP_KEY=abc==\n", map[string]string{"APP_KEY": "abc=="}},
		{"no value", "APP_NAME=\nAPP_KEY= # later\n", map[string]string{"APP_NAME": "", "APP_KEY": ""}},
		{"quotes", "A=\"my shop # 1\"\nB='my shop' # name\nC=\"\"\n", map[string]string{"A": "my shop # 1", "B": "my shop", "C": ""}},
		{"taken as written", `A=$HOME` + "\n" + `B="a\nb"` + "\n", map[string]string{"A": "$HOME", "B": `a\nb`}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parseEnv(".env", tt.text)
			if err != nil || !maps.Equal(got, tt.want) {
				t.Errorf("got %q, %v; want %q, nil", got, err, tt.want)
			}
		})
	}
}

// TestParseEnvErrors checks that every bad line is reported by number, that no
// error repeats a value, and that nothing is returned.
func TestParseEnvErrors(t *testing.T) {
	got, err := parseEnv(".env", "APP_NAME=shop\nhunter2\n=hunter2\nexport APP_KEY=hunter2\nA=\"hunter2\nB='hunter2' hunter2\nAPP_NAME=hunter2\n")
	want := "config: bad env file: .env:2: not KEY=value\n" +
		"config: bad env file: .env:3: not KEY=value\n" +
		"config: bad env file: .env:4: not KEY=value\n" +
		"config: bad env file: .env:5: A has a bad quote\n" +
		"config: bad env file: .env:6: B has a bad quote\n" +
		"config: bad env file: .env:7: APP_NAME is listed twice"
	if got != nil || err == nil || err.Error() != want {
		t.Fatalf("got %q, %v; want nil,\n%s", got, err, want)
	}

	if !errors.Is(err, ErrFile) || !errors.Is(err, problem.Invalid) {
		t.Error("the error is not ErrFile of class problem.Invalid")
	}
}

// TestSetEnv checks that a key already set keeps its value, even an empty one,
// and that the others are set for os.Getenv.
func TestSetEnv(t *testing.T) {
	t.Setenv("TEST_SET", "environment")
	t.Setenv("TEST_EMPTY", "")
	unset(t, "TEST_FILE")
	if err := setEnv(envFile(t, "TEST_SET=file\nTEST_EMPTY=file\nTEST_FILE=file\n")); err != nil {
		t.Fatal(err)
	}

	for key, want := range map[string]string{"TEST_SET": "environment", "TEST_EMPTY": "", "TEST_FILE": "file"} {
		if got := os.Getenv(key); got != want {
			t.Errorf("%s = %q, want %q", key, got, want)
		}
	}
}

// TestSetEnvErrors checks that a missing file sets nothing, while a path that
// cannot be read, a bad line and a value the system refuses fail.
func TestSetEnvErrors(t *testing.T) {
	dir := t.TempDir()
	if err := setEnv(filepath.Join(dir, ".env")); err != nil {
		t.Errorf("missing file: %v, want nil", err)
	}

	// A file it cannot read is ErrFile, naming the path and keeping the cause.
	if err := setEnv(dir); !errors.Is(err, ErrFile) || !errors.Is(err, problem.Invalid) || !strings.Contains(err.Error(), dir) {
		t.Errorf("folder: %v, want ErrFile naming %s", err, dir)
	}

	unset(t, "TEST_FILE")
	for _, text := range []string{"TEST_FILE=file\nbad\n", "TEST_FILE=hunter2\x00\n"} {
		err := setEnv(envFile(t, text))
		if _, set := os.LookupEnv("TEST_FILE"); set || !errors.Is(err, ErrFile) || strings.Contains(err.Error(), "hunter2") {
			t.Errorf("%q: set %v, %v; want unset, ErrFile without the value", text, set, err)
		}
	}
}

// TestFindEnv checks which .env is used from a subfolder: the nearest one at
// or below the folder with go.mod, and none above it or without a go.mod; and
// that a go.mod at or above the current folder marks a source checkout.
func TestFindEnv(t *testing.T) {
	for _, tt := range []struct {
		name     string
		files    []string
		want     string
		checkout bool
	}{
		{"in the current folder", []string{"app/cmd/api/.env", "app/.env", "app/go.mod"}, ".env", true},
		{"in the current folder without go.mod", []string{"app/cmd/api/.env"}, ".env", false},
		{"next to go.mod", []string{"app/.env", "app/go.mod"}, "app/.env", true},
		{"nearest wins", []string{"app/cmd/.env", "app/.env", "app/go.mod"}, "app/cmd/.env", true},
		{"above go.mod", []string{".env", "app/go.mod"}, ".env", true},
		{"no go.mod", []string{"app/.env"}, ".env", false},
		{"go.mod without .env", []string{"app/go.mod"}, ".env", true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			// Run from app/cmd/api.
			root := t.TempDir()
			t.Chdir(root)
			if err := os.MkdirAll("app/cmd/api", 0o755); err != nil {
				t.Fatal(err)
			}

			for _, name := range tt.files {
				if err := os.WriteFile(name, nil, 0o600); err != nil {
					t.Fatal(err)
				}
			}

			t.Chdir(filepath.Join(root, "app/cmd/api"))
			want := tt.want
			if want != ".env" {
				want = filepath.Join(root, want)
			}

			if got, checkout := findEnv(); got != want || checkout != tt.checkout {
				t.Errorf("got %s, %v; want %s, %v", got, checkout, want, tt.checkout)
			}
		})
	}
}

// TestLoad checks the order of sources: the environment, then .env in the
// current folder, then the default. os.Getenv sees the .env values too. A bad
// .env fails with the zero value.
func TestLoad(t *testing.T) {
	type settings struct {
		Addr string `env:"TEST_LOAD_ADDR" default:":8080"`
		Name string `env:"TEST_LOAD_NAME" default:"app"`
		Port int    `env:"TEST_LOAD_PORT" default:"80"`
	}

	path := envFile(t, "TEST_LOAD_NAME=file\nTEST_LOAD_PORT=9000\nTEST_LOAD_LIB=file\n")
	t.Chdir(filepath.Dir(path))
	t.Setenv("TEST_LOAD_NAME", "environment")
	unset(t, "TEST_LOAD_PORT")
	unset(t, "TEST_LOAD_LIB")
	got, err := Load[settings]()
	if want := (settings{Addr: ":8080", Name: "environment", Port: 9000}); err != nil || got != want {
		t.Errorf("got %+v, %v; want %+v, nil", got, err, want)
	}

	if lib := os.Getenv("TEST_LOAD_LIB"); lib != "file" {
		t.Errorf("os.Getenv = %q, want file", lib)
	}

	if err := os.WriteFile(path, []byte("TEST_LOAD_PORT\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	got, err = Load[settings]()
	if !errors.Is(err, ErrFile) || got != (settings{}) {
		t.Errorf("bad .env: got %+v, %v; want zero, ErrFile", got, err)
	}
}

// TestLoadSameKey checks a key that is in the environment and in .env: an
// empty environment value still wins, and so the default applies, and a
// repeat inside .env still fails.
func TestLoadSameKey(t *testing.T) {
	type settings struct {
		Name string `env:"TEST_LOAD_NAME" default:"app"`
	}

	for _, tt := range []struct {
		name    string
		environ string
		file    string
		want    string
		err     error
	}{
		{"empty in the environment", "", "TEST_LOAD_NAME=file\n", "app", nil},
		{"twice in .env", "environment", "TEST_LOAD_NAME=a\nTEST_LOAD_NAME=b\n", "", ErrFile},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Chdir(filepath.Dir(envFile(t, tt.file)))
			t.Setenv("TEST_LOAD_NAME", tt.environ)
			got, err := Load[settings]()
			if got.Name != tt.want || !errors.Is(err, tt.err) {
				t.Errorf("got %q, %v; want %q, %v", got.Name, err, tt.want, tt.err)
			}
		})
	}
}

// TestWriteEnv checks that WriteEnv replaces the key's line or adds one,
// keeping every other line.
func TestWriteEnv(t *testing.T) {
	cases := []struct {
		name, before, want string
	}{
		{"no file", "", "APP_KEY=new\n"},
		{"replaced", "A=1\nAPP_KEY=old\n# note\nB=2\n", "A=1\nAPP_KEY=new\n# note\nB=2\n"},
		{"indented", "  APP_KEY=old\n", "APP_KEY=new\n"},
		{"listed twice", "APP_KEY=old\nAPP_KEY=older\n", "APP_KEY=new\n"},
		{"added", "A=1\n", "A=1\nAPP_KEY=new\n"},
		{"added after a last line with no newline", "A=1", "A=1\nAPP_KEY=new\n"},
		{"comment kept", "# APP_KEY=old\n", "# APP_KEY=old\nAPP_KEY=new\n"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			// Start in an empty folder, with the file when the case has one.
			t.Chdir(t.TempDir())
			if c.before != "" {
				if err := os.WriteFile(".env", []byte(c.before), 0o640); err != nil {
					t.Fatal(err)
				}
			}

			// Write the key.
			path, err := WriteEnv("APP_KEY", "new")
			if err != nil || path != ".env" {
				t.Fatalf("WriteEnv = %q, %v; want .env, nil", path, err)
			}

			// The file holds the key once, with the other lines as they were.
			got, err := os.ReadFile(".env")
			if err != nil {
				t.Fatal(err)
			}

			if string(got) != c.want {
				t.Errorf("file = %q, want %q", got, c.want)
			}

			// The file is the owner's alone after, whatever its mode was.
			info, err := os.Stat(".env")
			if err != nil {
				t.Fatal(err)
			}

			if info.Mode().Perm() != 0o600 {
				t.Errorf("mode = %v, want 0600", info.Mode().Perm())
			}
		})
	}
}

// TestWriteEnvFails checks that WriteEnv reports a file it cannot read or
// write as ErrFile.
func TestWriteEnvFails(t *testing.T) {
	t.Run("read", func(t *testing.T) {
		// A folder named .env cannot be read as a file.
		t.Chdir(t.TempDir())
		if err := os.Mkdir(".env", 0o700); err != nil {
			t.Fatal(err)
		}

		if _, err := WriteEnv("APP_KEY", "new"); !errors.Is(err, ErrFile) {
			t.Errorf("WriteEnv = %v, want ErrFile", err)
		}
	})

	t.Run("write", func(t *testing.T) {
		// A read-only file cannot be written.
		t.Chdir(t.TempDir())
		if err := os.WriteFile(".env", []byte("A=1\n"), 0o400); err != nil {
			t.Fatal(err)
		}

		if _, err := WriteEnv("APP_KEY", "new"); !errors.Is(err, ErrFile) {
			t.Errorf("WriteEnv = %v, want ErrFile", err)
		}
	})

	t.Run("write-only", func(t *testing.T) {
		// A file that can be opened for writing but not read is not
		// rewritten from nothing.
		t.Chdir(t.TempDir())
		if err := os.WriteFile(".env", []byte("A=1\n"), 0o200); err != nil {
			t.Fatal(err)
		}

		if _, err := WriteEnv("APP_KEY", "new"); !errors.Is(err, ErrFile) {
			t.Errorf("WriteEnv = %v, want ErrFile", err)
		}
	})

	t.Run("read-only folder", func(t *testing.T) {
		// The new file cannot be made beside the old one; the old one stays,
		// and no temporary file is left.
		dir := t.TempDir()
		t.Chdir(dir)
		if err := os.WriteFile(".env", []byte("A=1\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		if err := os.Chmod(dir, 0o500); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })

		if _, err := WriteEnv("APP_KEY", "new"); !errors.Is(err, ErrFile) {
			t.Errorf("WriteEnv = %v, want ErrFile", err)
		}

		entries, _ := os.ReadDir(dir)
		if got, _ := os.ReadFile(".env"); string(got) != "A=1\n" || len(entries) != 1 {
			t.Errorf("file = %q, folder holds %d entries, want 1", got, len(entries))
		}
	})
}

// TestWriteEnvLink checks that WriteEnv writes the file a .env link names and
// keeps the link.
func TestWriteEnvLink(t *testing.T) {
	// .env links to a file in another folder.
	dir := t.TempDir()
	target := filepath.Join(t.TempDir(), "app.env")
	if err := os.WriteFile(target, []byte("A=1\n"), 0o640); err != nil {
		t.Fatal(err)
	}

	t.Chdir(dir)
	if err := os.Symlink(target, ".env"); err != nil {
		t.Fatal(err)
	}

	// Write the key through it.
	if _, err := WriteEnv("APP_KEY", "new"); err != nil {
		t.Fatal(err)
	}

	// The target holds the key and is the owner's alone; .env is still the
	// link.
	got, err := os.ReadFile(target)
	if err != nil || string(got) != "A=1\nAPP_KEY=new\n" {
		t.Errorf("target = %q, %v", got, err)
	}

	if info, err := os.Lstat(".env"); err != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Errorf(".env is no longer a link: %v, %v", info, err)
	}

	if info, err := os.Stat(target); err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("target mode = %v, %v", info, err)
	}
}

// TestPutEnvKeep checks that putEnv with keep leaves a value the file holds
// and writes over an empty one, and refuses a file it cannot parse.
func TestPutEnvKeep(t *testing.T) {
	for _, tt := range []struct {
		name, before, want, file string
	}{
		{"value kept", "APP_KEY=theirs\n", "theirs", "APP_KEY=theirs\n"},
		{"empty written", "A=1\nAPP_KEY=\n", "mine", "A=1\nAPP_KEY=mine\n"},
		{"missing written", "A=1\n", "mine", "A=1\nAPP_KEY=mine\n"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			path := envFile(t, tt.before)
			got, err := putEnv(path, "APP_KEY", "mine", true)
			file, _ := os.ReadFile(path)
			if err != nil || got != tt.want || string(file) != tt.file {
				t.Errorf("putEnv = %q, %v; file %q; want %q, file %q", got, err, file, tt.want, tt.file)
			}
		})
	}

	// A file it cannot parse is left as it is.
	path := envFile(t, "APP_KEY\n")
	if _, err := putEnv(path, "APP_KEY", "mine", true); !errors.Is(err, ErrFile) {
		t.Errorf("bad file: %v, want ErrFile", err)
	}
}

// TestEnvSize checks that a .env over 1 MiB, or with a line over 64 KiB, is
// refused without its text in the error.
func TestEnvSize(t *testing.T) {
	unset(t, "TEST_FILE")
	long := "TEST_FILE=" + strings.Repeat("x", 64<<10-len("TEST_FILE="))
	if err := setEnv(envFile(t, long+"\n")); err != nil || len(os.Getenv("TEST_FILE")) != 64<<10-len("TEST_FILE=") {
		t.Errorf("64 KiB line: %v, want it set", err)
	}

	unset(t, "TEST_FILE")
	for name, text := range map[string]string{
		"line": "A=1\nTEST_FILE=hunter2" + strings.Repeat("x", 64<<10) + "\n",
		"file": strings.Repeat("# hunter2 comment line\n", (1<<20)/23+1),
	} {
		path := envFile(t, text)
		err := setEnv(path)
		want := map[string]string{"line": path + ":2: line is over 64 KiB", "file": path + ": file is over 1 MiB"}[name]
		if !errors.Is(err, ErrFile) || !strings.Contains(err.Error(), want) || strings.Contains(err.Error(), "hunter2") {
			t.Errorf("%s: %v, want ErrFile with %q", name, err, want)
		}
	}

	if _, set := os.LookupEnv("TEST_FILE"); set {
		t.Error("TEST_FILE is set from a refused file")
	}
}

// TestWriteEnvRefused checks that WriteEnv refuses a key that is not one and
// a value that would add a line, and leaves the file as it is.
func TestWriteEnvRefused(t *testing.T) {
	t.Chdir(t.TempDir())
	if err := os.WriteFile(".env", []byte("A=1\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	for _, c := range []struct{ key, value, want string }{
		{"B\nAPP_KEY", "x", `"B\nAPP_KEY" is not a key such as MAIL_PORT`},
		{"lower", "x", `"lower" is not a key such as MAIL_PORT`},
		{"", "x", `"" is not a key such as MAIL_PORT`},
		{"B", "x\nAPP_KEY=hunter2", `the value for B has a line break or NUL`},
		{"B", "x\rhunter2", `the value for B has a line break or NUL`},
		{"B", "x\x00hunter2", `the value for B has a line break or NUL`},
	} {
		_, err := WriteEnv(c.key, c.value)
		if !errors.Is(err, ErrFile) || !strings.Contains(err.Error(), c.want) || strings.Contains(err.Error(), "hunter2") {
			t.Errorf("WriteEnv(%q, %q) = %v, want ErrFile with %q", c.key, c.value, err, c.want)
		}
	}

	if got, _ := os.ReadFile(".env"); string(got) != "A=1\n" {
		t.Errorf("file = %q, want it unchanged", got)
	}
}
