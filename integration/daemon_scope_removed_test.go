package integration_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	gh "github.com/open-conduit/open-conduit/extensions/github"
	"github.com/open-conduit/open-conduit/extensions/github/githubtest"
)

// scopeRemovedConfig has a GitHub entry for the same repository in each
// named scope, so the GitHub package keeps running when one is removed. An
// entry's namespace is named after its scope, or after another one given as
// "<scope>=<other>". A scope given as "<scope>=" has no entry.
func scopeRemovedConfig(apiURL string, ids ...string) []byte {
	ops := []string{"read_context", "declare_outcome"}
	script := `os outcome completed --summary fixed --schema core.turn.v1 --data '{"status":"done"}' --request-id done >/dev/null`
	scopes := []any{}
	for _, id := range ids {
		id, ns, named := strings.Cut(id, "=")
		if !named {
			ns = id
		}
		scope := map[string]any{
			"id": id, "name": id,
			"authorization": map[string]any{"connections": []string{"github"}, "operations": ops, "read_scopes": []any{}},
			"bindings": []any{map[string]any{"name": "run", "executor": "shell", "requires": map[string]any{"toolbelt": "cli"}, "operations": ops,
				"secret_names": []any{}, "config": map[string]any{"command": script}}},
			"routes": []any{map[string]any{"name": "issues", "handler": "github", "binding": "run", "active_policy": "queue", "config": map[string]any{}}},
			"extensions": []any{map[string]any{"name": "widgets", "type": "github", "connection": "github", "secret_names": []any{},
				"config": map[string]any{"namespace": "github/" + ns + "/widgets", "scope": id, "repo": "octo/widgets"}}},
		}
		if ns == "" {
			delete(scope, "extensions")
		}
		scopes = append(scopes, scope)
	}
	b, _ := json.Marshal(map[string]any{"version": 1, "settings": map[string]any{"reconcile_seconds": 3600},
		"connections": []any{map[string]any{"id": "github", "type": "github", "config": map[string]any{"api_url": apiURL},
			"secret_refs": map[string]any{"token": "env:OC_TEST_GITHUB_TOKEN", "webhook_secret": "env:OC_TEST_HOOK_SECRET"}}},
		"scopes": scopes})
	return b
}

// TestDaemonRemovedScopeTakesNoDelivery removes a scope whose package keeps
// running for another scope: a signed delivery to their shared connection
// webhook records no Event in the removed scope and creates no Work there,
// and the remaining scope still takes it.
func TestDaemonRemovedScopeTakesNoDelivery(t *testing.T) {
	// Entries are tried in name order, and the first resolves the shared
	// secret, so the removed scope is exercised on either side of the kept one.
	for _, removed := range []string{"gone", "zgone"} {
		t.Run(removed, func(t *testing.T) { testRemovedScopeTakesNoDelivery(t, removed) })
	}
}

func testRemovedScopeTakesNoDelivery(t *testing.T, removed string) {
	fake := githubtest.New("octo/widgets", "tok")
	defer fake.Close()
	t.Setenv("OC_TEST_GITHUB_TOKEN", "tok")
	t.Setenv("OC_TEST_HOOK_SECRET", "hook-secret")
	d := newDrill(t)
	if err := os.WriteFile(d.config, scopeRemovedConfig(fake.URL, "kept", removed), 0o600); err != nil {
		t.Fatal(err)
	}
	d.extra = []string{"--webhook-addr", "127.0.0.1:0"}
	d.start("")
	ctx := context.Background()
	var addr string
	d.until("webhooks listening", 30*time.Second, func() bool {
		r, err := d.c.Doctor(ctx, false)
		if err != nil {
			return false
		}
		m := listenerAddr.FindStringSubmatch(check(r, "webhooks").Detail)
		if m == nil {
			return false
		}
		addr = m[1]
		return strings.Count(strings.Join(check(r, "reconcile_lag").Items, " "), ": reconciled") == 2
	})
	post := func(guid string, body []byte) int {
		t.Helper()
		req, _ := http.NewRequest(http.MethodPost, "http://"+addr+"/github/github", bytes.NewReader(body))
		req.Header = githubtest.Sign("hook-secret", "issues", guid, body)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		return res.StatusCode
	}
	works := func(scope string) int {
		page, err := d.c.Works(ctx, url.Values{"scope_id": {scope}, "limit": {"200"}})
		if err != nil {
			t.Fatal(err)
		}
		return len(page.Items)
	}

	current, err := d.c.Config(ctx)
	if err != nil {
		t.Fatal(err)
	}
	next := scopeRemovedConfig(fake.URL, "kept")
	v, err := d.c.ValidateConfig(ctx, json.RawMessage(next))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = d.c.ApplyConfigText(ctx, next, v.CandidateHash, current.Generation, "remove-gone"); err != nil {
		t.Fatal(err)
	}

	n := fake.OpenIssue("After removal", "", githubtest.User{Login: "alice", Type: "User"}, "agent-ready")
	body := fake.IssuesHook("edited", n)
	if code := post("guid-after", body); code != http.StatusAccepted {
		t.Fatalf("delivery to the connection: %d", code)
	}
	// One delivery reaches both entries in order of name, so once the
	// remaining scope's Work exists the removed scope's has had its chance.
	d.until("the remaining scope's Work", 30*time.Second, func() bool { return works("kept") >= 1 })
	d.until("the delivery's routing", 30*time.Second, func() bool {
		for _, ev := range gateEvents(d.c, url.Values{}) {
			if strings.Contains(ev.DeliveryID, "guid-after") && strings.Contains(ev.Source, "kept") {
				return true
			}
		}
		return false
	})
	for _, ev := range gateEvents(d.c, url.Values{}) {
		if strings.Contains(ev.DeliveryID, "guid-after") && strings.Contains(ev.Source, "/"+removed+"/") {
			t.Errorf("the removed scope recorded an Event: %s from %s", ev.Type, ev.Source)
		}
	}
	if got := works(removed); got != 0 {
		t.Errorf("the removed scope received %d Work after the generation without it was active", got)
	}
}

