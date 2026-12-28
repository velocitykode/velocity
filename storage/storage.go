// Package storage keeps an app's files, such as uploads and generated PDFs,
// on local disk, in S3 or in memory, behind one API.
//
//	import _ "go.vel.build/velocity/storage/local"
//
//	cfg := storage.DefaultConfig()
//	cfg.Driver = "local"
//	files, err := storage.New(ctx, cfg, keys)
//	f, err := files.Upload(w, req, "avatar", "avatars")
//	err = files.Serve(w, req, f.Key)
//
// Every key passes [CheckKey] before a [Store] sees it. Upload caps the file
// at MaxSize, takes its type from its first 512 bytes, refuses a type outside
// Types and names the file with a random key. Serve shows raster images
// inline and sends every other type, SVG included, as a download. A link from
// URL expires within [MaxTTL]; a bad, changed or expired link is
// [ErrNotFound]. A sealed link opens with the one key its Signer holds, so a
// new app key ends every sealed link.
//
// Each driver lives in its own package: storage/local, storage/memory and
// storage/s3, a module of its own. Importing a driver's package registers
// it, and Config.Driver picks one by name; there is no default driver.
package storage

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"go.vel.build/velocity/config"
	"go.vel.build/velocity/internal/registry"
	"go.vel.build/velocity/problem"
	"go.vel.build/velocity/storage/internal/ctxio"
	"go.vel.build/velocity/storage/internal/disposition"
)

// Config is the storage settings.
type Config struct {
	// Driver names the driver New picks, such as local, s3 or memory.
	Driver string
	// Dir is the folder the local driver keeps files in.
	Dir string
	// Bucket is the S3 bucket the s3 driver uses.
	Bucket string
	// Region is the bucket's AWS Region.
	Region string
	// MaxSize is the largest file Upload accepts, in bytes.
	MaxSize int64
	// Types are the content types Upload accepts, as the bytes show them.
	Types []string
	// LinkPath is the route ServeLink answers for local and memory links.
	LinkPath string
}

// DefaultConfig returns the local driver's folder storage/files, a 10 MiB
// cap, PNG, JPEG, GIF and WebP uploads, and links under /files. It names no
// driver: the app sets Driver.
func DefaultConfig() Config {
	return Config{
		Dir:      "storage/files",
		MaxSize:  10 << 20,
		Types:    []string{"image/png", "image/jpeg", "image/gif", "image/webp"},
		LinkPath: "/files",
	}
}

// Info describes a stored file.
type Info struct {
	// Key names the file in its store.
	Key string
	// Size is its length in bytes.
	Size int64
	// Type is its content type, detected from its first 512 bytes.
	Type string
	// Modified is when it was last written.
	Modified time.Time
}

// Store is where the bytes live; every key it sees is checked. A Store
// without links of its own gets sealed links when it is also a [Placer].
type Store interface {
	// Put writes r under key. A reader never sees a part-written file.
	Put(ctx context.Context, key string, r io.Reader, info Info) error
	// Open returns the file for reading and seeking, and its Info.
	Open(ctx context.Context, key string) (io.ReadSeekCloser, Info, error)
	// Delete removes key. Deleting a missing key is not an error.
	Delete(ctx context.Context, key string) error
	// URL returns a link to key that stops working after ttl, or
	// ErrNoLinks if the driver has no links of its own.
	URL(ctx context.Context, key string, ttl time.Duration) (string, error)
}

// Placer is a Store that names where it keeps its bytes, such as its folder,
// so a sealed link opens no store in another place.
type Placer interface {
	// Place returns the name of that place, such as local and the absolute
	// folder.
	Place() string
}

// Signer seals link tokens. A *crypt.Keyring is a Signer.
type Signer interface {
	// Encrypt seals plain for purpose and returns the token.
	Encrypt(purpose string, plain []byte) (string, error)
	// Decrypt opens the token s that Encrypt sealed for purpose.
	Decrypt(purpose, s string) ([]byte, error)
}

