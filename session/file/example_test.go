package file_test

import (
	"fmt"
	"os"
	"path/filepath"

	"go.vel.build/velocity/config"
	"go.vel.build/velocity/crypt"
	"go.vel.build/velocity/session"
	_ "go.vel.build/velocity/session/file"
)

// The file driver keeps one file per session in Config.Dir. The app imports
// the drivers it uses, and Config.Driver picks one.
func Example() {
	keys, err := crypt.New(crypt.Config{Key: config.NewSecret(crypt.NewKey())})
	if err != nil {
		panic(err)
	}

	dir, _ := os.MkdirTemp("", "sessions")
	defer os.RemoveAll(dir)

	cfg := session.DefaultConfig()
	cfg.Driver, cfg.Dir = "file", filepath.Join(dir, "sessions")
	sessions, err := session.New(cfg, keys)
	if err != nil {
		panic(err)
	}

	// Close closes the folder.
	fmt.Println(sessions.Close())
	// Output:
	// <nil>
}
