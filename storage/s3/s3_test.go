package s3

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/s3"

	"go.vel.build/velocity/storage"
)

// pngBytes is the head of a PNG file.
var pngBytes = append([]byte("\x89PNG\r\n\x1a\n"), bytes.Repeat([]byte{1}, 100)...)

// pdfBytes is the head of a PDF file.
var pdfBytes = []byte("%PDF-1.7\n1 0 obj\n<<>>\nendobj\n")

// fakeEnv points the SDK at the fake through the environment only: its
// endpoint, a static key, and empty shared files, so no request or file
// outside the test is ever used.
func fakeEnv(t *testing.T, srv *httptest.Server) {
	t.Helper()
	empty := filepath.Join(t.TempDir(), "empty")
	if err := os.WriteFile(empty, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	for k, v := range map[string]string{
		"AWS_ENDPOINT_URL_S3":         srv.URL,
		"AWS_ENDPOINT_URL":            srv.URL,
		"AWS_ACCESS_KEY_ID":           fakeID,
		"AWS_SECRET_ACCESS_KEY":       fakeSecret,
		"AWS_SESSION_TOKEN":           "",
		"AWS_REGION":                  "",
		"AWS_DEFAULT_REGION":          "",
		"AWS_PROFILE":                 "",
		"AWS_CONFIG_FILE":             empty,
		"AWS_SHARED_CREDENTIALS_FILE": empty,
		"AWS_EC2_METADATA_DISABLED":   "true",
		"AWS_MAX_ATTEMPTS":            "1",
	} {
		t.Setenv(k, v)
	}
}

// fakeConfig is the storage config for the fake's bucket.
func fakeConfig() storage.Config {
	cfg := storage.DefaultConfig()
	cfg.Driver = "s3"
	cfg.Bucket = fakeBucket
	cfg.Region = fakeRegion

	return cfg
}

// newFiles starts a fake and returns storage on it through storage.New, as
// an app builds it.
func newFiles(t *testing.T) (*storage.Files, *fakeS3) {
	t.Helper()
	fake, srv := newFake(t)
	fakeEnv(t, srv)
	f, err := storage.New(t.Context(), fakeConfig(), nil)
	if err != nil {
		t.Fatal(err)
	}

	return f, fake
}

// newDriver starts a fake and returns the driver on it.
func newDriver(t *testing.T) (*store, *fakeS3) {
	t.Helper()
	fake, srv := newFake(t)
	fakeEnv(t, srv)
	s, err := newStore(t.Context(), fakeConfig())
	if err != nil {
		t.Fatal(err)
	}

	return s, fake
}

// readAll reads the file under key.
func readAll(t *testing.T, f *storage.Files, key string) ([]byte, storage.Info) {
	t.Helper()
	rc, info, err := f.Open(t.Context(), key)
	if err != nil {
		t.Fatal(err)
	}
	defer rc.Close()

	data, err := io.ReadAll(rc)
	if err != nil {
		t.Fatal(err)
	}

	return data, info
}

// TestRoundTrip checks Put, Open, Serve and Delete through storage.New on
// the fake, path style on the IP endpoint, every request signed.
func TestRoundTrip(t *testing.T) {
	f, fake := newFiles(t)
	ctx := t.Context()
	info, err := f.Put(ctx, "invoices/2026-0042.pdf", bytes.NewReader(pdfBytes))
	if err != nil {
		t.Fatal(err)
	}

	if info.Type != "application/pdf" || info.Size != int64(len(pdfBytes)) {
		t.Errorf("Put = %+v", info)
	}

	// The object holds the bytes and the type.
	if o := fake.objects["invoices/2026-0042.pdf"]; o == nil || !bytes.Equal(o.data, pdfBytes) || o.ctype != "application/pdf" {
		t.Fatalf("object = %+v", o)
	}

	data, got := readAll(t, f, "invoices/2026-0042.pdf")
	if !bytes.Equal(data, pdfBytes) || got.Type != "application/pdf" || got.Size != int64(len(pdfBytes)) || got.Modified.IsZero() {
		t.Errorf("Open = %q, %+v", data, got)
	}

	// Serve answers a Range with one ranged GET.
	before := len(fake.opList())
	req := httptest.NewRequest("GET", "/", nil)
	req.Header.Set("Range", "bytes=5-7")
	w := httptest.NewRecorder()
	if err := f.Serve(w, req, "invoices/2026-0042.pdf"); err != nil {
		t.Fatal(err)
	}

	if w.Code != 206 || w.Body.String() != "1.7" || w.Header().Get("Content-Disposition") != `attachment; filename="2026-0042.pdf"` {
		t.Errorf("Serve = %d %q %v", w.Code, w.Body, w.Header())
	}

	if ops := fake.opList()[before:]; !slices.Equal(ops, []string{"HeadObject", "GetObject"}) {
		t.Errorf("Serve sent %v, want one HeadObject and one GetObject", ops)
	}

	if last := fake.ranges[len(fake.ranges)-1]; last != "bytes=5-28" {
		t.Errorf("Serve asked for %s, want bytes=5-28", last)
	}

	// Delete removes it; a missing key is not found, and deleting it again
	// is fine.
	for range 2 {
		if err := f.Delete(ctx, "invoices/2026-0042.pdf"); err != nil {
			t.Fatal(err)
		}
	}

	if _, _, err := f.Open(ctx, "invoices/2026-0042.pdf"); !errors.Is(err, storage.ErrNotFound) {
		t.Errorf("Open after Delete = %v", err)
	}

	if fake.rejects != 0 {
		t.Errorf("fake refused %d signatures", fake.rejects)
	}
}

// TestMultipart checks that a file over one part goes up in parts and comes
// back whole.
func TestMultipart(t *testing.T) {
	f, fake := newFiles(t)
	big := append(append([]byte{}, pngBytes...), bytes.Repeat([]byte("0123456789abcdef"), (2*partSize+1234)/16)...)
	info, err := f.Put(t.Context(), "big/a", bytes.NewReader(big))
	if err != nil {
		t.Fatal(err)
	}

	if info.Size != int64(len(big)) || info.Type != "image/png" {
		t.Errorf("Put = %+v", info)
	}

	want := []string{"CreateMultipartUpload", "UploadPart", "UploadPart", "UploadPart", "CompleteMultipartUpload"}
	if ops := fake.opList(); !slices.Equal(ops, want) {
		t.Errorf("ops = %v, want %v", ops, want)
	}

	if data, got := readAll(t, f, "big/a"); !bytes.Equal(data, big) || got.Type != "image/png" {
		t.Errorf("read back %d bytes, type %s", len(data), got.Type)
	}

	// A file of exactly one part is one PutObject; two parts exactly is a
	// multipart upload of two.
	for _, tt := range []struct {
		size int
		ops  []string
	}{
		{partSize - 1, []string{"PutObject"}},
		{2 * partSize, []string{"CreateMultipartUpload", "UploadPart", "UploadPart", "CompleteMultipartUpload"}},
	} {
		before := len(fake.opList())
		data := bytes.Repeat([]byte{'x'}, tt.size)
		if _, err := f.Put(t.Context(), "big/b", bytes.NewReader(data)); err != nil {
			t.Fatal(err)
		}

		if ops := fake.opList()[before:]; !slices.Equal(ops, tt.ops) {
			t.Errorf("%d bytes: ops = %v, want %v", tt.size, ops, tt.ops)
		}

		if got, _ := readAll(t, f, "big/b"); !bytes.Equal(got, data) {
			t.Errorf("%d bytes: read back %d", tt.size, len(got))
		}
	}
}

// errAfter yields n bytes, then fails with err.
type errAfter struct {
	// n is how many bytes come first.
	n int
	// err comes after.
	err error
}

// Read returns zeros until n is used, then err.
func (r *errAfter) Read(p []byte) (int, error) {
	if r.n == 0 {
		return 0, r.err
	}

	n := min(len(p), r.n)
	clear(p[:n])
	r.n -= n

	return n, nil
}

// TestPutFaults checks that every failed write leaves no object and no open
// upload.
func TestPutFaults(t *testing.T) {
	boom := errors.New("boom")
	for _, tt := range []struct {
		name string
		fail string
		src  func() io.Reader
		ops  []string
	}{
		{"put", "PutObject", func() io.Reader { return bytes.NewReader(pngBytes) }, []string{"PutObject"}},
		{"source fails in first part", "", func() io.Reader { return &errAfter{n: 100, err: boom} }, nil},
		{"create", "CreateMultipartUpload", func() io.Reader { return &errAfter{n: partSize + 1, err: io.EOF} }, []string{"CreateMultipartUpload"}},
		{"part", "UploadPart", func() io.Reader { return &errAfter{n: partSize + 1, err: io.EOF} }, []string{"CreateMultipartUpload", "UploadPart", "AbortMultipartUpload"}},
		{"source fails in second part", "", func() io.Reader { return &errAfter{n: partSize + 100, err: boom} }, []string{"CreateMultipartUpload", "UploadPart", "AbortMultipartUpload"}},
		{"source cut off in first part", "", func() io.Reader { return &errAfter{n: 100, err: io.ErrUnexpectedEOF} }, nil},
		{"source cut off at part end", "", func() io.Reader { return &errAfter{n: partSize, err: io.ErrUnexpectedEOF} }, []string{"CreateMultipartUpload", "UploadPart", "AbortMultipartUpload"}},
		{"source cut off in second part", "", func() io.Reader { return &errAfter{n: partSize + 100, err: io.ErrUnexpectedEOF} }, []string{"CreateMultipartUpload", "UploadPart", "AbortMultipartUpload"}},
		{"complete", "CompleteMultipartUpload", func() io.Reader { return &errAfter{n: partSize + 1, err: io.EOF} }, []string{"CreateMultipartUpload", "UploadPart", "UploadPart", "CompleteMultipartUpload", "AbortMultipartUpload"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s, fake := newDriver(t)
			if tt.fail != "" {
				fake.fail[tt.fail] = 400
			}

			if err := s.Put(t.Context(), "k", tt.src(), storage.Info{Type: "image/png"}); err == nil {
				t.Fatal("Put succeeded")
			}

			if ops := fake.opList(); !slices.Equal(ops, tt.ops) {
				t.Errorf("ops = %v, want %v", ops, tt.ops)
			}

			if len(fake.objects) != 0 || len(fake.uploads) != 0 {
				t.Errorf("left %d objects and %d uploads", len(fake.objects), len(fake.uploads))
			}
		})
	}
}

// blockAfter yields n bytes, then cancels and fails with the context's
// error, as a request cut off mid-upload does.
type blockAfter struct {
	// n is how many bytes come first.
	n int
	// cancel ends the request.
	cancel context.CancelFunc
	// ctx is the request's context.
	ctx context.Context
}

// Read returns zeros until n is used, then cancels.
func (r *blockAfter) Read(p []byte) (int, error) {
	if r.n == 0 {
		r.cancel()
		return 0, r.ctx.Err()
	}

	n := min(len(p), r.n)
	clear(p[:n])
	r.n -= n

	return n, nil
}

// TestPutCancelled checks that a cancelled request still aborts its upload.
func TestPutCancelled(t *testing.T) {
	s, fake := newDriver(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	if err := s.Put(ctx, "k", &blockAfter{n: partSize + 10, cancel: cancel, ctx: ctx}, storage.Info{}); !errors.Is(err, context.Canceled) {
		t.Errorf("Put = %v, want canceled", err)
	}

	if ops := fake.opList(); ops[len(ops)-1] != "AbortMultipartUpload" || len(fake.uploads) != 0 {
		t.Errorf("ops = %v, %d uploads left", ops, len(fake.uploads))
	}
}

// TestTooManyParts checks the part cap with a small one.
func TestTooManyParts(t *testing.T) {
	s, fake := newDriver(t)
	defer func(n int32) { maxParts = n }(maxParts)
	maxParts = 2

	err := s.Put(t.Context(), "k", &errAfter{n: 2*partSize + 1, err: io.EOF}, storage.Info{})
	if err == nil || !strings.Contains(err.Error(), "over 2 parts") {
		t.Errorf("Put = %v", err)
	}

	if len(fake.uploads) != 0 {
		t.Errorf("%d uploads left", len(fake.uploads))
	}
}

// TestLinks checks presigned URLs: their shape and expiry, the download
// rule, and that a changed URL is refused.
func TestLinks(t *testing.T) {
	f, fake := newFiles(t)
	ctx := t.Context()
	for key, data := range map[string][]byte{"img/a": pngBytes, "doc/b.pdf": pdfBytes} {
		if _, err := f.Put(ctx, key, bytes.NewReader(data)); err != nil {
			t.Fatal(err)
		}
	}

	// An object whose stored type is a list ending in a page downloads, as
	// bytes, through a link and through Serve.
	fake.objects["img/comma"] = newObject([]byte("<html><script>alert(1)</script>"), "image/png, text/html")
	link, err := f.URL(ctx, "img/comma", time.Minute)
	if err != nil {
		t.Fatal(err)
	}

	if code, h := fetch(t, link); code != 200 || h.Get("Content-Type") != "application/octet-stream" || h.Get("Content-Disposition") != `attachment; filename="comma"` {
		t.Errorf("comma type link = %d %v", code, h)
	}

	w := httptest.NewRecorder()
	if err := f.Serve(w, httptest.NewRequest("GET", "/", nil), "img/comma"); err != nil || w.Header().Get("Content-Type") != "application/octet-stream" || w.Header().Get("Content-Disposition") != `attachment; filename="comma"` {
		t.Errorf("comma type Serve = %v %v", err, w.Header())
	}

	for _, tt := range []struct {
		key, disposition string
		ttl              time.Duration
	}{
		{"img/a", `inline; filename="a"`, 5 * time.Minute},
		{"doc/b.pdf", `attachment; filename="b.pdf"`, storage.MaxTTL},
	} {
		link, err := f.URL(ctx, tt.key, tt.ttl)
		if err != nil {
			t.Fatal(err)
		}

		// The URL has the SigV4 query, the expiry asked for and the rule.
		u, err := url.Parse(link)
		if err != nil {
			t.Fatal(err)
		}

		q := u.Query()
		wantExpires := strconv.Itoa(int(tt.ttl.Seconds()))
		if q.Get("X-Amz-Algorithm") != "AWS4-HMAC-SHA256" || q.Get("X-Amz-Expires") != wantExpires ||
			!strings.HasPrefix(q.Get("X-Amz-Credential"), fakeID+"/") || len(q.Get("X-Amz-Signature")) != 64 ||
			q.Get("X-Amz-SignedHeaders") != "host" || q.Get("response-content-disposition") != tt.disposition || q.Get("response-content-type") == "" || u.Path != "/"+fakeBucket+"/"+tt.key {
			t.Errorf("URL %s", link)
		}

		// It works now, and sends the rule.
		code, h := fetch(t, link)
		if code != 200 || h.Get("Content-Disposition") != tt.disposition {
			t.Errorf("GET %s = %d %v", tt.key, code, h)
		}

		// A changed key, rule or expiry is refused.
		for _, bad := range []string{
			strings.Replace(link, tt.key, "img/other", 1),
			strings.Replace(link, "response-content-disposition=", "response-content-disposition=x", 1),
			strings.Replace(link, "X-Amz-Expires="+wantExpires, "X-Amz-Expires=1"+wantExpires[1:], 1),
			strings.Replace(link, "X-Amz-Date=", "X-Amz-Date=1", 1),
		} {
			if code, _ := fetch(t, bad); code != 403 {
				t.Errorf("changed URL %s = %d, want 403", bad, code)
			}
		}

		// Once its time is up, the fake refuses it.
		fake.mu.Lock()
		fake.skew = tt.ttl
		fake.mu.Unlock()
		if code, _ := fetch(t, link); code != 403 {
			t.Errorf("expired URL = %d, want 403", code)
		}

		fake.mu.Lock()
		fake.skew = tt.ttl - 5*time.Second
		fake.mu.Unlock()
		if code, _ := fetch(t, link); code != 200 {
			t.Errorf("URL 5s before expiry = %d, want 200", code)
		}

		fake.mu.Lock()
		fake.skew = 0
		fake.mu.Unlock()
	}

	// Past MaxTTL, Files refuses before the driver; a missing key is not
	// found.
	if _, err := f.URL(ctx, "img/a", storage.MaxTTL+time.Second); err == nil {
		t.Error("URL past MaxTTL succeeded")
	}

	if _, err := f.URL(ctx, "nope", time.Minute); !errors.Is(err, storage.ErrNotFound) {
		t.Errorf("URL(nope) = %v", err)
	}
}

// fetch GETs u and returns the status and headers.
func fetch(t *testing.T, u string) (int, http.Header) {
	t.Helper()
	resp, err := http.Get(u)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	io.Copy(io.Discard, resp.Body)

	return resp.StatusCode, resp.Header
}

// TestFakeRefuses checks that the fake checks signatures at all: a wrong
// secret, a stale date and an unsigned request are refused.
func TestFakeRefuses(t *testing.T) {
	fake, srv := newFake(t)
	fakeEnv(t, srv)
	t.Setenv("AWS_SECRET_ACCESS_KEY", "wrong")
	s, err := newStore(t.Context(), fakeConfig())
	if err != nil {
		t.Fatal(err)
	}

	if err := s.Put(t.Context(), "k", bytes.NewReader(pngBytes), storage.Info{}); err == nil || !strings.Contains(err.Error(), "SignatureDoesNotMatch") {
		t.Errorf("Put with a wrong secret = %v", err)
	}

	// The right secret, with the fake's clock an hour off.
	t.Setenv("AWS_SECRET_ACCESS_KEY", fakeSecret)
	if s, err = newStore(t.Context(), fakeConfig()); err != nil {
		t.Fatal(err)
	}

	fake.skew = time.Hour
	if err := s.Put(t.Context(), "k", bytes.NewReader(pngBytes), storage.Info{}); err == nil {
		t.Error("Put with a stale date succeeded")
	}

	// A plain request without a signature.
	if code, _ := fetch(t, srv.URL+"/"+fakeBucket+"/k"); code != 403 {
		t.Errorf("unsigned GET = %d", code)
	}

	if fake.rejects != 3 {
		t.Errorf("rejects = %d, want 3", fake.rejects)
	}
}

// TestObjectReader checks Seek and Read on an object: each move sends a new
// ranged GET, and the reads stay on the version Open saw.
func TestObjectReader(t *testing.T) {
	s, fake := newDriver(t)
	ctx := t.Context()
	data := []byte("0123456789")
	if err := s.Put(ctx, "k", bytes.NewReader(data), storage.Info{Type: "text/plain"}); err != nil {
		t.Fatal(err)
	}

	rc, info, err := s.Open(ctx, "k")
	if err != nil {
		t.Fatal(err)
	}
	defer rc.Close()

	if info.Size != 10 || info.Type != "text/plain" {
		t.Errorf("Info = %+v", info)
	}

	// Seek from each end, then read.
	for _, tt := range []struct {
		offset int64
		whence int
		want   string
	}{
		{3, io.SeekStart, "3456789"},
		{-4, io.SeekEnd, "6789"},
		{-2, io.SeekCurrent, "89"},
		{0, io.SeekEnd, ""},
	} {
		if _, err := rc.Seek(tt.offset, tt.whence); err != nil {
			t.Fatal(err)
		}

		if got, err := io.ReadAll(rc); string(got) != tt.want || err != nil {
			t.Errorf("Seek(%d, %d) then read = %q, %v; want %q", tt.offset, tt.whence, got, err, tt.want)
		}
	}

	// A seek to where it is keeps the open GET; bad seeks fail.
	rc.Seek(0, io.SeekStart)
	buf := make([]byte, 2)
	rc.Read(buf)
	gets := len(fake.opList())
	if n, err := rc.Seek(0, io.SeekCurrent); n != 2 || err != nil {
		t.Errorf("Seek(0, current) = %d, %v", n, err)
	}

	if _, err := rc.Seek(-1, io.SeekStart); err == nil {
		t.Error("negative seek succeeded")
	}

	if _, err := rc.Seek(0, 7); err == nil {
		t.Error("bad whence succeeded")
	}

	rc.Read(buf)
	if string(buf) != "23" {
		t.Errorf("read after a no-op seek = %q", buf)
	}

	if n := len(fake.opList()); n != gets {
		t.Errorf("a no-op seek sent %d requests", n-gets)
	}

	// An object replaced after Open is not read: If-Match fails.
	rc2, _, err := s.Open(ctx, "k")
	if err != nil {
		t.Fatal(err)
	}
	defer rc2.Close()

	if err := s.Put(ctx, "k", strings.NewReader("other"), storage.Info{}); err != nil {
		t.Fatal(err)
	}

	if _, err := io.ReadAll(rc2); err == nil || !strings.Contains(err.Error(), "PreconditionFailed") {
		t.Errorf("read of a replaced object = %v", err)
	}

	// A GET cut short is an unexpected EOF.
	rc3, _, err := s.Open(ctx, "k")
	if err != nil {
		t.Fatal(err)
	}
	defer rc3.Close()

	fake.mu.Lock()
	fake.short = true
	fake.mu.Unlock()
	if _, err := io.ReadAll(rc3); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Errorf("short read = %v", err)
	}
}

// TestOtherFaults checks the errors of Delete, URL and Open that are not a
// missing key.
func TestOtherFaults(t *testing.T) {
	s, fake := newDriver(t)
	ctx := t.Context()
	if err := s.Put(ctx, "k", bytes.NewReader(pngBytes), storage.Info{}); err != nil {
		t.Fatal(err)
	}

	fake.fail["DeleteObject"] = 400
	if err := s.Delete(ctx, "k"); err == nil || errors.Is(err, storage.ErrNotFound) {
		t.Errorf("Delete = %v", err)
	}

	fake.fail["HeadObject"] = 400
	if _, _, err := s.Open(ctx, "k"); err == nil || errors.Is(err, storage.ErrNotFound) {
		t.Errorf("Open = %v", err)
	}

	fake.fail["HeadObject"] = 403
	if _, err := s.URL(ctx, "k", time.Minute); err == nil || errors.Is(err, storage.ErrNotFound) {
		t.Errorf("URL = %v", err)
	}

	// The presigner refuses a negative life; Files never asks for one.
	if _, err := s.URL(ctx, "k", -time.Second); err == nil {
		t.Error("URL with a negative ttl succeeded")
	}

	// The store refuses a life over MaxTTL on its own, before asking S3.
	delete(fake.fail, "HeadObject")
	if _, err := s.URL(ctx, "k", storage.MaxTTL+time.Nanosecond); err == nil || !strings.Contains(err.Error(), "at most 168h0m0s") {
		t.Errorf("URL over MaxTTL = %v, want refused", err)
	}

	// A GET for a key deleted after Open is not found.
	rc, _, err := s.Open(ctx, "k")
	if err != nil {
		t.Fatal(err)
	}
	defer rc.Close()

	if err := s.Delete(ctx, "k"); err != nil {
		t.Fatal(err)
	}

	if _, err := io.ReadAll(rc); !errors.Is(err, storage.ErrNotFound) {
		t.Errorf("read of a deleted object = %v", err)
	}
}

// TestNewStoreErrors checks the configs the driver refuses.
func TestNewStoreErrors(t *testing.T) {
	_, srv := newFake(t)
	fakeEnv(t, srv)

	// No bucket.
	cfg := fakeConfig()
	cfg.Bucket = ""
	if _, err := storage.New(t.Context(), cfg, nil); err == nil || err.Error() != `storage: Bucket="" must be set` {
		t.Errorf("New without a bucket = %v", err)
	}

	// A profile the shared config does not have.
	t.Setenv("AWS_PROFILE", "missing")
	if _, err := newStore(t.Context(), fakeConfig()); err == nil {
		t.Error("newStore with a missing profile succeeded")
	}

	// An empty Region leaves the SDK's own lookup.
	t.Setenv("AWS_PROFILE", "")
	t.Setenv("AWS_REGION", fakeRegion)
	cfg = fakeConfig()
	cfg.Region = ""
	s, err := newStore(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}

	if err := s.Put(t.Context(), "k", bytes.NewReader(pngBytes), storage.Info{}); err != nil {
		t.Errorf("Put with the region from the environment = %v", err)
	}
}

// TestOptions checks that newStore passes client options on.
func TestOptions(t *testing.T) {
	_, srv := newFake(t)
	fakeEnv(t, srv)
	var seen bool
	if _, err := newStore(t.Context(), fakeConfig(), func(*s3.Options) { seen = true }); err != nil || !seen {
		t.Errorf("newStore = %v, option seen %t", err, seen)
	}
}

// TestReadWindow checks that reads ask for bounded windows, never an
// open-ended range.
func TestReadWindow(t *testing.T) {
	s, fake := newDriver(t)
	defer func(n int64) { readWindow = n }(readWindow)
	readWindow = 4

	ctx := t.Context()
	if err := s.Put(ctx, "k", strings.NewReader("0123456789"), storage.Info{}); err != nil {
		t.Fatal(err)
	}

	rc, _, err := s.Open(ctx, "k")
	if err != nil {
		t.Fatal(err)
	}
	defer rc.Close()

	if data, err := io.ReadAll(rc); string(data) != "0123456789" || err != nil {
		t.Errorf("read = %q, %v", data, err)
	}

	want := []string{"bytes=0-3", "bytes=4-7", "bytes=8-9"}
	if !slices.Equal(fake.ranges, want) {
		t.Errorf("ranges = %v, want %v", fake.ranges, want)
	}
}

// TestAbortBounded checks that a failed Put waits at most abortWait for S3
// to drop its parts, even when S3 never answers the abort.
func TestAbortBounded(t *testing.T) {
	fake, _ := newFake(t)
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete && r.URL.Query().Has("uploadId") {
			<-release
		}

		fake.ServeHTTP(w, r)
	}))
	defer srv.Close()
	defer close(release)

	fakeEnv(t, srv)
	defer func(d time.Duration) { abortWait = d }(abortWait)
	abortWait = 200 * time.Millisecond
	fake.fail["UploadPart"] = 400
	s, err := newStore(t.Context(), fakeConfig())
	if err != nil {
		t.Fatal(err)
	}

	start := time.Now()
	if err := s.Put(t.Context(), "k", bytes.NewReader(make([]byte, partSize+10)), storage.Info{}); err == nil {
		t.Fatal("Put succeeded")
	}

	if took := time.Since(start); took > 3*time.Second {
		t.Errorf("Put took %s with a 200ms abort wait", took)
	}
}

