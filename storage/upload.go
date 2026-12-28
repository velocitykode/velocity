package storage

import (
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"math"
	"mime/multipart"
	"net/http"
	"slices"
	"strings"
	"time"

	"go.vel.build/velocity/storage/internal/ctxio"
)

// Upload saves the file part field of a multipart request under prefix with a
// random name, reading at most MaxSize bytes. It fails with ErrTooLarge over
// it, ErrType outside Types, ErrNoFile without the part, or ErrKey for a bad
// prefix.
func (f *Files) Upload(w http.ResponseWriter, r *http.Request, field, prefix string) (Info, error) {
	if f == nil {
		return Info{}, errNoFiles
	}

	// Name the file before reading a byte, so a bad prefix costs nothing.
	key := strings.ToLower(rand.Text())
	if prefix != "" {
		key = prefix + "/" + key
	}

	if err := CheckKey(key); err != nil {
		return Info{}, fmt.Errorf("%w: prefix %q", err, prefix)
	}

	// Give each read of the body a deadline, and the whole body one, so a
	// client that stalls or trickles frees the request. Unless the body was
	// read to its end, stop reading and close the connection on return, so
	// the server's drain of the rest cannot hang either.
	body := &idleBody{ReadCloser: r.Body, rc: http.NewResponseController(w), end: time.Now().Add(uploadTotal)}
	defer body.finish(w, r)

	// Cap the body, then walk its parts as a stream to the named one.
	r.Body = http.MaxBytesReader(w, body, min(f.maxSize, math.MaxInt64-formSlack)+formSlack)
	mr, err := r.MultipartReader()
	if err != nil {
		return Info{}, errors.Join(ErrNoFile, err)
	}

	part, err := filePart(mr, field)
	if err != nil {
		return Info{}, bodyError(err, ErrNoFile)
	}

	// Cap the file, read its head and check the type the bytes show.
	src := &recorder{r: &capped{r: part, left: f.maxSize}}
	head, typ, err := sniff(src)
	if err != nil {
		return Info{}, bodyError(err, errCut)
	}

	if !slices.Contains(f.types, media(typ)) {
		return Info{}, fmt.Errorf("%w: %s", ErrType, typ)
	}

	// Stream the head and the rest to the store. A failed read of the body
	// is the client's fault; any other failure is the store's.
	info, err := f.put(r.Context(), key, head, typ, src)
	if err != nil && src.err != nil {
		return Info{}, bodyError(errors.Join(src.err, err), errCut)
	}

	if err != nil {
		return Info{}, err
	}

	// Read past any parts after the file, so a whole body keeps the
	// connection open.
	for err == nil {
		_, err = mr.NextPart()
	}

	// After the closing boundary, read the body to its real end, under the
	// same deadlines and cap, so an honest client keeps its connection and
	// one that stalls past the form is still cut off.
	if ctxio.CleanEOF(err) {
		io.Copy(io.Discard, r.Body)
	}

	return info, nil
}

// filePart returns the first part named field that has a file name; a plain
// form value of that name is not a file.
func filePart(mr *multipart.Reader, field string) (*multipart.Part, error) {
	for {
		part, err := mr.NextPart()
		if err != nil || part.FormName() == field && part.FileName() != "" {
			return part, err
		}
	}
}

// The read deadlines of an upload body; vars, so a test can shorten them.
var (
	// uploadIdle is the longest Upload waits in one read, and the grace
	// before uploadRate applies.
	uploadIdle = 15 * time.Second
	// uploadRate is the slowest average a body may arrive at, in bytes per
	// second, after the grace.
	uploadRate int64 = 4 << 10
	// uploadTotal is the longest one body may take, store pauses included.
	uploadTotal = 10 * time.Minute
)

// idleBody sets a read deadline before each read of a request body, and
// clears it after. Only time spent waiting in a read counts toward the rate
// and the total, so a store that pauses between reads costs the client
// nothing.
type idleBody struct {
	io.ReadCloser
	// rc sets the deadline on the connection, where the server has one.
	rc *http.ResponseController
	// spent is the time spent inside reads so far.
	spent time.Duration
	// end is when the whole body must be read, store pauses included.
	end time.Time
	// n is the bytes read so far.
	n int64
	// done is true once a read saw the body's clean end.
	done bool
}

// Read sets the deadline, reads, then clears it: between reads the store
// may take its time, and an armed deadline would end the body or the
// request under it.
func (b *idleBody) Read(p []byte) (int, error) {
	start := time.Now()
	b.rc.SetReadDeadline(start.Add(min(b.wait(), b.end.Sub(start))))
	n, err := b.ReadCloser.Read(p)
	b.rc.SetReadDeadline(time.Time{})
	b.spent += time.Since(start)
	b.n += int64(n)
	if ctxio.CleanEOF(err) {
		b.done = true
	}

	return n, err
}

// wait returns how long the next read may wait: the idle time, at most
// what the bytes so far buy at uploadRate after the grace. Read also caps
// it at the body's end, a hard limit that counts store pauses too.
func (b *idleBody) wait() time.Duration {
	paid := uploadIdle + time.Duration(b.n/uploadRate)*time.Second

	return min(uploadIdle, paid-b.spent)
}

// finish leaves a whole body alone. Otherwise it ends reading now and, on
// HTTP/1, asks for the connection to close, so nothing waits on the client.
// HTTP/2 drops the rest of one stream by itself.
func (b *idleBody) finish(w http.ResponseWriter, r *http.Request) {
	if b.done {
		return
	}

	b.rc.SetReadDeadline(time.Now())
	if r.ProtoMajor < 2 {
		w.Header().Set("Connection", "close")
	}
}

// recorder keeps the first error other than io.EOF read through it.
type recorder struct {
	// r is the source.
	r io.Reader
	// err is the first error r returned, other than io.EOF.
	err error
}

// Read reads from r and keeps its error.
func (rec *recorder) Read(p []byte) (int, error) {
	n, err := rec.r.Read(p)
	if err != nil && !ctxio.CleanEOF(err) && rec.err == nil {
		rec.err = err
	}

	return n, err
}

// bodyError returns ErrTooLarge for an error from a body or file over its
// cap, else err joined with class.
func bodyError(err, class error) error {
	if _, over := errors.AsType[*http.MaxBytesError](err); over || errors.Is(err, ErrTooLarge) {
		return errors.Join(ErrTooLarge, err)
	}

	return errors.Join(class, err)
}

// capped reads at most left bytes from r, then fails with ErrTooLarge.
type capped struct {
	// r is the file part.
	r io.Reader
	// left is how many more bytes may come.
	left int64
}

// Read reads from r, and fails once more than the cap arrived.
func (c *capped) Read(p []byte) (int, error) {
	// Ask for one byte past the cap at most, to see a file over it.
	if int64(len(p)) > c.left {
		p = p[:c.left+1]
	}

	n, err := c.r.Read(p)
	c.left -= int64(n)
	if c.left < 0 {
		return 0, ErrTooLarge
	}

	return n, err
}
