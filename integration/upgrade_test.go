package integration_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// An upgrade replaces the install directory under a running daemon: Homebrew
// renames the old version's directory and deletes it. The daemon notices its
// toolbelt is gone and exits non-zero, so the service manager starts the new
// version. Until then a turn still running keeps a working `os`, which its
// git transport and toolbelt calls run.
func TestDaemonStopsWhenItsInstallIsRemoved(t *testing.T) {
	d := newDrill(t)
	install := filepath.Join(d.root, "install")
	if err := os.Mkdir(install, 0o755); err != nil {
		t.Fatal(err)
	}
	built := filepath.Dir(daemonBinary(t))
	for _, name := range []string{"open-conduit", "os"} {
		b, err := os.ReadFile(filepath.Join(built, name))
		if err != nil {
			t.Fatal(err)
		}
		if err = os.WriteFile(filepath.Join(install, name), b, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	// An install carries the packages its binary bundles beside it.
	if err := bundleHostPackages(install); err != nil {
		t.Fatal(err)
	}
	d.bin = filepath.Join(install, "open-conduit")
	d.start("")
	// As Homebrew does: the old version's directory is renamed aside, then
	// deleted.
	if err := os.Rename(install, install+".upgrading"); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(install + ".upgrading"); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command(filepath.Join(d.state, "toolbelt", "os"), "version").CombinedOutput(); err != nil || !strings.HasPrefix(string(out), "os ") {
		t.Fatalf("a run's os after its install was removed: %q, %v", out, err)
	}
	select {
	case <-d.exited:
	case <-time.After(15 * time.Second):
		t.Fatal("the daemon kept running after its install was moved away")
	}
	if code := d.cmd.ProcessState.ExitCode(); code != 1 {
		t.Fatalf("exit code %d, want 1 so a service manager restarts it", code)
	}
	log, _ := os.ReadFile(d.log.Name())
	if !strings.Contains(string(log), "the install this daemon runs from is gone") || !strings.Contains(string(log), "restart to run the new version") {
		t.Fatalf("the log does not say why it stopped:\n%s", log)
	}
}
