package aws

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/extensions/aws/sigv4"
)

// S3Destination is the backup destination type this package provides: a
// bucket and key prefix, reached with the daemon's own AWS identity, as the
// aws-sm scheme is. Lifecycle rules, versioning, object lock and server-side
// encryption are the bucket's own configuration. It also prunes
// (extension.BackupPruner), with s3:ListBucket and s3:DeleteObject, for an
// operator who runs `backup prune` with an identity that may delete.
const S3Destination = Name + "-s3"

const (
	// s3PartSize is the smallest part of a multipart upload this package
	// sends, and how much of a file it holds in memory while uploading.
	s3PartSize = 16 << 20
	// s3MaxParts stays under S3's limit of 10,000 parts.
	s3MaxParts = 9000
	// s3MaxObject is S3's largest object.
	s3MaxObject = 5 << 40
	// s3ReadWindow is how much one ranged GET fetches: the host reads in
	// small chunks, and a request for each would be slow and costly.
	s3ReadWindow = 8 << 20
)

// S3Config is an s3 backup destination's config.
type S3Config struct {
	Bucket string `json:"bucket"`
	Region string `json:"region"`
	// Prefix is the key prefix bundles go under.
	Prefix string `json:"prefix,omitempty"`
	// Endpoint replaces S3's regional endpoint (an emulator, a VPC
	// endpoint, an S3-compatible store), addressed path-style.
	Endpoint string `json:"endpoint,omitempty"`
}

var (
	s3Bucket = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]$`)
	s3Region = regexp.MustCompile(`^[a-z0-9-]{1,32}$`)
	s3Prefix = regexp.MustCompile(`^[A-Za-z0-9!_.*'()/-]{0,512}$`)
)

// ParseS3Config reads and checks a destination's config. Its refusal is an
// *extension.ConfigError naming every field that is wrong.
func ParseS3Config(raw []byte) (S3Config, error) {
	var c S3Config
	if err := extension.DecodeConfig(raw, &c); err != nil {
		return c, err
	}
	c, wrong := c.checked()
	return c, wrong.Err()
}

// checked is c with a trailing slash trimmed from its prefix, and what is wrong
// with it.
func (c S3Config) checked() (S3Config, *extension.ConfigError) {
	ce := &extension.ConfigError{}
	if !s3Bucket.MatchString(c.Bucket) {
		ce.Add("/bucket", "invalid_bucket", "bucket must be a valid S3 bucket name")
	}
	if !s3Region.MatchString(c.Region) {
		ce.Add("/region", "invalid_region", "region must be the bucket's region, such as eu-west-2")
	}
	if !s3Prefix.MatchString(c.Prefix) || strings.HasPrefix(c.Prefix, "/") || strings.Contains(c.Prefix, "//") || strings.Contains("/"+c.Prefix+"/", "/../") {
		ce.Add("/prefix", "invalid_prefix", "prefix must be a plain key prefix, with no leading slash or empty or .. segments")
	}
	c.Prefix = strings.TrimSuffix(c.Prefix, "/")
	if c.Endpoint != "" {
		u, err := url.Parse(c.Endpoint)
		if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
			ce.Add("/endpoint", "invalid_url", "endpoint must be an http(s) URL with a host and no credentials")
		}
	} else if s3Bucket.MatchString(c.Bucket) && strings.Contains(c.Bucket, ".") {
		ce.Add("/endpoint", "missing_endpoint", "a bucket with dots in its name needs an endpoint: the name doesn't fit S3's TLS certificate")
	}
	return c, ce
}

// s3Store serves S3Destination.
type s3Store struct {
	o    Options
	keys func(context.Context) (Keys, error)

	mu     sync.Mutex
	window struct {
		key    string
		offset int64
		data   []byte
		total  int64
	}
}

func (s *s3Store) config(t extension.BackupTarget) (S3Config, error) {
	return ParseS3Config(t.Config.Data)
}

func (c S3Config) root() string {
	if c.Prefix == "" {
		return ""
	}
	return c.Prefix + "/"
}

func (c S3Config) url(key string, query url.Values) string {
	escaped := (&url.URL{Path: "/" + key}).EscapedPath()
	var out string
	if c.Endpoint != "" {
		out = strings.TrimSuffix(c.Endpoint, "/") + "/" + c.Bucket + escaped
	} else {
		out = "https://" + c.Bucket + "." + regionalHost("s3", c.Region) + escaped
	}
	if len(query) > 0 {
		out += "?" + strings.ReplaceAll(query.Encode(), "+", "%20")
	}
	return out
}

