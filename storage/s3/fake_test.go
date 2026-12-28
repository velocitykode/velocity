package s3

import (
	"bufio"
	"bytes"
	"crypto/hmac"
	"crypto/md5"
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// The fake's credentials and place.
const (
	// fakeID is the access key id the fake accepts.
	fakeID = "AKIDFAKE0000EXAMPLE"
	// fakeSecret is the secret key the fake signs with.
	fakeSecret = "fake/secret/key/for/tests/only/0000000"
	// fakeRegion is the region the fake answers for.
	fakeRegion = "eu-west-1"
	// fakeBucket is the one bucket the fake holds.
	fakeBucket = "shop-files"
	// amzDate is the SigV4 time format.
	amzDate = "20060102T150405Z"
)

// fakeObject is one stored object.
type fakeObject struct {
	// data is the bytes.
	data []byte
	// ctype is the Content-Type it was put with.
	ctype string
	// etag is its quoted MD5.
	etag string
	// modified is when it was put.
	modified time.Time
}

// fakeS3 is an S3-compatible server for one bucket, path style, that checks
// the SigV4 signature of every request, by header or presigned query.
type fakeS3 struct {
	// mu guards the fields below.
	mu sync.Mutex
	// objects are the stored objects by key.
	objects map[string]*fakeObject
	// uploads are the open multipart uploads: parts by number.
	uploads map[string]map[int][]byte
	// ops logs each operation served, in order.
	ops []string
	// fail makes the named operation answer this status, once.
	fail map[string]int
	// ranges logs the Range of each ranged GET.
	ranges []string
	// short makes the next GET send one byte less than it says.
	short bool
	// skew moves the fake's clock from the real one.
	skew time.Duration
	// nextID numbers uploads.
	nextID int
	// rejects counts requests refused for their signature.
	rejects int
	// t reports what the fake sees wrong.
	t testing.TB
}

// newFake starts the fake on 127.0.0.1 and stops it at the test's end.
func newFake(t testing.TB) (*fakeS3, *httptest.Server) {
	f := &fakeS3{objects: map[string]*fakeObject{}, uploads: map[string]map[int][]byte{}, fail: map[string]int{}, t: t}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)

	return f, srv
}

// now is the fake's clock.
func (f *fakeS3) now() time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()

	return time.Now().Add(f.skew)
}

// opList returns a copy of the operation log.
func (f *fakeS3) opList() []string {
	f.mu.Lock()
	defer f.mu.Unlock()

	return slices.Clone(f.ops)
}

// ServeHTTP checks the signature, then serves the operation.
func (f *fakeS3) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, err.Error(), 400)
		return
	}

	// Refuse any request whose signature does not check.
	if err := f.verify(r, body); err != nil {
		f.mu.Lock()
		f.rejects++
		f.mu.Unlock()
		fail(w, 403, "SignatureDoesNotMatch", err.Error())
		return
	}

	// Decode an aws-chunked body.
	if strings.HasPrefix(r.Header.Get("X-Amz-Content-Sha256"), "STREAMING-") {
		if body, err = unchunk(body); err != nil {
			fail(w, 400, "IncompleteBody", err.Error())
			return
		}
	}

	// Find the bucket and key in the path.
	path, _, _ := strings.Cut(r.RequestURI, "?")
	path, err = url.PathUnescape(path)
	bucket, key, _ := strings.Cut(strings.TrimPrefix(path, "/"), "/")
	if err != nil || bucket != fakeBucket {
		fail(w, 404, "NoSuchBucket", bucket)
		return
	}

	q := r.URL.Query()
	op := operation(r.Method, q)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ops = append(f.ops, op)
	if status := f.fail[op]; status != 0 {
		delete(f.fail, op)
		fail(w, status, "InjectedFault", op)
		return
	}

	f.serve(w, r, op, key, q, body)
}

// operation names the S3 call a request makes.
func operation(method string, q url.Values) string {
	switch {
	case method == "PUT" && q.Has("partNumber"):
		return "UploadPart"
	case method == "PUT":
		return "PutObject"
	case method == "POST" && q.Has("uploads"):
		return "CreateMultipartUpload"
	case method == "POST":
		return "CompleteMultipartUpload"
	case method == "DELETE" && q.Has("uploadId"):
		return "AbortMultipartUpload"
	case method == "DELETE":
		return "DeleteObject"
	case method == "HEAD":
		return "HeadObject"
	}

	return "GetObject"
}

