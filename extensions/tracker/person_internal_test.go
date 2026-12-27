package tracker

import (
	"context"
	"encoding/json"
	"testing"
	"time"
)

// plainService is a Service whose issues have no history.
type plainService struct{ Service }

func (plainService) Account(context.Context) (string, error)          { return "bot", nil }
func (plainService) History(context.Context, string) (History, error) { return History{}, nil }

// TestWhoOpenedAnIssueIsNoNewVersion (#1933): an issue says who asked for its
// Work, and is still the observation it was before it did, so an upgrade hands
// no open issue to its Work again. Anything else it says is a new version.
func TestWhoOpenedAnIssueIsNoNewVersion(t *testing.T) {
	at := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	observe := func(i Issue) (string, IssuePayload) {
		t.Helper()
		n := newNormalizer(Settings{Type: "acme", Namespace: "acme/eng"}, plainService{}, at, nil)
		o, err := n.issueObservation(context.Background(), i)
		if err != nil {
			t.Fatal(err)
		}
		var p IssuePayload
		if err := json.Unmarshal(o.Event.Data.Data, &p); err != nil {
			t.Fatal(err)
		}
		return string(o.Event.ID) + " " + o.Version, p
	}
	issue := Issue{Key: "ENG-1", Title: "Header wobbles", Open: true, Author: "Ada", AuthorID: "u-1", CreatedAt: at}
	before, none := observe(issue)
	issue.PersonID = "u-1"
	after, said := observe(issue)
	if none.PersonID != "" || said.PersonID != "u-1" {
		t.Fatalf("says %q opened it, then %q", none.PersonID, said.PersonID)
	}
	if before != after {
		t.Errorf("saying who opened it made it another observation: %s, then %s", before, after)
	}
	issue.Title = "Footer wobbles"
	if renamed, _ := observe(issue); renamed == after {
		t.Error("a new title made no new version")
	}
}
