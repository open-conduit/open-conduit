package ssh

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/conformance"
	"github.com/open-conduit/open-conduit/extension"
)

// storeRemote is a fake remote with a second account, keeper, whose home the
// run's account can't enter, or put another in the place of: it is closed, and
// the directory it is in is held as it is, while a command of the run's runs,
// as another account's would be to it. (But for one that runs beside a command
// in the store, which must have it open.) refuse is a file with a word of the
// script whose connections fail.
type storeRemote struct {
	*fakeRemote
	keeper, above, refuse string
}

func newStoreRemote(t *testing.T) *storeRemote {
	t.Helper()
	if os.Getuid() == 0 {
		t.Skip("root can use a directory closed to its owner")
	}
	f := &storeRemote{fakeRemote: newFakeRemote(t)}
	bin := filepath.Dir(f.p.o.SSH)
	f.above = filepath.Dir(f.home)
	f.keeper, f.refuse = filepath.Join(f.above, "keeper-home"), filepath.Join(f.above, "refuse")
	if err := os.Mkdir(f.keeper, 0o700); err != nil {
		t.Fatal(err)
	}
	f.chmod(f.above, 0o700)
	t.Cleanup(func() { f.chmod(f.above, 0o700); f.chmod(f.keeper, 0o700) })
	write(t, f.p.o.SSH, `#!/bin/sh
printf '%s\n' "$*" >> `+quote(f.log)+`
user=
while [ $# -gt 0 ]; do
  case $1 in
    -l) user=$2; shift 2;;
    -o|-p|-i|-R|-F) shift 2;;
    -t|-T) shift;;
    *) break;;
  esac
done
shift
home=`+quote(f.home)+`
keeper=`+quote(f.keeper)+` above=`+quote(f.above)+`
if [ -f `+quote(f.refuse)+` ]; then
  case "$*" in *"$(cat `+quote(f.refuse)+`)"*) echo "connection refused" >&2; exit 255;; esac
fi
mode() { stat -c %a "$1" 2>/dev/null || stat -f %Lp "$1"; }
closed=
if [ "$user" = keeper ]; then home=$keeper; else
  case "$*" in *`+pipeDir+`/open-conduit-*) ;; *) closed="$(mode "$keeper") $(mode "$above")"; chmod 000 "$keeper"; chmod 500 "$above";; esac
fi
cd "$home" || exit 255
export HOME="$home" PATH=`+quote(bin+":/usr/bin:/bin:/usr/sbin:/sbin")+`
/bin/sh -c "$*"
code=$?
if [ -n "$closed" ]; then chmod "${closed#* }" "$above"; chmod "${closed% *}" "$keeper"; fi
exit $code
`, 0o700)
	write(t, filepath.Join(bin, "id"), `#!/bin/sh
case $HOME in `+quote(f.keeper)+`) echo 1002;; *) echo 1001;; esac
`, 0o700)
	write(t, filepath.Join(bin, "sudo"), "#!/bin/sh\nexit 1\n", 0o700)
	f.settings.StoreUser = "keeper"
	f.config = f.configFor(f.settings)
	return f
}

// chmod is os.Chmod, which no umask takes from.
func (f *storeRemote) chmod(path string, mode os.FileMode) {
	f.t.Helper()
	if err := os.Chmod(path, mode); err != nil {
		f.t.Fatal(err)
	}
}

func (f *storeRemote) place() extension.Placement {
	f.t.Helper()
	at, err := f.p.Place(context.Background(), extension.ResourceOwner{ExecutionID: "x"}, extension.ContainerPolicy{Config: f.config}, "")
	if err != nil {
		f.t.Fatal(err)
	}
	return at
}