// Files is the app's file storage: one Store and its rules. Many goroutines
// can use one at once. On a nil Files, an app without a StorageDriver, every
// call but Close fails with ErrNoDriver.
type Files struct {
	// store holds the bytes.
	store Store
	// links seals local and memory links; nil makes none.
	links Signer
	// maxSize caps an uploaded file.
	maxSize int64
	// types are the media types Upload accepts.
	types []string
	// linkPath is the route of sealed links.
	linkPath string
	// place names where the store keeps its bytes, so a sealed link opens
	// only the store that made it; "" when it is not a Placer, and then it
	// has no sealed links.
	place string
	// closer is the store New opened, when it is an io.Closer, for Close.
	closer io.Closer
}

// MaxTTL is the longest life of a link.
const MaxTTL = 7 * 24 * time.Hour

var (
	// ErrKey is the error for a key that breaks the key rules.
	ErrKey = problem.New(problem.Invalid, "storage: bad key")
	// ErrTooLarge is the error for an upload over MaxSize.
	ErrTooLarge = problem.New(problem.TooLarge, "storage: file too large")
	// ErrType is the error for an upload whose bytes are not an allowed type.
	ErrType = problem.New(problem.Invalid, "storage: file type not allowed")
	// ErrNoFile is the error for a request without the named file part.
	ErrNoFile = problem.New(problem.Invalid, "storage: no file in request")
	// ErrNotFound is the error for a missing key, or a bad or expired link.
	ErrNotFound = problem.New(problem.NotFound, "storage: not found")
	// ErrNoLinks is the error for URL on a store without links of its own, such
	// as local, when there is no Signer or the store is not a Placer.
	ErrNoLinks = problem.New(problem.Unavailable, "storage: no link signer")
	// ErrKeyClash is the error for a key that is a folder of another key's
	// file, or the reverse, such as a and a/b on the local driver.
	ErrKeyClash = problem.New(problem.Conflict, "storage: key clashes with another key")
)

// errCut is the Invalid error for an upload body that broke off or could not
// be read.
var errCut = problem.New(problem.Invalid, "storage: upload cut off")

// The limits of the package.
const (
	// maxKey is the longest key CheckKey allows, in bytes.
	maxKey = 512
	// sniffLen is the most bytes http.DetectContentType considers.
	sniffLen = 512
	// formSlack is what the multipart framing may add to MaxSize: the
	// boundaries, the part headers and any parts before the file.
	formSlack = 64 << 10
	// expirySize is the length of the expiry, in Unix nanoseconds, at the
	// head of a link token.
	expirySize = 8
)

// Driver opens a store for New, such as the local driver.
type Driver interface {
	// Name returns the name Config.Driver picks it by, such as local.
	Name() string
	// Open returns the store for cfg. ctx bounds any work it does to open.
	Open(ctx context.Context, cfg Config) (Store, error)
}

// ErrNoDriver means no driver is registered under Config.Driver, or the app
// has no file storage.
var ErrNoDriver = errors.New("storage: no driver")

// errNoFiles is the ErrNoDriver of a nil Files, an app without a
// StorageDriver.
var errNoFiles = fmt.Errorf("%w: add StorageDriver to the config, set STORAGE_DRIVER and import the driver's package", ErrNoDriver)

// drivers is the drivers Register keeps.
var drivers = registry.New[Driver]("storage", "local", "memory", "s3")

// Register makes d available to New under its name; a driver package calls
// it in init. It panics when another driver has the name.
func Register(d Driver) { drivers.Add(d.Name(), d) }

// New returns the storage cfg.Driver names, opened by the driver registered
// under that name. links seals local and memory links; it may be nil when the
// app makes no links.
func New(ctx context.Context, cfg Config, links Signer) (*Files, error) {
	// Check the rules first, so a bad config fails before a driver starts.
	if err := check(cfg); err != nil {
		return nil, err
	}

	// Find the driver Config.Driver names, and open its store.
	d, err := drivers.Find(cfg.Driver, ErrNoDriver)
	if err != nil {
		return nil, err
	}

	s, err := d.Open(ctx, cfg)
	if err != nil {
		return nil, drivers.OpenError(cfg.Driver, err)
	}

	// Keep the store, and close it in Close when it can be closed.
	f, err := NewStore(cfg, s, links)
	if err != nil {
		return nil, err
	}

	f.closer, _ = s.(io.Closer)

	return f, nil
}

