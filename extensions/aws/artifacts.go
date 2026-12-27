package aws

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"hash"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/open-conduit/open-conduit/storage"
)

// ArtifactProvider is the subcommand that serves the artifact store over
// the artifact provider protocol (protocol/artifactstore):
// `open-conduit extension-run aws artifact-provider`, which storage.json
// names as its command and args. It runs with the daemon's environment, so
// it signs with the daemon's own AWS identity, as the aws-sm scheme and the
// aws-s3 backup destination do.
const ArtifactProvider = "artifact-provider"

const (
	// s3MaxKey is S3's longest object key, in bytes.
	s3MaxKey = 1024
	// s3MaxCopy is the largest object one CopyObject copies; a larger one
	// is copied in parts.
	s3MaxCopy = 5 << 30
	// s3Stale is how old an upload or a pending object an unfinished
	// writer left must be before opening a store clears it up. Several
	// processes can have one location open, so a younger one may still be
	// another's.
	s3Stale = 7 * 24 * time.Hour
	// s3CopyPart is the part a multipart copy starts from. A copied part
	// passes through no buffer here, and S3 takes up to 5 GiB, so parts
	// are large and few.
	s3CopyPart = 512 << 20
	// s3CopiesAtOnce is how many parts a multipart copy copies at once.
	s3CopiesAtOnce = 4
)

// s3ArtifactID is an ID the store accepts. Its own are 64 hex characters,
// like the file store's; an import keeps another store's, which must sort
// after '/' byte for byte, so keys list in ID order.
var s3ArtifactID = regexp.MustCompile(`^[A-Za-z0-9_]{1,128}$`)

// ArtifactBackend is a storage.ArtifactBackend over an S3-compatible
// bucket: AWS S3, or any store that speaks its API at an endpoint
// (Cloudflare R2, Backblaze B2, MinIO, Google Cloud Storage's
// interoperability API). Its location is
//
//	s3://BUCKET[/PREFIX]?region=REGION[&endpoint=URL]
//
// A committed artifact is one object, objects/ID/SHA256/mMEDIATYPE under
// the prefix, the media type base64url-encoded, so listing the bucket
// gives every ref without reading an object, and publishing is that one
// object appearing. Content that fits a part is published with one PUT;
// larger content is uploaded in parts to pending/ID as it is written and
// copied into place on commit, inside the bucket. The bucket's own
// versioning, lifecycle rules, object lock and encryption are its owner's
// configuration.
func ArtifactBackend(o Options) storage.ArtifactBackend {
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Log == nil {
		o.Log = os.Stderr
	}
	keys := (&Ambient{Getenv: o.Getenv, Now: o.Now}).Keys
	if o.Ambient != nil {
		keys = o.Ambient("")
	}
	return &artifactBackend{o: o, keys: keys, part: s3PartSize, maxCopy: s3MaxCopy, copyPart: s3CopyPart}
}

type artifactBackend struct {
	o    Options
	keys func(context.Context) (Keys, error)
	// part, maxCopy and copyPart are s3PartSize, s3MaxCopy and
	// s3CopyPart, smaller in tests.
	part, maxCopy, copyPart int64
}

// ParseArtifactLocation reads an artifact store's location.
func ParseArtifactLocation(location string) (S3Config, error) {
	u, err := url.Parse(location)
	if err != nil || u.Scheme != "s3" || u.Host == "" || u.User != nil || u.Opaque != "" || u.Fragment != "" {
		return S3Config{}, fmt.Errorf("an s3 artifact location is s3://BUCKET[/PREFIX]?region=REGION[&endpoint=URL]: %w", storage.ErrInvalid)
	}
	q := u.Query()
	for k, v := range q {
		if (k != "region" && k != "endpoint") || len(v) != 1 {
			return S3Config{}, fmt.Errorf("an s3 artifact location takes region and endpoint, once each: %w", storage.ErrInvalid)
		}
	}
	c, wrong := S3Config{Bucket: u.Host, Region: q.Get("region"), Prefix: strings.TrimPrefix(u.Path, "/"), Endpoint: q.Get("endpoint")}.checked()
	if err := wrong.RefusedAs(errors.New("s3 artifact location")); err != nil {
		return c, fmt.Errorf("%v: %w", err, storage.ErrInvalid)
	}
	return c, nil
}

