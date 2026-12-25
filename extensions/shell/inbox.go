package shell

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
)

// The inbox is the shell executor's inject channel (04-02, the generic inject
// acknowledgement). A segment's run directory holds inbox/, named to the
// process as OS_INBOX. Inject writes each accepted Event there as
// <order>-<id digest>.json (the OS_INPUT_FILE event shape). The process takes
// input in by reading the inbox and acknowledging each event it read with
// inbox/consumed/<id digest> (the `os inbox` command does both). The result
// reports acknowledged events, and only those core put in the inbox, as
// Result.ConsumedInputs. The inbox lives on disk, so an adopted process keeps
// receiving input; once the result is recorded nothing more is accepted.
//
// The inbox is the run's to change, so the host keeps its own copy in the
// segment's records: what it delivered, which it alone goes by, and each
// acknowledgement as it sees it, so one the run removes later still counts.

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
	name := fmt.Sprintf("%06d-%s.json", len(entries)+1, digest)
	for _, entry := range entries {
		if entryDigest(entry) != digest {
			continue
		}
		// A retried dispatch of the same Event. It is delivered again only
		// where the first may not have been.
		if rn.acknowledged(digest) || exists(filepath.Join(rn.dir, inboxDir, entry)) {
			return nil
		}
		name = entry
	}
	data, err := json.Marshal(toInput(ev))
	if err != nil {
		return err
	}
	if rn.records != rn.dir {
		if err := writeFile(filepath.Join(kept, name), data); err != nil {
			return err
		}
	}
	if err := deliver(rn.dir, inboxDir+"/"+name, data); err != nil {
		return err
	}
	select {
	case rn.injected <- struct{}{}:
	default:
	}
	return nil
}

// TakenIn implements extension.IntakeExecutor: the delivered
// Events the process has acknowledged so far.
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
	taken, _ := rn.inbox()
	return taken, nil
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

// inbox is what the process has done with the events delivered to it: those it
// acknowledged, in delivery order, which are the proof for a finishing
// segment, and how many it hasn't. An acknowledgement for anything not
// delivered is ignored.
func (rn *run) inbox() (taken []domain.ID, waiting int) {
	kept := filepath.Join(rn.records, inboxDir)
	names, err := inboxEntries(kept)
	if err != nil {
		return nil, 0
	}
	for _, name := range names {
		digest := entryDigest(name)
		var ev inputEvent
		if readJSON(filepath.Join(kept, name), &ev) != nil || ev.ID == "" || eventDigest(domain.ID(ev.ID)) != digest {
			continue
		}
		if rn.acknowledged(digest) {
			taken = append(taken, domain.ID(ev.ID))
		} else {
			waiting++
		}
	}
	return taken, waiting
}

// acknowledged reports whether the process has acknowledged the delivered
// Event with digest, recording it the first time it is seen.
func (rn *run) acknowledged(digest string) bool {
	noted := filepath.Join(rn.records, inboxDir, "consumed", digest)
	if rn.records != rn.dir && exists(noted) {
		return true
	}
	f, err := extension.OpenWorkspaceFile(beneath(rn.dir, inboxDir+"/consumed/"+digest))
	if err != nil {
		return false
	}
	f.Close()
	if rn.records != rn.dir {
		_ = writeFile(noted, nil)
	}
	return true
}
