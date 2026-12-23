package runtime

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"strings"
	"sync"
	"testing"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/storage"
)

// memArtifacts is an in-memory storage.Artifacts; failOpen makes Open fail
// for that ID, failCreate makes every Create fail.
type memArtifacts struct {
	mu         sync.Mutex
	content    map[string][]byte
	deleted    []string
	failOpen   string
	failCreate bool
}

type memWriter struct {
	a         *memArtifacts
	mediaType string
	buf       bytes.Buffer
}

func (w *memWriter) Write(p []byte) (int, error) { return w.buf.Write(p) }
func (w *memWriter) Close() error                { return nil }
func (w *memWriter) Commit(context.Context) (storage.ArtifactRef, error) {
	sum := sha256.Sum256(w.buf.Bytes())
	id := hex.EncodeToString(sum[:])
	w.a.mu.Lock()
	w.a.content[id] = append([]byte(nil), w.buf.Bytes()...)
	w.a.mu.Unlock()
	return storage.ArtifactRef{ID: id, Size: int64(w.buf.Len()), MediaType: w.mediaType}, nil
}

func (a *memArtifacts) Create(_ context.Context, mediaType string) (storage.ArtifactWriter, error) {
	if a.failCreate {
		return nil, errors.New("disk full")
	}
	return &memWriter{a: a, mediaType: mediaType}, nil
}

func (a *memArtifacts) Open(_ context.Context, ref storage.ArtifactRef) (io.ReadCloser, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	b, ok := a.content[ref.ID]
	if !ok || ref.ID == a.failOpen {
		return nil, storage.ErrNotFound
	}
	return io.NopCloser(bytes.NewReader(b)), nil
}

func (a *memArtifacts) Delete(_ context.Context, ref storage.ArtifactRef) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	delete(a.content, ref.ID)
	a.deleted = append(a.deleted, ref.ID)
	return nil
}

func (a *memArtifacts) put(t *testing.T, text string) domain.ArtifactRef {
	t.Helper()
	w, _ := a.Create(context.Background(), "text/plain")
	w.Write([]byte(text))
	ref, err := w.Commit(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return ref
}

func (a *memArtifacts) read(id string) string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return string(a.content[id])
}

// The record is per execution, longest value first, and forgets only
// executions no longer held. What a Work's executions were served together
// outlives each of them, until the Work is no longer open.
func TestServedSecretsRecord(t *testing.T) {
	var s ServedSecrets
	s.Add("w/1", "x/1", []string{"abc", "abcdef", ""})
	s.Add("w/1", "x/2", []string{"other"})
	if got := strings.Join(s.Values("x/1"), ","); got != "abcdef,abc" {
		t.Fatalf("values = %q", got)
	}
	if got := len(s.All()); got != 3 {
		t.Fatalf("all = %d values", got)
	}
	down := func([]domain.ID) (map[domain.ID]bool, error) { return nil, errors.New("down") }
	only := func(id domain.ID) func([]domain.ID) (map[domain.ID]bool, error) {
		return func([]domain.ID) (map[domain.ID]bool, error) { return map[domain.ID]bool{id: true}, nil }
	}
	if err := s.Reconcile(down, down); err == nil || len(s.Values("x/1")) == 0 || len(s.WorkValues("w/1")) == 0 {
		t.Fatal("a failed holding check forgot values")
	}
	if err := s.Reconcile(only("x/2"), only("w/1")); err != nil {
		t.Fatal(err)
	}
	if len(s.Values("x/1")) != 0 || len(s.Values("x/2")) != 1 {
		t.Fatalf("after reconcile: %q %q", s.Values("x/1"), s.Values("x/2"))
	}
	if got := strings.Join(s.WorkValues("w/1"), ","); got != "abcdef,other,abc" {
		t.Fatalf("the open Work's values = %q", got)
	}
	if err := s.Reconcile(only("x/2"), only("w/2")); err != nil || len(s.WorkValues("w/1")) != 0 {
		t.Fatalf("an ended Work's values are kept: %q %v", s.WorkValues("w/1"), err)
	}
}

