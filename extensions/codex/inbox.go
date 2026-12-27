package codex

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
)

// The inbox is the codex executor's inject channel (the generic inject
// acknowledgement). `codex exec` takes no input once a turn has started,
// so an injected Event becomes a follow-up turn on the same thread within
// the same segment. A segment's run directory holds inbox/. Inject writes
// each accepted Event there as <order>-<id digest>.json, and beside it the
// event as the follow-up turn is told it (<order>-<id digest>.md), in the words
// of the extension that owns it, which no driver can ask. When a turn ends,
// the segment driver reads what is pending, says on its output that it is
// taken, starts `codex exec resume` with it and, once
// that turn has run, says it is consumed, unless the turn failed before it
// started (codex missing, or signed out), when the thread never had them.
// The inbox lives on disk, so an adopted segment keeps receiving input; once
// the result is recorded nothing more is accepted.
//
// The host goes by its own copy of what it delivered, in the segment's
// records (as does a driver that isn't confined, for the words), and by the
// driver's output: the result reports the Events consumed,
// and only those core put in the inbox, as Result.ConsumedInputs. A confined
// run may read its inbox and not write it, so no turn takes away what the next
// is to be given.

const inboxDir = "inbox"

func eventDigest(id domain.ID) string {
	sum := sha256.Sum256([]byte(id))
	return hex.EncodeToString(sum[:12])
}

// Inject delivers an accepted Event to the running segment's inbox. Success
// means the file is durably in the inbox, not that the process read it.
func (e *Executor) Inject(ctx context.Context, id domain.ID, ev domain.Event) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if ev.ID == "" {
		return extension.ErrInvalid
	}
	e.mu.Lock()
	rn := e.runs[id]
	e.mu.Unlock()
	if rn == nil {
		return extension.ErrNotAccepting
	}
	// The words are asked for before the lock, which the result waits for. An
	// Event whose Inject is given up on is delivered by its retry instead.
	text := rn.words(ctx, ev)
	if err := ctx.Err(); err != nil {
		return err
	}
	// The finalize lock orders every delivery before or after the result.
	unlock, err := lockFile(filepath.Join(rn.records, "finalize.lock"))
	if err != nil {
		return err
	}
	defer unlock()
	if _, ok, err := readResult(rn.records); err != nil {
		return err
	} else if ok {
		return extension.ErrNotAccepting
	}
	kept := filepath.Join(rn.records, inboxDir)
	entries, err := inboxEntries(kept)
	if err != nil {
		return err
	}
	digest := eventDigest(ev.ID)
	name := fmt.Sprintf("%06d-%s", len(entries)+1, digest)
	for _, entry := range entries {
		if entryDigest(entry) != digest {
			continue
		}
		// A retried dispatch of the same Event. It is delivered again only
		// where the first may not have been.
		if exists(filepath.Join(rn.dir, inboxDir, entry)) {
			return nil
		}
		name = strings.TrimSuffix(entry, ".json")
	}
	data, err := json.Marshal(toInput(ev))
	if err != nil {
		return err
	}
	if !rn.older() {
		if err := writeFile(filepath.Join(kept, name+".md"), []byte(text)); err != nil {
			return err
		}
		if err := writeFile(filepath.Join(kept, name+".json"), data); err != nil {
			return err
		}
	}
	// The event as the follow-up turn shows it goes first, for a driver
	// that can't render it (a container's): an entry is delivered once its
	// .json is there.
	if err := deliver(rn.dir, inboxDir+"/"+name+".md", []byte(text)); err != nil {
		return err
	}
	return deliver(rn.dir, inboxDir+"/"+name+".json", data)
}

// words is an injected Event as the follow-up turn is told it.
func (rn *run) words(ctx context.Context, ev domain.Event) string {
	rn.mu.Lock()
	own := rn.render
	rn.mu.Unlock()
	return extension.RenderInputs(ctx, own, []domain.Event{ev})
}

// TakenIn implements extension.IntakeExecutor: the delivered
// Events a follow-up turn has carried so far, including the one running.
func (e *Executor) TakenIn(ctx context.Context, id domain.ID) ([]domain.ID, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	e.mu.Lock()
	rn := e.runs[id]
	e.mu.Unlock()
	if rn == nil {
		return nil, nil
	}
	taken, consumed := rn.marks()
	return eventIDs(rn.delivered(taken, consumed)), nil
}

// inboxEntries lists delivered event files in delivery order.
func inboxEntries(dir string) ([]string, error) {
	files, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	var names []string
	for _, f := range files {
		if f.Type().IsRegular() && strings.HasSuffix(f.Name(), ".json") && !strings.HasPrefix(f.Name(), ".") {
			names = append(names, f.Name())
		}
	}
	sort.Strings(names)
	return names, nil
}

// entryDigest is the digest of the Event an entry is of.
func entryDigest(name string) string {
	return name[strings.LastIndex(name, "-")+1 : len(name)-len(".json")]
}