func (c S3Config) object(bundle, path string) (string, error) {
	if !extension.ValidBackupBundle(bundle) || !extension.ValidBackupPath(path) {
		return "", extension.Invalid("", "invalid_backup_path", "not a bundle file's name")
	}
	return c.root() + bundle + "/" + path, nil
}

// s3Error is S3's refusal, by its code alone: its messages echo the request.
type s3Error struct {
	Status int
	Code   string
}

func (e *s3Error) Error() string {
	if e.Code != "" {
		return fmt.Sprintf("s3 refused the call: %s (%d)", e.Code, e.Status)
	}
	return fmt.Sprintf("s3 refused the call (%d)", e.Status)
}

const (
	// s3Tries is how many times a call is made in all while S3 fails.
	s3Tries = 4
	// s3SlowTry is how long a try may take and still be made again: a
	// large body, or a peer that never answers, isn't sent over and over.
	s3SlowTry = time.Minute
)

var (
	errS3Unreachable = errors.New("s3: unreachable")
	errS3Unreadable  = errors.New("s3: answer unreadable")
)

// s3Backoff is the jittered wait after failed try n: up to 100ms, 200ms,
// 400ms.
func s3Backoff(n int) time.Duration {
	step := 100 * time.Millisecond << (n - 1)
	return step/2 + rand.N(step/2+1)
}

// s3Passing says an answer is a fault of S3's own that may pass: a 5xx, a
// 429 (which stores like S3 give for its SlowDown), or a 200 whose body
// reports one, as a completion's or a copy's can.
func s3Passing(resp *http.Response) bool {
	switch {
	case resp.StatusCode == http.StatusNotImplemented:
		return false
	case resp.StatusCode >= 500, resp.StatusCode == http.StatusTooManyRequests:
		return true
	case resp.StatusCode != http.StatusOK || resp.Request.Method != http.MethodPut && resp.Request.Method != http.MethodPost:
		return false
	}
	raw, _ := io.ReadAll(resp.Body)
	resp.Body = io.NopCloser(bytes.NewReader(raw))
	var failed *s3Error
	return errors.As(failedInBody(raw), &failed) && (failed.Code == "InternalError" || failed.Code == "SlowDown" || failed.Code == "ServiceUnavailable")
}

// do makes a call, and again while it fails for a reason that may pass: S3
// can't be reached, or answers that it is at fault. An earlier try may have
// been carried out and only its answer lost, so a caller whose call isn't
// the same made twice reads the refusal that follows (Put, completed).
func (s *s3Store) do(ctx context.Context, c S3Config, method, key string, query url.Values, headers map[string]string, body []byte) (*http.Response, error) {
	backoff := s.o.Backoff
	if backoff == nil {
		backoff = s3Backoff
	}
	for n := 1; ; n++ {
		began := time.Now()
		resp, err := s.once(ctx, c, method, key, query, headers, body)
		again := errors.Is(err, errS3Unreachable) || errors.Is(err, errS3Unreadable) || err == nil && s3Passing(resp)
		if !again || n == s3Tries || time.Since(began) > s3SlowTry {
			return resp, err
		}
		t := time.NewTimer(backoff(n))
		select {
		case <-ctx.Done():
			t.Stop()
			return nil, ctx.Err()
		case <-t.C:
		}
	}
}

// completed settles the refusal of a multipart upload's completion: an
// upload S3 no longer knows was completed by an earlier try whose answer
// was lost, when its object is there with the size it should have.
func (s *s3Store) completed(ctx context.Context, c S3Config, key string, size int64, err error) error {
	var refused *s3Error
	if !errors.As(err, &refused) || refused.Code != "NoSuchUpload" {
		return err
	}
	if have, e := s.size(ctx, c, key); e != nil || have != size {
		return err
	}
	return nil
}