// Open opens the store at location. It lists the bucket once, so a bucket
// or identity that can't be reached fails here rather than on first use,
// and answers. It changes nothing in the bucket: clearing up what writers
// that died long ago left behind waits for the store to be claimed
// (Claim), since until then the prefix may be another installation's.
func (b *artifactBackend) Open(ctx context.Context, location string) (storage.ArtifactStore, error) {
	c, err := ParseArtifactLocation(location)
	if err != nil {
		return nil, err
	}
	cx, cancel := context.WithCancel(context.Background())
	a := &s3Artifacts{s3: &s3Store{o: b.o, keys: b.keys}, c: c, part: b.part, maxCopy: b.maxCopy, copyPart: b.copyPart, ctx: cx, cancel: cancel, writers: map[*s3Writer]struct{}{}, swept: make(chan struct{})}
	if _, err := a.page(ctx, a.objects(), "", 1, ""); err != nil {
		cancel()
		return nil, fmt.Errorf("open %s: %w", location, err)
	}
	return a, nil
}

// s3Artifacts is an open store.
type s3Artifacts struct {
	s3                      *s3Store
	c                       S3Config
	part, maxCopy, copyPart int64
	// swept closes when the sweep a claim starts has finished; sweeping
	// starts it once.
	swept    chan struct{}
	sweeping sync.Once
	// started is set once the sweep has started, so Close waits for it.
	started atomic.Bool
	// ctx is the store's own, for writes and reads that outlive the call
	// that started them; Close cancels it.
	ctx    context.Context
	cancel context.CancelFunc

	mu      sync.Mutex
	closed  bool
	writers map[*s3Writer]struct{}
}

// SharesLocation: a bucket is reachable from any host with the identity.
func (a *s3Artifacts) SharesLocation() (shared, stated bool) { return true, true }

func (a *s3Artifacts) objects() string { return a.c.root() + "objects/" }
func (a *s3Artifacts) pending() string { return a.c.root() + "pending/" }

func (a *s3Artifacts) key(id, digest, mediaType string) string {
	return a.objects() + id + "/" + digest + "/m" + base64.RawURLEncoding.EncodeToString([]byte(mediaType))
}

// stored is a committed artifact and the object that holds it.
type stored struct {
	storage.StoredArtifact
	key string
}

// parse reads a committed artifact from its object's key, and refuses a
// key this store didn't write.
func (a *s3Artifacts) parse(key string, size int64, at time.Time) (stored, bool) {
	rest, ok := strings.CutPrefix(key, a.objects())
	if !ok {
		return stored{}, false
	}
	parts := strings.Split(rest, "/")
	if len(parts) != 3 || !s3ArtifactID.MatchString(parts[0]) || !storage.ValidDigest(parts[1]) || !strings.HasPrefix(parts[2], "m") {
		return stored{}, false
	}
	mt, err := base64.RawURLEncoding.DecodeString(parts[2][1:])
	if err != nil {
		return stored{}, false
	}
	ref := storage.ArtifactRef{ID: parts[0], Size: size, MediaType: string(mt), SHA256: parts[1]}
	return stored{StoredArtifact: storage.StoredArtifact{Ref: ref, PublishedAt: at}, key: key}, true
}

// page is one ListObjectsV2 page.
func (a *s3Artifacts) page(ctx context.Context, prefix, startAfter string, max int, token string) (s3Listing, error) {
	q := url.Values{"list-type": {"2"}, "prefix": {prefix}, "max-keys": {strconv.Itoa(max)}}
	if startAfter != "" {
		q.Set("start-after", startAfter)
	}
	if token != "" {
		q.Set("continuation-token", token)
	}
	_, raw, err := a.s3.call(ctx, a.c, http.MethodGet, "", q, nil, nil)
	if err != nil {
		return s3Listing{}, err
	}
	var p s3Listing
	if xml.Unmarshal(raw, &p) != nil {
		return p, errors.New("s3: answer unreadable")
	}
	if p.IsTruncated && (p.Next == "" || p.Next == token) {
		return p, errors.New("s3: listing did not advance")
	}
	return p, nil
}

