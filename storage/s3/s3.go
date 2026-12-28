// Package s3 is the Amazon S3 driver for storage. Importing this package
// registers the s3 driver; Config.Driver s3 selects it, which velocity.New
// sets from the app's StorageDriver field.
//
// It keeps files in the private Config.Bucket, with the credentials the AWS
// SDK finds. The role needs s3:GetObject, s3:PutObject, s3:DeleteObject,
// s3:AbortMultipartUpload and s3:ListBucket; without s3:ListBucket a missing
// key is an error, not storage.ErrNotFound. A link stops working when the
// temporary credentials that signed it expire, which may be before its ttl.
package s3

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"

	velconfig "go.vel.build/velocity/config"
	"go.vel.build/velocity/storage"
	"go.vel.build/velocity/storage/internal/ctxio"
	"go.vel.build/velocity/storage/internal/disposition"
)

// partSize is the size of each part but the last: the smallest S3 takes.
const partSize = 5 << 20

// The limits of the driver; vars, so a test can lower them.
var (
	// maxParts is the most parts one upload may have.
	maxParts int32 = 10000
	// readWindow is the most bytes one ranged GET asks for.
	readWindow int64 = 8 << 20
	// abortWait is the longest a failed Put waits for S3 to drop its parts.
	abortWait = 5 * time.Second
)

func init() { storage.Register(driver{}) }

// driver opens a bucket as a store.
type driver struct{}

// Name returns s3.
func (driver) Name() string { return "s3" }

// Open builds the store from cfg with the SDK's default credentials; ctx
// bounds the credential lookup.
func (driver) Open(ctx context.Context, cfg storage.Config) (storage.Store, error) {
	return newStore(ctx, cfg)
}

// store keeps files in one bucket.
type store struct {
	// client sends the requests.
	client *s3.Client
	// presign signs links.
	presign *s3.PresignClient
	// bucket is the bucket name.
	bucket string
}

// newStore loads the SDK config for cfg.Region and returns the driver;
// opts change the client, as tests do.
func newStore(ctx context.Context, cfg storage.Config, opts ...func(*s3.Options)) (*store, error) {
	if cfg.Bucket == "" {
		return nil, velconfig.Invalid("storage", "Bucket", cfg.Bucket, "must be set")
	}

	// Load the region and credentials. An empty Region leaves the SDK's own
	// lookup, such as AWS_REGION.
	var load []func(*config.LoadOptions) error
	if cfg.Region != "" {
		load = append(load, config.WithRegion(cfg.Region))
	}

	acfg, err := config.LoadDefaultConfig(ctx, load...)
	if err != nil {
		return nil, err
	}

	// Keep the SDK quiet about a ranged GET it cannot checksum.
	quiet := func(o *s3.Options) { o.DisableLogOutputChecksumValidationSkipped = true }
	client := s3.NewFromConfig(acfg, append([]func(*s3.Options){quiet}, opts...)...)

	return &store{client: client, presign: s3.NewPresignClient(client), bucket: cfg.Bucket}, nil
}

// Put streams r to key: one PutObject when it fits in a part, else a
// multipart upload, aborted on any error. The part buffer grows with the
// file, so a small file holds a small buffer.
func (s *store) Put(ctx context.Context, key string, r io.Reader, info storage.Info) error {
	// Read the first part; a clean end within it is the whole file. Any other
	// error, io.ErrUnexpectedEOF included, fails the Put.
	var buf bytes.Buffer
	_, err := io.CopyN(&buf, r, partSize)
	if ctxio.CleanEOF(err) {
		_, err = s.client.PutObject(ctx, &s3.PutObjectInput{
			Bucket:        &s.bucket,
			Key:           &key,
			Body:          bytes.NewReader(buf.Bytes()),
			ContentLength: aws.Int64(int64(buf.Len())),
			ContentType:   aws.String(info.Type),
		})
		return wrap("put", key, err)
	}

	if err != nil {
		return wrap("put", key, err)
	}

	return s.multipart(ctx, key, info, &buf, r)
}

