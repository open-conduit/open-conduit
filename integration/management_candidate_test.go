package integration_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/client"
	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/internal/config"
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

// TestManagementConfigCandidateWithANewFolder checks that a proposal to
// include a new folder, which its package validated without reading it, is
// applied by an admin with the folder's scopes, and that one whose folder is
// at fault is refused with what is wrong in it.
func TestManagementConfigCandidateWithANewFolder(t *testing.T) {
	root := t.TempDir()
	including := func(name, fragment string) []byte {
		t.Helper()
		file := filepath.Join(root, name, config.FragmentFile)
		if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte(fragment), 0o600); err != nil {
			t.Fatal(err)
		}
		return []byte(strings.Replace(grantsConfig, `"connections": [],`, `"connections": [], "includes": [{"path": "`+filepath.Join(root, name)+`", "parent": "team-a"}],`, 1))
	}
	h := newManagementHarnessWith(t, grantsConfig, nil)
	ctx := context.Background()
	created, err := h.operatorClient().CreateWork(ctx, client.WorkRequest{ScopeID: "team-a", Kind: "manual.task", Binding: "run"}, "make-a")
	if err != nil {
		t.Fatal(err)
	}
	var text []byte
	h.candidate = func(domain.Work) management.ConfigCandidate {
		s, skipped, err := h.configs.ValidateProposed(text)
		if err != nil || len(skipped) != 1 {
			t.Errorf("the package's validation: skipped %v, %v", skipped, err)
			return management.ConfigCandidate{}
		}
		return management.ConfigCandidate{Text: text, Hash: s.FileHash, BaseGeneration: "1"}
	}
	admin := operatorWith(t, h, "admin")
	apply := func(key string, proposed []byte) error {
		t.Helper()
		text = proposed
		c, err := admin.WorkConfigCandidate(ctx, created.Work.ID)
		if err != nil || !c.Ready {
			t.Fatalf("candidate: %+v %v", c, err)
		}
		_, err = admin.ApplyConfigText(ctx, []byte(c.ConfigText), c.CandidateHash, c.BaseGeneration, key)
		return err
	}
	var api *client.Error
	if err := apply("apply-broken", including("broken", "not a fragment")); !errors.As(err, &api) || api.Code != "invalid_config" || len(api.Details) == 0 || !strings.HasPrefix(api.Details[0].Path, "includes/0") {
		t.Errorf("applying a broken folder: %v, want its diagnostics", err)
	}
	if err := apply("apply-good", including("good", string(teamFragment("added")))); err != nil {
		t.Fatalf("applying a new folder: %v", err)
	}
	if s, err := admin.Scope(ctx, "added"); err != nil || s.Name != "added" {
		t.Errorf("the folder's scope: %+v %v", s, err)
	}
}
