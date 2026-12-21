package extension

import (
	"context"
	"encoding/json"

	"github.com/open-conduit/open-conduit/domain"
)

// Candidate is a configuration an extension's Work proposes, and the
// changes it is made of, for the operator to review (issue #242). Core
// draws the review: each change's before and after, approve and reject,
// and Apply. The decisions are the extension's own actions on the Work,
// named here, so each one is still a core.action Event it reads back; Apply
// is core's alone.
//
// Handle is the host's handle on the config file text with every approved
// change made (inproc.ConfigHost), BaseGeneration the generation it is
// based on and Hash its hash. The host serves the text to the operator,
// who applies it with POST /config/apply (config_text, expected_generation,
// candidate_hash); nothing else can. Handle is empty while nothing is
// approved: there is nothing to apply yet.
type Candidate struct {
	Handle         string
	BaseGeneration string
	Hash           string
	// Changes are every change proposed on the Work, in proposal order.
	Changes []CandidateChange
	// ApproveAll and Validate are the action IDs that approve every open
	// change and validate the approved ones, when offered now.
	ApproveAll, Validate string
}

// Change states core knows: a change waiting on the operator, and one
// approved and waiting to be applied. Others (rejected, withdrawn, applied)
// are shown as they are.
const (
	ChangeProposed = "proposed"
	ChangeApproved = "approved"
)

// CandidateChange is one thing the operator decides: an edit at a JSON
// pointer of the config file, or several made together, with its reason and
// its problems. Title says what it does in the operator's words, and Why
// why. Approve and Reject are the action IDs that decide it, every edit at
// once, when offered now; Reject takes an optional reason as input.
//
// A change of one edit gives it as Op, Pointer, Before and After. One of
// several gives them as Edits and leaves those empty, and its package
// declares the manifest's candidate_edits: a host too old to draw Edits
// refuses the package, rather than offer Approve on a change it can't show.
type CandidateChange struct {
	ID, Op, Pointer, State, Title, Why string
	Before, After                      json.RawMessage
	Edits                              []CandidateEdit
	Problems                           []string
	Approve, Reject                    string
}

// CandidateEdit is one edit of a change: an op at a JSON pointer of the
// config file, with the redacted value before and after (nil when there is
// none: an add, a remove).
type CandidateEdit struct {
	Op, Pointer   string
	Before, After json.RawMessage
}

// AllEdits are the change's edits, however it gives them.
func (c CandidateChange) AllEdits() []CandidateEdit {
	if len(c.Edits) > 0 {
		return c.Edits
	}
	return []CandidateEdit{{Op: c.Op, Pointer: c.Pointer, Before: c.Before, After: c.After}}
}

// ConfigCandidate is implemented by an extension whose Work proposes
// configuration (setup's change sets). GET /work/{id}/config-candidate, an
// operator-class read, serves it. A Work with no changes is
// storage.ErrNotFound.
type ConfigCandidate interface {
	ConfigCandidate(ctx context.Context, w domain.Work) (Candidate, error)
}
