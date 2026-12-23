package runtime

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"sort"
	"strings"
	"sync"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/storage"
)

// Redacted replaces a served secret wherever an execution publishes it.
const Redacted = "[REDACTED]"

// ServedSecrets remembers, in memory only, the secret values the toolbelt
// served each execution through operations with a secret output
// (extension.Operation.SecretOutput), so that what the execution publishes
// can be scrubbed of them. Values are never stored, so a daemon restart
// forgets them: a process adopted after a restart publishes unscrubbed
// what it printed before. The zero value is ready to use.
type ServedSecrets struct {
	mu     sync.Mutex
	values map[domain.ID]map[string]bool
	// works holds the same values by Work, for as long as the Work is
	// open: its container home keeps what every turn printed.
	works map[domain.ID]map[string]bool
}

// Add records values as served to an execution of work.
func (s *ServedSecrets) Add(work, execution domain.ID, values []string) {
	if len(values) == 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.values == nil {
		s.values, s.works = map[domain.ID]map[string]bool{}, map[domain.ID]map[string]bool{}
	}
	remember(s.values, execution, values)
	remember(s.works, work, values)
}

func remember(in map[domain.ID]map[string]bool, id domain.ID, values []string) {
	set := in[id]
	if set == nil {
		set = map[string]bool{}
		in[id] = set
	}
	for _, v := range values {
		if v != "" {
			set[v] = true
		}
	}
}

// Values are the secrets served to execution, longest first, so a value
// that contains another is replaced whole.
func (s *ServedSecrets) Values(execution domain.ID) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return sortedValues(s.values[execution])
}

// WorkValues are the secrets served to any execution of work, longest
// first, including those that have ended.
func (s *ServedSecrets) WorkValues(work domain.ID) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return sortedValues(s.works[work])
}

// All are the secrets served to every execution still remembered, for
// redaction where the execution is not known (telemetry).
func (s *ServedSecrets) All() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	all := map[string]bool{}
	for _, set := range s.values {
		for v := range set {
			all[v] = true
		}
	}
	return sortedValues(all)
}

// Reconcile forgets the secrets of every execution holding no longer
// reports as held (Scheduler.Holding): one that is terminal with its stop
// confirmed, after which nothing it publishes is accepted. A parked
// execution is still held, so its values outlive the park. What a Work's
// executions were served together (WorkValues) goes once open no longer
// reports the Work (Scheduler.OpenWorks).
func (s *ServedSecrets) Reconcile(holding, open func([]domain.ID) (map[domain.ID]bool, error)) error {
	return errors.Join(s.forget(&s.values, holding), s.forget(&s.works, open))
}

func (s *ServedSecrets) forget(from *map[domain.ID]map[string]bool, keep func([]domain.ID) (map[domain.ID]bool, error)) error {
	s.mu.Lock()
	ids := make([]domain.ID, 0, len(*from))
	for id := range *from {
		ids = append(ids, id)
	}
	s.mu.Unlock()
	if len(ids) == 0 {
		return nil
	}
	kept, err := keep(ids)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, id := range ids {
		if !kept[id] {
			delete(*from, id)
		}
	}
	return nil
}

func sortedValues(set map[string]bool) []string {
	if len(set) == 0 {
		return nil
	}
	out := make([]string, 0, len(set))
	for v := range set {
		out = append(out, v)
	}
	sort.Slice(out, func(i, j int) bool {
		if len(out[i]) != len(out[j]) {
			return len(out[i]) > len(out[j])
		}
		return out[i] < out[j]
	})
	return out
}

// ScrubString replaces each of values in s with Redacted.
func ScrubString(s string, values []string) string {
	for _, v := range values {
		s = strings.ReplaceAll(s, v, Redacted)
	}
	return s
}

// scrubBytes replaces each of values in b, both as it is and as it reads
// inside a JSON string, since transcripts and payloads are often JSON.
func scrubBytes(b []byte, values []string) ([]byte, bool) {
	changed := false
	for _, v := range values {
		for _, form := range forms(v) {
			if bytes.Contains(b, form) {
				b = bytes.ReplaceAll(b, form, []byte(Redacted))
				changed = true
			}
		}
	}
	return b, changed
}