// TestStoreConformance: the second account's directories are a store that
// keeps the contract, whatever a command of the run's account does.
func TestStoreConformance(t *testing.T) {
	f := newStoreRemote(t)
	if err := os.MkdirAll(f.root+f.ws, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := conformance.CheckContainerStore(conformance.StoreFixture{Provider: f.p, Policy: extension.ContainerPolicy{Config: f.config},
		Dir: f.ws, Pwd: f.root + f.ws, Search: filepath.Dir(f.root)}); err != nil {
		t.Fatal(err)
	}
}

// TestStoreToolbelt: a command in the store reaches the execution's toolbelt
// at paths in its own account, and nothing of the command stays.
func TestStoreToolbelt(t *testing.T) {
	f := newStoreRemote(t)
	at := f.place()
	if at.Store != "keeper@runner.test:22" {
		t.Fatalf("the placement's store is %q", at.Store)
	}
	site := extension.PlacedSite{Provider: Type, Placer: f.p, At: at, Toolbelt: f.tb, TokenFile: filepath.Join(filepath.Dir(f.tb), "token"),
		Env: map[string]string{"RUN": "layer"}, StoreSpace: "host-a/s", StoreFor: "git"}
	res, err := site.StoreRun(context.Background(), extension.StoreCommand{Key: "k",
		From: extension.SiteCommand{Argv: []string{"/bin/sh", "-c", `printf '%s\n' "$RUN" "$OS_ENDPOINT" "$OS_TOKEN_FILE" && cat "$OS_TOKEN_FILE"`}},
		To:   &extension.SiteCommand{Argv: []string{"/bin/sh", "-c", `cat; printf '\n%s|%s' "$RUN" "$OS_TOKEN_FILE"`}}})
	if err != nil || res.From.ExitCode != 0 || res.To == nil {
		t.Fatalf("%+v %v", res, err)
	}
	got := strings.Split(string(res.To.Stdout), "\n")
	if len(got) != 5 || got[0] != "layer" || got[3] != "toolbelt-token" || got[4] != "|" {
		t.Fatalf("the commands saw %q", got)
	}
	socket := strings.TrimPrefix(got[1], "unix://")
	if !strings.HasPrefix(socket, f.keeper+"/") || !strings.HasPrefix(got[2], f.keeper+"/") {
		t.Errorf("the store's toolbelt is at %q and its token at %q, want both in its own account", socket, got[2])
	}
	if !strings.Contains(read(t, f.log), "-R "+socket+":"+f.tb) {
		t.Error("the toolbelt's socket wasn't forwarded to the store's account")
	}
	left, _ := filepath.Glob(filepath.Join(f.keeper, storeDir, "run", "*"))
	pipes, _ := filepath.Glob(filepath.Join(f.root+pipeDir, "*"))
	if len(left)+len(pipes) != 0 {
		t.Errorf("the command left %v %v", left, pipes)
	}
}

// TestStoreGivesAsItGoes: what the store gives is read as it is written, and
// isn't kept on the way: the store's command here writes its second line only
// once the one at the site has read its first.
func TestStoreGivesAsItGoes(t *testing.T) {
	f := newStoreRemote(t)
	at := f.place()
	read := filepath.Join(t.TempDir(), "read")
	if out, err := exec.Command("mkfifo", read).CombinedOutput(); err != nil {
		t.Fatalf("mkfifo: %v %s", err, out)
	}
	sh := func(script string) extension.SiteCommand {
		return extension.SiteCommand{Argv: []string{"/bin/sh", "-c", script, "sh", read}, Timeout: 20 * time.Second}
	}
	take := sh(`read -r one; echo "$one" > "$1"; cat`)
	res, err := f.p.StoreRun(context.Background(), at.ID, extension.StoreCommand{Key: extension.StoreKey("s", "git", "k"), From: sh(`echo one; read -r said < "$1"; echo "$said, two"`), To: &take})
	if err != nil || res.From.ExitCode != 0 || res.To == nil || string(res.To.Stdout) != "one, two\n" {
		t.Fatalf("%+v %v", res, err)
	}
}

// TestStoreEndsTogether: when either end of the pipe never opens it, the other
// is let go, and nothing is left waiting on the remote.
func TestStoreEndsTogether(t *testing.T) {
	// unminding is a store command that exits with 0 though nobody read what
	// it wrote, as some do.
	const unminding = -1
	for _, tc := range []struct {
		name, refuse, says string
		to                 extension.SiteCommand
		from, code         int
	}{
		{"the store can't be reached", "exec > ", "connection refused", extension.SiteCommand{}, 0, 0},
		{"the site can't be reached", "exec < ", "connection refused", extension.SiteCommand{}, 0, 0},
		{"the site has no such directory", "", "nowhere", extension.SiteCommand{Dir: "/nowhere"}, 0, 0},
		{"nor does the store's command mind", "", "nowhere", extension.SiteCommand{Dir: "/nowhere"}, unminding, 0},
		{"the store's command fails", "", "", extension.SiteCommand{}, 9, 0},
		{"the site's command fails", "", "", extension.SiteCommand{Argv: []string{"/bin/sh", "-c", "cat >/dev/null; exit 9"}}, 0, 9},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newStoreRemote(t)
			at := f.place()
			if tc.refuse != "" {
				write(t, f.refuse, tc.refuse, 0o600)
			}
			if tc.to.Argv == nil {
				tc.to.Argv = []string{"wc", "-c"}
			}
			script := fmt.Sprintf("head -c 1000000 /dev/zero || exit; exit %d", tc.from)
			if tc.from == unminding {
				script = "head -c 1000000 /dev/zero; exit 0"
			}
			from := extension.SiteCommand{Argv: []string{"/bin/sh", "-c", script}}
			start := time.Now()
			res, err := f.p.StoreRun(context.Background(), at.ID, extension.StoreCommand{Key: extension.StoreKey("s", "git", "k"), From: from, To: &tc.to})
			if took := time.Since(start); took > siteTimeout/2 {
				t.Fatalf("it took %s: one end was left waiting", took)
			}
			if tc.says != "" {
				if !errors.Is(err, extension.ErrSiteUnavailable) || !strings.Contains(strings.ToLower(err.Error()), tc.says) {
					t.Fatalf("%+v %v, want the site unavailable: %s", res, err, tc.says)
				}
			} else if err != nil || res.From.ExitCode != tc.from || res.To == nil || res.To.ExitCode != tc.code {
				t.Fatalf("%+v %v, want exits %d and %d", res, err, tc.from, tc.code)
			}
			if pipes, _ := filepath.Glob(filepath.Join(f.root+pipeDir, "*")); len(pipes) != 0 {
				t.Errorf("it left %v", pipes)
			}
		})
	}
}