// serve answers op; f.mu is held.
func (f *fakeS3) serve(w http.ResponseWriter, r *http.Request, op, key string, q url.Values, body []byte) {
	switch op {
	case "PutObject":
		f.objects[key] = newObject(body, r.Header.Get("Content-Type"))
		w.Header().Set("ETag", f.objects[key].etag)
	case "UploadPart":
		parts, ok := f.uploads[q.Get("uploadId")]
		n, _ := strconv.Atoi(q.Get("partNumber"))
		if !ok {
			fail(w, 404, "NoSuchUpload", q.Get("uploadId"))
			return
		}

		parts[n] = body
		w.Header().Set("ETag", etag(body))
		w.Header().Set("X-Amz-Checksum-Crc32", r.Header.Get("X-Amz-Checksum-Crc32"))
	case "CreateMultipartUpload":
		f.nextID++
		id := fmt.Sprintf("upload-%d", f.nextID)
		f.uploads[id] = map[int][]byte{0: []byte(r.Header.Get("Content-Type"))}
		fmt.Fprintf(w, `<InitiateMultipartUploadResult><Bucket>%s</Bucket><Key>%s</Key><UploadId>%s</UploadId></InitiateMultipartUploadResult>`, fakeBucket, key, id)
	case "CompleteMultipartUpload":
		f.complete(w, key, q.Get("uploadId"), body)
	case "AbortMultipartUpload":
		delete(f.uploads, q.Get("uploadId"))
		w.WriteHeader(204)
	case "DeleteObject":
		delete(f.objects, key)
		w.WriteHeader(204)
	case "HeadObject", "GetObject":
		f.get(w, r, op, key, q)
	}
}

// complete joins the parts the body lists into the object.
func (f *fakeS3) complete(w http.ResponseWriter, key, id string, body []byte) {
	var req struct {
		Parts []struct {
			PartNumber int
			ETag       string
		} `xml:"Part"`
	}
	parts, ok := f.uploads[id]
	if err := xml.Unmarshal(body, &req); err != nil || !ok || len(req.Parts) == 0 {
		fail(w, 400, "MalformedXML", string(body))
		return
	}

	// Each part is listed in order with its ETag; all but the last are at
	// least 5 MiB.
	var data []byte
	for i, p := range req.Parts {
		part, ok := parts[p.PartNumber]
		if !ok || p.PartNumber != i+1 || p.ETag != etag(part) || (i < len(req.Parts)-1 && len(part) < partSize) {
			fail(w, 400, "InvalidPart", strconv.Itoa(p.PartNumber))
			return
		}

		data = append(data, part...)
	}

	f.objects[key] = newObject(data, string(parts[0]))
	delete(f.uploads, id)
	fmt.Fprintf(w, `<CompleteMultipartUploadResult><Key>%s</Key><ETag>%s</ETag></CompleteMultipartUploadResult>`, key, f.objects[key].etag)
}

// get answers HeadObject and GetObject, with If-Match and Range.
func (f *fakeS3) get(w http.ResponseWriter, r *http.Request, op, key string, q url.Values) {
	o, ok := f.objects[key]
	if !ok {
		code := "NoSuchKey"
		if op == "HeadObject" {
			code = "NotFound"
		}

		fail(w, 404, code, key)
		return
	}

	if m := r.Header.Get("If-Match"); m != "" && m != o.etag {
		fail(w, 412, "PreconditionFailed", key)
		return
	}

	// Send the presigned response header and the object's own.
	h := w.Header()
	if d := q.Get("response-content-disposition"); d != "" {
		h.Set("Content-Disposition", d)
	}

	h.Set("Content-Type", o.ctype)
	if t := q.Get("response-content-type"); t != "" {
		h.Set("Content-Type", t)
	}
	h.Set("ETag", o.etag)
	h.Set("Last-Modified", o.modified.UTC().Format(http.TimeFormat))
	data, status := o.data, 200
	if rg := r.Header.Get("Range"); rg != "" {
		a, b, _ := strings.Cut(strings.TrimPrefix(rg, "bytes="), "-")
		from, err := strconv.Atoi(a)
		to := len(data) - 1
		if b != "" {
			to, err = strconv.Atoi(b)
		}

		if err != nil || from >= len(data) || to < from {
			fail(w, 416, "InvalidRange", rg)
			return
		}

		to = min(to, len(data)-1)
		h.Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", from, to, len(data)))
		data, status = data[from:to+1], 206
		f.ranges = append(f.ranges, rg)
	}

	if op == "GetObject" && f.short {
		f.short = false
		data = data[:len(data)-1]
	}

	h.Set("Content-Length", strconv.Itoa(len(data)))
	w.WriteHeader(status)
	if op == "GetObject" {
		w.Write(data)
	}
}

