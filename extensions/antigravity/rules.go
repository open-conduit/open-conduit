package antigravity

import (
	"bytes"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/open-conduit/open-conduit/extension"
)

// A binding's permission rules (Config.Allow, Config.Deny) reach the CLI in
// --settings, whose lists take the place of those in the settings.json of its
// home. The rules a person gave a project, or all of Google's Antigravity
// products, are kept elsewhere and hold whatever --settings says.

// ruleForm is a permission rule: an action and its target.
var ruleForm = regexp.MustCompile(`^(command|mcp|read_file|write_file|read_url|execute_url|download_url)\((.*\S.*)\)$`)

// checkRules adds to ce the rules of field that the CLI wouldn't read. It ignores
// such a rule and says nothing, so one that forbids an action wouldn't.
func checkRules(ce *extension.ConfigError, field string, rules []string) {
	for i, rule := range rules {
		m := ruleForm.FindStringSubmatch(rule)
		if m == nil {
			ce.Add(extension.ConfigPointer(field, i), "invalid_rule", field+" must hold the Antigravity CLI's own permission rules, an action and its target such as command(git push), because the CLI ignores any other. "+
				"The actions are command, mcp, read_file, write_file, read_url, execute_url and download_url")
			continue
		}
		if pattern, ok := strings.CutPrefix(m[2], "regex:"); ok && m[1] == "command" {
			for _, word := range strings.Fields(pattern) {
				if _, err := regexp.Compile("^(?:" + word + ")$"); err != nil {
					ce.Add(extension.ConfigPointer(field, i), "invalid_rule", field+" has a command(regex:…) rule with a word that isn't a regular expression of its own, so the Antigravity CLI would ignore the rule")
					break
				}
			}
		}
	}
}

// settingsFile is the CLI's settings, beneath its home, and maxSettings the
// most of it that is read.
const (
	settingsFile = stateDir + "/antigravity-cli/settings.json"
	maxSettings  = 1 << 20
)

// errSettings refuses a launch whose home's deny rules can't be read, since the
// binding's would silently take their place.
var errSettings = errors.New("the binding's deny rules take the place of those in the settings.json of the Antigravity CLI's home, and that file could not be read to keep them. " +
	"Make it plain JSON without comments, which is all the CLI reads, or remove it")

// denied are the deny rules of a launch: the binding's, and those of the
// settings.json in home, which they would otherwise replace. It is nil for a
// binding with none, since the CLI then keeps to that file itself. An agent in
// a sandbox can write its home, so nothing there leads the host out of it.
func (c Config) denied(home string, sandboxed bool) ([]string, error) {
	if len(c.Deny) == 0 {
		return nil, nil
	}
	var data []byte
	var err error
	if sandboxed {
		data, err = extension.ReadWorkspaceFile(home, settingsFile, maxSettings)
	} else {
		data, err = os.ReadFile(filepath.Join(home, filepath.FromSlash(settingsFile)))
	}
	if errors.Is(err, fs.ErrNotExist) || err == nil && len(bytes.TrimSpace(data)) == 0 {
		return c.Deny, nil
	}
	var own struct {
		Permissions struct {
			Deny []string `json:"deny"`
		} `json:"permissions"`
	}
	if err != nil || json.Unmarshal(data, &own) != nil {
		return nil, errSettings
	}
	rules := slices.Clone(c.Deny)
	for _, rule := range own.Permissions.Deny {
		if !slices.Contains(rules, rule) {
			rules = append(rules, rule)
		}
	}
	return rules, nil
}