// find locates id's object.
func (a *s3Artifacts) find(ctx context.Context, id string) (stored, error) {
	if !s3ArtifactID.MatchString(id) {
		return stored{}, fmt.Errorf("artifact %q: %w", id, storage.ErrNotFound)
	}
	p, err := a.page(ctx, a.objects()+id+"/", "", 2, "")
	if err != nil {
		return stored{}, err
	}
	var found []stored
	for _, x := range p.Contents {
		if s, ok := a.parse(x.Key, x.Size, x.LastModified); ok && s.Ref.ID == id {
			found = append(found, s)
		}
	}
	switch len(found) {
	case 0:
		return stored{}, fmt.Errorf("artifact %s: %w", id, storage.ErrNotFound)
	case 1:
		return found[0], nil
	}
	return stored{}, fmt.Errorf("artifact %s has more than one object in the bucket: %w", id, storage.ErrCorrupt)
}

// matches is whether ref describes s: a ref from before digests is checked
// by size and media type, and read against the digest the key records.
func matches(ref storage.ArtifactRef, s stored) bool {
	return ref.Size == s.Ref.Size && ref.MediaType == s.Ref.MediaType && (ref.SHA256 == "" || ref.SHA256 == s.Ref.SHA256)
}

func newArtifactID() (string, error) {
	var b [32]byte
	_, err := rand.Read(b[:])
	return hex.EncodeToString(b[:]), err
}

func (a *s3Artifacts) Create(ctx context.Context, mediaType string) (storage.ArtifactWriter, error) {
	id, err := newArtifactID()
	if err != nil {
		return nil, err
	}
	return a.writer(ctx, id, mediaType, nil)
}

func (a *s3Artifacts) writer(ctx context.Context, id, mediaType string, expect *storage.ArtifactRef) (*s3Writer, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(a.key(id, strings.Repeat("0", 64), mediaType)) > s3MaxKey {
		return nil, fmt.Errorf("media type too long for an S3 key: %w", storage.ErrInvalid)
	}
	w := &s3Writer{a: a, id: id, mediaType: mediaType, expect: expect, hash: sha256.New()}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed {
		return nil, fmt.Errorf("artifact store: %w", os.ErrClosed)
	}
	a.writers[w] = struct{}{}
	return w, nil
}

func (a *s3Artifacts) forget(w *s3Writer) {
	a.mu.Lock()
	defer a.mu.Unlock()
	delete(a.writers, w)
}

// s3Part is a part of a multipart upload.
type s3Part struct {
	PartNumber int    `xml:"PartNumber"`
	ETag       string `xml:"ETag"`
}

// s3Writer buffers up to a part in memory and uploads each full part to
// pending/ID as it fills.
type s3Writer struct {
	a              *s3Artifacts
	id, mediaType  string
	expect         *storage.ArtifactRef // an import's ref
	hash           hash.Hash
	size           int64
	buf            []byte
	upload         string // the multipart upload at pending/ID
	parts          []s3Part
	mu             sync.Mutex
	done, uploaded bool // uploaded: pending/ID exists
	err            error
}

var errWriterDone = fmt.Errorf("artifact writer is finished: %w", os.ErrClosed)

func (w *s3Writer) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.done {
		return 0, errWriterDone
	}
	if w.err != nil {
		return 0, w.err
	}
	_, _ = w.hash.Write(p)
	w.size += int64(len(p))
	w.buf = append(w.buf, p...)
	for int64(len(w.buf)) >= w.a.part {
		if err := w.sendPart(w.a.ctx, w.buf[:w.a.part]); err != nil {
			w.err = err
			return 0, err
		}
		w.buf = append(w.buf[:0], w.buf[w.a.part:]...)
	}
	return len(p), nil
}

