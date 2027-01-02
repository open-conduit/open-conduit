package bitbucket_test

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/extensions/bitbucket"
	"github.com/open-conduit/open-conduit/storage"
)

// workStore is a store that holds one Work.
type workStore struct {
	w domain.Work
	// entry is its scope's entry config, "" for none.
	entry string
}

type workTx struct {
	storage.Tx
	workStore
}

func (s workStore) Transact(_ context.Context, _ storage.Guard, f func(storage.Tx) error) error {
	return f(workTx{workStore: s})
}

func (t workTx) Scope(id domain.ID) (domain.Scope, error) {
	if t.entry == "" {
		return domain.Scope{ID: id}, nil
	}
	return scopeOf(t.entry), nil
}

func (t workTx) Work(id domain.ID) (domain.Work, error) {
	if id != t.w.ID {
		return domain.Work{}, storage.ErrNotFound
	}
	return t.w, nil
}

// Bitbucket's search for PROJ-1 also finds a PR that mentions PROJ-12, and
// one of another issue's that only mentions PROJ-1. Neither is this Work's:
// checks without a number never reports it, and pr.list leaves it out.
func TestToolsKeepToTheWorksOwnPulls(t *testing.T) {
	f, c, s := newEnv(t)
	work := domain.Work{ID: "w1", ScopeID: "proj", CorrelationKeys: []domain.CorrelationKey{{Source: "jira/acme/proj", ExternalID: "issue/PROJ-1"}}}
	tools, err := bitbucket.NewTools(bitbucket.ToolsOptions{Store: workStore{w: work}, Now: f.Now,
		Sources: func() []bitbucket.Source { return []bitbucket.Source{{Settings: s, Client: c}} }})
	if err != nil {
		t.Fatal(err)
	}
	call := func(op, input string, out any) error {
		t.Helper()
		for _, o := range tools.Registration().Operations {
			if o.Name != op {
				continue
			}
			got, err := o.Handler(context.Background(), extension.Authority{ScopeID: "proj", WorkID: "w1"}, domain.Payload{Data: json.RawMessage(input)})
			if err != nil {
				return err
			}
			return json.Unmarshal(got.Data, out)
		}
		t.Fatalf("no operation %s", op)
		return nil
	}

	f.AddPR(2, "Another fix", "feature", "bbb2222abc").Description = "Refs PROJ-12"
	f.AddPR(3, "Third fix", "agent/issue/PROJ-3", "ccc3333abc").Description = "Follows PROJ-1"
	f.SetStatus("bbb2222abc", "build", "SUCCESSFUL", "https://ci/2")
	f.SetStatus("ccc3333abc", "build", "SUCCESSFUL", "https://ci/3")
	var checks bitbucket.ChecksPayload
	var refused *extension.OperationError
	if err := call(bitbucket.OpChecks, `{}`, &checks); !errors.As(err, &refused) || refused.Code != "no_pull" {
		t.Fatalf("checks with no PR of its own: %+v %v", checks, err)
	}

	f.AddPR(1, "Fix it", "agent/issue/PROJ-1", "aaa1111abc")
	f.SetStatus("aaa1111abc", "build", "FAILED", "https://ci/1")
	if err := call(bitbucket.OpChecks, `{}`, &checks); err != nil || checks.Number != 1 || len(checks.Failed) != 1 {
		t.Fatalf("checks %+v %v", checks, err)
	}
	var list struct {
		Pulls []struct {
			Number int `json:"number"`
		} `json:"pulls"`
	}
	if err := call(bitbucket.OpPRList, `{}`, &list); err != nil || len(list.Pulls) != 1 || list.Pulls[0].Number != 1 {
		t.Fatalf("list %+v %v", list, err)
	}
}
