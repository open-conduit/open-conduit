package integration_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/client"
	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/internal/management"
)

// operatorWith is a client for a new operator holding role daemon-wide.
func operatorWith(t *testing.T, h *managementHarness, role string) *client.Client {
	t.Helper()
	issued, err := h.operatorClient().AddOperator(context.Background(), "op-"+role, role)
	if err != nil {
		t.Fatal(err)
	}
	c, err := client.New(h.endpoint, issued.Token)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// TestManagementConfigCandidateTextNeedsAdmin checks that everyone who can
// read what a Work proposes gets every change, its state and the actions that
// decide it, and whether it is ready to apply, and that only an admin, who
// can apply it, gets the config's text and hash.
func TestManagementConfigCandidateTextNeedsAdmin(t *testing.T) {
	h := newManagementHarnessWith(t, grantsConfig, nil)
	ctx := context.Background()
	owner := h.operatorClient()
	created, err := owner.CreateWork(ctx, client.WorkRequest{ScopeID: "team-a", Kind: "manual.task", Binding: "run"}, "make-a")
	if err != nil {
		t.Fatal(err)
	}
	const text = `{"secret_refs": {"token": "cmd:vault read token"}}`
	proposed := management.ConfigCandidate{Text: []byte(text), Hash: "h-1", BaseGeneration: "1", ApproveAll: "approve_all", Validate: "validate", Changes: []extension.CandidateChange{
		{ID: "c1", Op: "replace", Pointer: "/scopes/team-a/name", State: "approved", Before: json.RawMessage(`"team-a"`), After: json.RawMessage(`"Team A"`), Reject: "reject_c1"},
		{ID: "c2", Op: "remove", Pointer: "/scopes/team-b", State: "proposed", Approve: "approve_c2", Reject: "reject_c2"},
	}}
	h.candidate = func(domain.Work) management.ConfigCandidate { return proposed }
	read := func(c *client.Client) (client.ConfigCandidate, string) {
		t.Helper()
		var raw json.RawMessage
		if err := c.Do(ctx, "GET", "work/"+strings.ReplaceAll(created.Work.ID, "/", "%2F")+"/config-candidate", nil, nil, "", &raw); err != nil {
			t.Fatal(err)
		}
		var out client.ConfigCandidate
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatal(err)
		}
		return out, string(raw)
	}
	roles := map[string]*client.Client{}
	for _, role := range []string{"view", "operate", "configure", "admin"} {
		roles[role] = operatorWith(t, h, role)
	}
	for role, c := range roles {
		got, raw := read(c)
		if !got.Ready || got.BaseGeneration != "1" || got.ApproveAll != "approve_all" || got.Validate != "validate" || len(got.Changes) != 2 ||
			got.Changes[0].State != "approved" || string(got.Changes[0].After) != `"Team A"` || got.Changes[0].Reject != "reject_c1" || got.Changes[1].Approve != "approve_c2" {
			t.Errorf("%s: the proposal is incomplete: %s", role, raw)
		}
		if role == "admin" {
			if got.ConfigText != text || got.CandidateHash != "h-1" {
				t.Errorf("admin: no config to apply: %s", raw)
			}
			continue
		}
		for _, private := range []string{"config_text", "candidate_hash", "cmd:vault", "h-1"} {
			if strings.Contains(raw, private) {
				t.Errorf("%s was given %s: %s", role, private, raw)
			}
		}
	}

	// With nothing approved, or changes that don't validate, nobody is told
	// there is a config to apply.
	proposed.Text, proposed.Hash = nil, ""
	for role, c := range roles {
		if got, raw := read(c); got.Ready || got.ConfigText != "" || got.CandidateHash != "" || len(got.Changes) != 2 {
			t.Errorf("%s: nothing to apply: %s", role, raw)
		}
	}
}