// multipart uploads the full first part in buf, then the rest of r, part by
// part through buf.
func (s *store) multipart(ctx context.Context, key string, info storage.Info, buf *bytes.Buffer, r io.Reader) error {
	up, err := s.client.CreateMultipartUpload(ctx, &s3.CreateMultipartUploadInput{
		Bucket:            &s.bucket,
		Key:               &key,
		ContentType:       aws.String(info.Type),
		ChecksumAlgorithm: types.ChecksumAlgorithmCrc32,
	})
	if err != nil {
		return wrap("put", key, err)
	}

	// Send each part; buf holds the next one.
	parts, err := s.parts(ctx, key, up.UploadId, buf, r)
	if err == nil {
		_, err = s.client.CompleteMultipartUpload(ctx, &s3.CompleteMultipartUploadInput{
			Bucket:          &s.bucket,
			Key:             &key,
			UploadId:        up.UploadId,
			MultipartUpload: &types.CompletedMultipartUpload{Parts: parts},
		})
	}

	// On any error, drop the parts, even when ctx is done, so S3 keeps none,
	// but wait at most abortWait for S3 to answer.
	if err != nil {
		actx, cancel := context.WithTimeout(context.WithoutCancel(ctx), abortWait)
		defer cancel()

		s.client.AbortMultipartUpload(actx, &s3.AbortMultipartUploadInput{Bucket: &s.bucket, Key: &key, UploadId: up.UploadId})
		return wrap("put", key, err)
	}

	return nil
}

// parts uploads buf, which is full, then each further part of r.
func (s *store) parts(ctx context.Context, key string, id *string, buf *bytes.Buffer, r io.Reader) ([]types.CompletedPart, error) {
	var parts []types.CompletedPart
	for num := int32(1); buf.Len() > 0; num++ {
		if num > maxParts {
			return nil, fmt.Errorf("file is over %d parts of %d bytes", maxParts, partSize)
		}

		out, err := s.client.UploadPart(ctx, &s3.UploadPartInput{
			Bucket:            &s.bucket,
			Key:               &key,
			UploadId:          id,
			PartNumber:        aws.Int32(num),
			Body:              bytes.NewReader(buf.Bytes()),
			ContentLength:     aws.Int64(int64(buf.Len())),
			ChecksumAlgorithm: types.ChecksumAlgorithmCrc32,
		})
		if err != nil {
			return nil, err
		}

		parts = append(parts, types.CompletedPart{PartNumber: aws.Int32(num), ETag: out.ETag, ChecksumCRC32: out.ChecksumCRC32})

		// Read the next part; only a clean end makes it the last.
		buf.Reset()
		if _, err := io.CopyN(buf, r, partSize); err != nil && !ctxio.CleanEOF(err) {
			return nil, err
		}
	}

	return parts, nil
}

// Open heads key for its Info and returns a reader that sends a ranged GET
// for a window of up to 8 MiB from its offset, on the first Read after Open
// or a Seek, and at each window's end.
func (s *store) Open(ctx context.Context, key string) (io.ReadSeekCloser, storage.Info, error) {
	head, err := s.client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: &s.bucket, Key: &key})
	if err != nil {
		return nil, storage.Info{}, wrap("open", key, err)
	}

	info := storage.Info{
		Key:      key,
		Size:     aws.ToInt64(head.ContentLength),
		Type:     aws.ToString(head.ContentType),
		Modified: aws.ToTime(head.LastModified),
	}

	return &object{ctx: ctx, s: s, key: key, etag: head.ETag, size: info.Size}, info, nil
}

// Delete removes key; S3 answers success for a missing key too.
func (s *store) Delete(ctx context.Context, key string) error {
	_, err := s.client.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: &s.bucket, Key: &key})
	return wrap("delete", key, err)
}

