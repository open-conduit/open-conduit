package awstest

import (
	"bytes"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
)

// upload is a multipart upload's object and when it was started.
type upload struct {
	key string
	at  time.Time
}

func s3Fail(w http.ResponseWriter, status int, code string) {
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(status)
	fmt.Fprintf(w, `<Error><Code>%s</Code><Message>refused for the request</Message></Error>`, code)
}

// Object returns a stored S3 object.
func (s *Server) Object(key string) ([]byte, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	b, ok := s.objects[key]
	return b, ok
}

// Keys are the stored objects' bucket/keys beginning with prefix, in order.
func (s *Server) Keys(prefix string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for k := range s.objects {
		if strings.HasPrefix(k, prefix) {
			out = append(out, k)
		}
	}
	sort.Strings(out)
	return out
}

// PutObject stores an S3 object directly, as someone with write access to
// the bucket could.
func (s *Server) PutObject(key string, data []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.put(key, bytes.Clone(data))
}

// Age makes an object, or every multipart upload, look written d earlier,
// as one a writer left long ago would.
func (s *Server) Age(d time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for k, at := range s.modified {
		s.modified[k] = at.Add(-d)
	}
	for id, u := range s.started {
		u.at = u.at.Add(-d)
		s.started[id] = u
	}
}

// S3Listings returns the prefix of every object listing served so far, in
// order. A store lists from goroutines of its own (an artifact store's
// sweep), so the fake keeps the record under its lock.
func (s *Server) S3Listings() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.listed)
}

// OpenUploads counts multipart uploads neither completed nor aborted.
func (s *Server) OpenUploads() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.uploads)
}

func (s *Server) put(key string, data []byte) {
	s.objects[key] = data
	s.modified[key] = s.Now()
}

// s3 serves the path-style calls a backup destination and an artifact
// store make.
func (s *Server) s3(w http.ResponseWriter, r *http.Request, body []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	key := strings.TrimPrefix(r.URL.Path, "/")
	q := r.URL.Query()
	uploadID := q.Get("uploadId")
	source := r.Header.Get("X-Amz-Copy-Source")
	switch {
	case r.Method == http.MethodGet && q.Get("list-type") == "2":
		maxKeys, _ := strconv.Atoi(q.Get("max-keys"))
		s.s3List(w, key, q.Get("prefix"), q.Get("delimiter"), q.Get("start-after"), q.Get("continuation-token"), maxKeys)
	case r.Method == http.MethodGet && q.Has("uploads"):
		if s.RefuseUploadListing != "" {
			s3Fail(w, 403, s.RefuseUploadListing)
			return
		}
		s.s3Uploads(w, key, q.Get("prefix"), q.Get("key-marker"), q.Get("upload-id-marker"))
	case r.Method == http.MethodPost && q.Has("uploads"):
		s.next++
		id := fmt.Sprintf("upload-%d", s.next)
		s.uploads[id] = map[int][]byte{}
		s.started[id] = upload{key, s.Now()}
		fmt.Fprintf(w, `<InitiateMultipartUploadResult><UploadId>%s</UploadId></InitiateMultipartUploadResult>`, id)
	case r.Method == http.MethodPut && uploadID != "":
		parts, ok := s.uploads[uploadID]
		n, err := strconv.Atoi(q.Get("partNumber"))
		if !ok || err != nil || n < 1 || n > 10000 || s.started[uploadID].key != key {
			s3Fail(w, 404, "NoSuchUpload")
			return
		}
		if s.FailS3 != nil && s.FailS3(key) {
			s3Fail(w, 503, "SlowDown")
			return
		}
		part := bytes.Clone(body)
		if source != "" {
			data, ok := s.copySource(w, source)
			if !ok {
				return
			}
			var from, to int
			if n, err := fmt.Sscanf(r.Header.Get("X-Amz-Copy-Source-Range"), "bytes=%d-%d", &from, &to); err != nil || n != 2 || from > to || to >= len(data) {
				s3Fail(w, 400, "InvalidRange")
				return
			}
			part = bytes.Clone(data[from : to+1])
			fmt.Fprintf(w, `<CopyPartResult><ETag>"part-%d"</ETag></CopyPartResult>`, n)
		} else {
			w.Header().Set("ETag", fmt.Sprintf(`"part-%d"`, n))
		}
		parts[n] = part
	case r.Method == http.MethodPost && uploadID != "":
		parts, ok := s.uploads[uploadID]
		if !ok {
			s3Fail(w, 404, "NoSuchUpload")
			return
		}
		if strings.Count(string(body), "<Part>") != len(parts) || s.started[uploadID].key != key {
			s3Fail(w, 400, "InvalidPart")
			return
		}
		if !s.conditional(w, r, key) {
			return
		}
		joined := make([][]byte, len(parts))
		for n, part := range parts {
			if n > len(parts) {
				s3Fail(w, 400, "InvalidPartOrder")
				return
			}
			joined[n-1] = part
		}
		s.put(key, bytes.Join(joined, nil))
		delete(s.uploads, uploadID)
		delete(s.started, uploadID)
		fmt.Fprint(w, `<CompleteMultipartUploadResult></CompleteMultipartUploadResult>`)
	case r.Method == http.MethodDelete && uploadID != "":
		delete(s.uploads, uploadID)
		delete(s.started, uploadID)
		w.WriteHeader(http.StatusNoContent)
	case r.Method == http.MethodDelete:
		delete(s.objects, key)
		delete(s.modified, key)
		w.WriteHeader(http.StatusNoContent)
	case r.Method == http.MethodPut && source != "":
		data, ok := s.copySource(w, source)
		if !ok {
			return
		}
		s.put(key, bytes.Clone(data))
		fmt.Fprint(w, `<CopyObjectResult><ETag>"copied"</ETag></CopyObjectResult>`)
	case r.Method == http.MethodPut:
		if s.FailS3 != nil && s.FailS3(key) {
			s3Fail(w, 503, "SlowDown")
			return
		}
		if !s.conditional(w, r, key) {
			return
		}
		s.put(key, bytes.Clone(body))
	case r.Method == http.MethodHead:
		data, ok := s.objects[key]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	case r.Method == http.MethodGet:
		s.s3Get(w, r, key)
	default:
		s3Fail(w, 405, "MethodNotAllowed")
	}
}

