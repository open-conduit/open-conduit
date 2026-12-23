package storage_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/storage"
)

// downStore refuses its first down commits, and counts what it is asked.
type downStore struct {
	down, tries int
	fail        func(try int) error
	stored      []string
}

type downWriter struct {
	s *downStore
	b bytes.Buffer
}

func (s *downStore) Create(context.Context, string) (storage.ArtifactWriter, error) {
	return &downWriter{s: s}, nil
}
func (s *downStore) Open(context.Context, storage.ArtifactRef) (io.ReadCloser, error) {
	return nil, storage.ErrNotFound
}
func (s *downStore) Delete(context.Context, storage.ArtifactRef) error { return nil }
func (w *downWriter) Write(p []byte) (int, error)                      { return w.b.Write(p) }
func (w *downWriter) Close() error                                     { return nil }
func (w *downWriter) Commit(context.Context) (storage.ArtifactRef, error) {
	w.s.tries++
	if w.s.tries <= w.s.down {
		if w.s.fail != nil {
			return storage.ArtifactRef{}, w.s.fail(w.s.tries)
		}
		return storage.ArtifactRef{}, errors.New("503")
	}
	w.s.stored = append(w.s.stored, w.b.String())
	return storage.ArtifactRef{ID: w.b.String()}, nil
}

func text(s string) func() (io.ReadCloser, error) {
	return func() (io.ReadCloser, error) { return io.NopCloser(strings.NewReader(s)), nil }
}

func TestPublisherOutlastsAPassingFault(t *testing.T) {
	s := &downStore{down: 2}
	p := storage.Publisher{Artifacts: s, Retry: storage.RetryPolicy{Attempts: 3}}
	ref, err := p.Publish(context.Background(), "the log", "text/plain", text("whole"))
	if err != nil || ref.ID != "whole" || p.Err() != "" {
		t.Fatalf("%+v, %v, %q", ref, err, p.Err())
	}
}

// The attempts are the run's: a store that stays down is not waited for
// again by each further output, and every output lost is named.
func TestPublisherNamesWhatItLost(t *testing.T) {
	s := &downStore{down: 1000}
	p := storage.Publisher{Artifacts: s, Retry: storage.RetryPolicy{Attempts: 3}}
	for _, name := range []string{"a", "b", "c", "d", "e", "f", "g"} {
		if _, err := p.Publish(context.Background(), name, "", text(name)); err == nil {
			t.Fatal("a store that is down took it")
		}
	}
	if s.tries != 9 {
		t.Errorf("%d tries, want 3 for the first and 1 for each of 6", s.tries)
	}
	if _, err := p.Publish(context.Background(), "absent", "", func() (io.ReadCloser, error) { return nil, fs.ErrNotExist }); !errors.Is(err, fs.ErrNotExist) {
		t.Fatal(err)
	}
	if _, err := p.Publish(context.Background(), "secret", "", func() (io.ReadCloser, error) { return nil, fs.ErrPermission }); !errors.Is(err, fs.ErrPermission) {
		t.Fatal(err)
	}
	if got, want := p.Err(), "a, b, c, d, e, 2 more could not be stored: the artifact store failed; secret could not be read"; got != want {
		t.Errorf("lost %q, want %q", got, want)
	}
}

// A context that ends is the caller's stop, not a loss.
func TestPublisherStopsWithItsContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	s := &downStore{down: 1000, fail: func(int) error { cancel(); return errors.New("cut off") }}
	p := storage.Publisher{Artifacts: s, Retry: storage.RetryPolicy{Attempts: 3}}
	if _, err := p.Publish(ctx, "the log", "", text("x")); !errors.Is(err, context.Canceled) || p.Err() != "" || s.tries != 1 {
		t.Fatalf("%v, %q after %d tries", err, p.Err(), s.tries)
	}
}

func TestPublisherDoesNotRetryARefusal(t *testing.T) {
	for _, refusal := range []error{storage.ErrInvalid, storage.ErrUnsupported} {
		s := &downStore{down: 1000, fail: func(int) error { return refusal }}
		p := storage.Publisher{Artifacts: s, Retry: storage.RetryPolicy{Attempts: 3}}
		if _, err := p.Publish(context.Background(), "x", "", text("x")); !errors.Is(err, refusal) || s.tries != 1 || p.Err() == "" {
			t.Fatalf("%v, %q after %d tries", err, p.Err(), s.tries)
		}
	}
}
