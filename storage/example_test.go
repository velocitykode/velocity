package storage_test

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"time"

	"go.vel.build/velocity/config"
	"go.vel.build/velocity/crypt"
	"go.vel.build/velocity/storage"
	_ "go.vel.build/velocity/storage/memory"
)

// The memory driver keeps files in a map: nothing on disk, nothing to clean
// up. The type comes from the bytes.
func Example() {
	cfg := storage.DefaultConfig()
	cfg.Driver = "memory"
	files, err := storage.New(context.Background(), cfg, nil)
	if err != nil {
		panic(err)
	}

	f, err := files.Put(context.Background(), "avatars/a1", bytes.NewReader(pngBytes))
	fmt.Println(f.Key, f.Size, f.Type, err)
	// Output:
	// avatars/a1 72 image/png <nil>
}

// Upload saves the named file part under a random key, after checking its
// size and the type its bytes show.
func ExampleFiles_Upload() {
	cfg := storage.DefaultConfig()
	cfg.Driver = "memory"
	files, _ := storage.New(context.Background(), cfg, nil)

	// upload posts data as the avatar part, named name.
	upload := func(name string, data []byte) {
		var body bytes.Buffer
		mw := multipart.NewWriter(&body)
		w, _ := mw.CreateFormFile("avatar", name)
		w.Write(data)
		mw.Close()
		req := httptest.NewRequest("POST", "/avatar", &body)
		req.Header.Set("Content-Type", mw.FormDataContentType())

		f, err := files.Upload(httptest.NewRecorder(), req, "avatar", "avatars")
		fmt.Println(strings.HasPrefix(f.Key, "avatars/"), f.Type, err)
	}

	upload("me.png", pngBytes)
	upload("me.png", []byte("<html><script>alert(1)</script></html>"))
	// Output:
	// true image/png <nil>
	// false  storage: file type not allowed: text/html; charset=utf-8
}

// A link hides the key and stops working after its ttl. ServeLink answers it.
func ExampleFiles_URL() {
	keys, _ := crypt.New(crypt.Config{Key: config.NewSecret("AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8=")})
	cfg := storage.DefaultConfig()
	cfg.Driver = "memory"
	files, _ := storage.New(context.Background(), cfg, keys)
	files.Put(context.Background(), "invoices/2026-0042.pdf", strings.NewReader("%PDF-1.7\n"))

	link, _ := files.URL(context.Background(), "invoices/2026-0042.pdf", 5*time.Minute)
	fmt.Println(strings.HasPrefix(link, "/files?t="), strings.Contains(link, "invoices"))

	// Serve it the way the route GET /files would.
	mux := http.NewServeMux()
	mux.HandleFunc("GET /files", func(w http.ResponseWriter, r *http.Request) {
		if err := files.ServeLink(w, r); err != nil {
			http.Error(w, "not found", http.StatusNotFound)
		}
	})
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, httptest.NewRequest("GET", link, nil))
	body, _ := io.ReadAll(w.Body)
	fmt.Println(w.Code, w.Header().Get("Content-Disposition"), strings.TrimSpace(string(body)))
	// Output:
	// true false
	// 200 attachment; filename="2026-0042.pdf" %PDF-1.7
}
