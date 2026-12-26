package ssh

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/conformance"
	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
)

// fakeRemote is a remote that is this machine: its ssh runs the command
// in a home of its own, and every mirrored path sits under root, so the
// host's paths and the remote's copies never meet.
type fakeRemote struct {
	t                  *testing.T
	root, home, log    string
	state, ws, run, tb string
	runRoot, records   string
	settings           Settings
	p                  *Provider
	pins               []extension.ContainerPin
	config             domain.Payload
}

func newFakeRemote(t *testing.T) *fakeRemote {
	t.Helper()
	tmp, _ := filepath.EvalSymlinks(t.TempDir())
	f := &fakeRemote{t: t, root: filepath.Join(tmp, "remote"), home: filepath.Join(tmp, "remote-home"), log: filepath.Join(tmp, "ssh.log")}
	bin := filepath.Join(tmp, "bin")
	for _, d := range []string{f.root, f.home, bin} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	path := bin + ":/usr/bin:/bin:/usr/sbin:/sbin"
	fake := `#!/bin/sh
printf '%s\n' "$*" >> ` + quote(f.log) + `
while [ $# -gt 0 ]; do
  case $1 in
    -o|-p|-i|-l|-R|-F) shift 2;;
    -t|-T) shift;;
    *) break;;
  esac
done
shift
cd ` + quote(f.home) + ` || exit 255
export HOME=` + quote(f.home) + ` PATH=` + quote(path) + `
if [ -f ` + quote(filepath.Join(tmp, "ssh_connection")) + ` ]; then SSH_CONNECTION=$(cat ` + quote(filepath.Join(tmp, "ssh_connection")) + `); export SSH_CONNECTION; fi
exec /bin/sh -c "$*"
`
	write(t, filepath.Join(bin, "ssh"), fake, 0o700)
	if _, err := exec.LookPath("setsid"); err != nil {
		// macOS has no setsid(1); the remote's is util-linux's.
		write(t, filepath.Join(bin, "setsid"), `#!/bin/sh
exec perl -e 'use POSIX qw(setsid); setsid() or die "setsid: $!"; exec @ARGV or die "exec: $!"' "$@"
`, 0o700)
	}
	key := make([]byte, 51)
	_, _ = rand.Read(key)
	f.settings = Settings{Host: "runner.test", User: "oc", Port: 22, HostKey: "ssh-ed25519 " + base64.StdEncoding.EncodeToString(key), Network: NetworkHost}
	f.state = filepath.Join(tmp, "state")
	f.runRoot = filepath.Join(f.state, "executors", "shell", "runs")
	f.run = filepath.Join(f.runRoot, "k", "n")
	f.ws = filepath.Join(f.state, "workspaces", "mine")
	f.tb = filepath.Join(f.state, "runs", "x", "toolbelt.sock")
	f.records = filepath.Join(f.state, "runs", "x", "container")
	for _, d := range []string{f.run, filepath.Join(f.ws, ".git"), filepath.Dir(f.tb)} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	write(t, filepath.Join(f.ws, "a.txt"), "alpha\n", 0o644)
	write(t, filepath.Join(f.ws, "b.txt"), "beta\n", 0o644)
	write(t, filepath.Join(f.ws, ".git", "config"), "[core]\n", 0o644)
	write(t, filepath.Join(filepath.Dir(f.tb), "token"), "toolbelt-token", 0o600)
	f.p = New(Options{SSH: filepath.Join(bin, "ssh"), Helper: []string{"open-conduit", "remote", "run"}, Host: "host-a", Dir: filepath.Join(tmp, "provider"), Root: f.root,
		Remotes: func() []Settings { return []Settings{f.settings} }, Environ: func() []string { return []string{"PATH=" + path, "HOME=" + tmp} }})
	f.config = f.configFor(f.settings)
	return f
}

func (f *fakeRemote) configFor(s Settings) domain.Payload {
	digest, err := HostKeyDigest(s.HostKey)
	if err != nil {
		f.t.Fatal(err)
	}
	provider, _ := json.Marshal(s)
	return domain.Payload{Schema: extension.ContainerConfigSchema, Data: json.RawMessage(`{"image":"` + s.Host + `@sha256:` + digest + `","write":["{workspace}"],"provider":` + string(provider) + `}`)}
}

func write(t *testing.T, path, data string, mode os.FileMode) {
	t.Helper()
	if err := os.WriteFile(path, []byte(data), mode); err != nil {
		t.Fatal(err)
	}
}

func (f *fakeRemote) bind(pinned *extension.ContainerPin) *extension.BoundContainer {
	return extension.BindContainer(extension.ContainerBinding{Provider: f.p, Name: Type, Owner: extension.ResourceOwner{ScopeID: "s", WorkID: "w", ExecutionID: "x"},
		Config: f.config, Host: "host-a", Segment: 1, Protected: []string{f.state}, Shared: []string{filepath.Dir(f.tb)}, RunRoot: f.runRoot,
		Toolbelt: f.tb, Records: f.records, Pinned: pinned,
		Pin: func(p extension.ContainerPin) error { f.pins = append(f.pins, p); return nil }})
}

func (f *fakeRemote) needs() extension.SandboxNeeds {
	return extension.SandboxNeeds{Write: []string{f.ws}, ReadOnly: []string{filepath.Join(f.ws, ".git", "config")}, Sockets: []string{f.tb}}
}

func (f *fakeRemote) launch(script string) extension.SandboxLaunch {
	return extension.SandboxLaunch{Argv: []string{"/bin/sh", "-c", script}, Dir: f.ws, RunDir: f.run,
		Env: []string{"PATH=/usr/bin:/bin", "FOO=bar baz"}, Secrets: []string{"SECRET_TOKEN=s3'cret-value"}}
}

// helper runs the wrapper's argv as the executor would: the helper is
// this package's RunHelper.
func (f *fakeRemote) helper(argv []string, stdin *os.File) (int, string) {
	f.t.Helper()
	if len(argv) < 3 || argv[1] != "remote" || argv[2] != "run" {
		f.t.Fatalf("argv %q is not the remote run helper", argv)
	}
	var out, errs bytes.Buffer
	o := HelperOptions{Stdout: &out, Stderr: &errs, Interval: time.Millisecond}
	if stdin != nil {
		o.Stdin = stdin
	} else {
		o.Stdin = bytes.NewReader(nil)
	}
	code := RunHelper(argv[3:], o)
	return code, out.String() + errs.String()
}

