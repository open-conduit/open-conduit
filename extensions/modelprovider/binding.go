package modelprovider

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/extension/inproc"
	"github.com/open-conduit/open-conduit/protocol"
)

// Workspace is what an agent executor's binding config says about where its
// turns run: the branch and mode it asks the binding's resource for, or the
// folder they run in without one.
type Workspace struct{ Branch, Mode, Dir string }

// branchPlaceholders are the ones an executor fills in a branch template, each
// with something it could become.
var branchPlaceholders = strings.NewReplacer("{key}", "k-1", "{number}", "1", "{work}", "w")

// notInBranch is what git refuses in a branch's name (git check-ref-format).
var notInBranch = regexp.MustCompile(`[\x00-\x20\x7f~^:?*\[\\]|\.\.|//|@\{|/\.|\.lock(/|$)|^[/.-]|[/.]$|^@$`)

// Validate adds to ce what would fail every turn of a binding that has a resource:
// a dir beside it, and a branch git can't make. Nothing reads branch without a
// resource, so Review says that of it instead.
func (w Workspace) Validate(ce *extension.ConfigError, resource bool) {
	if !resource {
		return
	}
	if w.Dir != "" {
		ce.AddLater("/dir", "resource_conflict", "dir is where the turns of a binding without a resource run, and this one has a resource; remove one of them")
	}
	switch name := branchPlaceholders.Replace(w.Branch); {
	case name == "":
	case strings.ContainsAny(name, "{}"):
		ce.AddLater("/branch", "unknown_placeholder", "branch may use only {key}, {number} and {work}")
	case notInBranch.MatchString(name):
		ce.AddLater("/branch", "invalid_branch", "branch must be a name git takes for a branch, such as agent/issue-{number}: without spaces, .., ~, ^, :, ?, *, [ or \\, and not starting or ending with / or .")
	}
}

// gitModes are the modes of the git provider (extensions/git).
var gitModes = []string{extension.ResourceShared, extension.ResourceWork, extension.ResourceFresh, "clone"}

// Review is what in w does nothing for the binding, or asks its resource for what
// it can't give.
func (w Workspace) Review(b protocol.CheckBinding) []string {
	if b.Resource != nil {
		// Another provider may have modes of its own.
		if w.Mode != "" && b.Resource.Provider == "git" && !slices.Contains(gitModes, w.Mode) {
			return []string{"config.workspace_mode names a mode the git provider doesn't have, so every turn fails before it starts; set it to work, fresh, shared or clone"}
		}
		return nil
	}
	const none = ": the binding has no resource, so its turns get no checkout; add a resource to the binding, or remove "
	switch {
	case w.Branch != "" && w.Mode != "":
		return []string{"config.branch and config.workspace_mode do nothing" + none + "them"}
	case w.Branch != "":
		return []string{"config.branch does nothing" + none + "it"}
	case w.Mode != "":
		return []string{"config.workspace_mode does nothing" + none + "it"}
	}
	return nil
}

// ReviewTimeout is what to say of an executor config's own limit of a turn, in
// seconds, when the host's for the binding always comes first.
func ReviewTimeout(own int64, b protocol.CheckBinding) []string {
	if b.TimeoutSeconds == 0 || own <= int64(b.TimeoutSeconds) {
		return nil
	}
	return []string{fmt.Sprintf("config.timeout_seconds (%d) is never reached: a turn of this binding is stopped after %d seconds; to let turns run longer, set timeout_seconds on the binding itself, beside config", own, b.TimeoutSeconds)}
}

// CheckSecretVariables adds to ce each variable that two of the binding's
// selected secrets would be given to a run in, since it can hold only one.
// variable is the one a secret goes to, "" for a secret that goes to none.
func CheckSecretVariables(ce *extension.ConfigError, secrets []string, mapped map[string]string, variable func(secret string) string) {
	taken := map[string]string{}
	for _, secret := range secrets {
		name := variable(secret)
		if name == "" {
			continue
		}
		first, ok := taken[name]
		if !ok {
			taken[name] = secret
			continue
		}
		if first == secret {
			continue
		}
		path := "/secret_env"
		if _, ok := mapped[secret]; ok {
			path = extension.ConfigPointer("secret_env", secret)
		}
		ce.AddLater(path, "duplicate_env", "two of the binding's secrets go to the variable "+name+", which can hold only one; map each to a variable of its own in secret_env")
	}
}

// ConfigCheck is the Config check of an agent executor: review says what of a
// binding's config does nothing. A binding the scope takes from its parent is
// reviewed there. playbook is the one it starts its turns on and the plugin_dir
// that has it: without a plugin_dir it is one of the host's.
func ConfigCheck(executor string, playbook func(b protocol.CheckBinding) (pluginDir, name string), review func(b protocol.CheckBinding) []string) inproc.Check {
	return inproc.ConfigCheck(func(cfg protocol.CheckConfig, scope protocol.CheckScope, n *inproc.ConfigNotes) {
		for _, b := range scope.Bindings {
			if b.Executor != executor || b.Inherited {
				continue
			}
			if dir, name := playbook(b); dir == "" && name != "" && name != "-" && len(cfg.Playbooks) > 0 && !slices.Contains(cfg.Playbooks, name) {
				n.Add(scope.ID, "binding %s: config.playbook names %s, which no installed package has, so its turns can't start on it; use one of %s, or name the folder that has yours in config.plugin_dir", b.Name, name, strings.Join(cfg.Playbooks, ", "))
			}
			for _, note := range review(b) {
				n.Add(scope.ID, "binding %s: %s", b.Name, note)
			}
		}
	})
}

// PlaybookCheck is an Offline check that the playbook each binding of the
// executor starts its turns on is in the plugin_dir it names. paths are where in
// that folder a playbook may be. ConfigCheck has the bindings without one.
func PlaybookCheck(executor string, named func(b protocol.CheckBinding) (pluginDir, playbook string), paths func(playbook string) []string) inproc.Check {
	check := ConfigCheck(executor, func(protocol.CheckBinding) (string, string) { return "", "" }, func(b protocol.CheckBinding) []string {
		dir, playbook := named(b)
		if dir == "" || playbook == "" || playbook == "-" {
			return nil
		}
		for _, p := range paths(playbook) {
			if _, err := os.Stat(filepath.Join(dir, p)); !os.IsNotExist(err) {
				return nil
			}
		}
		return []string{"config.playbook names " + playbook + ", which config.plugin_dir doesn't have (" + paths(playbook)[0] + "), so its turns can't start on it; put it there, or correct the name"}
	})
	run := check.Run
	return inproc.Check{Offline: true, Run: func(ctx context.Context, cfg protocol.CheckConfig) inproc.CheckResult {
		res := run(ctx, cfg)
		if res.Status == inproc.CheckWarn {
			res.Code = "playbook_missing"
		}
		return res
	}}
}

// SkillFile is where a plugin_dir holds a playbook.
func SkillFile(playbook string) []string { return []string{"skills/" + playbook + "/SKILL.md"} }

// RunCheck is c for a package that serves its checks over the protocol itself.
func RunCheck(ctx context.Context, c inproc.Check, cfg protocol.CheckConfig) protocol.CheckRunResult {
	r := c.Run(ctx, cfg)
	return protocol.CheckRunResult{OK: r.Status == inproc.CheckOK, Status: r.Status, Code: r.Code, Detail: r.Detail, Items: r.Items}
}
