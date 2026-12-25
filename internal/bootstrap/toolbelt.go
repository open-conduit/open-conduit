package bootstrap

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/internal/config"
	"github.com/open-conduit/open-conduit/internal/runtime"
)

// noToolbeltCode is the code of a start refused, and of doctor's toolbelt
// check failing, because the daemon has no `os` to give a run that needs it.
const noToolbeltCode = "toolbelt_missing"

// osFix is what puts a missing `os` right. The daemon looks only when it
// starts.
const osFix = "put the os binary of the same release beside open-conduit (or name its directory with serve --toolbelt-dir) and restart the daemon"

// besideDirs are the directories that count as beside the executable at self.
// A link to the executable (Homebrew links only open-conduit onto PATH, and the
// install script does the same) is resolved first, so the toolbelt is found in
// the real install directory, never an unrelated `os` that happens to sit
// beside the link.
func besideDirs(self string) []string {
	var dirs []string
	if real, err := filepath.EvalSymlinks(self); err == nil {
		dirs = append(dirs, filepath.Dir(real))
	}
	return slices.Compact(append(dirs, filepath.Dir(self)))
}

// toolbeltBeside finds the directory holding the `os` toolbelt next to the
// executable at self. It returns "" when none has one (missingOS).
func toolbeltBeside(self string) string {
	for _, dir := range besideDirs(self) {
		if isFile(filepath.Join(dir, "os")) {
			return dir
		}
	}
	return ""
}

func isFile(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular()
}

// missingOS is why the daemon has no `os` to give its runs, "" when it has:
// dir is the toolbelt directory it was given or found ("" for neither), and
// copied the error of copying that one's `os` (stableToolbelt). A copy that
// failed is no loss while the original runs where it is.
func missingOS(dir string, copied error) string {
	if dir == "" {
		looked := "beside open-conduit"
		if self, err := os.Executable(); err == nil {
			looked = "in " + strings.Join(besideDirs(self), " or ")
		}
		return "there is no os binary " + looked
	}
	file := filepath.Join(dir, "os")
	switch {
	case copied == nil, isFile(file) && runnable(file) == nil:
		return ""
	case errors.Is(copied, fs.ErrNotExist) && !isFile(file):
		return "there is no os binary in " + dir
	}
	return "the os binary can't be used: " + copied.Error()
}

// needsOS reports whether a run reaches the toolbelt its binding requires
// through the daemon's `os`: as the CLI, or as the MCP server it serves. An
// executor that calls the toolbelt itself (sdk) needs none, and a container has
// an `os` of its own.
func needsOS(requires domain.Capabilities, contained bool) bool {
	return !contained && (requires.Toolbelt == extension.ToolbeltCLI || requires.Toolbelt == extension.ToolbeltMCP)
}

// toolbeltGap is the scheduler's NoToolbelt: nil, refusing nothing, while the
// daemon has an `os`.
func (d *daemon) toolbeltGap() func(runtime.AttemptState) string {
	if d.noOS == "" {
		return nil
	}
	return func(state runtime.AttemptState) string {
		// As bindContainer reads it: from the current config.
		container, err := d.configs.Container(state)
		if !needsOS(state.Binding.Requires, err == nil && container != nil) {
			return ""
		}
		return d.noOS
	}
}

// withoutOS are the bindings of s, as scope/binding, whose runs don't start
// because the daemon has no `os`; none while it has one.
func (d *daemon) withoutOS(s *config.Snapshot) []string {
	if d.noOS == "" || s == nil {
		return nil
	}
	var out []string
	for _, id := range s.Order {
		scope := s.Scopes[id]
		if !scope.Enabled {
			continue
		}
		for _, b := range scope.Bindings {
			if needsOS(b.Requires, b.Container != nil) {
				out = append(out, string(id)+"/"+b.Name)
			}
		}
	}
	return out
}

// toolbeltCheck fails doctor while the daemon has no `os` and a binding needs
// it, naming where it looked and the bindings whose runs don't start.
func (d *daemon) toolbeltCheck(context.Context) runtime.Check {
	if d.noOS == "" {
		return runtime.Check{Name: "toolbelt", Status: runtime.CheckOK, Code: "available", Detail: "runs are given the os binary"}
	}
	s, _ := d.configs.Current()
	stopped := d.withoutOS(s)
	if len(stopped) == 0 {
		return runtime.Check{Name: "toolbelt", Status: runtime.CheckInfo, Code: "not_needed", Detail: d.noOS + "; no binding needs one"}
	}
	return runtime.Check{Name: "toolbelt", Status: runtime.CheckFail, Code: noToolbeltCode, Items: stopped,
		Detail: fmt.Sprintf("%s, so runs of %d binding(s) that require a toolbelt don't start; %s", d.noOS, len(stopped), osFix)}
}

// stableToolbelt copies the `os` in dir to <state>/toolbelt/os and returns
// <state>/toolbelt, the toolbelt directory executions are given. A package
// manager installs each version in a directory of its own and removes the
// old one on upgrade (Homebrew's Caskroom/open-conduit/<version>), so a run
// whose PATH, git transport or MCP server named that directory, or a link
// into it, would lose its toolbelt mid-turn. The copy outlives the install;
// each daemon start replaces it, atomically, with the `os` of the install it
// runs from, so `os` is always the version of the daemon that last started.
// `os` needs no file beside it. With no toolbelt (dir is "") it returns "".
func stableToolbelt(stateDir, dir string) (string, error) {
	if dir == "" {
		return "", nil
	}
	content, err := os.ReadFile(filepath.Join(dir, "os"))
	if err != nil {
		return "", err
	}
	stable := filepath.Join(stateDir, "toolbelt")
	if err := os.MkdirAll(stable, 0o755); err != nil {
		return "", err
	}
	file := filepath.Join(stable, "os")
	// Lstat: a daemon from before the copy left a link here.
	if info, err := os.Lstat(file); err == nil && info.Mode().IsRegular() && info.Mode().Perm()&0o100 != 0 {
		if got, err := os.ReadFile(file); err == nil && bytes.Equal(got, content) {
			return stable, runnable(file)
		}
	}
	tmp := file + ".new"
	_ = os.Remove(tmp)
	if err := os.WriteFile(tmp, content, 0o755); err != nil {
		_ = os.Remove(tmp)
		return "", err
	}
	if err := os.Rename(tmp, file); err != nil {
		_ = os.Remove(tmp)
		return "", err
	}
	return stable, runnable(file)
}

// runnable is an error when file can't be executed where it is, as on a
// state directory mounted noexec.
func runnable(file string) error {
	if err := unix.Access(file, unix.X_OK); err != nil {
		return fmt.Errorf("%s can't be executed: %w", file, err)
	}
	return nil
}
