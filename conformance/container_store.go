package conformance

import (
	"context"
	"errors"
	"fmt"
	"path"
	"strings"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
)

// StoreFixture is a container provider that keeps a store for its placements
// (extension.ContainerStorer) to check. Its sites and its store must have a
// POSIX sh, find and grep.
type StoreFixture struct {
	Provider extension.ContainerStorer
	Policy   extension.ContainerPolicy
	// Dir is a directory at every site that a command there can write, and
	// Pwd what such a command knows it as, "" for Dir itself (as
	// PlacerFixture's).
	Dir, Pwd string
	// Search is where a command at a site looks for the store: "/" for a site
	// with a filesystem of its own. A fake site that shares the machine
	// running the check names what a run there could reach. Dir is within it.
	Search string
}

// CheckContainerStore checks the store contract a resource provider relies on
// to share between runs what one of them fetched:
//
//   - a placement that has a store names it, and names the same one again;
//   - what a command leaves in a key's directory is there for the next, in a
//     directory that starts empty, and no other key's command is started in
//     it;
//   - a command there has its own environment, an empty home of its own each
//     time, and nothing a site command left in its home;
//   - its output reaches the command at the site whole, whatever bytes it
//     has, and isn't in its result; that command is an ordinary one, in its
//     directory; and when the command in the store fails, the result says so;
//   - no command at the site finds what is in the store, can use its
//     directory's path, or can write a directory above it, and so put
//     another in its place;
//   - a placement the provider can't name is ErrSiteUnavailable.
func CheckContainerStore(f StoreFixture) error {
	ctx := context.Background()
	p := f.Provider
	if f.Pwd == "" {
		f.Pwd = f.Dir
	}
	owner := extension.ResourceOwner{ScopeID: "conformance-scope", WorkID: "conformance-work", ExecutionID: "conformance-stored"}
	at, err := p.Place(ctx, owner, extension.ContainerPolicy{Config: f.Policy.Config}, "")
	if err != nil {
		return fmt.Errorf("place: %v", err)
	}
	if at.Store == "" {
		return errors.New("the placement names no store")
	}
	owner.ExecutionID = domain.ID("conformance-stored-again")
	if again, err := p.Place(ctx, owner, extension.ContainerPolicy{Config: f.Policy.Config}, at.ID); err != nil || again.Store != at.Store {
		return fmt.Errorf("placing again at %q names the store %q, not %q (%v)", at.ID, again.Store, at.Store, err)
	}
	sh := func(script string, args ...string) extension.SiteCommand {
		return extension.SiteCommand{Argv: append([]string{"/bin/sh", "-c", script, "conformance"}, args...)}
	}
	key, other := extension.StoreKey("conformance", "check", "one"), extension.StoreKey("conformance", "check", "two")
	in := func(key, script string, to *extension.SiteCommand, args ...string) (extension.StoreResult, error) {
		from := sh(script, args...)
		from.Env = []string{"CONFORMANCE=store"}
		return p.StoreRun(ctx, at.ID, extension.StoreCommand{Key: key, From: from, To: to})
	}
	// secret is what no command at the site may find. It is made in the
	// store, so nothing outside has it to begin with but this check.
	secret := string(extension.StoreKey("conformance", at.ID, at.Store))
	// bait is what the search for it must find, or it searched nothing.
	bait := string(extension.StoreKey("conformance", at.ID, at.Store+" bait"))
	// A site command's home is the run's to write, so it can't be the store's.
	planted := f.Pwd + "/conformance-home"
	if res, err := p.SiteRun(ctx, at.ID, sh(`mkdir -p "$1" && printf %s "$2" > "$1/planted" && { [ -z "$HOME" ] || echo planted > "$HOME/.conformance-planted"; }`, planted, bait)); err != nil || res.ExitCode != 0 {
		return fmt.Errorf("a command at the site can't write where a run can: exit %d, %s (%v)", res.ExitCode, res.Stderr, err)
	}
	defer func() {
		_, _ = p.SiteRun(ctx, at.ID, sh(`rm -rf -- "$1" "$HOME/.conformance-planted"`, planted))
		for _, k := range []string{key, other} {
			_, _ = in(k, `rm -rf -- ./*`, nil)
		}
	}()

	res, err := in(key, `[ -z "$(ls -A .)" ] || { echo "it isn't empty" >&2; exit 1; }
[ -d "$HOME" ] && [ -z "$(ls -A "$HOME")" ] || { echo "its home isn't an empty directory" >&2; exit 1; }
echo left > "$HOME/left"
printf %s "$1" > kept
printf '%s|%s' "$CONFORMANCE" "$(pwd)"`, nil, secret)
	if err != nil || res.From.ExitCode != 0 || res.To != nil {
		return fmt.Errorf("the first command for a key: exit %d, %s (%v)", res.From.ExitCode, res.From.Stderr, err)
	}
	env, dir, _ := strings.Cut(string(res.From.Stdout), "|")
	if env != "store" || !strings.HasPrefix(dir, "/") {
		return fmt.Errorf("a command in the store has the environment %q and the directory %q", env, dir)
	}
	res, err = in(key, `[ "$(cat kept)" = "$1" ] || { echo "what the last command left isn't there" >&2; exit 1; }
[ -z "$(ls -A "$HOME")" ] || { echo "its home holds what another command left" >&2; exit 1; }`, nil, secret)
	if err != nil || res.From.ExitCode != 0 {
		return fmt.Errorf("the next command for the key: exit %d, %s (%v)", res.From.ExitCode, res.From.Stderr, err)
	}
	res, err = in(other, `[ ! -e kept ]`, nil)
	if err != nil || res.From.ExitCode != 0 {
		return fmt.Errorf("another key's command found what this one's left (%v)", err)
	}

	// More than any pipe or buffer holds, of bytes that text handling
	// would change: 8, doubled 18 times.
	const size = 8 << 18
	take := sh(`cat > taken && printf '%s|' "$(pwd)" && wc -c < taken | tr -d ' ' && od -An -tx1 -N 4 taken && rm -f taken`)
	take.Dir = f.Dir
	res, err = in(key, `printf '\000\001\002\003\377\015\012\177' > bytes
i=0; while [ "$i" -lt 18 ]; do cat bytes bytes > twice && mv twice bytes; i=$((i+1)); done
cat bytes; rm -f bytes`, &take)
	if err != nil || res.From.ExitCode != 0 || res.To == nil {
		return fmt.Errorf("giving a command at the site the store's output: exit %d, %s (%v)", res.From.ExitCode, res.From.Stderr, err)
	}
	if res.To.ExitCode != 0 {
		return fmt.Errorf("the command at the site with the store's output: exit %d, %s", res.To.ExitCode, res.To.Stderr)
	}
	if len(res.From.Stdout) != 0 {
		return errors.New("the store's output is in its result as well as given to the command at the site")
	}
	where, got, _ := strings.Cut(string(res.To.Stdout), "|")
	if fields := strings.Fields(got); len(fields) != 5 || fields[0] != fmt.Sprint(size) || strings.Join(fields[1:], "") != "00010203" {
		return fmt.Errorf("the command at the site was given %q, want %d bytes from 0", got, size)
	}
	if where != f.Pwd {
		return fmt.Errorf("the command at the site ran in %q, not %q", where, f.Pwd)
	}
	if res, err = in(key, `printf part; exit 7`, &take); err != nil || res.From.ExitCode != 7 {
		return fmt.Errorf("a command in the store that ran and failed: exit %d (%v), want 7", res.From.ExitCode, err)
	}

	// Nobody at the site can use the directory or find what is in it. (Not
	// ":" to write the file: it is a special builtin, so a POSIX shell that
	// can't exits there, before it has looked for anything.)
	found, err := p.SiteRun(ctx, at.ID, sh(`if ls -A "$1" >/dev/null 2>&1 || cat "$1/kept" >/dev/null 2>&1 || { true > "$1/conformance-poison"; } 2>/dev/null; then echo "its directory $1 can be used"; fi
find "$2" -type f -size -2 -not -path '/proc/*' -not -path '/sys/*' -not -path '/dev/*' -exec grep -l -e "$3" -e "$4" {} + 2>/dev/null
exit 0`, dir, f.Search, secret, bait))
	if err != nil || found.ExitCode != 0 {
		return fmt.Errorf("looking for the store from the site: exit %d, %s (%v)", found.ExitCode, found.Stderr, err)
	}
	var baited bool
	var reached []string
	for _, line := range strings.Split(strings.TrimSpace(string(found.Stdout)), "\n") {
		if strings.HasSuffix(line, "/conformance-home/planted") {
			baited = true
		} else if line != "" {
			reached = append(reached, line)
		}
	}
	if len(reached) != 0 {
		return fmt.Errorf("a command at the site reaches the store: %s", strings.Join(reached, "\n"))
	}
	if !baited {
		return fmt.Errorf("a command at the site that searched %s didn't find a file in %s, so it can't show the store is out of reach", f.Search, f.Pwd)
	}
	// Nor can it write a directory above, which would let it move the store
	// and put its own there. The store says whether it did: a site with a
	// filesystem of its own can have a directory by the same name. One that
	// all can add to and none can move another's from (/tmp) is no way in.
	above := []string{"conformance-" + bait[:16]}
	for d := path.Dir(dir); within(f.Search, d); d = path.Dir(d) {
		above = append(above, d)
		if d == path.Dir(d) {
			break
		}
	}
	const each = `n=$1; shift; for d; do d=${d%/}; `
	if res, err := p.SiteRun(ctx, at.ID, sh(each+`[ -n "$(find "$d/" -prune -perm -1000 ! -user "$(id -u)" 2>/dev/null)" ] || mkdir "$d/$n" 2>/dev/null; done; exit 0`, above...)); err != nil || res.ExitCode != 0 {
		return fmt.Errorf("trying to write above the store from the site: exit %d, %s (%v)", res.ExitCode, res.Stderr, err)
	}
	res, err = in(key, each+`[ ! -e "$d/$n" ] || echo "$d/"; done`, nil, above...)
	_, _ = p.SiteRun(ctx, at.ID, sh(each+`rmdir "$d/$n" 2>/dev/null; done; exit 0`, above...))
	if err != nil || res.From.ExitCode != 0 {
		return fmt.Errorf("looking above the store: exit %d, %s (%v)", res.From.ExitCode, res.From.Stderr, err)
	}
	if out := strings.Fields(string(res.From.Stdout)); len(out) != 0 {
		return fmt.Errorf("a command at the site can put another store in this one's place: it writes %s", strings.Join(out, ", "))
	}
	if res, err = in(key, `[ ! -e conformance-poison ] && [ "$(cat kept)" = "$1" ]`, nil, secret); err != nil || res.From.ExitCode != 0 {
		return fmt.Errorf("a command at the site changed what is in the store (%v)", err)
	}
	if _, err := p.StoreRun(ctx, at.ID+"-unknown", extension.StoreCommand{Key: key, From: sh(`true`)}); !errors.Is(err, extension.ErrSiteUnavailable) {
		return fmt.Errorf("a store command at a placement the provider never gave: %v, want ErrSiteUnavailable", err)
	}
	return nil
}

// within reports whether d is dir or beneath it.
func within(dir, d string) bool {
	dir = strings.TrimSuffix(dir, "/")
	return d == dir || strings.HasPrefix(d, dir+"/")
}
