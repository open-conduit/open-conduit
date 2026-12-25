package runtime

import (
	"errors"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/storage"
)

// A wait or an outcome releases the authority of the run that declares it, so
// a caller whose answer was lost (the daemon stopped between the two) could
// only be told its authority had gone, as for any other call. It couldn't tell
// that the declaration landed. So the answer is kept in the transaction that
// declares, and that same call made again is given it.

// releasingToolCall is a call as it would be found again if it released the
// authority, taken before anything changes its input.
type releasingToolCall struct {
	record toolbeltReplay
	// keep is false for a call whose own answer is never kept (a credential's).
	keep bool
}

// maxKeptAnswer bounds the output kept with a declaration, which must not be
// what stops the declaration from being recorded.
const maxKeptAnswer = 64 << 10

func releasingCall(execution domain.ID, requestID string, c extension.ToolCall) releasingToolCall {
	// The host makes a wait's timeout a time of day, which differs at each
	// try, so it is no part of the hash.
	timed := c.Wait != nil && c.Wait.Timeout != nil
	if timed {
		w := *c.Wait
		w.Timeout, c.Wait = nil, &w
	}
	return releasingToolCall{record: toolbeltReplay{Hash: requestHash(c), Execution: execution, Operation: c.Operation, RequestID: requestID, Timed: timed}}
}

func releasedKey(execution domain.ID) string { return identity(string(execution), "released") }

// putInTx keeps the call's answer, in the transaction that declares.
func (r releasingToolCall) putInTx(tx storage.Tx, out extension.ToolResult, now time.Time) error {
	if !r.keep || len(out.Output.Data) > maxKeptAnswer {
		return nil
	}
	r.record.Result, r.record.At = out, now
	return putJSON(tx, requestNamespace, releasedKey(r.record.Execution), r.record)
}

// repeatInTx is the kept answer when this call is the one that made the
// segment's declaration, made again: the same operation with the same input. A
// wait with a timeout is the same only under the same request ID, because the
// two timeouts can't be compared. Any other call gets refusal.
func (r releasingToolCall) repeatInTx(tx storage.Tx, state AttemptState, refusal error) (*toolbeltReplay, error) {
	var was toolbeltReplay
	err := getJSON(tx, requestNamespace, releasedKey(r.record.Execution), &was)
	if errors.Is(err, storage.ErrNotFound) {
		return nil, refusal
	}
	if err != nil {
		return nil, err
	}
	d := state.Declaration
	// An execution can park more than once: the record must be this
	// declaration's, not an earlier segment's.
	current := d != nil && (d.Wait == nil && was.Result.Wait == nil || d.Wait != nil && was.Result.Wait != nil && d.Wait.ID == was.Result.Wait.ID)
	if !current || was.Operation != r.record.Operation {
		return nil, refusal
	}
	sameID := was.RequestID != "" && was.RequestID == r.record.RequestID
	if was.Hash != r.record.Hash || was.Timed != r.record.Timed {
		if sameID {
			return nil, ErrRequestConflict
		}
		return nil, refusal
	}
	if was.Timed && !sameID {
		return nil, refusal
	}
	return &was, nil
}

// interrupted refuses a call made again that may have been carried out the
// first time, where doing it twice would show.
func interrupted(operation string) error {
	return &extension.OperationError{Code: extension.CodeCallInterrupted, Message: "Open Conduit stopped while it was carrying out " + operation + ", and can't tell whether it finished. " +
		"It is running again now, and nothing about the call was refused. If the call only reads, make it again. If it changes something, look first at whether that was done, and make it again only if it wasn't"}
}
