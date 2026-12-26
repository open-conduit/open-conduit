package srt

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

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