// conditional applies a write's If-None-Match, answering and returning
// false when it refuses the write. A conditional write (If-None-Match: *)
// creates the object only when it is absent, as S3 does, and with
// RequireConditionalWrites one without it is denied, as a policy
// requiring s3:if-none-match on object creation denies it.
func (s *Server) conditional(w http.ResponseWriter, r *http.Request, key string) bool {
	conditional := r.Header.Get("If-None-Match") == "*"
	if s.RequireConditionalWrites && !conditional {
		s3Fail(w, 403, "AccessDenied")
		return false
	}
	if _, held := s.objects[key]; held && conditional {
		s3Fail(w, 412, "PreconditionFailed")
		return false
	}
	return true
}

// copySource is the object an x-amz-copy-source header names, /bucket/key
// URL-encoded.
func (s *Server) copySource(w http.ResponseWriter, source string) ([]byte, bool) {
	name, err := url.PathUnescape(strings.TrimPrefix(source, "/"))
	data, ok := s.objects[name]
	if err != nil || !ok {
		s3Fail(w, 404, "NoSuchKey")
		return nil, false
	}
	return data, true
}

func (s *Server) s3Get(w http.ResponseWriter, r *http.Request, key string) {
	data, ok := s.objects[key]
	if !ok {
		s3Fail(w, 404, "NoSuchKey")
		return
	}
	var from, to int64
	if n, err := fmt.Sscanf(r.Header.Get("Range"), "bytes=%d-%d", &from, &to); err != nil || n != 2 {
		s3Fail(w, 400, "InvalidRange")
		return
	}
	size := int64(len(data))
	if from >= size {
		s3Fail(w, http.StatusRequestedRangeNotSatisfiable, "InvalidRange")
		return
	}
	to = min(to, size-1)
	w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", from, to, size))
	w.WriteHeader(http.StatusPartialContent)
	_, _ = w.Write(data[from : to+1])
}

