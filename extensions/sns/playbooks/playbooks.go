// Package playbooks holds the instructions an agent follows under Open
// Conduit for a CloudWatch alarm. It needs only toolbelt operations, so any
// executor can run it.
package playbooks

import (
	"embed"
	"strings"
)

//go:embed *.md
var files embed.FS

// FileAlarm is the playbook that files an alarm as an issue. Its argument is
// the project to file in.
const FileAlarm = "file-alarm"

// All returns every playbook by name.
func All() map[string]string {
	out := map[string]string{}
	entries, _ := files.ReadDir(".")
	for _, e := range entries {
		if data, err := files.ReadFile(e.Name()); err == nil {
			out[strings.TrimSuffix(e.Name(), ".md")] = string(data)
		}
	}
	return out
}
