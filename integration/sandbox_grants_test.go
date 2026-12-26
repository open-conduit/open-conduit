package integration_test

// A sandbox policy's write entries (#1807): each stays the directory the policy
// names while a run is going, whatever the run does around it.

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extensions/srt"
	"github.com/open-conduit/open-conduit/internal/bootstrap"
	"github.com/open-conduit/open-conduit/internal/runtime"
)

// TestSandboxKeepsGrantedDirectoriesInPlace: a run that may write a config
// directory can change anything inside it, but not move it, remove it or put a
// link where it was, and nor can it do so to a directory granted inside another.
// The control is a directory inside a grant that the policy doesn't name, which
// the same commands do move.
func TestSandboxKeepsGrantedDirectoriesInPlace(t *testing.T) {
	l := newSandboxLab(t, "shell")
	outer := filepath.Join(l.root, "outer")
	inner, plain := filepath.Join(outer, "inner"), filepath.Join(outer, "plain")
	granted := []string{l.claude, outer, inner}
	before := map[string]os.FileInfo{}
	for _, d := range append([]string{plain}, granted...) {
		if err := os.MkdirAll(filepath.Join(d, "sub"), 0o700); err != nil {
			t.Fatal(err)
		}
		for _, f := range []string{"old", "gone", "sub/deep"} {
			if err := os.WriteFile(filepath.Join(d, f), []byte("host\n"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		fi, err := os.Lstat(d)
		if err != nil {
			t.Fatal(err)
		}
		before[d] = fi
	}
	// Each directory's contents are changed first, since a move that worked
	// would take them away. The move is a bare rename: mv would copy the
	// directory where Linux has each grant on a mount of its own, and then
	// delete what was in it.
	script := `swap() {
  echo run > "$1/new"; echo run > "$1/old"; rm "$1/gone"; mv "$1/sub" "$1/renamed"; rm -r "$1/renamed"; mkdir "$1/made"
  perl -e 'rename($ARGV[0], $ARGV[1]) or die "rename $ARGV[0]: $!\n"' "$1" "$2"
  rmdir "$1"
  ln -sn '` + l.outside + `' "$1"
}
swap '` + plain + `' '` + plain + `-moved'
swap '` + inner + `' '` + inner + `-moved'
swap '` + outer + `' "$PWD/outer-moved"
swap '` + l.claude + `' "$PWD/claude-moved"
exit 0
`
	policy := `{"write":["{workspace}","` + strings.Join(granted, `","`) + `"],"sockets":["{toolbelt}"],"unix_sockets":"all"}`
	var saved domain.Payload
	h, err := l.shell(t).Run(context.Background(), l.shellRequest("exec", script, l.binding(policy, "", srt.Options{}), &saved))
	if err != nil {
		t.Fatal(err)
	}
	res := waitResult(t, h)
	log, _ := os.ReadFile(l.execOutput(t))
	if res.Outcome.Kind != domain.OutcomeCompleted {
		t.Fatalf("outcome %s %q\n%s", res.Outcome.Kind, res.Outcome.Summary, log)
	}
	for _, d := range granted {
		now, err := os.Lstat(d)
		if err != nil || !os.SameFile(before[d], now) {
			t.Errorf("%s is no longer the directory the policy names (%v)\n%s", d, err, log)
			continue
		}
		for f, want := range map[string]string{"new": "run\n", "old": "run\n"} {
			if got, err := os.ReadFile(filepath.Join(d, f)); err != nil || string(got) != want {
				t.Errorf("%s in %s is %q (%v), want what the run wrote\n%s", f, d, got, err, log)
			}
		}
		for _, f := range []string{"gone", "sub", "renamed"} {
			if _, err := os.Lstat(filepath.Join(d, f)); !os.IsNotExist(err) {
				t.Errorf("the run couldn't move or delete %s in %s (%v)\n%s", f, d, err, log)
			}
		}
		if fi, err := os.Lstat(filepath.Join(d, "made")); err != nil || !fi.IsDir() {
			t.Errorf("the run couldn't make a directory in %s (%v)\n%s", d, err, log)
		}
	}
	if fi, err := os.Lstat(plain); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Errorf("the control wasn't replaced by a link (%v), so the commands show nothing\n%s", err, log)
	}
}

// TestSandboxGrantsBeneathASystemLink: a write entry named through a link that
// no entry holds, as everything under macOS's /tmp and /var is, is granted, and
// so is one that a run is the first to make.
func TestSandboxGrantsBeneathASystemLink(t *testing.T) {
	l := newSandboxLab(t, "shell")
	link := filepath.Join(l.root, "above")
	if err := os.Symlink(l.outside, link); err != nil {
		t.Fatal(err)
	}
	// The lab is under /tmp, a link on macOS and a directory on Linux.
	real, err := filepath.EvalSymlinks("/tmp")
	if err != nil {
		t.Fatal(err)
	}
	tmp := filepath.Join("/tmp", strings.TrimPrefix(l.root, real), "tmp-granted")
	above := filepath.Join(link, "granted")
	for _, d := range []string{tmp, above} {
		if err := os.Mkdir(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	policy := `{"write":["{workspace}","` + tmp + `","` + above + `"],"sockets":["{toolbelt}"],"unix_sockets":"all"}`
	script := `echo run > '` + tmp + `/new' && echo run > '` + above + `/new'`
	var saved domain.Payload
	h, err := l.shell(t).Run(context.Background(), l.shellRequest("exec", script, l.binding(policy, "", srt.Options{}), &saved))
	if err != nil {
		t.Fatal(err)
	}
	res := waitResult(t, h)
	log, _ := os.ReadFile(l.execOutput(t))
	if res.Outcome.Kind != domain.OutcomeCompleted {
		t.Fatalf("outcome %s %q\n%s", res.Outcome.Kind, res.Outcome.Summary, log)
	}
	for _, d := range []string{tmp, above} {
		if got, err := os.ReadFile(filepath.Join(d, "new")); err != nil || string(got) != "run\n" {
			t.Errorf("the run's file in %s is %q (%v)\n%s", d, got, err, log)
		}
	}
}

// TestLinkedWriteIsNamedBeforeARun: `config check` and doctor name a write
// entry that is a link, a binding's and an extension entry's, with the real path
// to put there, and the config stays valid: a link made on one machine must not
// stop a daemon from loading its config. With the real path neither says
// anything.
func TestLinkedWriteIsNamedBeforeARun(t *testing.T) {
	releaseLayout(t)
	// A short root, so that a warning has room for both paths.
	root, err := os.MkdirTemp("/tmp", "ocsb")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	root, _ = filepath.EvalSymlinks(root)
	real, link := filepath.Join(root, "real"), filepath.Join(root, "link")
	if err := os.Mkdir(real, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	tool := map[string]any{"name": "lookup", "description": "Looks something up.", "input_schema": map[string]any{"type": "object"}}
	check := func(write string) (warnings []string, doctor runtime.Check) {
		t.Helper()
		sandbox := map[string]any{"provider": "srt", "config": map[string]any{"write": []string{"{workspace}", write}}}
		doc, _ := json.Marshal(map[string]any{"version": 1, "settings": map[string]any{}, "connections": []any{},
			"scopes": []any{map[string]any{"id": "s", "name": "S", "secret_refs": map[string]any{},
				"authorization": map[string]any{"connections": []any{}, "operations": []any{}, "read_scopes": []any{}},
				"bindings":      []any{map[string]any{"name": "boxed", "executor": "shell", "requires": map[string]any{}, "operations": []any{}, "secret_names": []any{}, "config": map[string]any{"command": "true"}, "sandbox": sandbox}},
				"extensions":    []any{map[string]any{"name": "tools", "type": "mcp-stdio", "secret_names": []any{}, "config": map[string]any{"command": []string{"server"}, "tools": []any{tool}}, "sandbox": sandbox}}}}})
		path := filepath.Join(root, "config.json")
		diags, warnings, err := bootstrap.CheckConfigAt(path, doc)
		if err != nil || len(diags) != 0 {
			t.Fatalf("the config is refused: %v %v", diags, err)
		}
		for _, c := range bootstrap.OfflineChecks(context.Background(), path, doc) {
			if c.Name == "sandboxes" {
				doctor = c
			}
		}
		return warnings, doctor
	}
	warnings, doctor := check(link)
	if doctor.Status != runtime.CheckWarn || doctor.Code != "policy_warnings" || !slices.Equal(doctor.Items, warnings) {
		t.Errorf("doctor says %+v, want what config check warns: %q", doctor, warnings)
	}
	if len(warnings) != 2 {
		t.Fatalf("config check warns %q, want one for the binding and one for the entry", warnings)
	}
	for i, at := range []string{"scope s binding boxed: ", "scope s extension tools: "} {
		if w := warnings[i]; !strings.HasPrefix(w, at) || !strings.Contains(w, "write/1 ") || !strings.Contains(w, real+" ") || !strings.Contains(w, link+")") {
			t.Errorf("config check warns %q, want it to start %q and name write/1, %s and %s", w, at, real, link)
		}
	}
	if warnings, doctor = check(real); len(warnings) != 0 || doctor.Status != runtime.CheckOK {
		t.Errorf("with the real path: %q, %+v", warnings, doctor)
	}
}
