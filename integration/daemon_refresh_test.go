package integration_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/client"
)

// refreshScript is one turn of an agent that asks for the latest version of
// its repository, with a push landing between two of its calls ($OTHER is
// another clone). Each answer is kept under its name. The second turn only
// asks where it is.
const refreshScript = `set -e
ask() { os call resource.refresh > "$OUT/$1.json" 2> "$OUT/$1.err" || true; }
if [ -e "$OUT/turn" ]; then
	ask next-turn
else
	touch "$OUT/turn"
	ask start
	(cd "$OTHER" && echo v3 > a.txt && git commit -qam three && git push -q origin HEAD:main)
	ask behind
	cat a.txt > "$OUT/a-behind"
	git fetch -q origin main
	git merge -q origin/main
	ask moved
	ask settled
	os call resource.refresh --data '{"branch":"main"}' > /dev/null 2> "$OUT/input.err" && exit 1
fi
os outcome handoff --summary asked --request-id "done-$OS_EXECUTION_ID" > /dev/null
`

// TestDaemonRefreshesAWork: an agent asks for the latest version through its
// toolbelt, and the git package, out of process, answers. The Work's version
// follows its files and never gets ahead of them, and the next turn starts
// where this one left it. A run with no resource, and one not granted the
// operation, are refused.
func TestDaemonRefreshesAWork(t *testing.T) {
	d := newDrill(t)
	checkout := workspaceRepo(t, d.root)
	other := filepath.Join(d.root, "other")
	scope := func(id string, ops []string, resource map[string]any) map[string]any {
		out := filepath.Join(d.root, id)
		if err := os.MkdirAll(out, 0o755); err != nil {
			t.Fatal(err)
		}
		command := refreshScript
		if id != "repo" {
			command = "os call resource.refresh > /dev/null 2> \"$OUT/refused.err\"\nos outcome completed --summary asked --request-id done > /dev/null\n"
		}
		binding := map[string]any{"name": "run", "executor": "shell", "requires": map[string]any{"toolbelt": "cli"}, "operations": ops, "secret_names": []any{},
			"config": map[string]any{"command": command, "env": map[string]string{"OUT": out, "OTHER": other,
				"GIT_AUTHOR_NAME": "t", "GIT_AUTHOR_EMAIL": "t@t", "GIT_COMMITTER_NAME": "t", "GIT_COMMITTER_EMAIL": "t@t"}}}
		if resource != nil {
			binding["resource"] = resource
		}
		return map[string]any{"id": id, "name": id, "authorization": map[string]any{"connections": []any{}, "operations": []string{"declare_outcome", "resource.refresh"}, "read_scopes": []any{}},
			"bindings": []any{binding}, "secret_refs": map[string]any{},
			"routes": []any{map[string]any{"name": "incoming", "handler": "manual", "binding": "run", "active_policy": "queue", "config": map[string]any{}}}}
	}
	repo := map[string]any{"provider": "git", "config": map[string]any{"checkout": checkout, "mode": "clone"}}
	both := []string{"declare_outcome", "resource.refresh"}
	raw, _ := json.Marshal(map[string]any{"version": 1, "settings": map[string]any{"retry_delays_seconds": []int{}}, "connections": []any{},
		"scopes": []any{scope("repo", both, repo), scope("none", both, nil), scope("ungranted", []string{"declare_outcome"}, repo)}})
	if err := os.WriteFile(d.config, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	d.start("")
	turn := func(scope, id, wait string) {
		t.Helper()
		if _, err := d.c.SubmitEvent(context.Background(), client.EventRequest{ScopeID: scope, Type: "agent.turn", DeliveryID: id, CorrelationKey: &client.Key{Source: "drill", ExternalID: scope}}, "submit-"+id); err != nil {
			t.Fatal(err)
		}
		d.until(scope+" asked", 60*time.Second, func() bool { _, err := os.Stat(filepath.Join(d.root, scope, wait)); return err == nil })
	}
	first := gitCmd(t, other, "rev-parse", "HEAD")
	turn("repo", "one", "input.err")
	newest := gitCmd(t, other, "rev-parse", "HEAD")
	turn("repo", "two", "next-turn.err")
	type answer struct{ Version, Was, Latest, Next string }
	said := func(name string) (a answer) {
		t.Helper()
		var got answer
		d.until(name+" answered", 30*time.Second, func() bool {
			raw := strings.TrimSpace(readFile(t, filepath.Join(d.root, "repo", name+".json")))
			var out struct {
				Schema string
				Data   answer
			}
			ok := json.Unmarshal([]byte(raw), &out) == nil && out.Schema == "core.resource.refresh.v1"
			got = out.Data
			return ok
		})
		return got
	}
	if first == newest {
		t.Fatal("the turn pushed nothing")
	}
	for name, want := range map[string]answer{
		"start":     {Version: first, Latest: first},
		"behind":    {Version: first, Latest: newest, Next: "Run `git fetch origin main`, then bring it in with `git merge origin/main` or `git rebase origin/main`. Then call `resource.refresh` again, so that your Work moves to it."},
		"moved":     {Version: newest, Was: first, Latest: newest},
		"settled":   {Version: newest, Latest: newest},
		"next-turn": {Version: newest, Latest: newest},
	} {
		if got := said(name); got != want {
			t.Errorf("%s: %+v, want %+v", name, got, want)
		}
	}
	if got := strings.TrimSpace(readFile(t, filepath.Join(d.root, "repo", "a-behind"))); got != "v2" {
		t.Errorf("a.txt is %q after a refresh, want it left alone", got)
	}
	if got := readFile(t, filepath.Join(d.root, "repo", "input.err")); !strings.Contains(got, "takes no input") {
		t.Errorf("an input was answered with %q", got)
	}
	turn("none", "three", "refused.err")
	turn("ungranted", "four", "refused.err")
	for id, want := range map[string]string{"none": "no_resource", "ungranted": "forbidden"} {
		d.until(id+" refused", 30*time.Second, func() bool {
			return strings.Contains(readFile(t, filepath.Join(d.root, id, "refused.err")), want)
		})
	}
	d.handedBack(2)
	var results []string
	for _, r := range d.recordsNamed("resource.refreshed", "") {
		results = append(results, r.Attributes["resource.result"])
	}
	if got := strings.Join(results, " "); got != "latest behind moved latest latest" {
		t.Errorf("the refreshes were recorded as %q", got)
	}
}
