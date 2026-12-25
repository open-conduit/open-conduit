package ssh

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/conformance"
	"github.com/open-conduit/open-conduit/extension"
)

// storeRemote is a fake remote with a second account, keeper, whose home the
// run's account can't enter: it is closed while a command of the run's runs,
// as another account's would be to it.
type storeRemote struct {
	*fakeRemote
	keeper string
}

func newStoreRemote(t *testing.T) *storeRemote {
	t.Helper()
	if os.Getuid() == 0 {
		t.Skip("root can use a directory closed to its owner")
	}
	f := &storeRemote{fakeRemote: newFakeRemote(t)}
	bin := filepath.Dir(f.p.o.SSH)
	f.keeper = filepath.Join(filepath.Dir(f.home), "keeper-home")
	if err := os.Mkdir(f.keeper, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(f.keeper, 0o700) })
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
if [ "$user" = keeper ]; then home=`+quote(f.keeper)+`; else chmod 000 `+quote(f.keeper)+`; fi
cd "$home" || exit 255
export HOME="$home" PATH=`+quote(bin+":/usr/bin:/bin:/usr/sbin:/sbin")+`
/bin/sh -c "$*"
code=$?
chmod 700 `+quote(f.keeper)+`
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
	spooled, _ := filepath.Glob(filepath.Join(f.root+spoolDir, "*"))
	if len(left)+len(spooled) != 0 {
		t.Errorf("the command left %v %v", left, spooled)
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
		{"two accounts named", "", func(f *storeRemote, _ string) {
			another := f.settings
			another.StoreUser = "other"
			f.p.o.Remotes = func() []Settings { return []Settings{f.settings, another} }
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newStoreRemote(t)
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