// s3Uploads lists uploads by key then upload ID, S3PageSize at a time,
// after the markers.
func (s *Server) s3Uploads(w http.ResponseWriter, bucket, prefix, keyMarker, idMarker string) {
	root := strings.TrimSuffix(bucket, "/") + "/"
	type entry struct{ name, id string }
	var all []entry
	for id, u := range s.started {
		if name, ok := strings.CutPrefix(u.key, root); ok && strings.HasPrefix(name, prefix) {
			if keyMarker == "" || name > keyMarker || (name == keyMarker && id > idMarker) {
				all = append(all, entry{name, id})
			}
		}
	}
	sort.Slice(all, func(i, j int) bool {
		if all[i].name != all[j].name {
			return all[i].name < all[j].name
		}
		return all[i].id < all[j].id
	})
	page := s.S3PageSize
	if page <= 0 {
		page = 1000
	}
	var b strings.Builder
	b.WriteString("<ListMultipartUploadsResult>")
	for _, e := range all[:min(page, len(all))] {
		fmt.Fprintf(&b, "<Upload><Key>%s</Key><UploadId>%s</UploadId><Initiated>%s</Initiated></Upload>", esc(e.name), esc(e.id), s.started[e.id].at.UTC().Format(time.RFC3339))
	}
	if len(all) > page {
		last := all[page-1]
		fmt.Fprintf(&b, "<IsTruncated>true</IsTruncated><NextKeyMarker>%s</NextKeyMarker><NextUploadIdMarker>%s</NextUploadIdMarker>", esc(last.name), esc(last.id))
	} else {
		b.WriteString("<IsTruncated>false</IsTruncated>")
	}
	b.WriteString("</ListMultipartUploadsResult>")
	w.Header().Set("Content-Type", "application/xml")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	_, _ = w.Write([]byte(b.String()))
}

func (s *Server) s3List(w http.ResponseWriter, bucket, prefix, delimiter, startAfter, token string, maxKeys int) {
	s.listed = append(s.listed, prefix)
	root := strings.TrimSuffix(bucket, "/") + "/"
	sizes := map[string]int{}
	times := map[string]time.Time{}
	common := map[string]bool{}
	for k, v := range s.objects {
		name, ok := strings.CutPrefix(k, root)
		if !ok || !strings.HasPrefix(name, prefix) || name <= startAfter {
			continue
		}
		if delimiter != "" {
			if head, _, cut := strings.Cut(name[len(prefix):], delimiter); cut {
				common[prefix+head+delimiter] = true
				continue
			}
		}
		sizes[name], times[name] = len(v), s.modified[k]
	}
	entries := make([]string, 0, len(sizes)+len(common))
	for k := range sizes {
		entries = append(entries, k)
	}
	for k := range common {
		entries = append(entries, k)
	}
	sort.Strings(entries)
	page := s.S3PageSize
	if page <= 0 {
		page = 1000
	}
	if maxKeys > 0 && maxKeys < page {
		page = maxKeys
	}
	start := 0
	if token != "" {
		start, _ = strconv.Atoi(token)
	}
	start = min(start, len(entries))
	end := min(start+page, len(entries))
	var b strings.Builder
	b.WriteString("<ListBucketResult>")
	for _, e := range entries[start:end] {
		if common[e] {
			fmt.Fprintf(&b, "<CommonPrefixes><Prefix>%s</Prefix></CommonPrefixes>", esc(e))
		} else {
			fmt.Fprintf(&b, "<Contents><Key>%s</Key><Size>%d</Size><LastModified>%s</LastModified></Contents>", esc(e), sizes[e], times[e].UTC().Format(time.RFC3339))
		}
	}
	if end < len(entries) {
		fmt.Fprintf(&b, "<IsTruncated>true</IsTruncated><NextContinuationToken>%d</NextContinuationToken>", end)
	} else {
		b.WriteString("<IsTruncated>false</IsTruncated>")
	}
	b.WriteString("</ListBucketResult>")
	w.Header().Set("Content-Type", "application/xml")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	_, _ = w.Write([]byte(b.String()))
}
