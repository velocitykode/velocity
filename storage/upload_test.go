package storage_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"net/url"
	"os"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"go.vel.build/velocity/log"
	"go.vel.build/velocity/problem"
	"go.vel.build/velocity/storage"
	"go.vel.build/velocity/web"
)

// part is one part of a multipart body.
type part struct {
	// field is the form name.
	field string
	// filename is the client's file name; empty for a plain value.
	filename string
	// ctype is the client's Content-Type for the part.
	ctype string
	// data is the bytes.
	data []byte
}

// quote escapes a name for a quoted Content-Disposition value, as
// mime/multipart does.
var quote = strings.NewReplacer(`\`, `\\`, `"`, `\"`)

// form returns a multipart POST request with parts.
func form(t testing.TB, parts ...part) *http.Request {
	t.Helper()
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	for _, p := range parts {
		h := make(map[string][]string)
		cd := `form-data; name="` + quote.Replace(p.field) + `"`
		if p.filename != "" {
			cd += `; filename="` + quote.Replace(p.filename) + `"`
		}

		h["Content-Disposition"] = []string{cd}
		if p.ctype != "" {
			h["Content-Type"] = []string{p.ctype}
		}

		w, err := mw.CreatePart(h)
		if err != nil {
			t.Fatal(err)
		}

		w.Write(p.data)
	}

	mw.Close()
	req := httptest.NewRequest("POST", "/upload", &body)
	req.Header.Set("Content-Type", mw.FormDataContentType())

	return req
}

// randomKey matches the key Upload makes under avatars.
var randomKey = regexp.MustCompile(`^avatars/[a-z2-7]{26}$`)

// TestUpload checks that an allowed file is stored under a random key with
// its type from the bytes, whatever the client says.
func TestUpload(t *testing.T) {
	for _, driver := range drivers {
		t.Run(driver, func(t *testing.T) {
			f := newFiles(t, driver, nil)

			// Other parts before the file are skipped; the client's name and
			// type are ignored.
			req := form(t,
				part{field: "note", data: []byte("hello")},
				part{field: "avatar", data: htmlBytes},
				part{field: "avatar", filename: "../../evil.html", ctype: "text/html", data: pngBytes},
			)
			info, err := f.Upload(httptest.NewRecorder(), req, "avatar", "avatars")
			if err != nil {
				t.Fatal(err)
			}

			if !randomKey.MatchString(info.Key) || info.Type != "image/png" || info.Size != int64(len(pngBytes)) {
				t.Errorf("Upload = %+v", info)
			}

			rc, _, err := f.Open(t.Context(), info.Key)
			if err != nil {
				t.Fatal(err)
			}
			defer rc.Close()

			if data, _ := io.ReadAll(rc); !bytes.Equal(data, pngBytes) {
				t.Errorf("stored %d bytes, want the upload", len(data))
			}

			// Two uploads get two keys; no prefix means a bare name.
			other, err := f.Upload(httptest.NewRecorder(), form(t, part{field: "avatar", filename: "a.png", data: pngBytes}), "avatar", "")
			if err != nil || !regexp.MustCompile(`^[a-z2-7]{26}$`).MatchString(other.Key) || other.Key == info.Key {
				t.Errorf("second Upload = %+v, %v", other, err)
			}
		})
	}
}

// TestUploadTypes checks the content-type gate against spoofed files: SVG,
// HTML, polyglots, a wrong extension and a lying Content-Type.
func TestUploadTypes(t *testing.T) {
	f := newFiles(t, "memory", nil)
	for _, tt := range []struct {
		name     string
		filename string
		ctype    string
		data     []byte
		want     string
	}{
		{"png", "a.png", "image/png", pngBytes, "image/png"},
		{"jpeg", "a.jpg", "", []byte("\xff\xd8\xff\xe0\x00\x10JFIF\x00"), "image/jpeg"},
		{"gif", "a.gif", "", gifBytes, "image/gif"},
		{"webp", "a.webp", "", []byte("RIFF\x00\x00\x00\x00WEBPVP8 "), "image/webp"},
		{"png bytes, html name", "a.html", "text/html", pngBytes, "image/png"},
		{"svg", "a.svg", "image/svg+xml", svgBytes, ""},
		{"svg named png", "a.png", "image/png", svgBytes, ""},
		{"html named png", "a.png", "image/png", htmlBytes, ""},
		{"html after spaces", "a.png", "image/png", append([]byte("\n\t  "), htmlBytes...), ""},
		{"html then png", "a.png", "image/png", append(htmlBytes, pngBytes...), ""},
		{"pdf", "a.pdf", "application/pdf", pdfBytes, ""},
		{"exe", "a.png", "image/png", []byte("MZ\x90\x00\x03\x00\x00\x00"), ""},
		{"text", "a.png", "image/png", []byte("just text"), ""},
		{"empty", "a.png", "image/png", nil, ""},
		{"script in comment", "a.png", "image/png", []byte("<!--\x89PNG--><script>alert(1)</script>"), ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			req := form(t, part{field: "f", filename: tt.filename, ctype: tt.ctype, data: tt.data})
			info, err := f.Upload(httptest.NewRecorder(), req, "f", "up")
			if tt.want == "" {
				if !errors.Is(err, storage.ErrType) || !errors.Is(err, problem.Invalid) {
					t.Errorf("Upload = %+v, %v, want ErrType", info, err)
				}

				return
			}

			if err != nil || info.Type != tt.want {
				t.Errorf("Upload = %+v, %v, want type %s", info, err, tt.want)
			}
		})
	}
}

// TestUploadPolyglot checks that a GIF that also holds a script is stored
// as a GIF and served as an image with nosniff, so a browser never runs it.
func TestUploadPolyglot(t *testing.T) {
	f := newFiles(t, "memory", nil)
	poly := append([]byte("GIF89a/*\x00\x00"), []byte("*/=1;alert(1)//<html><script>alert(1)</script>")...)
	info, err := f.Upload(httptest.NewRecorder(), form(t, part{field: "f", filename: "x.js", data: poly}), "f", "up")
	if err != nil {
		t.Fatal(err)
	}

	w := httptest.NewRecorder()
	if err := f.Serve(w, httptest.NewRequest("GET", "/", nil), info.Key); err != nil {
		t.Fatal(err)
	}

	if h := w.Header(); h.Get("Content-Type") != "image/gif" || h.Get("X-Content-Type-Options") != "nosniff" {
		t.Errorf("headers = %v", h)
	}
}