// TestDaemonProjectionFollowsAnApply removes a scope with a GitHub entry, and
// moves an entry to another scope under its own namespace, while the package
// keeps running. The host refuses the package a scope the generation doesn't
// have, so an entry kept there would fail every projection pass until a
// restart: the removed entry is let go, the moved one writes to GitHub from
// its new scope, and doctor reports neither as failing (#1284).
func TestDaemonProjectionFollowsAnApply(t *testing.T) {
	for _, tc := range []struct {
		name            string
		before, after   []string
		scope, unlisted string // the scope that takes the issue, and an entry doctor must not list
	}{
		{"removed", []string{"kept", "gone"}, []string{"kept"}, "kept", "github/gone/widgets"},
		{"moved", []string{"old"}, []string{"new=old"}, "new", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := githubtest.New("octo/widgets", "tok")
			defer fake.Close()
			t.Setenv("OC_TEST_GITHUB_TOKEN", "tok")
			t.Setenv("OC_TEST_HOOK_SECRET", "hook-secret")
			d := newDrill(t)
			if err := os.WriteFile(d.config, scopeRemovedConfig(fake.URL, tc.before...), 0o600); err != nil {
				t.Fatal(err)
			}
			d.extra = []string{"--webhook-addr", "127.0.0.1:0"}
			d.start("")
			ctx := context.Background()
			var addr string
			d.until("webhooks listening and every entry reconciled", 30*time.Second, func() bool {
				r, err := d.c.Doctor(ctx, false)
				if err != nil {
					return false
				}
				m := listenerAddr.FindStringSubmatch(check(r, "webhooks").Detail)
				if m == nil {
					return false
				}
				addr = m[1]
				return strings.Count(strings.Join(check(r, "reconcile_lag").Items, " "), ": reconciled") == len(tc.before)
			})

			current, err := d.c.Config(ctx)
			if err != nil {
				t.Fatal(err)
			}
			next := scopeRemovedConfig(fake.URL, tc.after...)
			v, err := d.c.ValidateConfig(ctx, json.RawMessage(next))
			if err != nil {
				t.Fatal(err)
			}
			if _, err = d.c.ApplyConfigText(ctx, next, v.CandidateHash, current.Generation, "apply-"+tc.name); err != nil {
				t.Fatal(err)
			}

			n := fake.OpenIssue("After the apply", "", githubtest.User{Login: "alice", Type: "User"}, "agent-ready")
			body := fake.IssuesHook("edited", n)
			req, _ := http.NewRequest(http.MethodPost, "http://"+addr+"/github/github", bytes.NewReader(body))
			req.Header = githubtest.Sign("hook-secret", "issues", "guid-"+tc.name, body)
			res, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			res.Body.Close()
			if res.StatusCode != http.StatusAccepted {
				t.Fatalf("delivery after the apply: %d", res.StatusCode)
			}
			d.until("the issue's Work in "+tc.scope, 30*time.Second, func() bool {
				page, err := d.c.Works(ctx, url.Values{"scope_id": {tc.scope}, "limit": {"200"}})
				return err == nil && len(page.Items) == 1
			})
			// A pass covers every entry the package holds, so once this one
			// has written to GitHub a leftover entry has had its turn too.
			d.until("the finished notice on the issue", 30*time.Second, func() bool {
				for _, c := range fake.Comments(n) {
					if strings.Contains(c.Body, gh.FinishedNotice) {
						return true
					}
				}
				return false
			})
			r, err := d.c.Doctor(ctx, false)
			if err != nil {
				t.Fatal(err)
			}
			c := check(r, "github")
			items := strings.Join(c.Items, "\n")
			if c.Status != "ok" || strings.Contains(items, "store_failed") {
				t.Errorf("doctor after the apply: %s %s\n%s", c.Status, c.Code, items)
			}
			if tc.unlisted != "" && strings.Contains(items, tc.unlisted) {
				t.Errorf("doctor lists an entry the config no longer names:\n%s", items)
			}
		})
	}
}