func (w *s3Writer) sendPart(ctx context.Context, body []byte) error {
	key := w.a.pending() + w.id
	if w.upload == "" {
		id, err := w.a.initiate(ctx, key)
		if err != nil {
			return err
		}
		w.upload = id
	}
	if len(w.parts) >= s3MaxParts {
		return errors.New("s3: the artifact is larger than this store's largest object")
	}
	n := len(w.parts) + 1
	h, _, err := w.a.s3.call(ctx, w.a.c, http.MethodPut, key, url.Values{"partNumber": {strconv.Itoa(n)}, "uploadId": {w.upload}}, nil, body)
	if err != nil {
		return err
	}
	w.parts = append(w.parts, s3Part{n, h.Get("ETag")})
	return nil
}

func (a *s3Artifacts) initiate(ctx context.Context, key string) (string, error) {
	_, raw, err := a.s3.call(ctx, a.c, http.MethodPost, key, url.Values{"uploads": {""}}, map[string]string{"Content-Type": "application/octet-stream"}, nil)
	if err != nil {
		return "", err
	}
	var started struct {
		UploadID string `xml:"UploadId"`
	}
	if xml.Unmarshal(raw, &started) != nil || started.UploadID == "" {
		return "", errors.New("s3: answer unreadable")
	}
	return started.UploadID, nil
}

// complete finishes a multipart upload. S3 can answer 200 and report a
// failure in the body.
func (a *s3Artifacts) complete(ctx context.Context, key, upload string, parts []s3Part, size int64) error {
	body, err := xml.Marshal(struct {
		XMLName xml.Name `xml:"CompleteMultipartUpload"`
		Parts   []s3Part `xml:"Part"`
	}{Parts: parts})
	if err != nil {
		return err
	}
	_, raw, err := a.s3.call(ctx, a.c, http.MethodPost, key, url.Values{"uploadId": {upload}}, map[string]string{"Content-Type": "application/xml"}, body)
	if err = a.s3.completed(ctx, a.c, key, size, err); err != nil {
		return err
	}
	return failedInBody(raw)
}

func failedInBody(raw []byte) error {
	var failed struct {
		XMLName xml.Name
		Code    string `xml:"Code"`
	}
	if xml.Unmarshal(raw, &failed) == nil && failed.XMLName.Local == "Error" {
		return &s3Error{Status: http.StatusOK, Code: failed.Code}
	}
	return nil
}

// copyObject copies from to to inside the bucket: one CopyObject, or for
// an object larger than that allows, a multipart copy.
func (a *s3Artifacts) copyObject(ctx context.Context, from, to string, size int64) error {
	source := "/" + a.c.Bucket + (&url.URL{Path: "/" + from}).EscapedPath()
	if size <= a.maxCopy {
		_, raw, err := a.s3.call(ctx, a.c, http.MethodPut, to, nil, map[string]string{"X-Amz-Copy-Source": source}, nil)
		if err != nil {
			return err
		}
		return failedInBody(raw)
	}
	upload, err := a.initiate(ctx, to)
	if err != nil {
		return err
	}
	part := min(a.maxCopy, max(a.copyPart, size/s3MaxParts+1))
	count := int((size + part - 1) / part)
	parts := make([]s3Part, count)
	cx, cancel := context.WithCancel(ctx)
	defer cancel()
	var (
		wg    sync.WaitGroup
		mu    sync.Mutex
		first error
	)
	next := make(chan int)
	for range min(s3CopiesAtOnce, count) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range next {
				at := int64(i) * part
				end := min(at+part, size) - 1
				etag, err := a.copyRange(cx, source, to, upload, i+1, at, end)
				if err != nil {
					mu.Lock()
					if first == nil {
						first = err
						cancel()
					}
					mu.Unlock()
					continue
				}
				parts[i] = s3Part{i + 1, etag}
			}
		}()
	}
	for i := 0; i < count && cx.Err() == nil; i++ {
		select {
		case next <- i:
		case <-cx.Done():
		}
	}
	close(next)
	wg.Wait()
	if first == nil && ctx.Err() != nil {
		first = ctx.Err()
	}
	if first != nil {
		a.abortUpload(ctx, to, upload)
		return first
	}
	if err := a.complete(ctx, to, upload, parts, size); err != nil {
		a.abortUpload(ctx, to, upload)
		return err
	}
	return nil
}