// forms are v and, when it differs, v escaped as JSON string content.
func forms(v string) [][]byte {
	out := [][]byte{[]byte(v)}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if enc.Encode(v) == nil {
		escaped := bytes.TrimSuffix(bytes.TrimSpace(buf.Bytes()), []byte(`"`))
		escaped = bytes.TrimPrefix(escaped, []byte(`"`))
		if !bytes.Equal(escaped, out[0]) && len(escaped) > 0 {
			out = append(out, escaped)
		}
	}
	return out
}

// ScrubCall returns a copy of c with each of values replaced in every
// string and payload it carries (an outcome, an Event, a child Work, a
// wait, an operation's input), so nothing a run sends through its toolbelt
// stores or passes on a secret it was served. The operation's name and the
// capability, which select what runs, are kept.
func ScrubCall(c extension.ToolCall, values []string) extension.ToolCall {
	if len(values) == 0 {
		return c
	}
	operation, capability := c.Operation, c.Capability
	v := reflect.ValueOf(&c).Elem()
	scrubValue(v, values)
	c.Operation, c.Capability = operation, capability
	return c
}

var bytesType = reflect.TypeFor[[]byte]()

// scrubValue scrubs v in place. Pointers, slices and maps are copied
// first, so nothing the caller still holds changes.
func scrubValue(v reflect.Value, values []string) {
	switch v.Kind() {
	case reflect.String:
		if v.CanSet() {
			v.SetString(ScrubString(v.String(), values))
		}
	case reflect.Pointer:
		if v.IsNil() || !v.CanSet() {
			return
		}
		cp := reflect.New(v.Type().Elem())
		cp.Elem().Set(v.Elem())
		scrubValue(cp.Elem(), values)
		v.Set(cp)
	case reflect.Interface:
		if v.IsNil() || !v.CanSet() {
			return
		}
		cp := reflect.New(v.Elem().Type()).Elem()
		cp.Set(v.Elem())
		scrubValue(cp, values)
		v.Set(cp)
	case reflect.Struct:
		for i := 0; i < v.NumField(); i++ {
			if v.Type().Field(i).IsExported() {
				scrubValue(v.Field(i), values)
			}
		}
	case reflect.Slice:
		if v.IsNil() || !v.CanSet() {
			return
		}
		if v.Type().ConvertibleTo(bytesType) && v.Type().Elem().Kind() == reflect.Uint8 {
			b, _ := scrubBytes(append([]byte(nil), v.Bytes()...), values)
			v.SetBytes(b)
			return
		}
		cp := reflect.MakeSlice(v.Type(), v.Len(), v.Len())
		reflect.Copy(cp, v)
		for i := 0; i < cp.Len(); i++ {
			scrubValue(cp.Index(i), values)
		}
		v.Set(cp)
	case reflect.Array:
		for i := 0; i < v.Len(); i++ {
			scrubValue(v.Index(i), values)
		}
	case reflect.Map:
		if v.IsNil() || !v.CanSet() {
			return
		}
		cp := reflect.MakeMapWithSize(v.Type(), v.Len())
		iter := v.MapRange()
		for iter.Next() {
			key := reflect.New(v.Type().Key()).Elem()
			key.Set(iter.Key())
			scrubValue(key, values)
			val := reflect.New(v.Type().Elem()).Elem()
			val.Set(iter.Value())
			scrubValue(val, values)
			cp.SetMapIndex(key, val)
		}
		v.Set(cp)
	}
}

// ScrubLive scrubs values from a running attempt's live output.
func ScrubLive(out []extension.LiveOutput, values []string) []extension.LiveOutput {
	if len(values) == 0 {
		return out
	}
	for i := range out {
		if b, changed := scrubBytes(out[i].Content, values); changed {
			out[i].Content = b
		}
	}
	return out
}

// scrubbedHandle scrubs the secrets served to its execution from the
// result it gives, before anything records it. A handle that gives the
// same result again (an executor that keeps it, for a caller that applies
// it again) gets the same scrubbed result: its plaintext artifacts are
// gone by then, so scrubbing it afresh would publish none.
type scrubbedHandle struct {
	extension.RunHandle
	scrub func(context.Context, extension.Result) extension.Result

	mu       sync.Mutex
	original *extension.Result
	scrubbed *extension.Result
}