// TestUploadTypesAdded checks that an app can add a type, and that a type
// with parameters matches by its media type.
func TestUploadTypesAdded(t *testing.T) {
	cfg := storage.DefaultConfig()
	cfg.Driver = "memory"
	cfg.Types = []string{"application/pdf", "Text/Plain; charset=utf-8"}
	f, err := storage.New(t.Context(), cfg, nil)
	if err != nil {
		t.Fatal(err)
	}

	for _, data := range [][]byte{pdfBytes, []byte("notes")} {
		if _, err := f.Upload(httptest.NewRecorder(), form(t, part{field: "f", filename: "x", data: data}), "f", "docs"); err != nil {
			t.Errorf("Upload(%.8q) = %v", data, err)
		}
	}

	if _, err := f.Upload(httptest.NewRecorder(), form(t, part{field: "f", filename: "x", data: pngBytes}), "f", "docs"); !errors.Is(err, storage.ErrType) {
		t.Errorf("png with only pdf and text allowed = %v", err)
	}
}

// TestUploadSize checks the cap on the file and on the whole body.
func TestUploadSize(t *testing.T) {
	for _, maxSize := range []int64{100, 1000, 64 << 10} {
		cfg := storage.DefaultConfig()
		cfg.Driver = "memory"
		cfg.MaxSize = maxSize
		f, err := storage.New(t.Context(), cfg, nil)
		if err != nil {
			t.Fatal(err)
		}

		// A file of exactly MaxSize fits; one byte more does not.
		exact := append(append([]byte{}, pngBytes...), bytes.Repeat([]byte{0}, int(maxSize)-len(pngBytes))...)
		if _, err := f.Upload(httptest.NewRecorder(), form(t, part{field: "f", filename: "x", data: exact}), "f", "up"); err != nil {
			t.Errorf("MaxSize %d: exact Upload = %v", maxSize, err)
		}

		over := append(exact, 0)
		w := httptest.NewRecorder()
		_, err = f.Upload(w, form(t, part{field: "f", filename: "x", data: over}), "f", "over")
		if !errors.Is(err, storage.ErrTooLarge) || !errors.Is(err, problem.TooLarge) {
			t.Errorf("MaxSize %d: Upload over = %v, want ErrTooLarge", maxSize, err)
		}

		// Parts before the file count toward the body cap.
		big := bytes.Repeat([]byte("v"), int(maxSize)+128<<10)
		_, err = f.Upload(httptest.NewRecorder(), form(t, part{field: "pad", data: big}, part{field: "f", filename: "x", data: pngBytes}), "f", "over")
		if !errors.Is(err, storage.ErrTooLarge) {
			t.Errorf("MaxSize %d: Upload after a big part = %v, want ErrTooLarge", maxSize, err)
		}
	}

	// Nothing over the cap was stored.
	cfg := storage.DefaultConfig()
	cfg.Driver = "local"
	cfg.Dir = t.TempDir()
	cfg.MaxSize = 1000
	f, err := storage.New(t.Context(), cfg, nil)
	if err != nil {
		t.Fatal(err)
	}

	over := append(append([]byte{}, pngBytes...), bytes.Repeat([]byte{0}, 2000)...)
	if _, err := f.Upload(httptest.NewRecorder(), form(t, part{field: "f", filename: "x", data: over}), "f", "over"); !errors.Is(err, storage.ErrTooLarge) {
		t.Fatalf("Upload = %v", err)
	}

	if got := listDir(t, cfg.Dir); len(got) > 1 {
		t.Errorf("files left after an oversize upload: %v", got)
	}
}

// TestUploadHugeCap checks that a cap near the int64 limit does not wrap.
func TestUploadHugeCap(t *testing.T) {
	cfg := storage.DefaultConfig()
	cfg.Driver = "memory"
	cfg.MaxSize = 1<<63 - 1
	f, err := storage.New(t.Context(), cfg, nil)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := f.Upload(httptest.NewRecorder(), form(t, part{field: "f", filename: "x", data: pngBytes}), "f", "up"); err != nil {
		t.Errorf("Upload = %v", err)
	}
}

// TestUploadRequestErrors checks requests without the file.
func TestUploadRequestErrors(t *testing.T) {
	f := newFiles(t, "memory", nil)
	notForm := httptest.NewRequest("POST", "/", strings.NewReader(`{"a":1}`))
	notForm.Header.Set("Content-Type", "application/json")
	broken := httptest.NewRequest("POST", "/", strings.NewReader("--x\r\nContent-Disposition: form-data; name=\"f\"; filename=\"a\"\r\n\r\nPNG"))
	broken.Header.Set("Content-Type", "multipart/form-data; boundary=x")
	truncated := httptest.NewRequest("POST", "/", strings.NewReader("--x\r\nContent-Disposition: form-data; name=\"f\"\r\n"))
	truncated.Header.Set("Content-Type", "multipart/form-data; boundary=x")
	for _, tt := range []struct {
		name string
		req  *http.Request
	}{
		{"no part named f", form(t, part{field: "other", filename: "x", data: pngBytes})},
		{"f is a plain value", form(t, part{field: "f", data: pngBytes})},
		{"no parts", form(t)},
		{"not multipart", notForm},
		{"no content type", httptest.NewRequest("POST", "/", strings.NewReader("x"))},
		{"truncated headers", truncated},
	} {
		if _, err := f.Upload(httptest.NewRecorder(), tt.req, "f", "up"); !errors.Is(err, storage.ErrNoFile) || !errors.Is(err, problem.Invalid) {
			t.Errorf("%s: Upload = %v, want ErrNoFile", tt.name, err)
		}
	}

	// A file part cut off mid-body is the client's fault, and not stored.
	if _, err := f.Upload(httptest.NewRecorder(), broken, "f", "up"); !errors.Is(err, problem.Invalid) || !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Errorf("Upload of a cut-off part = %v, want invalid", err)
	}

	// A bad prefix fails before the body is read.
	for _, prefix := range []string{"../x", "/abs", "A", "a/", ".h"} {
		if _, err := f.Upload(httptest.NewRecorder(), form(t, part{field: "f", filename: "x", data: pngBytes}), "f", prefix); !errors.Is(err, storage.ErrKey) {
			t.Errorf("Upload with prefix %q = %v, want ErrKey", prefix, err)
		}
	}

	// A store error comes back as it is.
	boom := errors.New("boom")
	fs, err := storage.NewStore(storage.DefaultConfig(), &fakeStore{err: boom}, nil)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := fs.Upload(httptest.NewRecorder(), form(t, part{field: "f", filename: "x", data: pngBytes}), "f", "up"); !errors.Is(err, boom) || errors.Is(err, storage.ErrTooLarge) || errors.Is(err, problem.Invalid) {
		t.Errorf("Upload to a failing store = %v", err)
	}
}

