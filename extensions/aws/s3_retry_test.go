package aws

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/storage"
)

// faults is a transport that lets fault have each request first: it answers
// in S3's place, or, given the answer S3 made, loses it.
type faults struct {
	fault func(n int, r *http.Request) (answer *http.Response, lose bool)
	n     int
}

func (f *faults) RoundTrip(r *http.Request) (*http.Response, error) {
	f.n++
	answer, lose := f.fault(f.n, r)
	if answer != nil {
		answer.Request = r
		return answer, nil
	}
	resp, err := http.DefaultTransport.RoundTrip(r)
	if lose && err == nil {
		resp.Body.Close()
		return nil, errors.New("connection reset by peer")
	}
	return resp, err
}

func s3Answers(status int, body string) *http.Response {
	return &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}
}

const slowDown = `<Error><Code>SlowDown</Code></Error>`

func faultyArtifactStore(t *testing.T, part, maxCopy int64, fault func(int, *http.Request) (*http.Response, bool)) (storage.ArtifactStore, *faults) {
	t.Helper()
	_, location := artifactFake(t)
	b := testBackend(part, maxCopy)
	f := &faults{fault: func(int, *http.Request) (*http.Response, bool) { return nil, false }}
	b.o.HTTP, b.o.Backoff = &http.Client{Transport: f}, func(int) time.Duration { return 0 }
	s, err := b.Open(context.Background(), location())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	f.n, f.fault = 0, fault
	return s, f
}

func putArtifact(s storage.ArtifactStore, content string) (storage.ArtifactRef, error) {
	w, err := s.Create(context.Background(), "text/plain")
	if err != nil {
		return storage.ArtifactRef{}, err
	}
	if _, err := io.WriteString(w, content); err != nil {
		w.Close()
		return storage.ArtifactRef{}, err
	}
	return w.Commit(context.Background())
}

// #1177: a 5xx, a connection that can't be made and an answer lost on the way
// cost an artifact nothing, at any step of an upload.
func TestS3OutlastsAPassingFault(t *testing.T) {
	const content = "what the run wrote"
	steps := map[string]func(*http.Request) bool{
		"put":        func(r *http.Request) bool { return r.Method == http.MethodPut && r.URL.RawQuery == "" },
		"initiate":   func(r *http.Request) bool { return r.Method == http.MethodPost && r.URL.Query().Has("uploads") },
		"part":       func(r *http.Request) bool { return r.Method == http.MethodPut && r.URL.Query().Has("partNumber") },
		"completion": func(r *http.Request) bool { return r.Method == http.MethodPost && r.URL.Query().Has("uploadId") },
	}
	kinds := map[string]func() (*http.Response, bool){
		"503": func() (*http.Response, bool) { return s3Answers(503, slowDown), false },
		"200 error": func() (*http.Response, bool) {
			return s3Answers(200, `<Error><Code>InternalError</Code></Error>`), false
		},
		"lost answer": func() (*http.Response, bool) { return nil, true },
	}
	for step, at := range steps {
		for kind, fault := range kinds {
			if kind == "200 error" && step != "completion" {
				continue // S3 answers so only to a completion or a copy
			}
			t.Run(step+"/"+kind, func(t *testing.T) {
				part := int64(4)
				if step == "put" {
					part = s3PartSize
				}
				failed := false
				s, _ := faultyArtifactStore(t, part, s3MaxCopy, func(_ int, r *http.Request) (*http.Response, bool) {
					if failed || !at(r) {
						return nil, false
					}
					failed = true
					return fault()
				})
				ref, err := putArtifact(s, content)
				if err != nil || !failed {
					t.Fatalf("%v (fault met: %v)", err, failed)
				}
				r, err := s.Open(context.Background(), ref)
				if err != nil {
					t.Fatal(err)
				}
				defer r.Close()
				if got, err := io.ReadAll(r); err != nil || string(got) != content {
					t.Fatalf("read %q, %v", got, err)
				}
			})
		}
	}
}

// A fault that stays is reported after s3Tries, and a refusal at once.
func TestS3StopsTrying(t *testing.T) {
	for status, tries := range map[int]int{503: s3Tries, 403: 1, 501: 1} {
		s, f := faultyArtifactStore(t, s3PartSize, s3MaxCopy, func(int, *http.Request) (*http.Response, bool) { return s3Answers(status, slowDown), false })
		if _, err := putArtifact(s, "x"); err == nil || !strings.Contains(err.Error(), "SlowDown") || f.n != tries {
			t.Errorf("%d: %v after %d tries, want %d", status, err, f.n, tries)
		}
	}
}

// A backup's put whose answer was lost succeeds when it is made again, though
// it never replaces an object.
func TestS3BackupPutWhoseAnswerWasLost(t *testing.T) {
	for _, size := range []int{3, s3PartSize + 1} {
		s, target, _ := s3Harness(t)
		lost := false
		s.o.HTTP = &http.Client{Transport: &faults{fault: func(_ int, r *http.Request) (*http.Response, bool) {
			last := r.Header.Get("If-None-Match") != "" && !lost
			lost = lost || last
			return nil, last
		}}}
		if err := s.Put(context.Background(), target, "b", extension.BackupFile{Path: "conduit.db", Size: int64(size)}, bytes.NewReader(make([]byte, size))); err != nil || !lost {
			t.Errorf("%d bytes: %v (answer lost: %v)", size, err, lost)
		}
	}
}