// newObject returns an object of data put now.
func newObject(data []byte, ctype string) *fakeObject {
	return &fakeObject{data: data, ctype: ctype, etag: etag(data), modified: time.Now().Truncate(time.Second)}
}

// etag returns the quoted MD5 of data, as S3 makes for a plain PUT.
func etag(data []byte) string {
	sum := md5.Sum(data)
	return `"` + hex.EncodeToString(sum[:]) + `"`
}

// fail writes an S3 XML error.
func fail(w http.ResponseWriter, status int, code, msg string) {
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(status)
	fmt.Fprintf(w, `<Error><Code>%s</Code><Message>%s</Message></Error>`, code, xmlEscape(msg))
}

// xmlEscape escapes s for XML text.
func xmlEscape(s string) string {
	var b strings.Builder
	xml.EscapeText(&b, []byte(s))

	return b.String()
}

// unchunk decodes an aws-chunked body: hex size lines, data, a zero chunk
// and trailers.
func unchunk(body []byte) ([]byte, error) {
	var out []byte
	br := bufio.NewReader(bytes.NewReader(body))
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			return nil, err
		}

		size, _, _ := strings.Cut(strings.TrimSpace(line), ";")
		n, err := strconv.ParseInt(size, 16, 64)
		if err != nil {
			return nil, err
		}

		if n == 0 {
			return out, nil
		}

		chunk := make([]byte, n+2)
		if _, err := io.ReadFull(br, chunk); err != nil {
			return nil, err
		}

		out = append(out, chunk[:n]...)
	}
}

// verify checks the SigV4 signature of r, from its Authorization header or
// its presigned query, against the fake's secret and clock.
func (f *fakeS3) verify(r *http.Request, body []byte) error {
	q := r.URL.Query()
	if q.Has("X-Amz-Signature") {
		return f.verifyQuery(r, q)
	}

	// Parse the Authorization header.
	auth, ok := strings.CutPrefix(r.Header.Get("Authorization"), "AWS4-HMAC-SHA256 ")
	if !ok {
		return errors.New("no AWS4-HMAC-SHA256 Authorization header")
	}

	fields := map[string]string{}
	for kv := range strings.SplitSeq(auth, ",") {
		k, v, _ := strings.Cut(strings.TrimSpace(kv), "=")
		fields[k] = v
	}

	// The date is fresh and the payload hash is one SigV4 knows.
	date := r.Header.Get("X-Amz-Date")
	t, err := time.Parse(amzDate, date)
	if err != nil {
		return fmt.Errorf("X-Amz-Date %q: %w", date, err)
	}

	if d := f.now().Sub(t); d > 15*time.Minute || d < -15*time.Minute {
		return fmt.Errorf("X-Amz-Date %s is %s from now", date, d)
	}

	payload := r.Header.Get("X-Amz-Content-Sha256")
	switch {
	case payload == "UNSIGNED-PAYLOAD" || strings.HasPrefix(payload, "STREAMING-"):
	case len(payload) == 64:
		if sum := sha256.Sum256(body); hex.EncodeToString(sum[:]) != payload {
			return errors.New("X-Amz-Content-Sha256 does not match the body")
		}
	default:
		return fmt.Errorf("X-Amz-Content-Sha256 %q", payload)
	}

	return f.check(r, fields["Credential"], date, fields["SignedHeaders"], fields["Signature"], payload, "")
}