// slowBody hands out a few bytes, then blocks until ctx is done.
type slowBody struct {
	// head is sent first.
	head []byte
	// ctx ends the wait.
	ctx context.Context
}

// Read returns head, then waits for ctx and fails with its error.
func (b *slowBody) Read(p []byte) (int, error) {
	if len(b.head) > 0 {
		n := copy(p, b.head)
		b.head = b.head[n:]
		return n, nil
	}

	<-b.ctx.Done()

	return 0, b.ctx.Err()
}

// TestUploadSlow checks that a client that stops sending mid-file leaves
// nothing behind once its request is cancelled.
func TestUploadSlow(t *testing.T) {
	cfg := storage.DefaultConfig()
	cfg.Driver = "local"
	cfg.Dir = t.TempDir()
	f, err := storage.New(t.Context(), cfg, nil)
	if err != nil {
		t.Fatal(err)
	}

	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()

		head := "--x\r\nContent-Disposition: form-data; name=\"f\"; filename=\"a\"\r\n\r\n" + string(pngBytes) + strings.Repeat("\x00", 2000)
		req := httptest.NewRequestWithContext(ctx, "POST", "/", &slowBody{head: []byte(head), ctx: ctx})
		req.Header.Set("Content-Type", "multipart/form-data; boundary=x")
		start := time.Now()
		_, err := f.Upload(httptest.NewRecorder(), req, "f", "up")
		if !errors.Is(err, context.DeadlineExceeded) || time.Since(start) != 30*time.Second {
			t.Errorf("Upload = %v after %s", err, time.Since(start))
		}
	})

	if got := listDir(t, cfg.Dir); len(got) > 1 {
		t.Errorf("files left after a stalled upload: %v", got)
	}
}

// TestServe checks the headers and body Serve sends, with Range and a
// conditional request.
func TestServe(t *testing.T) {
	for _, driver := range drivers {
		t.Run(driver, func(t *testing.T) {
			f := newFiles(t, driver, nil)
			ctx := t.Context()
			for key, data := range map[string][]byte{"img/a": pngBytes, "doc/b.pdf": pdfBytes, "doc/c": svgBytes, "doc/d": htmlBytes} {
				if _, err := f.Put(ctx, key, bytes.NewReader(data)); err != nil {
					t.Fatal(err)
				}
			}

			for _, tt := range []struct {
				key, ctype, disposition string
			}{
				{"img/a", "image/png", `inline; filename="a"`},
				{"doc/b.pdf", "application/pdf", `attachment; filename="b.pdf"`},
				{"doc/c", "text/xml; charset=utf-8", `attachment; filename="c"`},
				{"doc/d", "text/html; charset=utf-8", `attachment; filename="d"`},
			} {
				w := httptest.NewRecorder()
				if err := f.Serve(w, httptest.NewRequest("GET", "/", nil), tt.key); err != nil {
					t.Fatal(err)
				}

				h := w.Header()
				if w.Code != 200 || h.Get("Content-Type") != tt.ctype || h.Get("Content-Disposition") != tt.disposition ||
					h.Get("X-Content-Type-Options") != "nosniff" || h.Get("Cache-Control") != "private" || h.Get("Last-Modified") == "" {
					t.Errorf("Serve(%s) = %d %v", tt.key, w.Code, h)
				}
			}

			// A Range request gets the part it asks for.
			req := httptest.NewRequest("GET", "/", nil)
			req.Header.Set("Range", "bytes=1-3")
			w := httptest.NewRecorder()
			if err := f.Serve(w, req, "img/a"); err != nil {
				t.Fatal(err)
			}

			if w.Code != 206 || w.Body.String() != "PNG" || w.Header().Get("Content-Range") != "bytes 1-3/72" {
				t.Errorf("Range = %d %q %v", w.Code, w.Body, w.Header())
			}

			// A conditional request for an unchanged file gets 304.
			req = httptest.NewRequest("GET", "/", nil)
			req.Header.Set("If-Modified-Since", time.Now().Add(time.Hour).UTC().Format(http.TimeFormat))
			w = httptest.NewRecorder()
			if err := f.Serve(w, req, "img/a"); err != nil || w.Code != 304 {
				t.Errorf("conditional = %d, %v", w.Code, err)
			}

			// A missing file is not found and nothing is written.
			w = httptest.NewRecorder()
			if err := f.Serve(w, httptest.NewRequest("GET", "/", nil), "nope"); !errors.Is(err, storage.ErrNotFound) || w.Body.Len() != 0 {
				t.Errorf("Serve(nope) = %v", err)
			}
		})
	}
}