func (s *s3Store) once(ctx context.Context, c S3Config, method, key string, query url.Values, headers map[string]string, body []byte) (*http.Response, error) {
	keys, err := s.keys(ctx)
	if err != nil || keys.AccessKeyID == "" || keys.SecretAccessKey == "" {
		return nil, errors.New("s3: the daemon has no AWS identity")
	}
	req, err := http.NewRequestWithContext(ctx, method, c.url(key, query), bytes.NewReader(body))
	if err != nil {
		return nil, errors.New("s3: invalid endpoint")
	}
	if len(body) == 0 {
		req.Body, req.GetBody, req.ContentLength = http.NoBody, nil, 0
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	sum := sha256.Sum256(body)
	req.Header.Set("X-Amz-Content-Sha256", hex.EncodeToString(sum[:]))
	now := time.Now
	if s.o.Now != nil {
		now = s.o.Now
	}
	sigv4.Sign(req, body, sigv4.Key{ID: keys.AccessKeyID, Secret: keys.SecretAccessKey, Token: keys.SessionToken}, c.Region, "s3", now())
	client := http.Client{Timeout: 10 * time.Minute}
	if s.o.HTTP != nil {
		client = *s.o.HTTP
	}
	// Never follow a redirect: a signed request goes only where it was
	// signed for.
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, errS3Unreachable
	}
	// Every answer is read whole, so a connection lost partway through one
	// is a failed try too.
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	_ = resp.Body.Close()
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, errS3Unreadable
	}
	resp.Body = io.NopCloser(bytes.NewReader(raw))
	return resp, nil
}

func s3Refusal(resp *http.Response) error {
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	var e struct {
		Code string `xml:"Code"`
	}
	_ = xml.Unmarshal(raw, &e)
	return &s3Error{Status: resp.StatusCode, Code: e.Code}
}

// call makes a request and returns the body of a 2xx answer.
func (s *s3Store) call(ctx context.Context, c S3Config, method, key string, query url.Values, headers map[string]string, body []byte) (http.Header, []byte, error) {
	resp, err := s.do(ctx, c, method, key, query, headers, body)
	if err != nil {
		return nil, nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return nil, nil, s3Refusal(resp)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return nil, nil, errors.New("s3: answer unreadable")
	}
	return resp.Header, raw, nil
}

// Put stores a file: in one PUT when it fits a part, otherwise as a
// multipart upload, which S3 shows only once it is completed. Each request
// carries its body's SHA-256, which S3 checks.
//
// It never replaces an object. The PUT, or the upload's completion, is a
// conditional write (If-None-Match: *), so a bucket or role policy can
// require one with s3:if-none-match and make the destination write-once.
// When S3 answers that the object is already there, the put succeeds if it
// is the size being put (a retry of a put whose answer was lost) and fails
// otherwise, leaving the stored object as it was.
func (s *s3Store) Put(ctx context.Context, t extension.BackupTarget, bundle string, f extension.BackupFile, r io.Reader) error {
	c, err := s.config(t)
	if err != nil {
		return err
	}
	key, err := c.object(bundle, f.Path)
	if err != nil {
		return err
	}
	err = s.put(ctx, c, key, f, r)
	var refused *s3Error
	if !errors.As(err, &refused) || refused.Status != http.StatusPreconditionFailed {
		return err
	}
	size, err := s.size(ctx, c, key)
	if err != nil {
		return err
	}
	if size != f.Size {
		return fmt.Errorf("s3: a different object (%d bytes, not %d) is already stored at this path, and is kept", size, f.Size)
	}
	return nil
}

// size is a stored object's size.
func (s *s3Store) size(ctx context.Context, c S3Config, key string) (int64, error) {
	resp, err := s.do(ctx, c, http.MethodHead, key, nil, nil, nil)
	if err != nil {
		return 0, err
	}
	_ = resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return 0, &s3Error{Status: resp.StatusCode}
	}
	size, err := strconv.ParseInt(resp.Header.Get("Content-Length"), 10, 64)
	if err != nil || size < 0 {
		return 0, errors.New("s3: answer unreadable")
	}
	return size, nil
}

