package config

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
)

// folderExecutor records the folder Compose hands it in its config.
type folderExecutor struct{ fakeExecutor }

func (folderExecutor) FolderConfig(c json.RawMessage, folder string, resource bool) (json.RawMessage, error) {
	var m map[string]any
	if err := json.Unmarshal(c, &m); err != nil {
		return nil, err
	}
	if !resource {
		m["dir"] = folder
	}
	return json.Marshal(m)
}

func includeRegistry() Registry {
	reg := registry()
	reg.Executors["folder_agent"] = folderExecutor{fakeExecutor{domain.Capabilities{Toolbelt: "cli"}}}
	return reg
}

// central is a config file with one root scope, "home", and one include.
func central(folder string) []byte {
	return []byte(`{"version":1,"settings":{},"connections":[],
		"includes":[{"path":` + quote(folder) + `,"parent":"home"}],
		"scopes":[{"id":"home","name":"home",
			"authorization":{"connections":[],"operations":["emit","read_context","declare_outcome"],"read_scopes":[]},
			"secret_refs":{"key":"env:KEY"}}]}`)
}

func quote(s string) string { b, _ := json.Marshal(s); return string(b) }

const fragment = `{"version":1,"scopes":[{"id":"web","name":"web",
	"bindings":[{"name":"run","executor":"folder_agent","requires":{"toolbelt":"cli"},"operations":["emit"],"secret_names":["key"],"config":{"command":"x"}}],
	"routes":[{"name":"incoming","handler":"manual","binding":"run","active_policy":"queue","config":{}}]}]}`