// TestServeStoreType checks Serve with a type the store reports: none, and
// an SVG image, which never shows inline.
func TestServeStoreType(t *testing.T) {
	for typ, want := range map[string][2]string{
		"":                                  {"application/octet-stream", "attachment"},
		"image/svg+xml":                     {"image/svg+xml", "attachment"},
		"Image/SVG+XML; a=b":                {"image/svg+xml; a=b", "attachment"},
		"image/":                            {"application/octet-stream", "attachment"},
		"image/avif":                        {"image/avif", "inline"},
		" IMAGE/PNG ; charset=x":            {"image/png; charset=x", "inline"},
		"image/png, text/html":              {"application/octet-stream", "attachment"},
		"image/png,text/html;charset=utf-8": {"application/octet-stream", "attachment"},
		"text/html\r\nSet-Cookie: a=b":      {"application/octet-stream", "attachment"},
	} {
		f, err := storage.NewStore(storage.DefaultConfig(), &fakeStore{data: []byte("x"), info: storage.Info{Type: typ}}, nil)
		if err != nil {
			t.Fatal(err)
		}

		w := httptest.NewRecorder()
		if err := f.Serve(w, httptest.NewRequest("GET", "/", nil), "k"); err != nil {
			t.Fatal(err)
		}

		if got := w.Header().Get("Content-Type"); got != want[0] || !strings.HasPrefix(w.Header().Get("Content-Disposition"), want[1]+";") {
			t.Errorf("type %q: Content-Type %q, Content-Disposition %q", typ, got, w.Header().Get("Content-Disposition"))
		}
	}
}

// TestLinks checks that a link opens until it expires, then is not found.
func TestLinks(t *testing.T) {
	for _, driver := range drivers {
		t.Run(driver, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newFiles(t, driver, newKeys(t, testKey))
				if _, err := f.Put(t.Context(), "invoices/a.pdf", bytes.NewReader(pdfBytes)); err != nil {
					t.Fatal(err)
				}

				u, err := f.URL(t.Context(), "invoices/a.pdf", 5*time.Minute)
				if err != nil {
					t.Fatal(err)
				}

				// The link hides the key and lives under LinkPath.
				if !strings.HasPrefix(u, "/files?t=") || strings.Contains(u, "invoices") {
					t.Errorf("URL = %s", u)
				}

				// It serves the file until its time is up.
				if code, body := get(t, f, u); code != 200 || body != string(pdfBytes) {
					t.Errorf("fresh link = %d %q", code, body)
				}

				time.Sleep(5*time.Minute - time.Second)
				if code, _ := get(t, f, u); code != 200 {
					t.Errorf("link 1s before expiry = %d", code)
				}

				time.Sleep(time.Second)
				if code, _ := get(t, f, u); code != 404 {
					t.Errorf("link at expiry = %d, want 404", code)
				}

				// A link to a deleted file is not found either.
				u, _ = f.URL(t.Context(), "invoices/a.pdf", MaxTTL())
				f.Delete(t.Context(), "invoices/a.pdf")
				if code, _ := get(t, f, u); code != 404 {
					t.Errorf("link to a deleted file = %d", code)
				}
			})
		})
	}
}

// MaxTTL returns storage.MaxTTL, the longest life URL takes.
func MaxTTL() time.Duration { return storage.MaxTTL }

// get serves link through a router like an app's and returns the status and
// body.
func get(t *testing.T, f *storage.Files, link string) (int, string) {
	t.Helper()
	logger, err := log.NewWriter(log.DefaultConfig(), io.Discard)
	if err != nil {
		t.Fatal(err)
	}

	r, err := web.New(web.DefaultConfig(), logger)
	if err != nil {
		t.Fatal(err)
	}

	r.Handle("GET /files", f.ServeLink)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest("GET", link, nil))

	return w.Code, w.Body.String()
}

// TestLinkTTL checks the life a link may have.
func TestLinkTTL(t *testing.T) {
	f := newFiles(t, "memory", newKeys(t, testKey))
	for _, ttl := range []time.Duration{0, -time.Second, storage.MaxTTL + time.Nanosecond, 30 * 24 * time.Hour} {
		if _, err := f.URL(t.Context(), "a", ttl); !errors.Is(err, problem.Invalid) {
			t.Errorf("URL with ttl %s = %v, want invalid", ttl, err)
		}
	}

	for _, ttl := range []time.Duration{time.Nanosecond, storage.MaxTTL} {
		if _, err := f.URL(t.Context(), "a", ttl); err != nil {
			t.Errorf("URL with ttl %s = %v", ttl, err)
		}
	}
}

// TestLinkForgery checks that a changed, foreign or replayed link is a 404.
func TestLinkForgery(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		keys := newKeys(t, testKey)
		f := newFiles(t, "memory", keys)
		ctx := t.Context()
		for _, key := range []string{"a", "b"} {
			if _, err := f.Put(ctx, key, bytes.NewReader(pngBytes)); err != nil {
				t.Fatal(err)
			}
		}

		u, err := f.URL(ctx, "a", time.Hour)
		if err != nil {
			t.Fatal(err)
		}

		token := strings.TrimPrefix(u, "/files?t=")

		// Every one-character change fails.
		for i := range len(token) {
			c := byte('A')
			if token[i] == 'A' {
				c = 'B'
			}

			bad := token[:i] + string(c) + token[i+1:]
			if code, _ := get(t, f, "/files?t="+url.QueryEscape(bad)); code != 404 {
				t.Fatalf("token changed at %d = %d", i, code)
			}
		}

		// A token from another app key, a token for another storage on the
		// same key, a truncated, an empty and a garbage token all fail.
		other := newFiles(t, "memory", newKeys(t, "ICEiIyQlJicoKSorLC0uLzAxMjM0NTY3ODk6Ozw9Pj8="))
		otherURL, _ := other.URL(ctx, "a", time.Hour)
		cfg := storage.DefaultConfig()
		cfg.Driver = "memory"
		cfg.LinkPath = "/shared"
		shared, err := storage.New(t.Context(), cfg, keys)
		if err != nil {
			t.Fatal(err)
		}

		sharedURL, _ := shared.URL(ctx, "a", time.Hour)

		// A twin: another memory storage with the same key and LinkPath.
		twin := newFiles(t, "memory", keys)
		twin.Put(ctx, "a", bytes.NewReader(pngBytes))
		twinURL, _ := twin.URL(ctx, "a", time.Hour)
		for _, bad := range []string{
			strings.TrimPrefix(otherURL, "/files?t="),
			strings.TrimPrefix(sharedURL, "/shared?t="),
			strings.TrimPrefix(twinURL, "/files?t="),
			token[:len(token)-4],
			"x",
			"..%2f..%2fetc%2fpasswd",
			token + "AAAA",
		} {
			if code, _ := get(t, f, "/files?t="+url.QueryEscape(bad)); code != 404 {
				t.Errorf("token %q = %d, want 404", bad, code)
			}
		}

		// A request with no t, or the token in the path, is not found.
		for _, target := range []string{"/files", "/files/" + token} {
			w := httptest.NewRecorder()
			if err := f.ServeLink(w, httptest.NewRequest("GET", target, nil)); !errors.Is(err, storage.ErrNotFound) {
				t.Errorf("ServeLink(%s) = %v", target, err)
			}
		}
	})
}