// URL presigns a GetObject for key that works for ttl, rounded up to a whole
// second, with the type S3 holds in its normal form and the inline or
// download rule of Serve. A link signed with temporary credentials stops
// working when they expire, which may be before ttl.
func (s *store) URL(ctx context.Context, key string, ttl time.Duration) (string, error) {
	// The SDK reads a zero life as its 15-minute default: refuse it, and a
	// life over MaxTTL. Files.URL refuses both first; this keeps the store
	// safe on its own.
	if ttl <= 0 || ttl > storage.MaxTTL {
		return "", fmt.Errorf("storage: s3: link ttl %s is not above zero and at most %s", ttl, storage.MaxTTL)
	}

	head, err := s.client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: &s.bucket, Key: &key})
	if err != nil {
		return "", wrap("link", key, err)
	}

	// Send the type in its normal form, and the rule for it. S3 counts
	// expiry in whole seconds, so a part second rounds up.
	typ := disposition.Type(aws.ToString(head.ContentType))
	req, err := s.presign.PresignGetObject(ctx, &s3.GetObjectInput{
		Bucket:                     &s.bucket,
		Key:                        &key,
		ResponseContentType:        aws.String(typ),
		ResponseContentDisposition: aws.String(disposition.Of(key, typ)),
	}, s3.WithPresignExpires((ttl + time.Second - 1).Truncate(time.Second)))
	if err != nil {
		return "", wrap("link", key, err)
	}

	return req.URL, nil
}

// wrap names the call and key in err, and makes a missing key
// storage.ErrNotFound. It returns nil for nil.
func wrap(call, key string, err error) error {
	if err == nil {
		return nil
	}

	if ae, ok := errors.AsType[smithy.APIError](err); ok && (ae.ErrorCode() == "NotFound" || ae.ErrorCode() == "NoSuchKey") {
		return fmt.Errorf("%w: %s", storage.ErrNotFound, key)
	}

	return fmt.Errorf("storage: s3: %s %s: %w", call, key, err)
}

// object reads one S3 object from an offset.
type object struct {
	// ctx is the context of the Open call.
	ctx context.Context
	// s is the store.
	s *store
	// key names the object.
	key string
	// etag pins the reads to the version Open saw.
	etag *string
	// size is the object's length.
	size int64
	// off is the next byte to read.
	off int64
	// body is the open GET from off, or nil.
	body io.ReadCloser
	// stop is the end of the open GET's window.
	stop int64
}

// Read reads from the open GET, sending one from off when none is open.
func (o *object) Read(p []byte) (int, error) {
	if o.off >= o.size {
		return 0, io.EOF
	}

	// Ask for the next window from off, so a short range never pulls the
	// whole object.
	if o.body == nil {
		o.stop = min(o.off+readWindow, o.size)
		out, err := o.s.client.GetObject(o.ctx, &s3.GetObjectInput{
			Bucket:  &o.s.bucket,
			Key:     &o.key,
			IfMatch: o.etag,
			Range:   aws.String(fmt.Sprintf("bytes=%d-%d", o.off, o.stop-1)),
		})
		if err != nil {
			return 0, wrap("read", o.key, err)
		}

		o.body = out.Body
	}

	// At the window's end, close it; the next Read opens the next one.
	n, err := o.body.Read(p)
	o.off += int64(n)
	switch {
	case ctxio.CleanEOF(err) && o.off < o.stop:
		err = io.ErrUnexpectedEOF
	case ctxio.CleanEOF(err) && o.off < o.size:
		o.Close()
		err = nil
	}

	return n, err
}

// Seek moves the offset; a move closes the open GET, so the next Read sends
// a new one.
func (o *object) Seek(offset int64, whence int) (int64, error) {
	off := offset
	switch whence {
	case io.SeekStart:
	case io.SeekCurrent:
		off += o.off
	case io.SeekEnd:
		off += o.size
	default:
		return 0, errors.New("storage: s3: seek: bad whence")
	}

	if off < 0 {
		return 0, errors.New("storage: s3: seek: negative offset")
	}

	if off != o.off {
		o.Close()
		o.off = off
	}

	return off, nil
}

// Close closes the open GET, if any.
func (o *object) Close() error {
	if o.body == nil {
		return nil
	}

	err := o.body.Close()
	o.body = nil

	return err
}