func (h *scrubbedHandle) Wait(ctx context.Context) (extension.Result, error) {
	r, err := h.RunHandle.Wait(ctx)
	if err != nil {
		return r, err
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.scrubbed != nil && sameResult(*h.original, r) {
		return *h.scrubbed, nil
	}
	original := r
	original.Artifacts = append([]domain.ArtifactRef(nil), r.Artifacts...)
	original.Outcome.Data.Data = append(json.RawMessage(nil), r.Outcome.Data.Data...)
	out := h.scrub(ctx, r)
	h.original, h.scrubbed = &original, &out
	return out, nil
}

// sameResult reports whether b is the result a was: the same outcome and
// artifacts.
func sameResult(a, b extension.Result) bool {
	if a.Outcome.Kind != b.Outcome.Kind || a.Outcome.Summary != b.Outcome.Summary || a.Outcome.Data.Schema != b.Outcome.Data.Schema || !bytes.Equal(a.Outcome.Data.Data, b.Outcome.Data.Data) || len(a.Artifacts) != len(b.Artifacts) {
		return false
	}
	for i := range a.Artifacts {
		if a.Artifacts[i].ID != b.Artifacts[i].ID {
			return false
		}
	}
	return true
}

// scrubResult replaces each of values in r's outcome and artifacts. An
// artifact that holds one is replaced by a scrubbed copy, and the original
// deleted. A store that fails is tried again under retry. An artifact that
// still cannot be read or rewritten is dropped from the result (and
// deleted), so nothing unscrubbed is published, and OutputError says so.
func scrubResult(ctx context.Context, artifacts storage.Artifacts, retry storage.RetryPolicy, r extension.Result, values []string) extension.Result {
	if len(values) == 0 {
		return r
	}
	r.Outcome.Summary = ScrubString(r.Outcome.Summary, values)
	r.OutputError = ScrubString(r.OutputError, values)
	if b, changed := scrubBytes(r.Outcome.Data.Data, values); changed && json.Valid(b) {
		r.Outcome.Data.Data = b
	} else if changed {
		r.Outcome.Data.Data = nil
	}
	if r.Workspace != nil {
		r.Workspace.Summary = ScrubString(r.Workspace.Summary, values)
		r.Workspace.Dir = ScrubString(r.Workspace.Dir, values)
	}
	if len(r.Artifacts) == 0 {
		return r
	}
	refs := make([]domain.ArtifactRef, 0, len(r.Artifacts))
	data := r.Outcome.Data.Data
	store := &storage.Publisher{Artifacts: artifacts, Retry: retry}
	dropped := 0
	for _, ref := range r.Artifacts {
		if artifacts == nil {
			dropped++ // cannot check it, so it is not published
			continue
		}
		scrubbed, ok := scrubArtifact(ctx, store, ref, values)
		if !ok {
			dropped++
			continue
		}
		refs = append(refs, scrubbed)
		if scrubbed.ID != ref.ID && len(data) > 0 {
			// An outcome that names its artifacts (the shell executor's
			// outputs, say) names the scrubbed copy.
			data = bytes.ReplaceAll(data, []byte(ref.ID), []byte(scrubbed.ID))
		}
	}
	if dropped > 0 {
		lost := fmt.Sprintf("%d of the turn's %d artifacts could not be cleared of secrets, so they were not kept", dropped, len(r.Artifacts))
		if r.OutputError != "" {
			lost = r.OutputError + "; " + lost
		}
		r.OutputError = lost
	}
	r.Artifacts = refs
	r.Outcome.Data.Data = data
	return r
}

func scrubArtifact(ctx context.Context, store *storage.Publisher, ref domain.ArtifactRef, values []string) (domain.ArtifactRef, bool) {
	discard := func() { _ = store.Artifacts.Delete(context.WithoutCancel(ctx), ref) }
	var content []byte
	if err := store.Do(ctx, func() error {
		rc, err := store.Artifacts.Open(ctx, ref)
		if err != nil {
			return err
		}
		defer rc.Close()
		content, err = io.ReadAll(rc)
		return err
	}); err != nil {
		discard()
		return domain.ArtifactRef{}, false
	}
	content, changed := scrubBytes(content, values)
	if !changed {
		return ref, true
	}
	scrubbed, err := store.Publish(ctx, ref.ID, ref.MediaType, func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(content)), nil })
	discard()
	return scrubbed, err == nil
}