// fakeSigner seals by writing plain as it is, so a test can make any token.
type fakeSigner struct {
	// err fails Encrypt when set.
	err error
}

// Encrypt returns plain as text, or err.
func (s fakeSigner) Encrypt(_ string, plain []byte) (string, error) { return string(plain), s.err }

// Decrypt returns the text as plain.
func (fakeSigner) Decrypt(_, text string) ([]byte, error) { return []byte(text), nil }

// TestLinkContents checks tokens that open but hold a bad key or no expiry.
func TestLinkContents(t *testing.T) {
	cfg := storage.DefaultConfig()
	cfg.Driver = "memory"
	f, err := storage.New(t.Context(), cfg, fakeSigner{})
	if err != nil {
		t.Fatal(err)
	}

	future := string(binary.BigEndian.AppendUint64(nil, uint64(time.Now().Add(time.Hour).Unix())))
	for _, plain := range []string{"", "1234567", "12345678", future, future + "../x", future + "A"} {
		if err := f.ServeLink(httptest.NewRecorder(), linkRequest(plain)); !errors.Is(err, storage.ErrNotFound) {
			t.Errorf("token %q = %v, want ErrNotFound", plain, err)
		}
	}

	// A signer that fails makes no link.
	boom := errors.New("boom")
	f, _ = storage.New(t.Context(), cfg, fakeSigner{err: boom})
	if _, err := f.URL(t.Context(), "a", time.Minute); !errors.Is(err, boom) {
		t.Errorf("URL with a failing signer = %v", err)
	}
}

// TestNoLinks checks storage without a signer.
func TestNoLinks(t *testing.T) {
	f := newFiles(t, "memory", nil)
	if _, err := f.URL(t.Context(), "a", time.Minute); !errors.Is(err, storage.ErrNoLinks) || !errors.Is(err, problem.Unavailable) {
		t.Errorf("URL = %v, want ErrNoLinks", err)
	}

	if err := f.ServeLink(httptest.NewRecorder(), linkRequest("x")); !errors.Is(err, storage.ErrNotFound) {
		t.Errorf("ServeLink = %v, want ErrNotFound", err)
	}

	// A store's own URL error comes back as it is.
	boom := errors.New("boom")
	fs, _ := storage.NewStore(storage.DefaultConfig(), &fakeStore{err: boom}, nil)
	if _, err := fs.URL(t.Context(), "a", time.Minute); !errors.Is(err, boom) {
		t.Errorf("URL on a failing store = %v", err)
	}
}

// TestStatus checks the status web answers for each storage error.
func TestStatus(t *testing.T) {
	cfg := storage.DefaultConfig()
	cfg.Driver = "memory"
	cfg.MaxSize = 1000
	f, err := storage.New(t.Context(), cfg, nil)
	if err != nil {
		t.Fatal(err)
	}

	logger, _ := log.NewWriter(log.DefaultConfig(), io.Discard)
	r, err := web.New(web.DefaultConfig(), logger)
	if err != nil {
		t.Fatal(err)
	}

	r.Handle("POST /up", func(w http.ResponseWriter, req *http.Request) error {
		_, err := f.Upload(w, req, "f", "up")
		return err
	})
	r.Handle("GET /get/{key...}", func(w http.ResponseWriter, req *http.Request) error {
		return f.Serve(w, req, req.PathValue("key"))
	})

	for _, tt := range []struct {
		name string
		req  *http.Request
		want int
	}{
		{"ok", form(t, part{field: "f", filename: "a", data: pngBytes}), 200},
		{"too large", form(t, part{field: "f", filename: "a", data: append(pngBytes, make([]byte, 2000)...)}), 413},
		{"type", form(t, part{field: "f", filename: "a.png", data: htmlBytes}), 422},
		{"no file", form(t), 422},
		{"cut off", cutForm(), 422},
		{"missing", httptest.NewRequest("GET", "/get/nope", nil), 404},
		{"bad key", httptest.NewRequest("GET", "/get/..%2fetc", nil), 422},
	} {
		tt.req.URL.Path = strings.Replace(tt.req.URL.Path, "/upload", "/up", 1)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, tt.req)
		if w.Code != tt.want {
			t.Errorf("%s = %d, want %d: %s", tt.name, w.Code, tt.want, w.Body)
		}
	}
}

// cutForm returns an upload whose body ends inside the file.
func cutForm() *http.Request {
	body := "--x\r\nContent-Disposition: form-data; name=\"f\"; filename=\"a\"\r\n\r\n" + string(pngBytes)
	req := httptest.NewRequest("POST", "/up", strings.NewReader(body))
	req.Header.Set("Content-Type", "multipart/form-data; boundary=x")

	return req
}

// TestUploadClientFails checks that a body the client breaks off, before or
// after the sniffed head, is a 4xx and leaves no file.
func TestUploadClientFails(t *testing.T) {
	cfg := storage.DefaultConfig()
	cfg.Driver = "local"
	cfg.Dir = t.TempDir()
	f, err := storage.New(t.Context(), cfg, nil)
	if err != nil {
		t.Fatal(err)
	}

	head := "--x\r\nContent-Disposition: form-data; name=\"f\"; filename=\"a\"\r\n\r\n" + string(pngBytes)
	for _, n := range []int{100, 600, 100 << 10} {
		data := head + strings.Repeat("\x00", n)
		req := httptest.NewRequest("POST", "/", &errReader{data: []byte(data), err: io.ErrUnexpectedEOF})
		req.Header.Set("Content-Type", "multipart/form-data; boundary=x")
		if _, err := f.Upload(httptest.NewRecorder(), req, "f", "up"); !errors.Is(err, problem.Invalid) || !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Errorf("%d bytes then a broken body: %v", n, err)
		}
	}

	if got := listDir(t, cfg.Dir); len(got) > 1 {
		t.Errorf("files left: %v", got)
	}
}