// copyRange copies bytes at to end of source as part n of upload.
func (a *s3Artifacts) copyRange(ctx context.Context, source, to, upload string, n int, at, end int64) (string, error) {
	_, raw, err := a.s3.call(ctx, a.c, http.MethodPut, to, url.Values{"partNumber": {strconv.Itoa(n)}, "uploadId": {upload}},
		map[string]string{"X-Amz-Copy-Source": source, "X-Amz-Copy-Source-Range": fmt.Sprintf("bytes=%d-%d", at, end)}, nil)
	if err != nil {
		return "", err
	}
	if err := failedInBody(raw); err != nil {
		return "", err
	}
	var copied struct {
		ETag string `xml:"ETag"`
	}
	if xml.Unmarshal(raw, &copied) != nil || copied.ETag == "" {
		return "", errors.New("s3: answer unreadable")
	}
	return copied.ETag, nil
}

func (a *s3Artifacts) abortUpload(ctx context.Context, key, upload string) {
	cx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	_, _, _ = a.s3.call(cx, a.c, http.MethodDelete, key, url.Values{"uploadId": {upload}}, nil, nil)
}

func (a *s3Artifacts) deleteObject(ctx context.Context, key string) error {
	_, _, err := a.s3.call(ctx, a.c, http.MethodDelete, key, nil, nil, nil)
	return err
}

// Commit publishes the content: one PUT when it never filled a part,
// otherwise the multipart upload's completion and a copy into place.
func (w *s3Writer) Commit(ctx context.Context) (storage.ArtifactRef, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.done {
		return storage.ArtifactRef{}, errWriterDone
	}
	w.done = true
	defer w.a.forget(w)
	if w.err != nil {
		w.discard(ctx)
		return storage.ArtifactRef{}, w.err
	}
	ref := storage.ArtifactRef{ID: w.id, Size: w.size, MediaType: w.mediaType, SHA256: hex.EncodeToString(w.hash.Sum(nil))}
	if e := w.expect; e != nil && (e.Size != ref.Size || (e.SHA256 != "" && e.SHA256 != ref.SHA256)) {
		w.discard(ctx)
		return storage.ArtifactRef{}, fmt.Errorf("import %s doesn't match its ref: %w", w.id, storage.ErrCorrupt)
	}
	final := w.a.key(ref.ID, ref.SHA256, ref.MediaType)
	if w.upload == "" {
		if _, _, err := w.a.s3.call(ctx, w.a.c, http.MethodPut, final, nil, map[string]string{"Content-Type": "application/octet-stream"}, w.buf); err != nil {
			return storage.ArtifactRef{}, err
		}
		w.buf = nil
		return ref, nil
	}
	pending := w.a.pending() + w.id
	if len(w.buf) > 0 {
		if err := w.sendPart(ctx, w.buf); err != nil {
			w.discard(ctx)
			return storage.ArtifactRef{}, err
		}
	}
	w.buf = nil
	if err := w.a.complete(ctx, pending, w.upload, w.parts, ref.Size); err != nil {
		w.discard(ctx)
		return storage.ArtifactRef{}, err
	}
	w.upload, w.uploaded = "", true
	if err := w.a.copyObject(ctx, pending, final, ref.Size); err != nil {
		w.discard(ctx)
		return storage.ArtifactRef{}, err
	}
	// Published; a pending copy left behind is cleared up by a later open.
	_ = w.a.deleteObject(context.WithoutCancel(ctx), pending)
	return ref, nil
}

// discard drops what an unfinished writer uploaded.
func (w *s3Writer) discard(ctx context.Context) {
	w.buf = nil
	if w.upload != "" {
		w.a.abortUpload(ctx, w.a.pending()+w.id, w.upload)
		w.upload = ""
	}
	if w.uploaded {
		cx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		_ = w.a.deleteObject(cx, w.a.pending()+w.id)
		w.uploaded = false
	}
}

// Close without Commit aborts.
func (w *s3Writer) Close() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.done {
		return errWriterDone
	}
	w.done = true
	w.discard(context.Background())
	w.a.forget(w)
	return nil
}