// NewStore returns storage over a Store the app provides. The app closes s;
// Close leaves it open.
func NewStore(cfg Config, s Store, links Signer) (*Files, error) {
	if err := check(cfg); err != nil {
		return nil, err
	}

	if s == nil {
		return nil, errors.New("storage: Store is nil")
	}

	// Keep the media type of each allowed type, the part Upload compares.
	types := make([]string, len(cfg.Types))
	for i, t := range cfg.Types {
		types[i] = media(t)
	}

	return &Files{store: s, links: links, maxSize: cfg.MaxSize, types: types, linkPath: cfg.LinkPath, place: place(s)}, nil
}

// Close closes the store New opened when it is an io.Closer, such as the
// local driver's folder. A Store given to NewStore stays open.
func (f *Files) Close() error {
	if f == nil || f.closer == nil {
		return nil
	}

	return f.closer.Close()
}

// place names where s keeps its bytes: what its Place method returns, such
// as the folder of a local store, or "" when s is not a Placer.
func place(s Store) string {
	if p, ok := s.(Placer); ok {
		return p.Place()
	}

	return ""
}

// check returns an error for a setting no driver can use: a cap not above
// zero, or a LinkPath that is not a route.
func check(cfg Config) error {
	var errs []error
	if cfg.MaxSize <= 0 {
		errs = append(errs, config.Invalid("storage", "MaxSize", cfg.MaxSize, "must be above zero"))
	}

	if !strings.HasPrefix(cfg.LinkPath, "/") || strings.HasSuffix(cfg.LinkPath, "/") || strings.ContainsAny(cfg.LinkPath, "{}?# ") {
		errs = append(errs, config.Invalid("storage", "LinkPath", cfg.LinkPath, "is not a path such as /files"))
	}

	return errors.Join(errs...)
}

// CheckKey returns ErrKey unless key is 1 to 512 bytes of lowercase
// segments, each of a-z, 0-9, dot, dash and underscore, not starting with a dot.
func CheckKey(key string) error {
	if key == "" || len(key) > maxKey {
		return ErrKey
	}

	// Check each segment: not empty, no dot first, only the allowed bytes.
	for seg := range strings.SplitSeq(key, "/") {
		if seg == "" || seg[0] == '.' {
			return ErrKey
		}

		for i := range len(seg) {
			if c := seg[i]; (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '.' && c != '-' && c != '_' {
				return ErrKey
			}
		}
	}

	return nil
}

// sniff reads the first 512 bytes of r and returns them and the content type
// they show.
func sniff(r io.Reader) ([]byte, string, error) {
	// Only a clean end of r is a short file; io.ErrUnexpectedEOF from r is
	// a failure.
	var head bytes.Buffer
	if _, err := io.CopyN(&head, r, sniffLen); err != nil && !ctxio.CleanEOF(err) {
		return nil, "", err
	}

	return head.Bytes(), http.DetectContentType(head.Bytes()), nil
}

// media returns the media type of a content type, without parameters, in
// lowercase.
func media(typ string) string {
	m, _, _ := strings.Cut(typ, ";")
	return strings.ToLower(strings.TrimSpace(m))
}

// Put writes r under key and returns its Info. It streams; it does not
// apply MaxSize or Types, which are for uploads.
func (f *Files) Put(ctx context.Context, key string, r io.Reader) (Info, error) {
	if f == nil {
		return Info{}, errNoFiles
	}

	if err := CheckKey(key); err != nil {
		return Info{}, err
	}

	head, typ, err := sniff(r)
	if err != nil {
		return Info{}, err
	}

	return f.put(ctx, key, head, typ, r)
}

// put streams head then rest to the store under key.
func (f *Files) put(ctx context.Context, key string, head []byte, typ string, rest io.Reader) (Info, error) {
	// Count the bytes as they pass, for Size.
	body := &counter{r: io.MultiReader(bytes.NewReader(head), rest)}
	info := Info{Key: key, Type: typ}
	if err := f.store.Put(ctx, key, body, info); err != nil {
		return Info{}, err
	}

	info.Size = body.n
	info.Modified = time.Now()

	return info, nil
}

// counter counts the bytes read through it.
type counter struct {
	// r is the source.
	r io.Reader
	// n is the bytes read so far.
	n int64
}

// Read reads from r and counts.
func (c *counter) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)

	return n, err
}