// TestUploadDeadlines checks over TCP that a client that stalls, or sends a
// byte at a time, is cut off: it gets a 4xx, the server closes the
// connection while the client keeps its side open, and nothing stays on disk.
func TestUploadDeadlines(t *testing.T) {
	cfg := storage.DefaultConfig()
	cfg.Driver = "local"
	cfg.Dir = t.TempDir()
	f, err := storage.New(t.Context(), cfg, nil)
	if err != nil {
		t.Fatal(err)
	}

	logger, _ := log.NewWriter(log.DefaultConfig(), io.Discard)
	r, err := web.New(web.DefaultConfig(), logger)
	if err != nil {
		t.Fatal(err)
	}

	errs := make(chan error, 4)
	r.Handle("POST /up", func(w http.ResponseWriter, req *http.Request) error {
		_, err := f.Upload(w, req, "f", "up")
		errs <- err
		return err
	})
	srv := httptest.NewServer(r)
	defer srv.Close()

	head := "--x\r\nContent-Disposition: form-data; name=\"f\"; filename=\"a\"\r\n\r\n" + string(pngBytes) + strings.Repeat("\x00", 1000)
	for _, tt := range []struct {
		name         string
		trickle      bool
		rate         int64
		total, least time.Duration
	}{
		{"stall", false, 1000, 10 * time.Second, 200 * time.Millisecond},
		{"trickle under the rate", true, 1000, 10 * time.Second, time.Second},
		{"trickle to the total", true, 1, time.Second, time.Second},
	} {
		t.Run(tt.name, func(t *testing.T) {
			defer storage.SetUploadDeadlines(200*time.Millisecond, tt.rate, tt.total)()
			conn, err := net.Dial("tcp", srv.Listener.Addr().String())
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()

			// Send the headers and part of the file, then stall or trickle.
			start := time.Now()
			fmt.Fprintf(conn, "POST /up HTTP/1.1\r\nHost: x\r\nContent-Type: multipart/form-data; boundary=x\r\nContent-Length: 100000\r\n\r\n%s", head)
			stop := make(chan struct{})
			var wg sync.WaitGroup
			if tt.trickle {
				wg.Go(func() {
					tick := time.NewTicker(50 * time.Millisecond)
					defer tick.Stop()
					for {
						select {
						case <-stop:
							return
						case <-tick.C:
							if _, err := conn.Write([]byte{0}); err != nil {
								return
							}
						}
					}
				})
			}

			defer wg.Wait()
			defer close(stop)

			// The client gets a 4xx, then the server closes the connection.
			conn.SetReadDeadline(time.Now().Add(10 * time.Second))
			br := bufio.NewReader(conn)
			resp, err := http.ReadResponse(br, nil)
			if err != nil {
				t.Fatal(err)
			}

			io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			if took := time.Since(start); resp.StatusCode != 422 || !resp.Close || took < tt.least || took > tt.least+3*time.Second {
				t.Errorf("response %d close=%t after %s", resp.StatusCode, resp.Close, time.Since(start))
			}

			if _, err := br.ReadByte(); err != io.EOF {
				t.Errorf("after the response, read = %v, want the server to close", err)
			}

			if err := <-errs; !errors.Is(err, problem.Invalid) || !errors.Is(err, os.ErrDeadlineExceeded) {
				t.Errorf("Upload = %v, want a deadline error of class invalid", err)
			}
		})
	}

	if got := listDir(t, cfg.Dir); len(got) > 1 {
		t.Errorf("files left: %v", got)
	}

	// A whole upload keeps the connection open for the next request.
	client := srv.Client()
	for range 2 {
		req := form(t, part{field: "f", filename: "a", data: pngBytes}, part{field: "after", data: []byte("x")})
		req.RequestURI = ""
		req.URL, _ = url.Parse(srv.URL + "/up")
		resp, err := client.Do(req.WithContext(t.Context()))
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if err := <-errs; err != nil || resp.StatusCode != 200 || resp.Close {
			t.Errorf("whole upload = %d close=%t, %v", resp.StatusCode, resp.Close, err)
		}
	}
}

// TestLinkExpiryExact checks that a link lives exactly its ttl, to the
// nanosecond, not rounded to a second.
func TestLinkExpiryExact(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		time.Sleep(700 * time.Millisecond)
		f := newFiles(t, "memory", newKeys(t, testKey))
		f.Put(t.Context(), "a", bytes.NewReader(pngBytes))
		u, err := f.URL(t.Context(), "a", 1500*time.Millisecond)
		if err != nil {
			t.Fatal(err)
		}

		time.Sleep(1500*time.Millisecond - time.Nanosecond)
		if code, _ := get(t, f, u); code != 200 {
			t.Errorf("1ns before expiry = %d", code)
		}

		time.Sleep(time.Nanosecond)
		if code, _ := get(t, f, u); code != 404 {
			t.Errorf("at expiry = %d", code)
		}
	})
}

// TestUploadWait checks how long a read may wait: the idle time and the
// rate budget, counting only time spent in reads, with no overflow for a
// body far past what int64 nanoseconds can count.
func TestUploadWait(t *testing.T) {
	for _, tt := range []struct {
		name  string
		spent time.Duration
		n     int64
		want  time.Duration
	}{
		{"idle first", time.Second, 1 << 30, 15 * time.Second},
		{"rate first", 10 * time.Second, 0, 5 * time.Second},
		{"rate earned", 20 * time.Second, 40 << 10, 5 * time.Second},
		{"20 GiB read", time.Minute, 20 << 30, 15 * time.Second},
	} {
		if got := storage.Wait(tt.spent, tt.n); got != tt.want {
			t.Errorf("%s: wait %s, want %s", tt.name, got, tt.want)
		}
	}
}

