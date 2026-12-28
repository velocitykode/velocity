package s3_test

import (
	"context"
	"fmt"
	"strings"

	"go.vel.build/velocity/storage"
	_ "go.vel.build/velocity/storage/s3"
)

// Importing storage/s3 registers the driver, and Config.Driver picks it. It
// finds its credentials as the AWS SDK does.
func Example() {
	cfg := storage.DefaultConfig()
	cfg.Driver = "s3"
	cfg.Bucket = "my-app-files"
	cfg.Region = "eu-west-1"
	files, err := storage.New(context.Background(), cfg, nil)
	if err != nil {
		fmt.Println(err)
		return
	}
	defer files.Close()

	// Keep a file in the bucket.
	if _, err := files.Put(context.Background(), "hello.txt", strings.NewReader("hello")); err != nil {
		fmt.Println(err)
	}
}