func writeFragment(t *testing.T, folder, data string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(folder, ".open-conduit"), 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(folder, FragmentFile)
	if err := os.WriteFile(path, []byte(data), mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
}

// TestIncludeComposesFolderScopes: a folder's scopes join the generation
// under the include's parent, inheriting its secrets, with their source
// recorded and their bindings adapted to the folder; the stored generation
// validates again on its own.
func TestIncludeComposesFolderScopes(t *testing.T) {
	folder := filepath.Join(t.TempDir(), "web")
	writeFragment(t, folder, fragment, 0o644)
	s, err := ValidateFile(central(folder), includeRegistry(), Includes{})
	if err != nil {
		t.Fatal(err)
	}
	web, ok := s.Scope("web")
	if !ok || web.ParentID != "home" || web.Source != folder || !web.Enabled {
		t.Fatalf("web scope %+v", web)
	}
	if b, _ := web.Binding("run"); !strings.Contains(string(b.Config), quote(folder)) {
		t.Fatalf("binding config not adapted to the folder: %s", b.Config)
	}
	if web.SecretRefs["key"] != "env:KEY" {
		t.Fatalf("the parent's secret was not inherited: %v", web.SecretRefs)
	}
	if !strings.Contains(string(s.Normalized), `"source":`+quote(folder)) || strings.Contains(string(s.Normalized), "includes") {
		t.Fatalf("normalized %s", s.Normalized)
	}
	stored, err := Validate(s.Normalized, includeRegistry())
	if err != nil || stored.Hash != s.Hash {
		t.Fatalf("stored generation did not round-trip: %v", err)
	}
	if home, _ := s.Scope("home"); home.Source != "" {
		t.Fatalf("the file's own scope has a source: %+v", home)
	}
}

// TestIncludePathsResolveAgainstTheConfigDirectory: a relative include is
// beside the config file; one that cannot be resolved is refused.
func TestIncludePathsResolveAgainstTheConfigDirectory(t *testing.T) {
	base := t.TempDir()
	writeFragment(t, filepath.Join(base, "web"), fragment, 0o644)
	if s, err := ValidateFile(central("web"), includeRegistry(), Includes{Base: base}); err != nil {
		t.Fatal(err)
	} else if web, _ := s.Scope("web"); web.Source != filepath.Join(base, "web") {
		t.Fatalf("source %q", web.Source)
	}
	for _, path := range []string{"web", "~/web"} {
		_, err := ValidateFile(central(path), includeRegistry(), Includes{})
		if d := diagnostics(t, err); len(d) != 1 || d[0].Path != "includes/0/path" {
			t.Fatalf("%s: %v", path, d)
		}
	}
}

// TestIncludedScopesStayBeneathTheirParent: a folder cannot carry secret
// references, hang its scopes elsewhere or widen its parent's ceiling, and
// diagnostics point into the include.
func TestIncludedScopesStayBeneathTheirParent(t *testing.T) {
	cases := []struct{ name, fragment, path, code string }{
		{"secret references", `{"version":1,"scopes":[{"id":"web","name":"web","secret_refs":{"key":"cmd:true"}}]}`, "includes/0/scopes/0/secret_refs", "unknown_field"},
		{"daemon variables", `{"version":1,"scopes":[{"id":"web","name":"web","bindings":[{"name":"run","executor":"folder_agent","pass_env":["AWS_SECRET_ACCESS_KEY"],"config":{"command":"x"}}]}]}`, "includes/0/scopes/0/bindings/0/pass_env", "unknown_field"},
		{"workspace variables", `{"version":1,"scopes":[{"id":"web","name":"web","bindings":[{"name":"run","executor":"folder_agent","resource":{"provider":"git","config":{},"pass_env":["SSH_AUTH_SOCK"]},"config":{"command":"x"}}]}]}`, "includes/0/scopes/0/bindings/0/resource/pass_env", "unknown_field"},
		{"source", `{"version":1,"scopes":[{"id":"web","name":"web","source":"/elsewhere"}]}`, "includes/0/scopes/0/source", "unknown_field"},
		{"connections", `{"version":1,"connections":[],"scopes":[]}`, "includes/0/connections", "unknown_field"},
		{"package variables", `{"version":1,"settings":{"extensions":{"ssh":{"pass_env":["SSH_AUTH_SOCK"]}}},"scopes":[]}`, "includes/0/settings", "unknown_field"},
		{"package trust", `{"version":1,"settings":{"extension_trust":{"pinned":{"acme":["sha256:` + strings.Repeat("0", 64) + `"]}}},"scopes":[]}`, "includes/0/settings", "unknown_field"},
		{"another parent", `{"version":1,"scopes":[{"id":"web","name":"web","parent":"other"}]}`, "includes/0/scopes/0/parent", "invalid_value"},
		{"wider ceiling", `{"version":1,"scopes":[{"id":"web","name":"web","authorization":{"connections":[],"operations":["github.issue.comment"],"read_scopes":[]}}]}`, "includes/0/scopes/0/authorization/operations", ""},
		{"duplicate id", `{"version":1,"scopes":[{"id":"home","name":"again"}]}`, "includes/0/scopes/0/id", "duplicate_id"},
		{"version", `{"version":2,"scopes":[]}`, "includes/0/version", "unsupported_version"},
		{"no scopes", `{"version":1}`, "includes/0/scopes", "missing_field"},
		{"no version", `{"scopes":[]}`, "includes/0/version", "missing_field"},
	}
	for _, tc := range cases {
		folder := filepath.Join(t.TempDir(), "web")
		writeFragment(t, folder, tc.fragment, 0o644)
		_, err := ValidateFile(central(folder), includeRegistry(), Includes{})
		found := false
		for _, d := range diagnostics(t, err) {
			if strings.HasPrefix(d.Path, tc.path) && (tc.code == "" || d.Code == tc.code) {
				found = true
			}
		}
		if !found {
			t.Fatalf("%s: diagnostics %v", tc.name, diagnostics(t, err))
		}
	}
	folder := filepath.Join(t.TempDir(), "web")
	writeFragment(t, folder, fragment, 0o644)
	data := []byte(strings.Replace(string(central(folder)), `"parent":"home"`, `"parent":"nowhere"`, 1))
	if d := diagnostics(t, func() error { _, err := ValidateFile(data, includeRegistry(), Includes{}); return err }()); !slices.Contains(codes(d), "unknown_scope") {
		t.Fatalf("unknown include parent: %v", d)
	}
}

// TestIncludedFolderFileMustBeSafe: a fragment others can write, or a
// symlink, is refused rather than read.
func TestIncludedFolderFileMustBeSafe(t *testing.T) {
	folder := filepath.Join(t.TempDir(), "web")
	writeFragment(t, folder, fragment, 0o666)
	_, err := ValidateFile(central(folder), includeRegistry(), Includes{})
	if d := diagnostics(t, err); len(d) != 1 || d[0].Code != "include_unreadable" {
		t.Fatalf("writable fragment: %v", d)
	}
	other := filepath.Join(t.TempDir(), "real.json")
	if err := os.WriteFile(other, []byte(fragment), 0o644); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(folder, FragmentFile)
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(other, path); err != nil {
		t.Fatal(err)
	}
	_, err = ValidateFile(central(folder), includeRegistry(), Includes{})
	if d := diagnostics(t, err); len(d) != 1 || d[0].Code != "include_unreadable" {
		t.Fatalf("symlinked fragment: %v", d)
	}
}

// TestDeletedFolderKeepsItsScopesDisabled: once a folder has gone, the
// configuration still validates; the committed generation's scopes from it
// stay, disabled, and come back enabled with the folder.
func TestDeletedFolderKeepsItsScopesDisabled(t *testing.T) {
	folder := filepath.Join(t.TempDir(), "web")
	writeFragment(t, folder, fragment, 0o644)
	data := central(folder)
	first, err := ValidateFile(data, includeRegistry(), Includes{})
	if err != nil {
		t.Fatal(err)
	}
	if w := IncludeWarnings(data, ""); len(w) != 0 {
		t.Fatalf("warnings with the folder present: %v", w)
	}
	if err := os.RemoveAll(folder); err != nil {
		t.Fatal(err)
	}
	gone, err := ValidateFile(data, includeRegistry(), Includes{Previous: first.Normalized})
	if err != nil {
		t.Fatalf("a deleted folder broke the configuration: %v", err)
	}
	web, ok := gone.Scope("web")
	if !ok || web.Enabled || web.Source != folder {
		t.Fatalf("web after deletion %+v", web)
	}
	if home, _ := gone.Scope("home"); !home.Enabled {
		t.Fatal("the parent was disabled")
	}
	if w := IncludeWarnings(data, ""); len(w) != 1 || !strings.Contains(w[0], folder) {
		t.Fatalf("warnings %v", w)
	}
	if again, err := ValidateFile(data, includeRegistry(), Includes{Previous: gone.Normalized}); err != nil {
		t.Fatal(err)
	} else if web, _ := again.Scope("web"); web.Enabled {
		t.Fatal("still gone, but enabled")
	}
	if none, err := ValidateFile(data, includeRegistry(), Includes{}); err != nil {
		t.Fatal(err)
	} else if _, ok := none.Scope("web"); ok {
		t.Fatal("a folder never applied contributed scopes")
	}
	writeFragment(t, folder, fragment, 0o644)
	back, err := ValidateFile(data, includeRegistry(), Includes{Previous: gone.Normalized})
	if err != nil {
		t.Fatal(err)
	}
	if web, _ := back.Scope("web"); !web.Enabled || back.Hash != first.Hash {
		t.Fatalf("folder back: %+v", web)
	}
}

// TestStoredAndFileFormsStayApart: the config file cannot claim a scope's
// source, and a stored generation never carries a folder include.
func TestStoredAndFileFormsStayApart(t *testing.T) {
	file := []byte(`{"version":1,"settings":{},"connections":[],"scopes":[{"id":"home","name":"home","source":"/x"}]}`)
	if _, err := ValidateFile(file, registry(), Includes{}); !slices.Contains(codes(diagnostics(t, err)), "unknown_field") {
		t.Fatalf("source accepted in the config file: %v", err)
	}
	if _, err := Validate(central("/x"), registry()); !slices.Contains(codes(diagnostics(t, err)), "unknown_field") {
		t.Fatalf("includes accepted without the file: %v", err)
	}
}

// CommittedOnly composes only the folders the committed generation has
// scopes from, and refuses any other alike, whether or not it is there.
func TestCommittedOnlyReadsNoOtherFolder(t *testing.T) {
	base := t.TempDir()
	in, other := filepath.Join(base, "in"), filepath.Join(base, "other")
	writeFragment(t, in, fragment, 0o644)
	writeFragment(t, other, strings.ReplaceAll(fragment, `"web"`, `"secret"`), 0o644)
	reg := includeRegistry()
	active, err := ValidateFile(central(in), reg, Includes{Base: base})
	if err != nil {
		t.Fatal(err)
	}
	inc := Includes{Base: base, Previous: active.Normalized, CommittedOnly: true}
	if _, err = ValidateFile(central(in), reg, inc); err != nil {
		t.Fatalf("the active include: %v", err)
	}
	refusal := func(folder string) Diagnostic {
		_, err := ValidateFile(central(folder), reg, inc)
		ds := diagnostics(t, err)
		if len(ds) != 1 || ds[0].Code != "forbidden" {
			t.Fatalf("%s: %+v", folder, ds)
		}
		return ds[0]
	}
	if there, absent := refusal(other), refusal(filepath.Join(base, "absent")); there != absent {
		t.Fatalf("the refusal tells the folders apart: %+v %+v", there, absent)
	}

	// With Skipped, any other folder is left out instead, alike whether it
	// is there, is broken or is not, and still checked as an include.
	broken := filepath.Join(base, "broken")
	writeFragment(t, broken, "not a fragment", 0o644)
	var hashes []string
	for _, folder := range []string{other, broken, filepath.Join(base, "absent")} {
		var skipped []string
		inc.Skipped = &skipped
		s, err := ValidateFile(central(folder), reg, inc)
		if err != nil || !slices.Equal(skipped, []string{"includes/0/path"}) || len(s.Scopes) != 1 {
			t.Fatalf("%s: skipped %v, %v", folder, skipped, err)
		}
		hashes = append(hashes, s.Hash)
	}
	if len(slices.Compact(hashes)) != 1 {
		t.Fatalf("the hash tells the folders apart: %v", hashes)
	}
	var skipped []string
	inc.Skipped = &skipped
	if s, err := ValidateFile(central(in), reg, inc); err != nil || len(skipped) != 0 || s.Hash != active.Hash {
		t.Fatalf("the active include was skipped: %v %v", skipped, err)
	}
	budget := strings.Replace(string(central(other)), `"settings":{}`, `"settings":{"budgets":[{"scope":"secret","unit":"usd","per":"scope","period":"day","max":1}]}`, 1)
	_, err = ValidateFile([]byte(budget), reg, inc)
	if ds := diagnostics(t, err); len(ds) != 1 || ds[0].Code != "unknown_scope" || !strings.Contains(ds[0].Message, "apply the include first") {
		t.Fatalf("a budget on a scope that may be in the skipped folder: %+v", ds)
	}
}

// TestHeldPaths: what is held of the configuration is each included folder's
// .open-conduit directory and the playbook directories its own bindings and
// their grants name, as applied and as the files say now. The file's own
// bindings hold nothing.
func TestHeldPaths(t *testing.T) {
	base := t.TempDir()
	path := filepath.Join(base, "config.json")
	folder, empty := filepath.Join(base, "web"), filepath.Join(base, "empty")
	binding := func(name, dir string) string {
		return `{"name":"` + name + `","executor":"folder_agent","requires":{"toolbelt":"cli"},"operations":["emit"],"secret_names":[],
			"config":{"plugin_dir":` + quote(dir) + `,"other":"/not/playbooks"},
			"grants":[{"name":"deep","label":"Deep","config":{"plugin_dir":"/elsewhere/deep"}}]}`
	}
	fragment := func(bindings ...string) string {
		return `{"version":1,"scopes":[{"id":"web","name":"web","bindings":[` + strings.Join(bindings, ",") + `]}]}`
	}
	file := func(includes string) string {
		return `{"version":1,"settings":{},"connections":[],"includes":[` + includes + `],
		"scopes":[{"id":"home","name":"home",
			"authorization":{"connections":[],"operations":["emit","read_context","declare_outcome"],"read_scopes":[]},"secret_refs":{},
			"bindings":[{"name":"mine","executor":"folder_agent","requires":{"toolbelt":"cli"},"operations":["emit"],"secret_names":[],"config":{"plugin_dir":"/the/operators"}}]}]}`
	}
	const web, both = `{"path":"web","parent":"home"}`, `{"path":"web","parent":"home"},{"path":"empty","parent":"home"}`
	write := func(data string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	applied := fragment(binding("run", filepath.Join(folder, "plugin")))
	writeFragment(t, folder, applied, 0o644)
	writeFragment(t, empty, `{"version":1,"scopes":[]}`, 0o644)
	write(file(both))
	s, err := ValidateFile([]byte(file(both)), includeRegistry(), Includes{Base: base})
	if err != nil {
		t.Fatal(err)
	}
	playbooks := map[string][]string{"folder_agent": {"plugin_dir"}}
	config := func(f string) extension.HeldPath {
		return extension.HeldPath{Path: filepath.Join(f, ".open-conduit"), Folder: f}
	}
	plays := func(dir string) extension.HeldPath {
		return extension.HeldPath{Path: dir, Folder: folder, Liftable: true}
	}
	fromGeneration := []extension.HeldPath{config(folder), plays(filepath.Join(folder, "plugin")), plays("/elsewhere/deep")}
	held := func(what string, s *Snapshot, want ...extension.HeldPath) {
		t.Helper()
		if got, err := HeldPaths(s, path, playbooks); err != nil || !slices.Equal(got, want) {
			t.Errorf("%s: held %+v, %v; want %+v", what, got, err, want)
		}
	}
	held("as applied", s, append(slices.Clone(fromGeneration), config(empty))...)

	// What isn't applied yet is held beside what is: a binding added to a
	// folder's file, its directory relative to the folder, and one moved.
	writeFragment(t, folder, fragment(binding("run", "moved"), binding("new", "./review/plugin/")), 0o644)
	held("the folder's file edited", s, append(slices.Clone(fromGeneration), plays(filepath.Join(folder, "moved")), plays(filepath.Join(folder, "review/plugin")), config(empty))...)
	held("a folder never applied", nil, config(folder), plays(filepath.Join(folder, "moved")), plays("/elsewhere/deep"), plays(filepath.Join(folder, "review/plugin")), config(empty))

	// A folder's file that can't be read holds the folder whole, and says why.
	for what, breakIt := range map[string]func(){
		"half saved":         func() { writeFragment(t, folder, `{"version":1,"scopes":[{`, 0o644) },
		"writable by others": func() { writeFragment(t, folder, applied, 0o666) },
	} {
		breakIt()
		got, err := HeldPaths(s, path, playbooks)
		i := slices.IndexFunc(got, func(h extension.HeldPath) bool { return h.Unread != "" })
		if err != nil || i < 0 || got[i].Path != folder || got[i].Folder != folder || got[i].Liftable {
			t.Errorf("the folder's file %s: held %+v, %v; want %s held as unread", what, got, err, folder)
			continue
		}
		if rest := slices.Delete(slices.Clone(got), i, i+1); !slices.Equal(rest, append(slices.Clone(fromGeneration), config(empty))) {
			t.Errorf("the folder's file %s: held %+v beside it", what, rest)
		}
	}
	if err := os.Remove(filepath.Join(folder, FragmentFile)); err != nil {
		t.Fatal(err)
	}
	held("the folder's file gone", s, append(slices.Clone(fromGeneration), config(empty))...)

	// The config file: one that is gone includes nothing, and one that can't
	// be read could include any folder.
	write(file(web))
	held("a folder taken out", s, fromGeneration...)
	write(`{"includes":[`)
	if got, err := HeldPaths(s, path, playbooks); err == nil || !strings.Contains(err.Error(), path) {
		t.Errorf("a config file that doesn't parse: held %+v, %v; want an error that names it", got, err)
	}
	write(file(both))
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	if got, err := HeldPaths(s, path, playbooks); !errors.Is(err, ErrUnsafeFile) {
		t.Errorf("a config file others may read: held %+v, %v; want %v", got, err, ErrUnsafeFile)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	held("no config file", s, fromGeneration...)
	held("no configuration", nil)
}