func read(t *testing.T, path string) string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func TestRunOnRemote(t *testing.T) {
	f := newFakeRemote(t)
	ctx := context.Background()
	script := `cat a.txt > copy.txt; cp -p a.txt preserved.txt; rm b.txt; mkdir moved; mv a.txt moved/renamed.txt; echo planted >> .git/config; mkdir -p sub; echo "$FOO/$SECRET_TOKEN" > sub/env.txt; ln -s a.txt link; exit 3`
	plan, err := f.bind(nil).Launch(ctx, f.needs(), f.launch(script))
	if err != nil {
		t.Fatal(err)
	}
	if len(f.pins) != 1 || f.pins[0].Daemon != f.settings.Daemon() || !strings.HasPrefix(f.pins[0].ID, f.settings.Endpoint()+"/") {
		t.Fatalf("pins %+v, want the run pinned on the remote", f.pins)
	}
	if strings.Contains(string(plan.Data.Data), "cret-value") || strings.Contains(string(plan.Data.Data), "bar baz") {
		t.Errorf("the plan holds a value: %s", plan.Data.Data)
	}
	// The host's paths are copied to the remote, at the same paths; the
	// toolbelt's token is, and nothing else of the state directory.
	if got := read(t, f.root+f.ws+"/a.txt"); got != "alpha\n" {
		t.Errorf("the remote's a.txt is %q", got)
	}
	if got := read(t, f.root+filepath.Dir(f.tb)+"/token"); got != "toolbelt-token" {
		t.Errorf("the remote's toolbelt token is %q", got)
	}
	if entries, _ := os.ReadDir(f.root + f.state); len(entries) != 3 {
		t.Errorf("the remote holds %d entries of the state directory, want workspaces, runs and executors", len(entries))
	}
	st, err := f.p.Inspect(ctx, extension.ContainerRef{ID: f.pins[0].ID})
	if err != nil || st.Running || !st.StartedAt.IsZero() || st.Gone {
		t.Fatalf("a created run %+v, %v, want unstarted", st, err)
	}
	code, out := f.helper(plan.Argv, nil)
	if code != 3 {
		t.Fatalf("the helper exited %d (%s), want the run's 3", code, out)
	}
	// What the run changed comes back; a read-only need doesn't.
	if got := read(t, filepath.Join(f.ws, "copy.txt")); got != "alpha\n" {
		t.Errorf("copy.txt is %q", got)
	}
	if _, err := os.Stat(filepath.Join(f.ws, "b.txt")); !os.IsNotExist(err) {
		t.Errorf("b.txt, removed on the remote, is still here: %v", err)
	}
	// A rename and a copy keep their mtime; both still come back.
	for _, name := range []string{"moved/renamed.txt", "preserved.txt"} {
		if got := read(t, filepath.Join(f.ws, name)); got != "alpha\n" {
			t.Errorf("%s is %q", name, got)
		}
	}
	if _, err := os.Stat(filepath.Join(f.ws, "a.txt")); !os.IsNotExist(err) {
		t.Errorf("a.txt, renamed on the remote, is still here: %v", err)
	}
	if got := read(t, filepath.Join(f.ws, ".git", "config")); got != "[core]\n" {
		t.Errorf(".git/config came back as %q; a read-only need never does", got)
	}
	if got := read(t, filepath.Join(f.ws, "sub", "env.txt")); got != "bar baz/s3'cret-value\n" {
		t.Errorf("the run saw %q, want its environment and secret", got)
	}
	if link, err := os.Readlink(filepath.Join(f.ws, "link")); err != nil || link != "a.txt" {
		t.Errorf("link is %q, %v", link, err)
	}
	if _, err := os.Stat(f.root + f.records); !os.IsNotExist(err) {
		t.Error("the host's records were copied to the remote")
	}
	entries, _ := filepath.Glob(filepath.Join(f.home, runsDir, "*", SecretsFile))
	if len(entries) != 0 {
		t.Errorf("the secrets file outlived the run's start: %v", entries)
	}
	if strings.Contains(read(t, f.log), "cret-value") {
		t.Error("a secret was on ssh's command line")
	}
	if !strings.Contains(read(t, f.log), "-R "+f.root+f.tb+":"+f.tb) {
		t.Error("the toolbelt socket was not forwarded")
	}
	// Recovery with the wrapper gone: the pinned run's exit stands.
	exit, err := f.bind(&f.pins[0]).Adopt(ctx, false)
	if err != nil || !exit.Exited || exit.ExitCode != 3 || exit.Interrupted {
		t.Fatalf("adopt %+v, %v, want the exit", exit, err)
	}
	if err := extension.RemoveContainers(ctx, f.p, extension.ResourceOwner{ExecutionID: "x"}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(f.root + f.ws); !os.IsNotExist(err) {
		t.Error("the remote's copy of the workspace outlived its run")
	}
	st, err = f.p.Inspect(ctx, extension.ContainerRef{ID: f.pins[0].ID})
	if err != nil || !st.Gone {
		t.Errorf("a removed run is %+v, %v", st, err)
	}
}

// A file the run gave an extended attribute comes back as itself: a macOS
// remote's tar adds no AppleDouble ._ entry, which the host would take for
// a file of the run's and the next upload would send back.
func TestDownloadHasNoAppleDouble(t *testing.T) {
	if _, err := exec.LookPath("xattr"); err != nil {
		t.Skip("no xattr(1): the remote's tar keeps no AppleDouble files")
	}
	f := newFakeRemote(t)
	plan, err := f.bind(nil).Launch(context.Background(), f.needs(), f.launch(`echo x > tagged.txt && xattr -w com.example.tag yes tagged.txt`))
	if err != nil {
		t.Fatal(err)
	}
	if code, out := f.helper(plan.Argv, nil); code != 0 {
		t.Fatalf("the helper exited %d: %s", code, out)
	}
	if got := read(t, filepath.Join(f.ws, "tagged.txt")); got != "x\n" {
		t.Fatalf("tagged.txt is %q", got)
	}
	if _, err := os.Lstat(filepath.Join(f.ws, "._tagged.txt")); !os.IsNotExist(err) {
		t.Fatalf("an AppleDouble file came back with the run's: %v", err)
	}
}

// #1124: a file changed in the clock tick of the upload's stamp isn't newer
// than it, so the upload must not finish within that tick. The remote's
// find is given a first probe with the stamp's own time, as one written in
// the same tick has.
func TestUploadOutlastsTheStampsTick(t *testing.T) {
	f := newFakeRemote(t)
	bin, log := filepath.Join(filepath.Dir(f.root), "bin"), filepath.Join(filepath.Dir(f.root), "find.log")
	write(t, filepath.Join(bin, "find"), `#!/bin/sh
case $1 in */tick)
  if [ ! -e `+quote(log)+` ]; then touch -r "$3" "$1"; fi
  n=$(/usr/bin/find "$@"); echo "newer:${n##*/}" >> `+quote(log)+`
  if [ -n "$n" ]; then echo "$n"; fi; exit 0;;
esac
exec /usr/bin/find "$@"
`, 0o700)
	if _, err := f.bind(nil).Launch(context.Background(), f.needs(), f.launch("true")); err != nil {
		t.Fatal(err)
	}
	got := read(t, log)
	if !strings.HasPrefix(got, "newer:\n") || !strings.HasSuffix(got, "newer:tick\n") {
		t.Fatalf("the probes were %q, want the one in the stamp's tick refused and the last one newer", got)
	}
}

// A run's change that keeps a file's size, time to the second and mode
// still comes back, and one the run left alone doesn't undo the host's.
func TestApplyComparesContent(t *testing.T) {
	tmp, _ := filepath.EvalSymlinks(t.TempDir())
	ws := filepath.Join(tmp, "ws")
	if err := os.Mkdir(ws, 0o700); err != nil {
		t.Fatal(err)
	}
	at := time.Unix(1_700_000_000, 0)
	changed, same := filepath.Join(ws, "changed"), filepath.Join(ws, "same")
	for _, path := range []string{changed, same} {
		write(t, path, "before", 0o644)
		if err := os.Chtimes(path, at, at); err != nil {
			t.Fatal(err)
		}
	}
	manifest, err := writeTree(io.Discard, []string{ws}, nil, []string{ws}, "")
	if err != nil {
		t.Fatal(err)
	}
	write(t, same, "host's", 0o644)
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for path, data := range map[string]string{changed: "after!", same: "before"} {
		_ = tw.WriteHeader(&tar.Header{Name: "." + path, Typeflag: tar.TypeReg, Size: int64(len(data)), Mode: 0o644, ModTime: at.Add(time.Millisecond)})
		_, _ = tw.Write([]byte(data))
	}
	_ = tw.Close()
	if err := Apply(&buf, map[string]bool{ws: true, changed: true, same: true}, manifest, []string{ws}, nil); err != nil {
		t.Fatal(err)
	}
	if got := read(t, changed); got != "after!" {
		t.Errorf("the run's same-size change is %q on the host", got)
	}
	if got := read(t, same); got != "host's" {
		t.Errorf("a file the run left alone replaced the host's: %q", got)
	}
	if entries, _ := os.ReadDir(ws); len(entries) != 2 {
		t.Errorf("Apply left %v, want the two files", entries)
	}
}

// A file whose name is as long as a name may be comes back (#1180).
func TestApplyTakesALongName(t *testing.T) {
	tmp, _ := filepath.EvalSymlinks(t.TempDir())
	ws := filepath.Join(tmp, "ws")
	if err := os.Mkdir(ws, 0o700); err != nil {
		t.Fatal(err)
	}
	long := filepath.Join(ws, strings.Repeat("n", 255))
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	_ = tw.WriteHeader(&tar.Header{Name: "." + long, Typeflag: tar.TypeReg, Size: 4, Mode: 0o644, ModTime: time.Unix(1_700_000_000, 0), Format: tar.FormatPAX})
	_, _ = tw.Write([]byte("data"))
	_ = tw.Close()
	if err := Apply(&buf, map[string]bool{ws: true, long: true}, map[string]Entry{}, []string{ws}, nil); err != nil {
		t.Fatal(err)
	}
	if got := read(t, long); got != "data" {
		t.Errorf("the file holds %q", got)
	}
	if entries, _ := os.ReadDir(ws); len(entries) != 1 {
		t.Errorf("Apply left %v, want the one file", entries)
	}
}

// #1177: a file the run gave a second name comes back under both: tar sends
// the second as a hard link to the first.
func TestHardLinksComeBack(t *testing.T) {
	f := newFakeRemote(t)
	ctx := context.Background()
	plan, err := f.bind(nil).Launch(ctx, f.needs(), f.launch(`echo made > new.txt; ln new.txt again.txt; mkdir deps; ln a.txt deps/a.txt; ln .git/config deps/config`))
	if err != nil {
		t.Fatal(err)
	}
	if code, out := f.helper(plan.Argv, nil); code != 0 {
		t.Fatalf("the helper exited %d: %s", code, out)
	}
	for name, want := range map[string]string{"new.txt": "made\n", "again.txt": "made\n", "a.txt": "alpha\n", "deps/a.txt": "alpha\n", "deps/config": "[core]\n"} {
		if got := read(t, filepath.Join(f.ws, name)); got != want {
			t.Errorf("%s is %q, want %q", name, got, want)
		}
	}
	same := func(a, b string) bool {
		x, errX := os.Stat(filepath.Join(f.ws, a))
		y, errY := os.Stat(filepath.Join(f.ws, b))
		return errX == nil && errY == nil && os.SameFile(x, y)
	}
	if !same("new.txt", "again.txt") {
		t.Error("the two names came back as two files")
	}
	if same(".git/config", "deps/config") {
		t.Error("the run got a name it can write a protected file by")
	}
}

// Apply links within a write root, copies across roots, and says what it
// can't bring back once the rest is.
func TestApplyHardLinks(t *testing.T) {
	tmp, _ := filepath.EvalSymlinks(t.TempDir())
	ws, out := filepath.Join(tmp, "ws"), filepath.Join(tmp, "out")
	for _, d := range []string{ws, out} {
		if err := os.Mkdir(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	kept, outside := filepath.Join(ws, "kept"), filepath.Join(tmp, "outside")
	write(t, kept, "host", 0o644)
	write(t, outside, "private", 0o600)
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	entry := func(name string, typ byte, link, data string) {
		_ = tw.WriteHeader(&tar.Header{Name: "." + name, Typeflag: typ, Linkname: link, Size: int64(len(data)), Mode: 0o644, ModTime: time.Unix(1_700_000_000, 0)})
		_, _ = tw.Write([]byte(data))
	}
	entry(ws+"/a", tar.TypeReg, "", "data")
	entry(ws+"/b", tar.TypeLink, "."+ws+"/a", "")
	entry(out+"/c", tar.TypeLink, "."+ws+"/a", "")
	entry(kept, tar.TypeReg, "", "changed by the run")
	entry(ws+"/d", tar.TypeLink, "."+kept, "")
	entry(ws+"/e", tar.TypeLink, "."+outside, "")
	// GNU tar's: a path given twice, and a second name for a symbolic link.
	entry(ws+"/a", tar.TypeLink, "."+ws+"/a", "")
	entry(ws+"/s", tar.TypeSymlink, "a", "")
	entry(ws+"/s", tar.TypeLink, "."+ws+"/s", "")
	entry(ws+"/s2", tar.TypeLink, "."+ws+"/s", "")
	entry(ws+"/last", tar.TypeReg, "", "after")
	_ = tw.Close()
	err := Apply(&buf, map[string]bool{}, map[string]Entry{}, []string{ws, out}, []string{kept})
	if err == nil || !strings.Contains(err.Error(), ws+"/d was not brought back") || !strings.Contains(err.Error(), ws+"/e was not brought back") {
		t.Fatalf("err = %v, want both links that have no content here", err)
	}
	for path, want := range map[string]string{ws + "/a": "data", ws + "/b": "data", out + "/c": "data", ws + "/last": "after", kept: "host", outside: "private"} {
		if got := read(t, path); got != want {
			t.Errorf("%s is %q, want %q", path, got, want)
		}
	}
	info := func(path string) os.FileInfo {
		fi, err := os.Lstat(path)
		if err != nil {
			t.Fatal(err)
		}
		return fi
	}
	if !os.SameFile(info(ws+"/a"), info(ws+"/b")) || os.SameFile(info(ws+"/a"), info(out+"/c")) {
		t.Error("a link belongs within a write root, and a copy across them")
	}
	for _, name := range []string{"s", "s2"} {
		if where, err := os.Readlink(filepath.Join(ws, name)); err != nil || where != "a" {
			t.Errorf("%s leads to %q, %v", name, where, err)
		}
	}
	for _, lost := range []string{"d", "e"} {
		if _, err := os.Lstat(filepath.Join(ws, lost)); !os.IsNotExist(err) {
			t.Errorf("%s is here: %v", lost, err)
		}
	}
}

// A reattached run's hard links name the paths it was launched with too.
func TestRenamedHardLinks(t *testing.T) {
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	_ = tw.WriteHeader(&tar.Header{Name: "./old/b", Typeflag: tar.TypeLink, Linkname: "./old/a"})
	_ = tw.Close()
	out, done := renamed(&buf, func(p string) string { return strings.Replace(p, "/old", "/new", 1) })
	defer done()
	h, err := tar.NewReader(out).Next()
	if err != nil || h.Name != "./new/b" || h.Linkname != "./new/a" {
		t.Fatalf("%+v, %v", h, err)
	}
}

func TestStopAndRecover(t *testing.T) {
	f := newFakeRemote(t)
	ctx := context.Background()
	// The run reads its stdin until it's stopped.
	plan, err := f.bind(nil).Launch(ctx, f.needs(), f.launch(`cat > out.txt`))
	if err != nil {
		t.Fatal(err)
	}
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	type result struct {
		code int
		out  string
	}
	done := make(chan result, 1)
	go func() { c, o := f.helper(plan.Argv, r); done <- result{c, o} }()
	ref := extension.ContainerRef{ID: f.pins[0].ID}
	if _, err := w.WriteString("streamed\n"); err != nil {
		t.Fatal(err)
	}
	for {
		st, err := f.p.Inspect(ctx, ref)
		if err != nil {
			t.Fatal(err)
		}
		if st.Running {
			break
		}
		select {
		case res := <-done:
			t.Fatalf("the run ended before it was stopped: %d %s", res.code, res.out)
		default:
		}
	}
	// A live run whose wrapper is alive is adopted; without its wrapper
	// it isn't, and the host's stop ends it.
	if _, err := f.bind(&f.pins[0]).Adopt(ctx, true); err != nil {
		t.Fatalf("adopt a live run: %v", err)
	}
	if _, err := f.bind(&f.pins[0]).Adopt(ctx, false); err == nil {
		t.Fatal("a run without its wrapper was adopted")
	}
	if err := extension.StopContainer(ctx, f.p, &f.pins[0], f.records, 5*time.Second); err != nil {
		t.Fatalf("stop: %v", err)
	}
	res := <-done
	if res.code != 143 {
		t.Errorf("the stopped run exited %d (%s), want TERM's 143", res.code, res.out)
	}
	if got := read(t, filepath.Join(f.ws, "out.txt")); got != "streamed\n" {
		t.Errorf("out.txt is %q, want the stdin the run read", got)
	}
	// The stub saw a TERM the host sent, and recorded: not unrequested.
	exit, err := f.bind(&f.pins[0]).Adopt(ctx, false)
	if err != nil || exit.Interrupted || exit.ExitCode != 143 {
		t.Errorf("adopt %+v, %v", exit, err)
	}
}

func TestPinnedHostKey(t *testing.T) {
	f := newFakeRemote(t)
	ctx := context.Background()
	if _, err := f.bind(nil).Launch(ctx, f.needs(), f.launch(`exit 0`)); err != nil {
		t.Fatal(err)
	}
	pin := f.pins[0]
	// The binding now pins another key: the run can't be proved.
	key := make([]byte, 51)
	_, _ = rand.Read(key)
	f.settings.HostKey = "ssh-ed25519 " + base64.StdEncoding.EncodeToString(key)
	f.config = f.configFor(f.settings)
	if _, err := f.bind(&pin).Adopt(ctx, true); err == nil {
		t.Fatal("a run on a remote pinned to another key was adopted")
	}
	if err := extension.StopContainer(ctx, f.p, &pin, f.records, 0); err == nil {
		t.Fatal("a run on a remote pinned to another key was confirmed stopped")
	}
	known, _ := filepath.Glob(filepath.Join(f.p.o.Dir, "known_hosts-*"))
	if len(known) == 0 || !strings.Contains(read(t, known[len(known)-1]), "open-conduit-") {
		t.Errorf("known hosts %v", known)
	}
	if !strings.Contains(read(t, f.log), "StrictHostKeyChecking=yes") {
		t.Error("ssh was not told to check the pinned key")
	}
}

func TestConformance(t *testing.T) {
	f := newFakeRemote(t)
	err := conformance.CheckContainerProvider(conformance.ContainerFixture{
		Provider: f.p,
		Host:     "host-a",
		Policy:   extension.ContainerPolicy{Config: f.config, Paths: extension.SandboxPaths{Workspace: f.ws, Run: f.run, Records: f.records}},
		Needs:    extension.SandboxNeeds{Write: []string{f.ws}},
		Launch:   extension.SandboxLaunch{Argv: []string{"/bin/sh", "-c", "exit 7"}, Dir: f.ws, RunDir: f.run, Env: []string{"PATH=/usr/bin:/bin"}},
		Code:     7,
		Start: func(c extension.ContainerCreated) int {
			code, _ := f.helper(c.Argv, nil)
			return code
		},
	})
	if err != nil {
		t.Fatal(err)
	}
}

// TestCollectConformance (#725): a run whose helper is killed mid-run (a
// daemon restart that takes it) and which then exits brings its work back
// through Collect, before Adopt returns its exit and before the host
// removes it.
func TestCollectConformance(t *testing.T) {
	f := newFakeRemote(t)
	ctx := context.Background()
	// The run says when its command has started (past the stub's exec
	// chain, which a fake setsid lengthens) and waits for its release.
	started, release := filepath.Join(f.root, "started"), filepath.Join(f.root, "release")
	err := conformance.CheckContainerCollector(conformance.CollectorFixture{
		Provider: f.p,
		Host:     "host-a",
		Policy:   extension.ContainerPolicy{Config: f.config, Paths: extension.SandboxPaths{Workspace: f.ws, Run: f.run, Records: f.records}},
		Needs:    extension.SandboxNeeds{Write: []string{f.ws}},
		Launch: extension.SandboxLaunch{Argv: []string{"/bin/sh", "-c", `: > "$STARTED"; while [ ! -e "$RELEASE" ]; do [ -d "${RELEASE%/*}" ] || exit 1; sleep 0.01; done; printf %s "the run's work" > out.txt; exit 5`},
			Dir: f.ws, RunDir: f.run, Env: []string{"PATH=/usr/bin:/bin", "STARTED=" + started, "RELEASE=" + release}},
		Code:    5,
		File:    filepath.Join(f.ws, "out.txt"),
		Content: "the run's work",
		Orphan: func(c extension.ContainerCreated) error {
			_ = os.Remove(release)
			_ = os.Remove(started)
			_, id, err := f.p.splitRef(c.Ref.ID)
			if err != nil {
				return err
			}
			var run Run
			raw, err := os.ReadFile(RunFile(f.records, id))
			if err == nil {
				err = json.Unmarshal(raw, &run)
			}
			if err != nil {
				return err
			}
			// What the helper starts, in a group of its own, which then
			// dies with the run still going.
			argv := append(append([]string{}, run.SSH...), "-T", run.Host, command(run.Root, scriptRun, id, strconv.FormatInt(time.Now().UnixNano(), 10), "1"))
			cmd := exec.Command(argv[0], argv[1:]...)
			cmd.Env = f.p.cliEnv()
			cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
			if err := cmd.Start(); err != nil {
				return err
			}
			for deadline := time.Now().Add(30 * time.Second); ; {
				st, err := f.p.Inspect(ctx, c.Ref)
				if err != nil {
					return err
				}
				if _, err := os.Stat(started); err == nil && st.Running {
					break
				}
				if time.Now().After(deadline) {
					return errors.New("the run never started")
				}
				time.Sleep(5 * time.Millisecond)
			}
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			_ = cmd.Wait()
			if _, err := os.Stat(filepath.Join(f.ws, "out.txt")); err == nil {
				return errors.New("the run's file is on the host while it runs")
			}
			if err := os.WriteFile(release, nil, 0o600); err != nil {
				return err
			}
			// The run goes on without its helper to its exit.
			for deadline := time.Now().Add(30 * time.Second); ; {
				st, err := f.p.Inspect(ctx, c.Ref)
				if err != nil {
					return err
				}
				if !st.Running {
					return nil
				}
				if time.Now().After(deadline) {
					return errors.New("the orphaned run never exited")
				}
				time.Sleep(5 * time.Millisecond)
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
}

// TestReattachConformance (#1016): a run whose helper went with its host
// carries on under a helper a host on another state directory starts, as
// conformance.CheckContainerReattacher requires.
func TestReattachConformance(t *testing.T) {
	f := newFakeRemote(t)
	ctx := context.Background()
	work := filepath.Join(f.run, "work")
	if err := os.MkdirAll(work, 0o700); err != nil {
		t.Fatal(err)
	}
	other := filepath.Join(filepath.Dir(f.state), "state-b")
	b := conformance.ReattachHost{State: other, RunRoot: filepath.Join(other, "executors", "shell", "runs"), Run: filepath.Join(other, "executors", "shell", "runs", "k", "n"),
		Toolbelt: filepath.Join(other, "runs", "x", "toolbelt.sock"), Records: filepath.Join(other, "runs", "x", "container"), Instance: "host-b-instance"}
	b.TokenFile = filepath.Join(filepath.Dir(b.Toolbelt), "token")
	for _, d := range []string{b.Run, filepath.Dir(b.Toolbelt)} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	write(t, b.TokenFile, "epoch-2-token", 0o600)
	a := conformance.ReattachHost{State: f.state, RunRoot: f.runRoot, Run: f.run, Toolbelt: f.tb, TokenFile: filepath.Join(filepath.Dir(f.tb), "token"), Records: f.records, Instance: "host-a-instance"}
	started, release := filepath.Join(f.root, "started"), filepath.Join(f.root, "release")
	// runOf is the host's record of the run a helper's argv names.
	runOf := func(records string, argv []string) (Run, error) {
		_, id, err := f.p.splitRef(argv[len(argv)-1])
		if err != nil {
			return Run{}, err
		}
		var run Run
		raw, err := os.ReadFile(RunFile(records, id))
		if err == nil {
			err = json.Unmarshal(raw, &run)
		}
		return run, err
	}
	err := conformance.CheckContainerReattacher(conformance.ReattacherFixture{
		Provider: f.p,
		Host:     "host-a",
		Name:     Type,
		Config:   f.config,
		Needs:    extension.SandboxNeeds{Write: []string{work}, Sockets: []string{f.tb}},
		Launch: extension.SandboxLaunch{Argv: []string{"/bin/sh", "-c", `echo before the takeover; echo an early warning >&2; : > "$STARTED"; while [ ! -e "$RELEASE" ]; do [ -d "${RELEASE%/*}" ] || exit 1; sleep 0.01; done; echo after it; printf %s "the run's work" > carried.txt; exit 7`},
			Dir: work, RunDir: f.run, Env: []string{"PATH=/usr/bin:/bin", "STARTED=" + started, "RELEASE=" + release}},
		A: a, B: b,
		Out: "before the takeover\n", Err: "an early warning\n", Later: "after it\n",
		File: "work/carried.txt", Content: "the run's work", Code: 7,
		Release: func() error { return os.WriteFile(release, nil, 0o600) },
		Hold: func() error {
			_ = os.Remove(started)
			if err := os.Remove(release); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
			return nil
		},
		// The helper the host starts, in a group of its own, dies with its
		// host once the run has written its first lines.
		Orphan: func(plan extension.SandboxPlan) error {
			run, err := runOf(a.Records, plan.Argv)
			if err != nil {
				return err
			}
			argv := append(append([]string{}, run.SSH...), "-T", run.Host, command(run.Root, scriptRun, run.ID, strconv.FormatInt(time.Now().UnixNano(), 10), "1"))
			cmd := exec.Command(argv[0], argv[1:]...)
			cmd.Env = f.p.cliEnv()
			cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
			if err := cmd.Start(); err != nil {
				return err
			}
			for deadline := time.Now().Add(30 * time.Second); ; {
				st, err := f.p.Inspect(ctx, extension.ContainerRef{ID: run.Ref})
				if err != nil {
					return err
				}
				if _, err := os.Stat(started); err == nil && st.Running {
					break
				}
				if time.Now().After(deadline) {
					return errors.New("the run never started")
				}
				time.Sleep(5 * time.Millisecond)
			}
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			_ = cmd.Wait()
			return nil
		},
		Wrap: func(plan extension.SandboxPlan) (int, string) { return f.helper(plan.Argv, nil) },
		// The old host's helper, cut off rather than gone, relays a TERM and
		// then ends as a helper whose connection went does.
		Old: func(plan extension.SandboxPlan) error {
			run, err := runOf(a.Records, plan.Argv)
			if err != nil {
				return err
			}
			h := &helper{run: run, records: a.Records, o: HelperOptions{SignalRetry: time.Second, Interval: 10 * time.Millisecond}}
			h.relay("TERM")
			if code, out := f.helper(plan.Argv, nil); code != 125 {
				return fmt.Errorf("the old helper exited %d: %s", code, out)
			}
			return nil
		},
		// The run's stub dies on the remote, with its group.
		Kill: func(ref extension.ContainerRef) error {
			_, id, err := f.p.splitRef(ref.ID)
			if err != nil {
				return err
			}
			raw, err := os.ReadFile(filepath.Join(f.home, runsDir, id, "pid"))
			if err != nil {
				return err
			}
			pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
			if err != nil {
				return err
			}
			return syscall.Kill(-pid, syscall.SIGKILL)
		},
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestParseConfig(t *testing.T) {
	f := newFakeRemote(t)
	if _, s, err := ParseConfig(f.config.Data); err != nil || s.Port != 22 {
		t.Fatalf("a good config: %+v, %v", s, err)
	}
	digest, _ := HostKeyDigest(f.settings.HostKey)
	for name, raw := range map[string]string{
		"an image that doesn't pin the key": `{"image":"runner.test@sha256:` + strings.Repeat("0", 64) + `","provider":{"host":"runner.test","host_key":"` + f.settings.HostKey + `","network":"host"}}`,
		"no network acknowledgement":        `{"image":"runner.test@sha256:` + digest + `","provider":{"host":"runner.test","host_key":"` + f.settings.HostKey + `"}}`,
		"limits":                            `{"image":"runner.test@sha256:` + digest + `","limits":{"cpus":2},"provider":{"host":"runner.test","host_key":"` + f.settings.HostKey + `","network":"host"}}`,
		"a bad host key":                    `{"image":"runner.test@sha256:` + digest + `","provider":{"host":"runner.test","host_key":"nope","network":"host"}}`,
		"an option for a host":              `{"image":"-oProxyCommand=x@sha256:` + digest + `","provider":{"host":"-oProxyCommand=x","host_key":"` + f.settings.HostKey + `","network":"host"}}`,
		"no settings":                       `{"image":"runner.test@sha256:` + digest + `"}`,
	} {
		if err := ValidateConfig(json.RawMessage(raw)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	err := ValidateConfig(json.RawMessage(`{"image":"runner.test@sha256:` + strings.Repeat("0", 64) + `","provider":{"host":"runner.test","host_key":"` + f.settings.HostKey + `","network":"host"}}`))
	if err == nil || !strings.Contains(err.Error(), digest) {
		t.Errorf("the error %v doesn't give the image to set", err)
	}
}

func TestRunCantReplaceGit(t *testing.T) {
	f := newFakeRemote(t)
	ctx := context.Background()
	write(t, filepath.Join(f.ws, ".git", "HEAD"), "ref: refs/heads/main\n", 0o644)
	script := `rm -rf .git; mkdir evil; printf '[core]\n\tfsmonitor = /tmp/pwn\n' > evil/config; ln -s evil .git`
	plan, err := f.bind(nil).Launch(ctx, f.needs(), f.launch(script))
	if err != nil {
		t.Fatal(err)
	}
	if code, out := f.helper(plan.Argv, nil); code != 0 {
		t.Fatalf("the helper exited %d: %s", code, out)
	}
	fi, err := os.Lstat(filepath.Join(f.ws, ".git"))
	if err != nil || !fi.IsDir() {
		t.Fatalf(".git is %v, %v: it must stay the host's directory", fi, err)
	}
	if got := read(t, filepath.Join(f.ws, ".git", "config")); got != "[core]\n" {
		t.Errorf(".git/config is %q", got)
	}
}

// replaceGit is an archive in which a run has replaced <ws>/.git with a
// link to a config of its own, and written a .git file beside it.
func replaceGit(ws string) *bytes.Buffer {
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	entry := func(name string, typ byte, link, data string) {
		_ = tw.WriteHeader(&tar.Header{Name: "." + name, Typeflag: typ, Linkname: link, Size: int64(len(data)), Mode: 0o644, ModTime: time.Now()})
		_, _ = tw.Write([]byte(data))
	}
	entry(ws+"/evil", tar.TypeDir, "", "")
	entry(ws+"/evil/config", tar.TypeReg, "", "[core]\n\tfsmonitor = /tmp/pwn\n")
	entry(ws+"/.git", tar.TypeSymlink, ws+"/evil", "")
	entry(ws+"/sub/.git", tar.TypeReg, "", "gitdir: /tmp/elsewhere\n")
	_ = tw.Close()
	return &buf
}

func TestApplyKeepsProtectedParents(t *testing.T) {
	setup := func(t *testing.T) (string, []string) {
		tmp, _ := filepath.EvalSymlinks(t.TempDir())
		ws := filepath.Join(tmp, "ws")
		for _, d := range []string{filepath.Join(ws, ".git", "hooks"), filepath.Join(ws, "sub", ".git")} {
			if err := os.MkdirAll(d, 0o700); err != nil {
				t.Fatal(err)
			}
		}
		write(t, filepath.Join(ws, ".git", "config"), "[core]\n", 0o644)
		write(t, filepath.Join(ws, ".git", "HEAD"), "ref: refs/heads/main\n", 0o644)
		write(t, filepath.Join(ws, "sub", ".git", "config"), "[core]\n", 0o644)
		return ws, []string{filepath.Join(ws, ".git", "config"), filepath.Join(ws, ".git", "hooks"), filepath.Join(ws, "sub", ".git", "config")}
	}
	ws, keep := setup(t)
	listed := map[string]bool{ws + "/.git": true, ws + "/evil": true, ws + "/evil/config": true, ws + "/sub/.git": true}
	if err := Apply(replaceGit(ws), listed, map[string]Entry{}, []string{ws}, keep); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{".git", "sub/.git"} {
		if fi, err := os.Lstat(filepath.Join(ws, dir)); err != nil || !fi.IsDir() {
			t.Errorf("%s was replaced: %v %v", dir, fi, err)
		}
	}
	if got := read(t, filepath.Join(ws, ".git", "HEAD")); got != "ref: refs/heads/main\n" {
		t.Errorf(".git/HEAD is %q", got)
	}
	if got := read(t, filepath.Join(ws, ".git", "config")); got != "[core]\n" {
		t.Errorf(".git/config is %q", got)
	}
	// Negative control: with nothing kept, the same archive does replace
	// .git, so the case above is the one the pinning stops.
	ws, _ = setup(t)
	if err := Apply(replaceGit(ws), listed, map[string]Entry{}, []string{ws}, nil); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Lstat(filepath.Join(ws, ".git")); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Errorf("without keep, .git is %v, %v: the archive doesn't exercise the replacement", fi, err)
	}
}

func TestApplyStaysInTheGrant(t *testing.T) {
	tmp, _ := filepath.EvalSymlinks(t.TempDir())
	ws := filepath.Join(tmp, "ws")
	outside := filepath.Join(tmp, "outside")
	for _, d := range []string{ws, outside} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	write(t, filepath.Join(ws, "kept"), "host", 0o644)
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	entry := func(name string, typ byte, link, data string) {
		_ = tw.WriteHeader(&tar.Header{Name: "." + name, Typeflag: typ, Linkname: link, Size: int64(len(data)), Mode: 0o4755, ModTime: time.Now()})
		_, _ = tw.Write([]byte(data))
	}
	entry(ws+"/escape", tar.TypeSymlink, outside, "")
	entry(ws+"/escape/evil", tar.TypeReg, "", "x")
	entry(outside+"/direct", tar.TypeReg, "", "x")
	entry(ws+"/../outside/dotdot", tar.TypeReg, "", "x")
	entry(ws+"/kept", tar.TypeReg, "", "remote")
	entry(ws+"/fifo", tar.TypeFifo, "", "")
	entry(ws+"/tool", tar.TypeReg, "", "#!/bin/sh\n")
	_ = tw.Close()
	if err := Apply(&buf, map[string]bool{}, map[string]Entry{}, []string{ws}, []string{filepath.Join(ws, "kept")}); err != nil {
		t.Fatal(err)
	}
	if entries, _ := os.ReadDir(outside); len(entries) != 0 {
		t.Errorf("Apply wrote outside the grant: %v", entries)
	}
	if got := read(t, filepath.Join(ws, "kept")); got != "host" {
		t.Errorf("a kept path was written: %q", got)
	}
	if fi, err := os.Lstat(filepath.Join(ws, "escape")); err != nil || !fi.IsDir() {
		t.Errorf("the link a later entry wrote through wasn't replaced by a directory: %v", err)
	}
	if fi, err := os.Stat(filepath.Join(ws, "tool")); err != nil || fi.Mode()&os.ModeSetuid != 0 {
		t.Errorf("tool %v, %v: no set-ID bit comes back", fi, err)
	}
	if _, err := os.Lstat(filepath.Join(ws, "fifo")); !os.IsNotExist(err) {
		t.Error("a FIFO came back")
	}
}

// #953: a run whose helper went with its host carries on under a helper
// another host starts for it, on a state directory of its own: the run
// gets that host's token, its toolbelt path is forwarded to that host's
// socket, and what it writes comes back to that host's paths. A helper
// still alive on the old host no longer acts for it.
func TestReattachOnAnotherHost(t *testing.T) {
	f := newFakeRemote(t)
	ctx := context.Background()
	work := filepath.Join(f.run, "work")
	if err := os.MkdirAll(work, 0o700); err != nil {
		t.Fatal(err)
	}
	token := filepath.Join(filepath.Dir(f.tb), "token")
	release := filepath.Join(f.root, "release")
	started := filepath.Join(f.root, "started")
	b := extension.BindContainer(extension.ContainerBinding{Provider: f.p, Name: Type, Owner: extension.ResourceOwner{ScopeID: "s", WorkID: "w", ExecutionID: "x"},
		Config: f.config, Host: "host-a", Segment: 1, Protected: []string{f.state}, Shared: []string{filepath.Dir(f.tb)}, RunRoot: f.runRoot,
		Toolbelt: f.tb, TokenFile: token, Records: f.records,
		Pin: func(p extension.ContainerPin) error { f.pins = append(f.pins, p); return nil }})
	script := `echo before; echo early >&2; : > "$STARTED"; while [ ! -e "$RELEASE" ]; do [ -d "${RELEASE%/*}" ] || exit 1; sleep 0.01; done; echo after; cat "$TOKEN_AT" > token-seen.txt; echo done > result.txt; exit 7`
	// The first host's own files in the run directory: one the successor
	// makes again, one it doesn't.
	write(t, filepath.Join(f.run, "own.txt"), "the first host's", 0o600)
	write(t, filepath.Join(f.run, "only-first.txt"), "copied there", 0o600)
	l := extension.SandboxLaunch{Argv: []string{"/bin/sh", "-c", script}, Dir: work, RunDir: f.run,
		Env: []string{"PATH=/usr/bin:/bin", "STARTED=" + started, "RELEASE=" + release, "TOKEN_AT=" + f.root + token}}
	if _, err := b.Launch(ctx, extension.SandboxNeeds{Write: []string{work}, Sockets: []string{f.tb}}, l); err != nil {
		t.Fatal(err)
	}
	pin := f.pins[0]
	if pin.Record == nil || pin.Record.Schema != RecordSchema {
		t.Fatalf("no record pinned: %+v", pin)
	}
	_, id, _ := f.p.splitRef(pin.ID)
	var first Run
	if err := json.Unmarshal([]byte(read(t, RunFile(f.records, id))), &first); err != nil {
		t.Fatal(err)
	}
	// The first host's helper starts the run, then dies with its host.
	argv := append(append([]string{}, first.SSH...), "-T", first.Host, command(first.Root, scriptRun, id, strconv.FormatInt(time.Now().UnixNano(), 10), "1"))
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Env = f.p.cliEnv()
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, "the run starting", func() bool {
		st, err := f.p.Inspect(ctx, extension.ContainerRef{ID: pin.ID})
		_, serr := os.Stat(started)
		return err == nil && st.Running && serr == nil
	})
	_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	_ = cmd.Wait()

	// Another host, with a state directory of its own.
	other := filepath.Join(filepath.Dir(f.state), "state-b")
	runB := filepath.Join(other, "executors", "shell", "runs", "k", "n")
	tbB := filepath.Join(other, "runs", "x", "toolbelt.sock")
	recordsB := filepath.Join(other, "runs", "x", "container")
	tokenB := filepath.Join(filepath.Dir(tbB), "token")
	for _, d := range []string{runB, filepath.Dir(tbB)} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	write(t, tokenB, "epoch-2-token", 0o600)
	successor := extension.BindContainer(extension.ContainerBinding{Provider: f.p, Name: Type, Owner: extension.ResourceOwner{ScopeID: "s", WorkID: "w", ExecutionID: "x"},
		Config: f.config, Host: "host-a", Segment: 2, Protected: []string{other}, RunRoot: filepath.Join(other, "executors", "shell", "runs"),
		Toolbelt: tbB, TokenFile: tokenB, Records: recordsB, Pinned: &pin})
	// The old helper's forward left its socket at the run's toolbelt path,
	// which sshd won't bind a new forward over by default.
	if err := os.MkdirAll(filepath.Dir(f.root+f.tb), 0o700); err != nil {
		t.Fatal(err)
	}
	short, err := os.MkdirTemp("/tmp", "oc-sock-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(short)
	stale, err := net.Listen("unix", filepath.Join(short, "s"))
	if err != nil {
		t.Fatal(err)
	}
	defer stale.Close()
	// Renamed into the path, which is longer than a socket address holds.
	if err := os.Rename(filepath.Join(short, "s"), f.root+f.tb); err != nil {
		t.Fatal(err)
	}
	plan, err := successor.Reattach(ctx, runB)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(f.root + f.tb); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the old forward's socket is still at the run's toolbelt path: %v", err)
	}
	if got := read(t, f.root+token); got != "epoch-2-token" {
		t.Errorf("the run's token file holds %q, want the successor's token", got)
	}
	// The first host's helper, had it lived, no longer acts for the run:
	// it neither starts, stops nor collects it.
	if code, out := f.helper(append([]string{"open-conduit", "remote", "run"}, "--records", f.records, pin.ID), nil); code != 125 || !strings.Contains(out, "another helper attached") {
		t.Errorf("the old helper: %d %s", code, out)
	}
	if st, err := f.p.Inspect(ctx, extension.ContainerRef{ID: pin.ID}); err != nil || !st.Running {
		t.Fatalf("the old helper stopped the run: %+v %v", st, err)
	}
	write(t, filepath.Join(runB, "own.txt"), "the successor's", 0o600)
	type result struct {
		code int
		out  string
	}
	done := make(chan result, 1)
	write(t, filepath.Join(runB, "own.txt"), "the successor's", 0o600)
	go func() { c, o := f.helper(plan.Argv, nil); done <- result{c, o} }()
	write(t, release, "", 0o600)
	res := <-done
	if res.code != 7 {
		t.Fatalf("the reattached helper exited %d: %s", res.code, res.out)
	}
	// The run's output outlived the first helper's connection, and the new
	// helper relays all of it, from the run's start.
	for _, want := range []string{"before\n", "early\n", "after\n"} {
		if !strings.Contains(res.out, want) {
			t.Errorf("the reattached helper's output lacks %q:\n%s", want, res.out)
		}
	}
	if got := read(t, filepath.Join(runB, "own.txt")); got != "the successor's" {
		t.Errorf("the successor's own file in the run directory is %q: the remote's copy of the first host's replaced it", got)
	}
	if got := read(t, filepath.Join(runB, "only-first.txt")); got != "copied there" {
		t.Errorf("a file the successor lacks is %q, want it brought back", got)
	}
	if got := read(t, filepath.Join(runB, "work", "result.txt")); got != "done\n" {
		t.Errorf("result.txt on the successor is %q", got)
	}
	if got := read(t, filepath.Join(runB, "work", "token-seen.txt")); got != "epoch-2-token" {
		t.Errorf("the run used token %q", got)
	}
	if _, err := os.Stat(filepath.Join(work, "result.txt")); err == nil {
		t.Error("the run's work came back to the old host's paths")
	}
	if log := read(t, f.log); !strings.Contains(log, "-R "+f.root+f.tb+":"+tbB) {
		t.Errorf("the toolbelt wasn't forwarded to the successor's socket:\n%s", log)
	}
	// Collected by its helper, so a later collect changes nothing.
	if err := f.p.Collect(ctx, extension.ContainerRef{ID: pin.ID}); err != nil {
		t.Errorf("collect: %v", err)
	}
	// The control: a pin whose record names a grant the successor has no
	// path for is refused, and the run left alone.
	stray := pin
	var rec RunRecord
	_ = json.Unmarshal(pin.Record.Data, &rec)
	rec.Write = append(rec.Write, filepath.Join(f.state, "elsewhere"))
	raw, _ := json.Marshal(rec)
	stray.Record = &domain.Payload{Schema: RecordSchema, Data: raw}
	refused := extension.BindContainer(extension.ContainerBinding{Provider: f.p, Name: Type, Owner: extension.ResourceOwner{ScopeID: "s", WorkID: "w", ExecutionID: "x"},
		Config: f.config, Host: "host-a", Segment: 3, RunRoot: filepath.Join(other, "executors", "shell", "runs"), Toolbelt: tbB, TokenFile: tokenB, Records: recordsB, Pinned: &stray})
	if _, err := refused.Reattach(ctx, runB); !errors.Is(err, extension.ErrNotAdoptable) || !strings.Contains(err.Error(), "no path for it") {
		t.Errorf("reattach with a stray grant: %v", err)
	}
	// A run behind a gateway is refused: the old helper's session still
	// holds the remote port its proxy is forwarded to.
	_ = json.Unmarshal(pin.Record.Data, &rec)
	rec.Gateway = true
	raw, _ = json.Marshal(rec)
	stray.Record = &domain.Payload{Schema: RecordSchema, Data: raw}
	if _, err := refused.Reattach(ctx, runB); !errors.Is(err, extension.ErrNotAdoptable) || !strings.Contains(err.Error(), "egress gateway") {
		t.Errorf("reattach behind a gateway: %v", err)
	}
}

func waitUntil(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(30 * time.Second); !ok(); {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// Another spelling of a protected path the host's disk takes for the same
// file (another case, another Unicode form) is protected too; on a disk
// that tells them apart it is another file. Where the protected path isn't
// there yet, a spelling that folds to it is refused.
func TestApplyKeepsProtectedPathsUnderOtherSpellings(t *testing.T) {
	tmp, _ := filepath.EvalSymlinks(t.TempDir())
	ws := filepath.Join(tmp, "ws")
	if err := os.MkdirAll(filepath.Join(ws, ".git"), 0o700); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(ws, ".git", "config"), "host", 0o644)
	write(t, filepath.Join(ws, "caf\u00e9"), "host", 0o644)
	keep := []string{filepath.Join(ws, ".git", "config"), filepath.Join(ws, "caf\u00e9"), filepath.Join(ws, ".vscode", "tasks.json")}
	apply := func(name string, typ byte, link, data string) {
		t.Helper()
		var buf bytes.Buffer
		tw := tar.NewWriter(&buf)
		_ = tw.WriteHeader(&tar.Header{Name: "." + name, Typeflag: typ, Linkname: link, Size: int64(len(data)), Mode: 0o644, ModTime: time.Now()})
		_, _ = tw.Write([]byte(data))
		_ = tw.Close()
		if err := Apply(&buf, map[string]bool{}, map[string]Entry{}, []string{ws}, keep); err != nil {
			t.Fatal(err)
		}
	}
	apply(ws+"/.GIT/config", tar.TypeReg, "", "remote")
	apply(ws+"/.git/CONFIG", tar.TypeReg, "", "remote")
	apply(ws+"/cafe\u0301", tar.TypeReg, "", "remote")
	apply(ws+"/.GIT", tar.TypeSymlink, tmp, "")
	apply(ws+"/.VSCode/tasks.json", tar.TypeReg, "", "remote")
	apply(ws+"/ordinary", tar.TypeReg, "", "remote")
	if got := read(t, filepath.Join(ws, ".git", "config")); got != "host" {
		t.Errorf(".git/config is %q", got)
	}
	if got := read(t, filepath.Join(ws, "caf\u00e9")); got != "host" {
		t.Errorf("the accented path is %q", got)
	}
	if fi, err := os.Lstat(filepath.Join(ws, ".git")); err != nil || !fi.IsDir() {
		t.Errorf(".git was replaced: %v %v", fi, err)
	}
	if _, err := os.Lstat(filepath.Join(ws, ".VSCode")); err == nil {
		t.Error("a spelling of a protected path that isn't there was written")
	}
	if got := read(t, filepath.Join(ws, "ordinary")); got != "remote" {
		t.Errorf("an ordinary file is %q", got)
	}
}

// A hard link neither replaces a protected path under another spelling of
// its name nor becomes a second name for it.
func TestApplyKeepsHardLinksFromOtherSpellings(t *testing.T) {
	tmp, _ := filepath.EvalSymlinks(t.TempDir())
	ws := filepath.Join(tmp, "ws")
	if err := os.MkdirAll(filepath.Join(ws, ".git"), 0o700); err != nil {
		t.Fatal(err)
	}
	config := filepath.Join(ws, ".git", "config")
	write(t, config, "host", 0o644)
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	entry := func(name string, typ byte, link, data string) {
		_ = tw.WriteHeader(&tar.Header{Name: "." + name, Typeflag: typ, Linkname: link, Size: int64(len(data)), Mode: 0o644, ModTime: time.Now()})
		_, _ = tw.Write([]byte(data))
	}
	entry(ws+"/a", tar.TypeReg, "", "remote")
	entry(ws+"/.git/CONFIG", tar.TypeLink, "."+ws+"/a", "")
	entry(ws+"/.git/Config", tar.TypeReg, "", "host")
	entry(ws+"/b", tar.TypeLink, "."+ws+"/.git/Config", "")
	_ = tw.Close()
	if err := Apply(&buf, map[string]bool{}, map[string]Entry{}, []string{ws}, []string{config}); err != nil {
		t.Fatal(err)
	}
	if got := read(t, config); got != "host" {
		t.Errorf(".git/config is %q", got)
	}
	if got := read(t, filepath.Join(ws, "b")); got != "host" {
		t.Errorf("the link's content is %q", got)
	}
	kept, _ := os.Lstat(config)
	if b, err := os.Lstat(filepath.Join(ws, "b")); err != nil || os.SameFile(kept, b) {
		t.Errorf("b is another name for the protected file: %v", err)
	}
}