func (a *s3Artifacts) Open(ctx context.Context, ref storage.ArtifactRef) (io.ReadCloser, error) {
	s, err := a.find(ctx, ref.ID)
	if err != nil {
		return nil, err
	}
	if !matches(ref, s) {
		return nil, fmt.Errorf("artifact %s: the ref doesn't match the stored content: %w", ref.ID, storage.ErrInvalid)
	}
	return &s3Reader{a: a, s: s, hash: sha256.New()}, nil
}

// s3Reader reads an object a window at a time with ranged GETs, checking
// its size and digest as it goes.
type s3Reader struct {
	a      *s3Artifacts
	s      stored
	hash   hash.Hash
	offset int64
	window []byte
	err    error
	closed bool
}

func (r *s3Reader) Read(p []byte) (int, error) {
	if r.closed {
		return 0, fmt.Errorf("artifact reader: %w", os.ErrClosed)
	}
	if r.err != nil {
		return 0, r.err
	}
	if len(p) == 0 {
		return 0, nil
	}
	if len(r.window) == 0 {
		if r.offset >= r.s.Ref.Size {
			r.err = io.EOF
			if hex.EncodeToString(r.hash.Sum(nil)) != r.s.Ref.SHA256 {
				r.err = fmt.Errorf("artifact %s: %w", r.s.Ref.ID, storage.ErrCorrupt)
			}
			return 0, r.err
		}
		data, total, err := r.a.s3.fetch(r.a.ctx, r.a.c, r.s.key, r.offset)
		if err != nil {
			return 0, err
		}
		if total != r.s.Ref.Size || len(data) == 0 {
			r.err = fmt.Errorf("artifact %s changed size in the bucket: %w", r.s.Ref.ID, storage.ErrCorrupt)
			return 0, r.err
		}
		r.window = data
	}
	n := copy(p, r.window)
	r.window = r.window[n:]
	r.offset += int64(n)
	_, _ = r.hash.Write(p[:n])
	return n, nil
}

func (r *s3Reader) Close() error {
	r.closed, r.window = true, nil
	return nil
}

