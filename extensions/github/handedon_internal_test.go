package github

import (
	"context"
	"testing"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension/inproc"
	"github.com/open-conduit/open-conduit/storage"
)

// worksTx is a transaction that holds only Work, and counts the reads of it.
type worksTx struct {
	storage.Tx
	works map[domain.ID]domain.Work
	reads int
}

func (t *worksTx) Work(id domain.ID) (domain.Work, error) {
	t.reads++
	w, ok := t.works[id]
	if !ok {
		return domain.Work{}, storage.ErrNotFound
	}
	return w, nil
}

// TestAHandOffWithNoIssueIsLookedUpOnce (#1933): Work whose hand-off began on
// nothing of this entry's has nowhere to say what holds it, so its ancestors are
// read once for each change to it, not on every pass.
func TestAHandOffWithNoIssueIsLookedUpOnce(t *testing.T) {
	p := &Projector{s: live(Settings{Namespace: "github/octo/widgets"}), o: ProjectorOptions{
		Hold: func(context.Context, domain.ID) (inproc.HoldStatus, bool, error) {
			return inproc.HoldStatus{}, false, nil
		}}}
	tx := &worksTx{works: map[domain.ID]domain.Work{
		"thread": {ID: "thread", CorrelationKeys: []domain.CorrelationKey{{Source: "slack/team", ExternalID: "thread/1"}}},
		"issue":  {ID: "issue", CorrelationKeys: []domain.CorrelationKey{{Source: "github/octo/widgets", ExternalID: IssueKey(7, "")}}},
	}}
	task := domain.Work{ID: "task", ParentID: "thread", RequestedBy: "slack:U1", State: domain.WorkReady, Revision: 1}
	look := func(w domain.Work) (bool, int) {
		t.Helper()
		before := tx.reads
		_, ok, err := p.handedOn(tx, w)
		if err != nil {
			t.Fatal(err)
		}
		return ok, tx.reads - before
	}
	for pass, reads := range []int{1, 0, 0} {
		if ok, n := look(task); ok || n != reads {
			t.Errorf("pass %d: found an issue %v, after %d reads, want %d", pass+1, ok, n, reads)
		}
	}
	// A hold changes the Work.
	task.Revision++
	if ok, n := look(task); ok || n != 1 {
		t.Errorf("once it changed: found an issue %v, after %d reads", ok, n)
	}
	// One with an issue is found each time: what holds it is for the host to say.
	task.ID, task.ParentID = "other", "issue"
	for range 2 {
		if ok, n := look(task); !ok || n != 1 {
			t.Errorf("a hand-off from an issue: found it %v, after %d reads", ok, n)
		}
	}
}