// TestStoreForgets: a key nothing has used for a while goes, and one in use
// stays.
func TestStoreForgets(t *testing.T) {
	f := newStoreRemote(t)
	at := f.place()
	run := func(key, script string) string {
		t.Helper()
		res, err := f.p.StoreRun(context.Background(), at.ID, extension.StoreCommand{Key: extension.StoreKey("s", "git", key), From: extension.SiteCommand{Argv: []string{"/bin/sh", "-c", script}}})
		if err != nil || res.From.ExitCode != 0 {
			t.Fatalf("%+v %v", res, err)
		}
		return string(res.From.Stdout)
	}
	run("old", "echo kept > f")
	run("new", "echo kept > f")
	used := filepath.Join(f.keeper, storeDir, extension.StoreKey("s", "git", "old"))
	long := time.Now().Add(-(storeDays + 2) * 24 * time.Hour)
	if err := os.Chtimes(used+".used", long, long); err != nil {
		t.Fatal(err)
	}
	if got := run("new", "cat f"); got != "kept\n" {
		t.Errorf("a key in use holds %q", got)
	}
	if _, err := os.Stat(used); !os.IsNotExist(err) {
		t.Errorf("a key unused for %d days is still there: %v", storeDays+2, err)
	}
}

// TestNoStore: a remote whose runs could reach the store, or that names two,
// has none, and doctor says why. Runs are placed there all the same.
func TestNoStore(t *testing.T) {
	for _, tc := range []struct {
		name, says string
		spoil      func(*storeRemote, string)
	}{
		{"one account", "are one account", func(f *storeRemote, bin string) {
			write(f.t, filepath.Join(bin, "id"), "#!/bin/sh\necho 1001\n", 0o700)
		}},
		{"runs as root", "act as root", func(f *storeRemote, bin string) {
			write(f.t, filepath.Join(bin, "id"), "#!/bin/sh\ncase $HOME in *keeper-home) echo 1002;; *) echo 0;; esac\n", 0o700)
		}},
		{"runs can sudo", "act as root", func(f *storeRemote, bin string) {
			write(f.t, filepath.Join(bin, "sudo"), "#!/bin/sh\nexit 0\n", 0o700)
		}},
		{"runs can use docker", "act as root (through the group docker)", func(f *storeRemote, bin string) {
			write(f.t, filepath.Join(bin, "id"), "#!/bin/sh\ncase \"$1 $HOME\" in -Gn*) echo oc docker;; *keeper-home) echo 1002;; *) echo 1001;; esac\n", 0o700)
		}},
		{"a home its group can write", "keeper-home, so a run could change", func(f *storeRemote, _ string) { f.chmod(f.keeper, 0o770) }},
		{"a home all can write", "keeper-home, so a run could change", func(f *storeRemote, _ string) { f.chmod(f.keeper, 0o1777) }},
		{"a directory above the home that others can write", "so a run could change", func(f *storeRemote, _ string) { f.chmod(f.above, 0o777) }},
		{"a file the store's shell reads", ".bashrc, so a run could change", func(f *storeRemote, _ string) {
			write(f.t, filepath.Join(f.keeper, ".bashrc"), "", 0o600)
			f.chmod(filepath.Join(f.keeper, ".bashrc"), 0o620)
		}},
		{"a file of another account's that the store's shell reads", ".profile, so a run could change", func(f *storeRemote, bin string) {
			write(f.t, filepath.Join(f.keeper, ".profile"), "", 0o600)
			// The store's own files are the test's, whatever account runs it.
			another := os.Getuid() + 1
			write(f.t, filepath.Join(bin, "ls"), fmt.Sprintf("#!/bin/sh\n/bin/ls \"$@\" | awk '/\\/\\.profile$/ { $3 = %d } { print }'\n", another), 0o700)
		}},
		{"a link to a file of another account's", ".bashrc (a link), so a run could change", func(f *storeRemote, _ string) {
			write(f.t, filepath.Join(f.home, ".bashrc"), "", 0o600)
			if err := os.Symlink(filepath.Join(f.home, ".bashrc"), filepath.Join(f.keeper, ".bashrc")); err != nil {
				f.t.Fatal(err)
			}
		}},
		{"a file sshd runs", "rc, so a run could change", func(f *storeRemote, _ string) {
			if err := os.Mkdir(filepath.Join(f.keeper, ".ssh"), 0o700); err != nil {
				f.t.Fatal(err)
			}
			write(f.t, filepath.Join(f.keeper, ".ssh", "rc"), "", 0o600)
			f.chmod(filepath.Join(f.keeper, ".ssh", "rc"), 0o602)
		}},
		{"a store that was open", "", nil},
		{"two accounts named", "", func(f *storeRemote, _ string) {
			another := f.settings
			another.StoreUser = "other"
			f.p.o.Remotes = func() []Settings { return []Settings{f.settings, another} }
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newStoreRemote(t)
			if tc.spoil == nil {
				// Its own directories are the store's to close.
				if err := os.MkdirAll(filepath.Join(f.keeper, storeDir), 0o700); err != nil {
					t.Fatal(err)
				}
				f.chmod(filepath.Join(f.keeper, storeDir), 0o777)
				write(t, filepath.Join(f.keeper, ".bashrc"), "", 0o644) // its own
				if at := f.place(); at.Store == "" {
					t.Error("a store that could be closed wasn't used")
				}
				return
			}
			tc.spoil(f, filepath.Dir(f.p.o.SSH))
			at := f.place()
			if at.Store != "" {
				t.Errorf("the placement has the store %q", at.Store)
			}
			if _, err := f.p.StoreRun(context.Background(), at.ID, extension.StoreCommand{Key: extension.StoreKey("s", "git", "k"), From: extension.SiteCommand{Argv: []string{"true"}}}); !errors.Is(err, extension.ErrSiteUnavailable) {
				t.Errorf("a command ran in a store there isn't: %v", err)
			}
			if h := f.p.Health(context.Background(), f.settings, "", false); h.Status != "ok" || tc.says != "" && !strings.Contains(strings.Join(h.Items, "\n"), tc.says) {
				t.Errorf("doctor says %+v, want an ok remote and why nothing is kept: %q", h, tc.says)
			}
		})
	}
	f := newStoreRemote(t)
	for _, user := range []string{"oc", "root", "-x"} {
		s := f.settings
		s.StoreUser = user
		if err := ValidateConfig(json.RawMessage(f.configFor(s).Data)); err == nil || !strings.Contains(err.Error(), "store_user") {
			t.Errorf("store_user %q: %v", user, err)
		}
	}
}
