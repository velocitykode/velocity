package local_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"go.vel.build/velocity/storage"
	_ "go.vel.build/velocity/storage/local"
)

// The local driver keeps files in Config.Dir and makes the folder on first
// use.
func Example() {
	dir, _ := os.MkdirTemp("", "files")
	defer os.RemoveAll(dir)

	cfg := storage.DefaultConfig()
	cfg.Driver = "local"
	cfg.Dir = filepath.Join(dir, "files")
	files, err := storage.New(context.Background(), cfg, nil)
	if err != nil {
		panic(err)
	}
	defer files.Close()

	info, err := files.Put(context.Background(), "notes/a.txt", strings.NewReader("hello"))
	fmt.Println(info.Key, info.Size, err)

	data, _ := os.ReadFile(filepath.Join(cfg.Dir, "notes", "a.txt"))
	fmt.Println(string(data))
	// Output:
	// notes/a.txt 5 <nil>
	// hello
}
