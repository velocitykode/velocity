package config

import (
	"bytes"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// keyed is a config with an app key, read from TEST_APP_KEY.
type keyed struct {
	Name   string `env:"TEST_APP_NAME" default:"shop"`
	AppKey Secret `env:"TEST_APP_KEY"`
}

// checkout makes a source checkout in a new folder, a go.mod and a .env with
// env when env is not "-", works in it, and returns the .env's path.
func checkout(t *testing.T, env string) string {
	t.Helper()

	dir := t.TempDir()
	t.Chdir(dir)
	if err := os.WriteFile("go.mod", []byte("module shop\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	if env != "-" {
		if err := os.WriteFile(".env", []byte(env), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	unset(t, "TEST_APP_KEY")
	unset(t, "TEST_APP_NAME")

	return filepath.Join(dir, ".env")
}

// fakeStderr makes stderr the returned buffer until the test ends.
func fakeStderr(t *testing.T) *bytes.Buffer {
	t.Helper()

	var buf bytes.Buffer
	old := stderr
	stderr = &buf
	t.Cleanup(func() { stderr = old })

	return &buf
}

// isKey32 reports whether s is 32 bytes in standard base64.
func isKey32(s string) bool {
	b, err := base64.StdEncoding.Strict().DecodeString(s)
	return err == nil && len(b) == 32
}

// TestLoadMakesAppKey checks that Load in a checkout writes a missing or
// empty AppKey to .env, keeps the other lines, uses the key and says so once
// without the value.
func TestLoadMakesAppKey(t *testing.T) {
	for _, tt := range []struct {
		name, before, rest string
		emptyEnviron       bool
	}{
		{"missing", "TEST_APP_NAME=market\n", "TEST_APP_NAME=market\n", false},
		{"empty", "# keys\nTEST_APP_KEY=\nTEST_APP_NAME=market\n", "# keys\nTEST_APP_NAME=market\n", false},
		{"empty in the environment too", "TEST_APP_NAME=market\n", "TEST_APP_NAME=market\n", true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			path := checkout(t, tt.before)
			if tt.emptyEnviron {
				t.Setenv("TEST_APP_KEY", "")
			}

			out := fakeStderr(t)

			// Load makes the key and fills the struct with it.
			cfg, err := Load[keyed]()
			if err != nil || !isKey32(cfg.AppKey.Reveal()) || cfg.Name != "market" {
				t.Fatalf("Load = %+v, %v", cfg, err)
			}

			// .env holds it, with the other lines as they were.
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}

			line := "TEST_APP_KEY=" + cfg.AppKey.Reveal() + "\n"
			if !strings.Contains(string(data), line) || strings.Replace(string(data), line, "", 1) != tt.rest {
				t.Errorf(".env = %q", data)
			}

			// The environment has it, and stderr says where, never what.
			if os.Getenv("TEST_APP_KEY") != cfg.AppKey.Reveal() {
				t.Error("the environment lacks the key")
			}

			if want := "config: TEST_APP_KEY was not set; wrote a new key to " + path + "\n"; out.String() != want {
				t.Errorf("stderr = %q, want %q", out, want)
			}

			// The next Load reads the same key and writes nothing.
			out.Reset()
			unset(t, "TEST_APP_KEY")
			again, err := Load[keyed]()
			if err != nil || again.AppKey != cfg.AppKey || out.Len() != 0 {
				t.Errorf("second Load = %+v, %v, stderr %q", again, err, out)
			}
		})
	}
}

// TestLoadLeavesAppKey checks the cases where Load makes no key: each leaves
// .env as it was and prints nothing.
func TestLoadLeavesAppKey(t *testing.T) {
	for _, tt := range []struct {
		name    string
		env     string
		environ *string
		gomod   bool
		err     error
	}{
		{"no .env", "-", nil, true, ErrRequired},
		{"no go.mod", "TEST_APP_NAME=market\n", nil, false, ErrRequired},
		{"set in the environment", "TEST_APP_NAME=market\n", new("from-env"), true, nil},
		{"an empty environment value hides the file's key", "TEST_APP_KEY=kept\n", new(""), true, ErrRequired},
		{"in .env", "TEST_APP_KEY=kept\n", nil, true, nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			path := checkout(t, tt.env)
			if !tt.gomod {
				if err := os.Remove("go.mod"); err != nil {
					t.Fatal(err)
				}
			}

			if tt.environ != nil {
				t.Setenv("TEST_APP_KEY", *tt.environ)
			}

			out := fakeStderr(t)
			_, err := Load[keyed]()
			data, _ := os.ReadFile(path)
			if !errors.Is(err, tt.err) || (tt.env != "-" && string(data) != tt.env) || out.Len() != 0 {
				t.Errorf("Load = %v, .env %q, stderr %q; want %v, .env %q", err, data, out, tt.err, tt.env)
			}

			if _, err := os.Stat(path); tt.env == "-" && err == nil {
				t.Error("Load made a .env")
			}
		})
	}
}

// TestLoadAppKeyFields checks that Load makes only a Secret AppKey Parse
// fills from its key: a string, one with a default, another type, no env tag
// or one in a section is left to Parse.
func TestLoadAppKeyFields(t *testing.T) {
	type section struct {
		AppKey Secret `env:"TEST_APP_KEY"`
	}

	for _, tt := range []struct {
		name string
		load func() error
		err  error
	}{
		{"string", func() error {
			_, err := Load[struct {
				AppKey string `env:"TEST_APP_KEY"`
			}]()
			return err
		}, ErrRequired},
		{"default", func() error {
			_, err := Load[struct {
				AppKey Secret `env:"TEST_APP_KEY" default:"x"`
			}]()
			return err
		}, nil},
		{"int", func() error {
			_, err := Load[struct {
				AppKey int `env:"TEST_APP_KEY"`
			}]()
			return err
		}, ErrRequired},
		{"no env tag", func() error {
			_, err := Load[struct{ AppKey Secret }]()
			return err
		}, ErrDeclaration},
		{"bad key", func() error {
			_, err := Load[struct {
				AppKey Secret `env:"app_key"`
			}]()
			return err
		}, ErrDeclaration},
		{"in a section", func() error {
			_, err := Load[struct{ Keys section }]()
			return err
		}, ErrRequired},
		{"not a struct", func() error {
			_, err := Load[string]()
			return err
		}, ErrDeclaration},
	} {
		t.Run(tt.name, func(t *testing.T) {
			path := checkout(t, "")
			fakeStderr(t)
			err := tt.load()
			data, _ := os.ReadFile(path)
			wrote := strings.Contains(string(data), "TEST_APP_KEY=")
			if !errors.Is(err, tt.err) || wrote {
				t.Errorf("Load = %v, .env %q; want %v", err, data, tt.err)
			}
		})
	}
}

// TestLoadAppKeyParent checks that Load writes the key to the .env it reads,
// beside go.mod above the current folder.
func TestLoadAppKeyParent(t *testing.T) {
	path := checkout(t, "")
	if err := os.MkdirAll("cmd/api", 0o755); err != nil {
		t.Fatal(err)
	}

	t.Chdir("cmd/api")
	fakeStderr(t)
	cfg, err := Load[keyed]()
	data, _ := os.ReadFile(path)
	if err != nil || string(data) != "TEST_APP_KEY="+cfg.AppKey.Reveal()+"\n" {
		t.Errorf("Load = %v, parent .env %q", err, data)
	}

	if _, err := os.Stat(".env"); err == nil {
		t.Error("Load made a .env in the current folder")
	}
}

// TestLoadAppKeyReadOnly checks that a .env Load cannot write fails with
// ErrFile, names the key and the fix, and changes nothing.
func TestLoadAppKeyReadOnly(t *testing.T) {
	path := checkout(t, "TEST_APP_NAME=market\n")
	if err := os.Chmod(path, 0o400); err != nil {
		t.Fatal(err)
	}

	out := fakeStderr(t)
	_, err := Load[keyed]()
	if !errors.Is(err, ErrFile) || !strings.Contains(err.Error(), "write TEST_APP_KEY") || !strings.HasSuffix(err.Error(), "; set TEST_APP_KEY or make the file writable") {
		t.Errorf("Load = %v", err)
	}

	if data, _ := os.ReadFile(path); string(data) != "TEST_APP_NAME=market\n" || out.Len() != 0 || os.Getenv("TEST_APP_KEY") != "" {
		t.Errorf(".env = %q, stderr %q", data, out)
	}
}

// TestParseMakesNoKey checks that Parse never writes: an empty AppKey is
// required.
func TestParseMakesNoKey(t *testing.T) {
	path := checkout(t, "")
	if _, err := Parse[keyed](nil); !errors.Is(err, ErrRequired) {
		t.Errorf("Parse = %v, want ErrRequired", err)
	}

	if data, _ := os.ReadFile(path); len(data) != 0 {
		t.Errorf(".env = %q", data)
	}
}

// childEnv marks the run of the test binary that TestLoadAppKeyRace starts.
const childEnv = "CONFIG_TEST_LOAD_CHILD"

// TestLoadAppKeyChild is the child of TestLoadAppKeyRace: it loads keyed in
// its folder and prints the key. Run alone, it does nothing.
func TestLoadAppKeyChild(t *testing.T) {
	if os.Getenv(childEnv) == "" {
		t.Skip("run by TestLoadAppKeyRace")
	}

	cfg, err := Load[keyed]()
	if err != nil {
		t.Fatal(err)
	}

	fmt.Printf("key=%s\n", cfg.AppKey)
}

// TestLoadAppKeyRace starts eight processes at once in one checkout: one
// writes the key, every process runs on it, .env holds one key line, and one
// process says so.
func TestLoadAppKeyRace(t *testing.T) {
	// Start the processes in a checkout whose .env lacks the key.
	path := checkout(t, "TEST_APP_NAME=market\n")
	const n = 8
	cmds := make([]*exec.Cmd, n)
	outs := make([]*bytes.Buffer, n)
	errs := make([]*bytes.Buffer, n)
	for i := range n {
		outs[i], errs[i] = &bytes.Buffer{}, &bytes.Buffer{}
		cmds[i] = exec.Command(os.Args[0], "-test.run=^TestLoadAppKeyChild$", "-test.v")
		cmds[i].Dir = filepath.Dir(path)
		cmds[i].Env = append(os.Environ(), childEnv+"=1")
		cmds[i].Stdout, cmds[i].Stderr = outs[i], errs[i]
		if err := cmds[i].Start(); err != nil {
			t.Fatal(err)
		}
	}

	// Each reports the key; all report the same one.
	keys := map[string]bool{}
	said := 0
	for i, cmd := range cmds {
		if err := cmd.Wait(); err != nil {
			t.Fatalf("child %d: %v\n%s%s", i, err, outs[i], errs[i])
		}

		said += strings.Count(errs[i].String(), "wrote a new key")

		for line := range strings.Lines(outs[i].String()) {
			if k, ok := strings.CutPrefix(strings.TrimSpace(line), "key="); ok {
				keys[k] = true
			}
		}
	}

	data, _ := os.ReadFile(path)
	if len(keys) != 1 || strings.Count(string(data), "TEST_APP_KEY=") != 1 || said != 1 {
		t.Errorf("keys %v, .env %q, %d processes said they wrote it", keys, data, said)
	}
}