// Open returns the file under key for reading. The caller closes it.
func (f *Files) Open(ctx context.Context, key string) (io.ReadSeekCloser, Info, error) {
	if f == nil {
		return nil, Info{}, errNoFiles
	}

	if err := CheckKey(key); err != nil {
		return nil, Info{}, err
	}

	return f.store.Open(ctx, key)
}

// Delete removes the file under key.
func (f *Files) Delete(ctx context.Context, key string) error {
	if f == nil {
		return errNoFiles
	}

	if err := CheckKey(key); err != nil {
		return err
	}

	return f.store.Delete(ctx, key)
}

// Serve streams the file under key to w, with Range and conditional
// requests. Raster images show inline; every other type downloads.
func (f *Files) Serve(w http.ResponseWriter, r *http.Request, key string) error {
	rc, info, err := f.Open(r.Context(), key)
	if err != nil {
		return err
	}

	src := &guarded{rc: rc}
	defer src.Close()

	// Say what the file is and how it opens; the browser must not guess.
	h := w.Header()
	h.Set("Content-Type", disposition.Type(info.Type))
	h.Set("Content-Disposition", disposition.Of(key, info.Type))
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Cache-Control", "private")

	// Stream it. Past this point the status is sent, so a read error cuts
	// the response; return it, so it is logged.
	http.ServeContent(w, r, "", info.Modified, src)
	if err := src.Err(); err != nil {
		return fmt.Errorf("storage: serve %s: %w", key, err)
	}

	return nil
}

// guarded serves one file to ServeContent, which for a multi-range request
// reads from a goroutine that can outlive the call. No lock is held during
// a read, so Close never waits on one: a Close during a read leaves the file
// to that read to close when it returns. The first read error is kept.
type guarded struct {
	// mu guards the fields below, never across a read.
	mu sync.Mutex
	// rc is the file.
	rc io.ReadSeekCloser
	// reading is true while a read is in flight.
	reading bool
	// closed is true once Close was called.
	closed bool
	// err is the first error a read returned, other than io.EOF.
	err error
}

// errClosed is the error for a read or seek after Close.
var errClosed = errors.New("storage: file closed")

// Read reads without the lock, keeps the error, and closes the file if
// Close came during the read.
func (g *guarded) Read(p []byte) (int, error) {
	g.mu.Lock()
	if g.closed {
		g.mu.Unlock()
		return 0, errClosed
	}

	g.reading = true
	g.mu.Unlock()

	n, err := g.rc.Read(p)

	g.mu.Lock()
	defer g.mu.Unlock()
	g.reading = false
	if err != nil && !ctxio.CleanEOF(err) && g.err == nil {
		g.err = err
	}

	if g.closed {
		g.rc.Close()
	}

	return n, err
}

// Seek seeks. ServeContent never seeks during a read.
func (g *guarded) Seek(offset int64, whence int) (int64, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.closed {
		return 0, errClosed
	}

	return g.rc.Seek(offset, whence)
}

// Close closes the file now, or when the read in flight returns.
func (g *guarded) Close() error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.closed {
		return nil
	}

	g.closed = true
	if g.reading {
		return nil
	}

	return g.rc.Close()
}

// Err returns the first read error.
func (g *guarded) Err() error {
	g.mu.Lock()
	defer g.mu.Unlock()

	return g.err
}
