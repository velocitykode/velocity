package memory_test

import (
	"bytes"
	"context"
	"fmt"

	"go.vel.build/velocity/storage"
	_ "go.vel.build/velocity/storage/memory"
)

// The memory driver keeps files in a map: nothing on disk, nothing to clean
// up.
func Example() {
	cfg := storage.DefaultConfig()
	cfg.Driver = "memory"
	files, err := storage.New(context.Background(), cfg, nil)
	if err != nil {
		panic(err)
	}

	info, err := files.Put(context.Background(), "avatars/a1", bytes.NewReader([]byte("GIF89a")))
	fmt.Println(info.Key, info.Size, info.Type, err)
	// Output:
	// avatars/a1 6 image/gif <nil>
}
