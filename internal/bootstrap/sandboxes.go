package bootstrap

import (
	"context"
	"strings"

	"github.com/open-conduit/open-conduit/internal/config"
	"github.com/open-conduit/open-conduit/internal/runtime"
)

// sandboxesCheck is doctor's check of the sandbox policies
// (config.SandboxWarnings): what each provider says should change in a policy
// it accepts, such as one that every launch on this machine would refuse.
func sandboxesCheck(s *config.Snapshot, reg config.Registry) runtime.Check {
	warnings, unsaid := config.SandboxWarnings(s, reg)
	unchecked := "policies not checked, because their provider isn't running, failed or didn't answer: " + strings.Join(unsaid, ", ")
	switch {
	case len(warnings) > 0:
		if len(unsaid) > 0 {
			warnings = append(warnings, unchecked)
		}
		return runtime.Check{Name: "sandboxes", Status: runtime.CheckWarn, Code: "policy_warnings", Detail: "sandbox policies to change; each says how", Items: warnings}
	case len(unsaid) > 0:
		return runtime.Check{Name: "sandboxes", Status: runtime.CheckWarn, Code: "unchecked", Detail: unchecked}
	}
	return runtime.Check{Name: "sandboxes", Status: runtime.CheckOK, Code: "ok", Detail: "no sandbox policy needs a change"}
}

// sandboxCheck is sandboxesCheck for the active generation. It asks the
// packages, so a link made since the config was applied shows, but none that is
// down (configRegistry).
func (d *daemon) sandboxCheck(context.Context) runtime.Check {
	s, _ := d.configs.Current()
	return sandboxesCheck(s, d.configRegistry(true))
}