// scrubResult replaces the values in the outcome and artifacts, renames a
// scrubbed artifact in the outcome, deletes the plaintext, keeps an
// artifact without a value as it is, and drops (and deletes) one it can't
// read or rewrite. With no values the result is untouched.
func TestScrubResult(t *testing.T) {
	ctx := context.Background()
	a := &memArtifacts{content: map[string][]byte{}}
	secret := "s3cr3t-value"
	leaky := a.put(t, "printed "+secret+" here")
	clean := a.put(t, "nothing to see")
	unreadable := a.put(t, "gone "+secret)
	a.failOpen = unreadable.ID
	in := extension.Result{
		Outcome:   domain.Outcome{Kind: domain.OutcomeCompleted, Summary: "said " + secret, Data: domain.Payload{Schema: "x.v1", Data: []byte(`{"log":"` + leaky.ID + `","note":"` + secret + `"}`)}},
		Artifacts: []domain.ArtifactRef{leaky, clean, unreadable},
	}
	if out := scrubResult(ctx, a, storage.RetryPolicy{Attempts: 1}, in, nil); out.Outcome.Summary != in.Outcome.Summary || len(out.Artifacts) != 3 {
		t.Fatalf("no values changed the result: %+v", out)
	}
	out := scrubResult(ctx, a, storage.RetryPolicy{Attempts: 1}, in, []string{secret})
	if strings.Contains(out.Outcome.Summary, secret) || strings.Contains(string(out.Outcome.Data.Data), secret) {
		t.Fatalf("outcome kept the secret: %+v", out.Outcome)
	}
	if len(out.Artifacts) != 2 || out.Artifacts[1] != clean || !strings.HasPrefix(out.OutputError, "1 of the turn's 3 artifacts") {
		t.Fatalf("artifacts = %+v, output error %q", out.Artifacts, out.OutputError)
	}
	scrubbed := out.Artifacts[0]
	if scrubbed.ID == leaky.ID || a.read(scrubbed.ID) != "printed "+Redacted+" here" {
		t.Fatalf("scrubbed copy %+v = %q", scrubbed, a.read(scrubbed.ID))
	}
	if !strings.Contains(string(out.Outcome.Data.Data), scrubbed.ID) || strings.Contains(string(out.Outcome.Data.Data), leaky.ID) {
		t.Fatalf("outcome names %s", out.Outcome.Data.Data)
	}
	if a.read(leaky.ID) != "" || !strings.Contains(strings.Join(a.deleted, ","), unreadable.ID) {
		t.Fatalf("plaintext kept: deleted %q", a.deleted)
	}
	// An artifact that can't be rewritten is not published.
	b := &memArtifacts{content: map[string][]byte{}}
	ref := b.put(t, secret)
	b.failCreate = true
	if out := scrubResult(ctx, b, storage.RetryPolicy{Attempts: 1}, extension.Result{Artifacts: []domain.ArtifactRef{ref}}, []string{secret}); len(out.Artifacts) != 0 {
		t.Fatalf("an unscrubbed artifact was published: %+v", out.Artifacts)
	}
	// Without an artifact store nothing can be checked, so nothing is published.
	if out := scrubResult(ctx, nil, storage.RetryPolicy{Attempts: 1}, extension.Result{Artifacts: []domain.ArtifactRef{clean}}, []string{secret}); len(out.Artifacts) != 0 {
		t.Fatalf("published unchecked: %+v", out.Artifacts)
	}
	// Live output is scrubbed in place.
	live := ScrubLive([]extension.LiveOutput{{Name: "activity.txt", Content: []byte("x " + secret)}}, []string{secret})
	if string(live[0].Content) != "x "+Redacted {
		t.Fatalf("live = %q", live[0].Content)
	}
}

// ScrubCall replaces the values everywhere a call carries text, the JSON
// escaped form inside payloads too, keeps the operation and capability,
// and changes nothing the caller still holds.
func TestScrubCall(t *testing.T) {
	secret := `k/ey"with+quote`
	escaped := `k/ey\"with+quote`
	outcome := &domain.Outcome{Kind: domain.OutcomeCompleted, Summary: "got " + secret, Data: domain.Payload{Schema: "x.v1", Data: []byte(`{"v":"` + escaped + `"}`)}}
	child := &domain.Work{Kind: "x.child", Display: &domain.WorkDisplay{Title: secret}}
	c := extension.ToolCall{Operation: "declare_outcome", Outcome: outcome, Child: child, Input: domain.Payload{Data: []byte(`["` + escaped + `"]`)}}
	got := ScrubCall(c, []string{secret})
	if got.Operation != "declare_outcome" || got.Outcome.Summary != "got "+Redacted || string(got.Outcome.Data.Data) != `{"v":"`+Redacted+`"}` || got.Child.Display.Title != Redacted || string(got.Input.Data) != `["`+Redacted+`"]` {
		t.Fatalf("scrubbed call = %+v %+v %+v %s", got, got.Outcome, got.Child.Display, got.Input.Data)
	}
	if outcome.Summary != "got "+secret || child.Display.Title != secret || !strings.Contains(string(c.Input.Data), escaped) {
		t.Fatal("ScrubCall changed the caller's call")
	}
	if same := ScrubCall(c, nil); same.Outcome != outcome {
		t.Fatal("no values copied the call")
	}
}

type repeatHandle struct {
	extension.RunHandle
	r extension.Result
}

func (h repeatHandle) Wait(context.Context) (extension.Result, error) { return h.r, nil }

// A handle that gives its result again gets the same scrubbed result, not
// a second scrub of artifacts the first one replaced; a different result
// is scrubbed afresh.
func TestScrubbedHandleRepeats(t *testing.T) {
	ctx := context.Background()
	a := &memArtifacts{content: map[string][]byte{}}
	ref := a.put(t, "x secret-1")
	inner := &repeatHandle{r: extension.Result{Outcome: domain.Outcome{Kind: domain.OutcomeCompleted}, Artifacts: []domain.ArtifactRef{ref}}}
	h := &scrubbedHandle{RunHandle: inner, scrub: func(ctx context.Context, r extension.Result) extension.Result {
		return scrubResult(ctx, a, storage.RetryPolicy{Attempts: 1}, r, []string{"secret-1"})
	}}
	first, _ := h.Wait(ctx)
	again, _ := h.Wait(ctx)
	if len(first.Artifacts) != 1 || len(again.Artifacts) != 1 || again.Artifacts[0] != first.Artifacts[0] || a.read(first.Artifacts[0].ID) != "x "+Redacted {
		t.Fatalf("first %+v, again %+v", first.Artifacts, again.Artifacts)
	}
	inner.r = extension.Result{Outcome: domain.Outcome{Kind: domain.OutcomeCompleted, Summary: "secret-1"}}
	if other, _ := h.Wait(ctx); other.Outcome.Summary != Redacted {
		t.Fatalf("another result = %+v", other.Outcome)
	}
}
