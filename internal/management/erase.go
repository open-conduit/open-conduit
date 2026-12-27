package management

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/internal/runtime"
	"github.com/open-conduit/open-conduit/storage"
)

// WorkEraser erases what a piece of ended Work holds.
type WorkEraser interface {
	// EraseWork records that the Work is to be erased, for by, with record in
	// the same transaction, starts it and waits a short while for it to be
	// done. The erasure it returns may still be going, and goes on by itself.
	// It refuses as runtime.Scheduler's RequestErasure does.
	EraseWork(ctx context.Context, work domain.ID, by string, shared bool, record func(storage.Tx) error) (runtime.Erasure, error)
}

// wireErased says who erased a record's words, and when. The record stays.
type wireErased struct {
	By string `json:"by"`
	At string `json:"at"`
}

func toErased(e *domain.Erasure) *wireErased {
	if e == nil {
		return nil
	}
	return &wireErased{By: e.By, At: ts(e.At)}
}

// The states of an erasure.
const (
	erasureGoing = "erasing"
	erasureDone  = "erased"
)

// wireErasure is how a Work's erasure stands: "erasing" until everything the
// daemon held for it has gone, then "erased". Waiting is what the last pass
// was held up by, as codes; the daemon tries again by itself.
type wireErasure struct {
	State   string   `json:"state"`
	By      string   `json:"by"`
	At      string   `json:"at"`
	DoneAt  string   `json:"done_at,omitempty"`
	Waiting []string `json:"waiting,omitempty"`
}

func toErasure(e runtime.Erasure) wireErasure {
	out := wireErasure{State: erasureGoing, By: e.By.By, At: ts(e.By.At), DoneAt: ts(e.DoneAt), Waiting: e.Waiting}
	if !e.DoneAt.IsZero() {
		out.State = erasureDone
	}
	return out
}

// wireErasedWork is POST /work/{id}/erase accepted: how the erasure stands,
// and the running extension packages that don't say they erase what they keep
// of a Work in records of their own.
type wireErasedWork struct {
	WorkID string `json:"work_id"`
	wireErasure
	NotAsked []string `json:"not_asked,omitempty"`
}

// wireEraseWorkRequest is the body of POST /v1/work/{id}/erase.
type wireEraseWorkRequest struct {
	Shared bool `json:"shared" doc:"Erase the Events that other Work holds too. Without it, a Work with any is refused and nothing is erased."`
}

// eraseWork erases what the Work holds. It takes no reason: that would be more
// words kept for good, about what was to go.
func (s *Server) eraseWork(c *call, in *wireEraseWorkRequest) (int, *wireErasedWork, error) {
	if err := c.decode(); err != nil {
		return 0, nil, err
	}
	if s.o.Eraser == nil {
		return 0, nil, fail(503, "erase_unavailable", "this daemon can't erase Work")
	}
	if in.Shared {
		c.note("shared", "true")
	}
	work := domain.ID(c.params[0])
	e, err := s.o.Eraser.EraseWork(c.ctx, work, c.who.actor(), in.Shared, func(tx storage.Tx) error { return s.auditInTx(tx, c) })
	if err != nil {
		return 0, nil, eraseRefusal(work, err)
	}
	out := &wireErasedWork{WorkID: c.params[0], wireErasure: toErasure(e), NotAsked: e.Absent}
	if out.State == erasureDone {
		return 200, out, nil
	}
	return 202, out, nil
}

// sharersNamed is how many of the other Work a refusal names.
const sharersNamed = 10

// eraseRefusal says what to do about an erasure that was refused.
func eraseRefusal(work domain.ID, err error) error {
	var shared *runtime.ErasureSharedError
	var archive *runtime.ErasureArchiveError
	switch {
	case errors.Is(err, runtime.ErrWorkNotEnded):
		return fail(409, "work_not_ended", fmt.Sprintf("the Work hasn't ended, so its agent may still hold the words. Cancel it first, with: open-conduit work cancel %s", work))
	case errors.As(err, &shared):
		names := make([]string, 0, sharersNamed)
		for _, id := range shared.Works[:min(len(shared.Works), sharersNamed)] {
			names = append(names, string(id))
		}
		more := ""
		if n := len(shared.Works) - len(names); n > 0 {
			more = fmt.Sprintf(" and %d more", n)
		}
		events := "1 of its Events is"
		if shared.Events != 1 {
			events = fmt.Sprintf("%d of its Events are", shared.Events)
		}
		return fail(409, "events_shared", fmt.Sprintf("%s also held by other Work: %s%s. Nothing was erased. To erase what that Work holds of them too, ask again with --shared (\"shared\": true)", events, strings.Join(names, ", "), more))
	case errors.As(err, &archive):
		return fail(409, "archive_cannot_erase", fmt.Sprintf("the event archive %q can't erase what it holds, and it may hold Events of this Work. Nothing was erased", archive.Archive))
	}
	return err
}

// EraseReplays deletes the answers kept to replay to a repeated request that
// name one of ids (the Work, its attempts and its Events), and those of the
// routes that act on the Work.
func (s *Server) EraseReplays(ctx context.Context, work domain.ID, ids []string) error {
	marks := make([]string, 0, len(ids))
	for _, id := range ids {
		quoted, err := json.Marshal(id)
		if err != nil {
			return err
		}
		marks = append(marks, string(quoted))
	}
	mentions := func(value []byte) (bool, error) {
		var r idemRecord
		if err := json.Unmarshal(value, &r); err != nil {
			return false, err
		}
		body := string(r.Body)
		return r.Work == work || slices.ContainsFunc(marks, func(mark string) bool { return strings.Contains(body, mark) }), nil
	}
	_, err := s.deleteReplays(ctx, replayPage, context.Context.Err, mentions)
	return err
}

// replayPage is how many records one transaction of EraseReplays deletes.
const replayPage = 100
