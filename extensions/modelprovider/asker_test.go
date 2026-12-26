package modelprovider

import (
	"testing"

	"github.com/open-conduit/open-conduit/domain"
)

// Only Work with neither a parent nor a route is a person's own: a route's
// Work answers where its Event came from, and a child answers its parent.
func TestAskerOf(t *testing.T) {
	for _, c := range []struct {
		name string
		work domain.Work
		want Asker
	}{
		{"started by hand", domain.Work{Kind: "manual.task"}, AskedByPerson},
		{"started by hand with a kind and key of its own", domain.Work{Kind: "report.weekly", CorrelationKeys: []domain.CorrelationKey{{Source: "crm", ExternalID: "7"}}}, AskedByPerson},
		{"a route's", domain.Work{Kind: "github.issue", Route: "issues"}, AskedByNobody},
		{"a child", domain.Work{Kind: "agent.task", ParentID: "work/1"}, AskedByAgent},
		{"a child of a route's Work", domain.Work{Kind: "agent.task", ParentID: "work/1", Route: "issues"}, AskedByAgent},
	} {
		if got := AskerOf(c.work); got != c.want {
			t.Errorf("%s: asked by %q, want %q", c.name, got, c.want)
		}
	}
}
