package extension_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/extension"
)

// grantLab is a tree with a directory a policy grants, one it doesn't, and
// links in and above them.
func grantLab(t *testing.T) string {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	must(t, err)
	for _, d := range []string{"granted/real/sub", "other/deep"} {
		must(t, os.MkdirAll(filepath.Join(root, d), 0o700))
	}
	must(t, os.WriteFile(filepath.Join(root, "other", "file"), nil, 0o600))
	for link, to := range map[string]string{
		"above":            "other",              // beside the grants, in none
		"granted/out":      "../other",           // in a grant, leading out of it
		"granted/in":       "real",               // in a grant, staying in it
		"other/twice":      "../granted/out",     // through a link in a grant
		"granted/dangling": "../other/not-there", // to nothing yet
	} {
		must(t, os.Symlink(to, filepath.Join(root, link)))
	}
	return root
}

func TestResolveGrants(t *testing.T) {
	root := grantLab(t)
	for _, c := range []struct {
		name, path string
		// also is granted beside path.
		also, real, link string
	}{
		{"a directory", "granted", "", "granted", ""},
		{"a directory in another grant", "granted/real", "granted", "granted/real", ""},
		{"nothing there yet", "granted/new/er", "granted", "granted/new/er", ""},
		{"beneath a file", "other/file/x", "", "other/file/x", ""},
		{"a link", "granted/out", "", "other", "granted/out"},
		{"a link in another grant", "granted/out", "granted", "other", "granted/out"},
		{"a link that stays in the grant", "granted/in", "granted", "granted/real", "granted/in"},
		{"a link with a slash after it", "granted/out/", "", "other", "granted/out"},
		{"a link to nothing yet", "granted/dangling", "", "other/not-there", "granted/dangling"},
		{"through a link in another grant", "granted/out/deep", "granted", "other/deep", "granted/out"},
		{"through a link to a link in another grant", "other/twice/deep", "granted", "other/deep", "granted/out"},
		{"through a link in another grant, to nothing yet", "granted/out/new", "granted", "other/new", "granted/out"},
		{"through a link no grant holds", "granted/out/deep", "", "other/deep", ""},
		{"through a link above", "above/deep", "granted", "other/deep", ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			at := func(p string) string { return filepath.Join(root, p) }
			paths := []string{root + "/" + c.path}
			if c.also != "" {
				paths = append([]string{at(c.also)}, paths...)
			}
			got := extension.ResolveGrants(paths)
			g := got[len(got)-1]
			want := extension.WriteGrant{Path: at(c.real)}
			if c.link != "" {
				want.Link = at(c.link)
			}
			if g != want {
				t.Errorf("%s is %+v, want %+v", c.path, g, want)
			}
			if c.also != "" && got[0] != (extension.WriteGrant{Path: at(c.also)}) {
				t.Errorf("the grant beside it is %+v", got[0])
			}
		})
	}
	t.Run("through a link in what every launch writes", func(t *testing.T) {
		g := extension.ResolveGrants([]string{filepath.Join(root, "granted/out/deep")}, filepath.Join(root, "granted"))[0]
		if g.Link != filepath.Join(root, "granted/out") {
			t.Errorf("%+v, want the link", g)
		}
	})
	t.Run("links that can't be read", func(t *testing.T) {
		loop := filepath.Join(root, "loop")
		must(t, os.Symlink("loop", loop))
		got := extension.ResolveGrants([]string{loop, filepath.Join(loop, "x"), filepath.Join(root, "granted")})
		if got[0].Err == nil || got[1].Err == nil || got[2] != (extension.WriteGrant{Path: filepath.Join(root, "granted")}) {
			t.Errorf("%+v, want an error for the first two alone", got)
		}
	})
}

// On such a disk one directory has many names, and a link in it is in the grant
// however each is spelled.
func TestResolveGrantsOnADiskThatIgnoresCase(t *testing.T) {
	root := grantLab(t)
	upper := filepath.Join(root, "GRANTED")
	if _, err := os.Stat(upper); err != nil {
		t.Skip("this disk tells letter case apart")
	}
	got := extension.ResolveGrants([]string{filepath.Join(root, "granted"), filepath.Join(upper, "out", "deep")})
	if !strings.HasSuffix(got[1].Link, "/out") {
		t.Errorf("%+v, want the link in the grant spelled another way", got[1])
	}
}