// TestServeReadError checks that a read that fails after the status is
// sent comes back from Serve, so it is logged.
func TestServeReadError(t *testing.T) {
	boom := errors.New("boom")
	f, err := storage.NewStore(storage.DefaultConfig(), &fakeStore{readErr: boom, info: storage.Info{Type: "image/png"}}, nil)
	if err != nil {
		t.Fatal(err)
	}

	if err := f.Serve(httptest.NewRecorder(), httptest.NewRequest("GET", "/", nil), "k"); !errors.Is(err, boom) {
		t.Errorf("Serve = %v, want the read error", err)
	}
}

// pauseStore reads a part of the body, pauses as an S3 part upload does,
// then reads the rest, and works again after the end, as a sync does.
type pauseStore struct{ fakeStore }

// Put reads 64 KiB, pauses, reads the rest and pauses again.
func (pauseStore) Put(ctx context.Context, _ string, r io.Reader, _ storage.Info) error {
	if _, err := io.CopyN(io.Discard, r, 64<<10); err != nil {
		return err
	}

	time.Sleep(time.Second)
	if _, err := io.Copy(io.Discard, r); err != nil {
		return err
	}

	select {
	case <-time.After(time.Second):
		return nil
	case <-ctx.Done():
		return context.Cause(ctx)
	}
}

// TestUploadStorePauses checks over HTTP/1 and HTTP/2 that a store that
// pauses longer than the idle time, mid-body or after it, does not cut off
// a client that sent everything, and that the connection is kept after a
// whole upload, chunked or not.
func TestUploadStorePauses(t *testing.T) {
	// A strict rate, and store pauses inside the total: only time spent
	// waiting on the client counts toward the rate.
	defer storage.SetUploadDeadlines(300*time.Millisecond, 1<<20, 5*time.Second)()
	f, err := storage.NewStore(storage.DefaultConfig(), &pauseStore{}, nil)
	if err != nil {
		t.Fatal(err)
	}

	for _, h2 := range []bool{false, true} {
		for _, chunked := range []bool{false, true} {
			t.Run(fmt.Sprint("h2=", h2, " chunked=", chunked), func(t *testing.T) {
				srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.Method == "GET" {
						return
					}

					if _, err := f.Upload(w, r, "f", "up"); err != nil {
						http.Error(w, err.Error(), 422)
					}
				}))
				srv.EnableHTTP2 = h2
				srv.StartTLS()
				defer srv.Close()

				// Post a 4 MiB PNG, with a length or chunked.
				var body bytes.Buffer
				mw := multipart.NewWriter(&body)
				pw, _ := mw.CreateFormFile("f", "a.png")
				pw.Write(append(append([]byte{}, pngBytes...), make([]byte, 4<<20)...))
				mw.Close()
				var rd io.Reader = &body
				if chunked {
					rd = io.MultiReader(&body)
				}

				req, _ := http.NewRequestWithContext(t.Context(), "POST", srv.URL, rd)
				req.Header.Set("Content-Type", mw.FormDataContentType())
				res, err := srv.Client().Do(req)
				if err != nil {
					t.Fatal(err)
				}

				out, _ := io.ReadAll(res.Body)
				res.Body.Close()
				if res.StatusCode != 200 || res.Header.Get("Connection") == "close" {
					t.Errorf("%s: %d Connection=%q %s", res.Proto, res.StatusCode, res.Header.Get("Connection"), out)
				}

				// The next request reuses the connection.
				var reused bool
				trace := &httptrace.ClientTrace{GotConn: func(i httptrace.GotConnInfo) { reused = i.Reused }}
				req, _ = http.NewRequestWithContext(httptrace.WithClientTrace(t.Context(), trace), "GET", srv.URL, nil)
				res, err = srv.Client().Do(req)
				if err != nil {
					t.Fatal(err)
				}

				res.Body.Close()
				if !reused {
					t.Error("the connection was not reused after a whole upload")
				}
			})
		}
	}
}

// TestUploadStallAfterForm checks over TCP that a client that sends a whole
// form and then stalls, with a longer Content-Length or without the last
// chunk, is still cut off: the file is saved, the response says close and
// the server closes the connection.
func TestUploadStallAfterForm(t *testing.T) {
	defer storage.SetUploadDeadlines(300*time.Millisecond, 1, 5*time.Second)()
	f := newFiles(t, "memory", nil)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, err := f.Upload(w, r, "f", "up"); err != nil {
			http.Error(w, err.Error(), 422)
		}
	}))
	defer srv.Close()

	var form bytes.Buffer
	mw := multipart.NewWriter(&form)
	pw, _ := mw.CreateFormFile("f", "a.png")
	pw.Write(pngBytes)
	mw.Close()
	head := "POST / HTTP/1.1\r\nHost: x\r\nContent-Type: " + mw.FormDataContentType() + "\r\n"
	for name, req := range map[string]string{
		"longer length": head + fmt.Sprintf("Content-Length: %d\r\n\r\n%s", form.Len()+1000, form.String()),
		"no last chunk": head + fmt.Sprintf("Transfer-Encoding: chunked\r\n\r\n%x\r\n%s\r\n", form.Len(), form.String()),
	} {
		t.Run(name, func(t *testing.T) {
			conn, err := net.Dial("tcp", srv.Listener.Addr().String())
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()

			start := time.Now()
			io.WriteString(conn, req)
			conn.SetReadDeadline(time.Now().Add(10 * time.Second))
			br := bufio.NewReader(conn)
			resp, err := http.ReadResponse(br, nil)
			if err != nil {
				t.Fatal(err)
			}

			io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			if resp.StatusCode != 200 || !resp.Close {
				t.Errorf("response %d close=%t", resp.StatusCode, resp.Close)
			}

			if _, err := br.ReadByte(); err != io.EOF {
				t.Errorf("after the response, read = %v, want the server to close", err)
			}

			if took := time.Since(start); took > 3*time.Second {
				t.Errorf("closed after %s", took)
			}
		})
	}
}

// goneWriter is a client that went away: every body write fails.
type goneWriter struct{ h http.Header }

// Header returns the headers.
func (w *goneWriter) Header() http.Header { return w.h }

// WriteHeader does nothing.
func (*goneWriter) WriteHeader(int) {}