// put writes key unless it is already there.
func (s *s3Store) put(ctx context.Context, c S3Config, key string, f extension.BackupFile, r io.Reader) error {
	if f.Size > s3MaxObject {
		return errors.New("s3: the file is larger than S3's largest object")
	}
	part := max(int64(s3PartSize), f.Size/s3MaxParts+1)
	if f.Size <= part {
		body := make([]byte, f.Size)
		if _, err := io.ReadFull(r, body); err != nil {
			return err
		}
		_, _, err := s.call(ctx, c, http.MethodPut, key, nil, map[string]string{"Content-Type": "application/octet-stream", "If-None-Match": "*"}, body)
		return err
	}
	_, raw, err := s.call(ctx, c, http.MethodPost, key, url.Values{"uploads": {""}}, map[string]string{"Content-Type": "application/octet-stream"}, nil)
	if err != nil {
		return err
	}
	var started struct {
		UploadID string `xml:"UploadId"`
	}
	if xml.Unmarshal(raw, &started) != nil || started.UploadID == "" {
		return errors.New("s3: answer unreadable")
	}
	abort := func() {
		a, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		_, _, _ = s.call(a, c, http.MethodDelete, key, url.Values{"uploadId": {started.UploadID}}, nil, nil)
	}
	type completedPart struct {
		PartNumber int    `xml:"PartNumber"`
		ETag       string `xml:"ETag"`
	}
	var parts []completedPart
	buf := make([]byte, part)
	for sent, n := int64(0), 1; sent < f.Size; n++ {
		size := min(part, f.Size-sent)
		if _, err := io.ReadFull(r, buf[:size]); err != nil {
			abort()
			return err
		}
		h, _, err := s.call(ctx, c, http.MethodPut, key, url.Values{"partNumber": {strconv.Itoa(n)}, "uploadId": {started.UploadID}}, nil, buf[:size])
		if err != nil {
			abort()
			return err
		}
		parts = append(parts, completedPart{n, h.Get("ETag")})
		sent += size
	}
	body, err := xml.Marshal(struct {
		XMLName xml.Name        `xml:"CompleteMultipartUpload"`
		Parts   []completedPart `xml:"Part"`
	}{Parts: parts})
	if err != nil {
		abort()
		return err
	}
	_, raw, err = s.call(ctx, c, http.MethodPost, key, url.Values{"uploadId": {started.UploadID}}, map[string]string{"Content-Type": "application/xml", "If-None-Match": "*"}, body)
	if err = s.completed(ctx, c, key, f.Size, err); err != nil {
		abort()
		return err
	}
	// S3 can answer 200 and report a failure in the body.
	var failed struct {
		XMLName xml.Name
		Code    string `xml:"Code"`
	}
	if xml.Unmarshal(raw, &failed) == nil && failed.XMLName.Local == "Error" {
		abort()
		return &s3Error{Status: http.StatusOK, Code: failed.Code}
	}
	return nil
}

type s3Listing struct {
	Contents []struct {
		Key          string    `xml:"Key"`
		Size         int64     `xml:"Size"`
		LastModified time.Time `xml:"LastModified"`
	} `xml:"Contents"`
	CommonPrefixes []struct {
		Prefix string `xml:"Prefix"`
	} `xml:"CommonPrefixes"`
	IsTruncated bool   `xml:"IsTruncated"`
	Next        string `xml:"NextContinuationToken"`
}

func (s *s3Store) list(ctx context.Context, c S3Config, prefix, delimiter string, each func(s3Listing)) error {
	token := ""
	for {
		q := url.Values{"list-type": {"2"}, "prefix": {prefix}}
		if delimiter != "" {
			q.Set("delimiter", delimiter)
		}
		if token != "" {
			q.Set("continuation-token", token)
		}
		_, raw, err := s.call(ctx, c, http.MethodGet, "", q, nil, nil)
		if err != nil {
			return err
		}
		var page s3Listing
		if xml.Unmarshal(raw, &page) != nil {
			return errors.New("s3: answer unreadable")
		}
		each(page)
		if !page.IsTruncated {
			return nil
		}
		if page.Next == "" || page.Next == token {
			return errors.New("s3: listing did not advance")
		}
		token = page.Next
	}
}

// List names the bundles that hold their manifest.
func (s *s3Store) List(ctx context.Context, t extension.BackupTarget) ([]string, error) {
	c, err := s.config(t)
	if err != nil {
		return nil, err
	}
	var names []string
	err = s.list(ctx, c, c.root(), "/", func(p s3Listing) {
		for _, x := range p.CommonPrefixes {
			name := strings.TrimSuffix(strings.TrimPrefix(x.Prefix, c.root()), "/")
			if extension.ValidBackupBundle(name) {
				names = append(names, name)
			}
		}
	})
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(names))
	for _, name := range names {
		resp, err := s.do(ctx, c, http.MethodHead, c.root()+name+"/"+extension.BackupManifest, nil, nil, nil)
		if err != nil {
			return nil, err
		}
		_ = resp.Body.Close()
		switch {
		case resp.StatusCode/100 == 2:
			out = append(out, name)
		case resp.StatusCode == http.StatusNotFound:
		default:
			return nil, &s3Error{Status: resp.StatusCode}
		}
	}
	sort.Strings(out)
	return out, nil
}