// marks are the digests of the Events the driver says a follow-up turn was
// given, and those one has had.
func (rn *run) marks() (taken, consumed map[string]bool) {
	if !rn.older() {
		return marked(filepath.Join(rn.records, eventsFile))
	}
	read := func(mark string) map[string]bool {
		out := map[string]bool{}
		root, dir := beneath(rn.dir, inboxDir+"/"+mark)
		files, _ := extension.ReadWorkspaceDir(root, dir, maxMarks)
		for _, f := range files {
			out[f.Name()] = true
		}
		return out
	}
	return read("taken"), read("consumed")
}

// maxMarks is the most an older version's segment is read of what its driver
// did with injected Events.
const maxMarks = 10000

// consumed is the proof for a finishing segment: the delivered events a
// follow-up turn has had, in delivery order. A mark for anything not
// delivered is ignored.
func (rn *run) consumed() []domain.Event {
	_, consumed := rn.marks()
	return rn.delivered(consumed)
}

// delivered are the events put in the inbox that any of marks names, in
// delivery order.
func (rn *run) delivered(marks ...map[string]bool) []domain.Event {
	var out []domain.Event
	for _, entry := range rn.entries(marks...) {
		out = append(out, entry.event)
	}
	return out
}

// told is what a follow-up turn on the events mark names was told of each.
func (rn *run) told(mark map[string]bool) []string {
	var out []string
	for _, entry := range rn.entries(mark) {
		out = append(out, entry.text)
	}
	return out
}

func (rn *run) entries(marks ...map[string]bool) []inboxEntry {
	kept := filepath.Join(rn.records, inboxDir)
	return readInbox(kept, kept, func(digest string) bool {
		return slices.ContainsFunc(marks, func(mark map[string]bool) bool { return mark[digest] })
	})
}

// inboxEntry is an Event in the inbox, and what a follow-up turn is told of it.
type inboxEntry struct {
	event        domain.Event
	digest, text string
}

// readInbox reads the entries of the inbox at dir that want names by their
// digests, in delivery order. Their words are read from the host's copy, kept,
// since a run that may write its own could have a driver that isn't confined
// read any file to it. An entry of a version that kept none has the general
// words that version told it in.
func readInbox(dir, kept string, want func(digest string) bool) []inboxEntry {
	names, err := inboxEntries(dir)
	if err != nil {
		return nil
	}
	var out []inboxEntry
	for _, name := range names {
		digest := entryDigest(name)
		if !want(digest) {
			continue
		}
		var in inputEvent
		if readJSON(filepath.Join(dir, name), &in) != nil || in.ID == "" || eventDigest(domain.ID(in.ID)) != digest {
			continue
		}
		entry := inboxEntry{event: in.event(), digest: digest}
		if text, err := os.ReadFile(filepath.Join(kept, strings.TrimSuffix(name, ".json")+".md")); err == nil {
			entry.text = string(text)
		} else {
			entry.text = extension.RenderEvent(context.Background(), nil, entry.event)
		}
		out = append(out, entry)
	}
	return out
}

func eventIDs(events []domain.Event) []domain.ID {
	var out []domain.ID
	for _, ev := range events {
		out = append(out, ev.ID)
	}
	return out
}

type inputEvent struct {
	ID             string                 `json:"id"`
	Type           string                 `json:"type"`
	Source         string                 `json:"source"`
	DeliveryID     string                 `json:"delivery_id"`
	OccurredAt     time.Time              `json:"occurred_at"`
	CorrelationKey *domain.CorrelationKey `json:"correlation_key,omitempty"`
	CausationID    string                 `json:"causation_id,omitempty"`
	Data           *inputPayload          `json:"data,omitempty"`
}
type inputPayload struct {
	Schema string          `json:"schema,omitempty"`
	Data   json.RawMessage `json:"data,omitempty"`
}

func toInput(ev domain.Event) inputEvent {
	out := inputEvent{ID: string(ev.ID), Type: ev.Type, Source: ev.Source, DeliveryID: ev.DeliveryID, OccurredAt: ev.OccurredAt, CorrelationKey: ev.CorrelationKey, CausationID: string(ev.CausationID)}
	if ev.Data.Schema != "" || len(ev.Data.Data) > 0 {
		out.Data = &inputPayload{Schema: ev.Data.Schema, Data: ev.Data.Data}
	}
	return out
}

func (in inputEvent) event() domain.Event {
	ev := domain.Event{ID: domain.ID(in.ID), Type: in.Type, Source: in.Source, DeliveryID: in.DeliveryID, OccurredAt: in.OccurredAt}
	if in.Data != nil {
		ev.Data = domain.Payload{Schema: in.Data.Schema, Data: in.Data.Data}
	}
	return ev
}

// pendingInbox is what the next turn is told of the events in the inbox at dir
// that no turn has had, in delivery order, with their digests. kept is the
// host's copy of the inbox.
func pendingInbox(dir, kept string, had map[string]bool) (texts, digests []string) {
	for _, entry := range readInbox(dir, kept, func(digest string) bool { return !had[digest] }) {
		texts = append(texts, entry.text)
		digests = append(digests, entry.digest)
	}
	return texts, digests
}