// Write fails.
func (*goneWriter) Write([]byte) (int, error) { return 0, errors.New("client gone") }

// TestServeMultiRange checks, under -race, a multi-range request whose
// client goes away: ServeContent reads from a goroutine that can outlive
// Serve, and the reads, the close and the kept error must not race.
func TestServeMultiRange(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		boom := errors.New("boom")
		for _, s := range []*fakeStore{{readErr: boom, info: storage.Info{Type: "image/png"}}, {data: make([]byte, 1<<20), info: storage.Info{Type: "image/png"}}} {
			f, err := storage.NewStore(storage.DefaultConfig(), s, nil)
			if err != nil {
				t.Fatal(err)
			}

			r := httptest.NewRequest("GET", "/", nil)
			r.Header.Set("Range", "bytes=0-1,3-4,100-200")
			f.Serve(&goneWriter{h: http.Header{}}, r, "k")
		}

		// Let ServeContent's reader goroutines finish.
		synctest.Wait()
	})
}

// blockingFile blocks each read until released, and counts closes.
type blockingFile struct {
	// release lets the read return.
	release chan struct{}
	// closes counts Close calls.
	closes atomic.Int32
}

// Read waits for release, then fails.
func (f *blockingFile) Read([]byte) (int, error) {
	<-f.release
	return 0, errors.New("disk gone")
}

// Seek does nothing.
func (*blockingFile) Seek(int64, int) (int64, error) { return 0, nil }

// Close counts.
func (f *blockingFile) Close() error {
	f.closes.Add(1)
	return nil
}

// TestGuard checks the wrapper Serve reads through: Close during a read
// returns at once and the read closes the file when it returns, once;
// reads and seeks after Close fail; the read error is kept.
func TestGuard(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		file := &blockingFile{release: make(chan struct{})}
		g, readErr := storage.Guard(file)

		done := make(chan struct{})
		go func() {
			defer close(done)
			g.Read(make([]byte, 1))
		}()

		// Close does not wait for the read, and leaves the file open for it.
		synctest.Wait()
		if err := g.Close(); err != nil || file.closes.Load() != 0 {
			t.Fatalf("Close = %v, closes %d", err, file.closes.Load())
		}

		close(file.release)
		<-done
		if file.closes.Load() != 1 || readErr() == nil {
			t.Errorf("after the read: closes %d, err %v", file.closes.Load(), readErr())
		}

		// After Close: reads and seeks fail, and Close again does nothing.
		if _, err := g.Read(make([]byte, 1)); err == nil {
			t.Error("Read after Close succeeded")
		}

		if _, err := g.Seek(0, io.SeekStart); err == nil {
			t.Error("Seek after Close succeeded")
		}

		if err := g.Close(); err != nil || file.closes.Load() != 1 {
			t.Errorf("second Close = %v, closes %d", err, file.closes.Load())
		}
	})
}

// trickleStore reads a byte at a time and pauses between reads.
type trickleStore struct{ fakeStore }

// Put reads one byte, pauses, and again, to the end.
func (trickleStore) Put(_ context.Context, _ string, r io.Reader, _ storage.Info) error {
	b := make([]byte, 1)
	for {
		if _, err := r.Read(b); err != nil {
			if err == io.EOF {
				return nil
			}

			return err
		}

		time.Sleep(50 * time.Millisecond)
	}
}

// stallStore reads 64 KiB, then stalls for stall before reading on.
type stallStore struct {
	fakeStore
	// stall is the pause.
	stall time.Duration
}

// Put reads, stalls, reads the rest.
func (s stallStore) Put(_ context.Context, _ string, r io.Reader, _ storage.Info) error {
	if _, err := io.CopyN(io.Discard, r, 64<<10); err != nil {
		return err
	}

	time.Sleep(s.stall)
	_, err := io.Copy(io.Discard, r)

	return err
}

// TestUploadTotal checks over TCP that the total is a hard cap from the
// start of the body, store pauses included: a trickling client with a
// store that pauses between reads, and a store that stalls past the total,
// are both cut off at it.
func TestUploadTotal(t *testing.T) {
	defer storage.SetUploadDeadlines(300*time.Millisecond, 1, 2*time.Second)()
	for _, tt := range []struct {
		name    string
		store   storage.Store
		trickle bool
	}{
		{"trickling client, pausing store", &trickleStore{}, true},
		{"store stalls past the total", &stallStore{stall: 3 * time.Second}, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f, err := storage.NewStore(storage.DefaultConfig(), tt.store, nil)
			if err != nil {
				t.Fatal(err)
			}

			errs := make(chan error, 1)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, err := f.Upload(w, r, "f", "up")
				errs <- err
			}))
			defer srv.Close()

			conn, err := net.Dial("tcp", srv.Listener.Addr().String())
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()

			// Send the head of a 4 MiB file, then trickle or send it all.
			part := "--x\r\nContent-Disposition: form-data; name=\"f\"; filename=\"a\"\r\n\r\n" + string(pngBytes)
			fmt.Fprintf(conn, "POST / HTTP/1.1\r\nHost: x\r\nContent-Type: multipart/form-data; boundary=x\r\nContent-Length: %d\r\n\r\n%s", len(part)+4<<20+8, part)
			start := time.Now()
			stop := make(chan struct{})
			var wg sync.WaitGroup
			wg.Go(func() {
				chunk := make([]byte, 4<<20)
				if tt.trickle {
					chunk = chunk[:1]
				}

				for {
					select {
					case <-stop:
						return
					default:
					}

					if _, err := conn.Write(chunk); err != nil || !tt.trickle {
						return
					}

					time.Sleep(20 * time.Millisecond)
				}
			})
			defer wg.Wait()
			defer close(stop)

			select {
			case err := <-errs:
				if took := time.Since(start); !errors.Is(err, problem.Invalid) || took > 4*time.Second {
					t.Errorf("Upload = %v after %s, want cut off at the 2s total", err, took)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("Upload still running after 10s")
			}
		})
	}
}

// linkRequest returns a GET for a link with token in t.
func linkRequest(token string) *http.Request {
	return httptest.NewRequest("GET", "/files?t="+url.QueryEscape(token), nil)
}