// TestLinkWholeSeconds checks that a ttl in part seconds rounds up, since
// S3 counts expiry in whole seconds and 0 would not do.
func TestLinkWholeSeconds(t *testing.T) {
	f, _ := newFiles(t)
	if _, err := f.Put(t.Context(), "a", bytes.NewReader(pngBytes)); err != nil {
		t.Fatal(err)
	}

	for ttl, want := range map[time.Duration]string{time.Nanosecond: "1", 500 * time.Millisecond: "1", time.Second: "1", 1500 * time.Millisecond: "2"} {
		link, err := f.URL(t.Context(), "a", ttl)
		if err != nil {
			t.Fatal(err)
		}

		u, _ := url.Parse(link)
		if got := u.Query().Get("X-Amz-Expires"); got != want {
			t.Errorf("ttl %s: X-Amz-Expires=%s, want %s", ttl, got, want)
		}
	}
}

// cutReader reads r, then fails with an error that wraps io.EOF, as a
// reader cut midway can.
type cutReader struct{ r io.Reader }

// Read reads r and turns its end into a wrapped io.EOF.
func (c *cutReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	if err == io.EOF {
		return n, fmt.Errorf("upstream cut: %w", io.EOF)
	}

	return n, err
}

// TestPutWrappedEOF checks that a reader that fails with a wrapped io.EOF
// fails Put and leaves no file: only io.EOF itself is a clean end.
func TestPutWrappedEOF(t *testing.T) {
	f := s3Files(t)
	_, err := f.Put(t.Context(), "a/cut.txt", &cutReader{strings.NewReader("half a file")})
	if err == nil || !strings.Contains(err.Error(), "upstream cut") {
		t.Fatalf("Put = %v, want the reader's error", err)
	}

	if _, _, err := f.Open(t.Context(), "a/cut.txt"); !errors.Is(err, storage.ErrNotFound) {
		t.Errorf("Open after a cut Put = %v, want ErrNotFound", err)
	}
}

// s3Files returns storage on the s3 driver over a fake S3.
func s3Files(t *testing.T) *storage.Files {
	t.Helper()
	_, srv := newFake(t)
	fakeEnv(t, srv)
	f, err := storage.New(t.Context(), fakeConfig(), nil)
	if err != nil {
		t.Fatal(err)
	}

	return f
}