// verifyQuery checks a presigned URL: its shape, its expiry, at most 7 days,
// and its signature.
func (f *fakeS3) verifyQuery(r *http.Request, q url.Values) error {
	if q.Get("X-Amz-Algorithm") != "AWS4-HMAC-SHA256" {
		return fmt.Errorf("X-Amz-Algorithm %q", q.Get("X-Amz-Algorithm"))
	}

	date := q.Get("X-Amz-Date")
	t, err := time.Parse(amzDate, date)
	if err != nil {
		return fmt.Errorf("X-Amz-Date %q: %w", date, err)
	}

	expires, err := strconv.Atoi(q.Get("X-Amz-Expires"))
	if err != nil || expires < 1 || expires > 604800 {
		return fmt.Errorf("X-Amz-Expires %q is not 1 to 604800", q.Get("X-Amz-Expires"))
	}

	if now := f.now(); now.Before(t.Add(-15*time.Minute)) || !now.Before(t.Add(time.Duration(expires)*time.Second)) {
		return fmt.Errorf("presigned URL expired: signed %s for %ds, now %s", date, expires, now.UTC().Format(amzDate))
	}

	return f.check(r, q.Get("X-Amz-Credential"), date, q.Get("X-Amz-SignedHeaders"), q.Get("X-Amz-Signature"), "UNSIGNED-PAYLOAD", "X-Amz-Signature")
}

// check rebuilds the canonical request and string to sign, and compares the
// signature it makes with sig.
func (f *fakeS3) check(r *http.Request, credential, date, signed, sig, payload, skip string) error {
	// The credential scope is the fake's key, the date's day, region and s3.
	scope := date[:8] + "/" + fakeRegion + "/s3/aws4_request"
	if credential != fakeID+"/"+scope {
		return fmt.Errorf("credential %q, want %s/%s", credential, fakeID, scope)
	}

	if len(sig) != 64 {
		return fmt.Errorf("signature %q is not 64 hex digits", sig)
	}

	// Host and the date must be signed.
	names := strings.Split(signed, ";")
	if !slices.Contains(names, "host") || !slices.IsSorted(names) {
		return fmt.Errorf("signed headers %q", signed)
	}

	// Build the canonical request.
	path, rawQuery, _ := strings.Cut(r.RequestURI, "?")
	var headers strings.Builder
	for _, name := range names {
		v := strings.Join(r.Header.Values(name), ",")
		switch name {
		case "host":
			v = r.Host
		case "content-length":
			v = strconv.FormatInt(r.ContentLength, 10)
		}

		headers.WriteString(name + ":" + strings.Join(strings.Fields(v), " ") + "\n")
	}

	canonical := strings.Join([]string{r.Method, path, canonicalQuery(rawQuery, skip), headers.String(), signed, payload}, "\n")
	sum := sha256.Sum256([]byte(canonical))
	toSign := "AWS4-HMAC-SHA256\n" + date + "\n" + scope + "\n" + hex.EncodeToString(sum[:])

	// Derive the signing key and sign.
	key := []byte("AWS4" + fakeSecret)
	for _, part := range []string{date[:8], fakeRegion, "s3", "aws4_request"} {
		key = mac(key, part)
	}

	if want := hex.EncodeToString(mac(key, toSign)); !hmac.Equal([]byte(want), []byte(sig)) {
		return fmt.Errorf("signature mismatch for canonical request:\n%s", canonical)
	}

	return nil
}

// mac returns HMAC-SHA256 of data under key.
func mac(key []byte, data string) []byte {
	h := hmac.New(sha256.New, key)
	h.Write([]byte(data))

	return h.Sum(nil)
}

// canonicalQuery returns the SigV4 canonical form of a raw query: each name
// and value encoded as RFC 3986 says, sorted, without skip.
func canonicalQuery(raw, skip string) string {
	var pairs []string
	for kv := range strings.SplitSeq(raw, "&") {
		if kv == "" {
			continue
		}

		k, v, _ := strings.Cut(kv, "=")
		k, _ = url.QueryUnescape(k)
		v, _ = url.QueryUnescape(v)
		if k != skip {
			pairs = append(pairs, encode(k)+"="+encode(v))
		}
	}

	slices.Sort(pairs)

	return strings.Join(pairs, "&")
}

// encode percent-encodes every byte but the RFC 3986 unreserved ones.
func encode(s string) string {
	var b strings.Builder
	for i := range len(s) {
		c := s[i]
		if c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-' || c == '_' || c == '.' || c == '~' {
			b.WriteByte(c)
			continue
		}

		fmt.Fprintf(&b, "%%%02X", c)
	}

	return b.String()
}