// Files lists a bundle's objects.
func (s *s3Store) Files(ctx context.Context, t extension.BackupTarget, bundle string) ([]extension.BackupFile, error) {
	c, err := s.config(t)
	if err != nil {
		return nil, err
	}
	if !extension.ValidBackupBundle(bundle) {
		return nil, extension.Invalid("", "invalid_backup_path", "not a bundle's name")
	}
	root := c.root() + bundle + "/"
	var out []extension.BackupFile
	err = s.list(ctx, c, root, "", func(p s3Listing) {
		for _, x := range p.Contents {
			out = append(out, extension.BackupFile{Path: strings.TrimPrefix(x.Key, root), Size: x.Size})
		}
	})
	return out, err
}

// Stored names every bundle and shared part with an object under the
// prefix, from one listing of it, each with its newest object's time.
func (s *s3Store) Stored(ctx context.Context, t extension.BackupTarget) ([]extension.BackupStored, error) {
	c, err := s.config(t)
	if err != nil {
		return nil, err
	}
	newest := map[string]time.Time{}
	err = s.list(ctx, c, c.root(), "", func(p s3Listing) {
		for _, x := range p.Contents {
			name, _, ok := strings.Cut(strings.TrimPrefix(x.Key, c.root()), "/")
			if !ok || !extension.ValidBackupBundle(name) {
				continue
			}
			if at, seen := newest[name]; !seen || x.LastModified.After(at) {
				newest[name] = x.LastModified
			}
		}
	})
	if err != nil {
		return nil, err
	}
	out := make([]extension.BackupStored, 0, len(newest))
	for name, at := range newest {
		out = append(out, extension.BackupStored{Name: name, Modified: at})
	}
	sort.Slice(out, func(a, b int) bool { return out[a].Name < out[b].Name })
	return out, nil
}

// Delete removes one object (s3:DeleteObject). S3 answers a key it doesn't
// hold as it answers one it removed; in a versioned bucket the delete leaves
// the bucket's own noncurrent versions to its lifecycle rules.
func (s *s3Store) Delete(ctx context.Context, t extension.BackupTarget, bundle, path string) error {
	c, err := s.config(t)
	if err != nil {
		return err
	}
	key, err := c.object(bundle, path)
	if err != nil {
		return err
	}
	resp, err := s.do(ctx, c, http.MethodDelete, key, nil, nil, nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 && resp.StatusCode != http.StatusNotFound {
		return s3Refusal(resp)
	}
	return nil
}

// Read serves part of an object from a window fetched with one ranged GET.
func (s *s3Store) Read(ctx context.Context, t extension.BackupTarget, bundle, path string, offset int64, length int) ([]byte, bool, error) {
	c, err := s.config(t)
	if err != nil {
		return nil, false, err
	}
	key, err := c.object(bundle, path)
	if err != nil {
		return nil, false, err
	}
	id := c.url(key, nil)
	s.mu.Lock()
	defer s.mu.Unlock()
	w := &s.window
	if w.key != id || offset < w.offset || offset >= w.offset+int64(len(w.data)) {
		data, total, err := s.fetch(ctx, c, key, offset)
		if err != nil {
			return nil, false, err
		}
		w.key, w.offset, w.data, w.total = id, offset, data, total
	}
	start := offset - w.offset
	if start > int64(len(w.data)) {
		return nil, true, nil
	}
	end := min(start+int64(length), int64(len(w.data)))
	out := bytes.Clone(w.data[start:end])
	return out, w.offset+end >= w.total, nil
}

var s3ContentRange = regexp.MustCompile(`^bytes \d+-\d+/(\d+)$`)

// fetch gets one window from offset, and the object's size.
func (s *s3Store) fetch(ctx context.Context, c S3Config, key string, offset int64) ([]byte, int64, error) {
	resp, err := s.do(ctx, c, http.MethodGet, key, nil, map[string]string{"Range": fmt.Sprintf("bytes=%d-%d", offset, offset+s3ReadWindow-1)}, nil)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusPartialContent:
		m := s3ContentRange.FindStringSubmatch(resp.Header.Get("Content-Range"))
		if m == nil {
			return nil, 0, errors.New("s3: answer unreadable")
		}
		total, err := strconv.ParseInt(m[1], 10, 64)
		if err != nil {
			return nil, 0, errors.New("s3: answer unreadable")
		}
		data, err := io.ReadAll(io.LimitReader(resp.Body, s3ReadWindow))
		if err != nil {
			return nil, 0, errors.New("s3: answer unreadable")
		}
		return data, total, nil
	case http.StatusRequestedRangeNotSatisfiable:
		// Reading at the end of an object, which is all of an empty one.
		return nil, offset, nil
	}
	return nil, 0, s3Refusal(resp)
}
