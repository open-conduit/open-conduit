package srt

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/open-conduit/open-conduit/extension"
)

// absolute is each path of a policy's list as this launch has it: ~ and the
// placeholders filled in, its symbolic links not yet followed. One for a path
// the launch doesn't have is left out.
func absolute(list []string, paths extension.SandboxPaths) []string {
	home, _ := os.UserHomeDir()
	var out []string
	for _, s := range list {
		s = strings.NewReplacer("{workspace}", paths.Workspace, "{run}", paths.Run, "{toolbelt}", paths.Toolbelt).Replace(s)
		if s == "~" || strings.HasPrefix(s, "~/") {
			s = home + s[1:]
		}
		if s != "" && filepath.IsAbs(s) {
			out = append(out, s)
		}
	}
	return out
}

// writeGrants resolves the policy's write entries, and refuses a launch where
// one isn't the directory the policy names (extension.ResolveGrants).
func writeGrants(write []string, run string, paths extension.SandboxPaths) ([]string, error) {
	var out []string
	for i, g := range extension.ResolveGrants(write, run) {
		switch {
		case g.Err != nil:
			return nil, fmt.Errorf("%w: the policy's write names %s, which can't be checked for symbolic links: %v", extension.ErrSandboxUnavailable, write[i], g.Err)
		case g.Link != "":
			return nil, fmt.Errorf("%w: the policy's write names %s, which goes through the symbolic link %s; put the real path, %s, in the policy instead", extension.ErrSandboxUnavailable, write[i], g.Link, placeheld(g.Path, paths))
		}
		out = append(out, g.Path)
	}
	return out, nil
}

// placeheld is path as a policy can name it for every launch: one in this
// launch's workspace or run directory starts with the placeholder.
func placeheld(path string, paths extension.SandboxPaths) string {
	for _, p := range []struct{ dir, name string }{{paths.Workspace, "{workspace}"}, {paths.Run, "{run}"}} {
		if dir := extension.CanonicalPath(p.dir); p.dir != "" && extension.Within(path, []string{dir}) {
			return p.name + strings.TrimPrefix(path, dir)
		}
	}
	return path
}

// keptName is a name denied in each granted directory on macOS (inPlace).
// Nothing makes it.
const keptName = ".open-conduit-kept-in-place"

// inPlace are the paths to deny writing on macOS so that each granted
// directory stays where it is. Seatbelt goes by a path's name, so a run that
// may write a directory could otherwise move it away and leave a link in its
// place, for the next launch and for whatever else reads it. srt lets no
// directory above a denied path be moved, removed or made, so one name denied
// in each is enough, and everything else in it stays the run's to change. On
// Linux bubblewrap mounts each grant, which can't be moved.
//
// A grant with nothing there yet is left out, since the run may be the one to
// make it. If the run makes it a link, the next launch refuses it.
func inPlace(grants []string) []string {
	var out []string
	for _, g := range grants {
		if fi, err := os.Stat(g); err == nil && fi.IsDir() {
			out = append(out, filepath.Join(g, keptName))
		}
	}
	return out
}

// SandboxShortfall says which needs the policy leaves out whatever paths the
// attempt gets (extension.SandboxShortfaller). Everything is readable but what a
// launch works out on this machine, so a path to read is never one.
func (p *Provider) SandboxShortfall(raw json.RawMessage, needs extension.SandboxNeeds) []string {
	pol, err := ParseConfig(raw)
	if err != nil {
		return nil
	}
	out := extension.ContainerShortfall(extension.ContainerConfig{Write: pol.Write}, extension.SandboxNeeds{Write: needs.Write})
	for _, h := range needs.Hosts {
		if !hostAllowed(h, pol.Network.Allow) {
			out = append(out, "host "+h)
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// maxWarning is how many characters of a warning the host shows. The path to
// use must not be cut short for the sake of the link's.
const maxWarning = 300

// ConfigWarnings names each path in a policy's write list that every launch
// will refuse for its symbolic link, and the real path to put there
// (extension.ConfigWarner). The policy itself is valid: what a path leads to is
// this machine's, and can change without it. A path that starts with a
// placeholder is known only at a launch.
func (p *Provider) ConfigWarnings(raw json.RawMessage) []string {
	pol, err := ParseConfig(raw)
	if err != nil {
		return nil
	}
	var write []string
	var at []int
	for i, s := range pol.Write {
		if a := absolute([]string{s}, extension.SandboxPaths{}); !strings.HasPrefix(s, "{") && len(a) == 1 {
			write, at = append(write, a[0]), append(at, i)
		}
	}
	var out []string
	for i, g := range extension.ResolveGrants(write) {
		switch {
		case g.Err != nil:
			out = append(out, fmt.Sprintf("write/%d can't be checked for symbolic links, so every run will be refused; name a directory that can be read", at[i]))
		case g.Link != "":
			w := fmt.Sprintf("write/%d goes through a symbolic link, so every run will be refused; put its real path there, %s", at[i], g.Path)
			if link := " (the link is " + g.Link + ")"; utf8.RuneCountInString(w+link) <= maxWarning {
				w += link
			}
			out = append(out, w)
		}
	}
	return out
}