func (a *s3Artifacts) Delete(ctx context.Context, ref storage.ArtifactRef) error {
	s, err := a.find(ctx, ref.ID)
	if errors.Is(err, storage.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if !matches(ref, s) {
		return fmt.Errorf("artifact %s: the ref doesn't match the stored content: %w", ref.ID, storage.ErrInvalid)
	}
	return a.deleteObject(ctx, s.key)
}

// List pages committed content in ID order. Each ID is one key beginning
// objects/ID/, and IDs hold only characters that sort after '/', so the
// bucket's own key order is ID order, and everything for after sorts
// before objects/after/~.
func (a *s3Artifacts) List(ctx context.Context, after string, limit int) ([]storage.StoredArtifact, error) {
	if limit < 1 || limit > 1000 {
		return nil, fmt.Errorf("list limit %d: %w", limit, storage.ErrInvalid)
	}
	start := ""
	if after != "" {
		start = a.objects() + after + "/~"
	}
	var out []storage.StoredArtifact
	token := ""
	for {
		p, err := a.page(ctx, a.objects(), start, limit, token)
		if err != nil {
			return nil, err
		}
		for _, x := range p.Contents {
			if s, ok := a.parse(x.Key, x.Size, x.LastModified); ok && s.Ref.ID > after {
				out = append(out, s.StoredArtifact)
				if len(out) == limit {
					return out, nil
				}
			}
		}
		if !p.IsTruncated {
			return out, nil
		}
		// S3 goes on from the token; start-after stays as it was.
		token = p.Next
	}
}

// Import publishes source as exactly ref.
func (a *s3Artifacts) Import(ctx context.Context, ref storage.ArtifactRef, source io.Reader) error {
	if !s3ArtifactID.MatchString(ref.ID) {
		return fmt.Errorf("artifact ID %q can't be an S3 key here: %w", ref.ID, storage.ErrInvalid)
	}
	if ref.SHA256 != "" && !storage.ValidDigest(ref.SHA256) {
		return fmt.Errorf("artifact %s digest: %w", ref.ID, storage.ErrInvalid)
	}
	if _, err := a.find(ctx, ref.ID); err == nil {
		return fmt.Errorf("artifact %s: %w", ref.ID, storage.ErrConflict)
	} else if !errors.Is(err, storage.ErrNotFound) {
		return err
	}
	w, err := a.writer(ctx, ref.ID, ref.MediaType, &ref)
	if err != nil {
		return err
	}
	if _, err := io.Copy(w, io.LimitReader(source, ref.Size+1)); err != nil {
		_ = w.Close()
		return err
	}
	_, err = w.Commit(ctx)
	return err
}

// Close aborts this store's unfinished writers.
func (a *s3Artifacts) Close() error {
	a.mu.Lock()
	if a.closed {
		a.mu.Unlock()
		return nil
	}
	a.closed = true
	writers := make([]*s3Writer, 0, len(a.writers))
	for w := range a.writers {
		writers = append(writers, w)
	}
	a.mu.Unlock()
	for _, w := range writers {
		_ = w.Close()
	}
	a.cancel()
	if a.started.Load() {
		<-a.swept
	}
	return nil
}

// sweep clears up after writers that died: multipart uploads under
// pending/ and pending objects a commit didn't remove, once they are
// s3Stale old, reading every page of both listings. It is best effort,
// stops when the store closes, and logs what it couldn't do.
func (a *s3Artifacts) sweep(ctx context.Context) {
	cutoff := a.s3.o.Now().Add(-s3Stale)
	logf := func(format string, args ...any) {
		if ctx.Err() == nil {
			fmt.Fprintf(a.s3.o.Log, "aws artifact store: "+format+"\n", args...)
		}
	}
	keyMarker, idMarker := "", ""
	for ctx.Err() == nil {
		q := url.Values{"uploads": {""}, "prefix": {a.pending()}}
		if keyMarker != "" {
			q.Set("key-marker", keyMarker)
			q.Set("upload-id-marker", idMarker)
		}
		_, raw, err := a.s3.call(ctx, a.c, http.MethodGet, "", q, nil, nil)
		var page struct {
			Uploads []struct {
				Key       string    `xml:"Key"`
				UploadID  string    `xml:"UploadId"`
				Initiated time.Time `xml:"Initiated"`
			} `xml:"Upload"`
			IsTruncated   bool   `xml:"IsTruncated"`
			NextKeyMarker string `xml:"NextKeyMarker"`
			NextIDMarker  string `xml:"NextUploadIdMarker"`
		}
		if err == nil && xml.Unmarshal(raw, &page) != nil {
			err = errors.New("s3: answer unreadable")
		}
		var refused *s3Error
		if errors.As(err, &refused) && refused.Code == "AccessDenied" {
			// Not a fault: S3 can't limit this permission to a prefix, so an
			// identity that shares its bucket may be meant to go without it.
			logf("not allowed to list unfinished uploads (s3:ListBucketMultipartUploads), so clearing them up is left to the bucket's lifecycle rules")
			break
		}
		if err != nil {
			logf("listing unfinished uploads: %v", err)
			break
		}
		for _, u := range page.Uploads {
			if a.sweepable(u.Key) && u.Initiated.Before(cutoff) {
				a.abortUpload(ctx, u.Key, u.UploadID)
			}
		}
		if !page.IsTruncated || page.NextKeyMarker == "" || (page.NextKeyMarker == keyMarker && page.NextIDMarker == idMarker) {
			break
		}
		keyMarker, idMarker = page.NextKeyMarker, page.NextIDMarker
	}
	token := ""
	for ctx.Err() == nil {
		p, err := a.page(ctx, a.pending(), "", 1000, token)
		if err != nil {
			logf("listing pending objects: %v", err)
			return
		}
		for _, x := range p.Contents {
			if a.sweepable(x.Key) && x.LastModified.Before(cutoff) {
				if err := a.deleteObject(ctx, x.Key); err != nil {
					logf("removing %s: %v", x.Key, err)
				}
			}
		}
		if !p.IsTruncated {
			return
		}
		token = p.Next
	}
}
