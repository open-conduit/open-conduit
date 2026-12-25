package codex

import (
	"context"
	"fmt"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/open-conduit/open-conduit/protocol"
)

// InstalledCheckName is doctor's codex: whether the codex each binding runs
// on this host is there.
const InstalledCheckName = "codex"

// CheckInstalled is the codex check: `<binary> --version` for each binary the
// codex bindings run on this host. It starts no session and needs no login,
// so doctor runs it with no daemon too. A binding in a container never runs
// the host's codex, so it is never looked for here: its container provider
// runs VersionProbe in the binding's image, or, when the provider runs no
// probe, it is named as not checked. version nil runs the binary.
func CheckInstalled(ctx context.Context, cfg protocol.CheckConfig, version func(ctx context.Context, binary string) (string, error)) protocol.CheckRunResult {
	if version == nil {
		version = binaryVersion
	}
	res := protocol.CheckRunResult{OK: true, Status: "ok", Code: "installed"}
	binaries := map[string][]string{}
	var contained, unchecked []string
	for _, scope := range cfg.Scopes {
		for _, b := range scope.Bindings {
			if b.Executor != Name {
				continue
			}
			c, err := ParseConfig(b.Config)
			if err != nil {
				continue
			}
			name := scope.ID + "/" + b.Name
			switch {
			case b.Probed:
				contained = append(contained, name)
			case b.Isolation == protocol.IsolationContainer:
				unchecked = append(unchecked, name)
			default:
				binaries[c.Binary] = append(binaries[c.Binary], name)
			}
		}
	}
	if len(binaries) == 0 {
		res.Status, res.Code, res.Detail = "info", "not_configured", "no codex bindings"
		if len(contained)+len(unchecked) > 0 {
			res.Code, res.Detail = "in_container", "every codex binding runs codex in its container, not on this host, so this host needs no codex"
		}
	}
	names := make([]string, 0, len(binaries))
	for bin := range binaries {
		names = append(names, bin)
	}
	sort.Strings(names)
	for _, bin := range names {
		v, err := version(ctx, bin)
		if err != nil {
			res.OK, res.Status, res.Code = false, "fail", "codex_missing"
			res.Items = append(res.Items, fmt.Sprintf("%s (bindings %s): not runnable; install the Codex CLI, or set the binding's binary to its path, then run open-conduit service install again if the daemon runs as the service", filepath.Base(bin), strings.Join(binaries[bin], ", ")))
			continue
		}
		res.Items = append(res.Items, filepath.Base(bin)+": "+v)
	}
	if len(contained) > 0 {
		res.Items = append(res.Items, "in their container images, not on the host: "+strings.Join(contained, ", "))
	}
	if len(unchecked) > 0 {
		res.Items = append(res.Items, "not checked: in containers whose provider tests no version, not on the host: "+strings.Join(unchecked, ", "))
	}
	return res
}

// binaryVersion runs `<binary> --version`.
func binaryVersion(ctx context.Context, binary string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, binary, "--version").Output()
	if err != nil {
		return "", err
	}
	v := strings.TrimSpace(string(out))
	if len(v) > 120 {
		v = v[:120]
	}
	return v, nil
}
