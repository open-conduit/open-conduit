package integration_test

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/client"
)

// An install that holds open-conduit without its `os` can give a run no
// toolbelt. The daemon still starts, and says so: doctor fails, naming the
// missing binary, where it looked and the binding, and that binding's Work
// waits, saying why, with no run spent on it. A restart with `os` in place
// starts the Work.
func TestDaemonWithoutOSStartsNoRunThatNeedsIt(t *testing.T) {
	d := newDrill(t)
	install := filepath.Join(d.root, "install")
	if err := os.Mkdir(install, 0o755); err != nil {
		t.Fatal(err)
	}
	built := filepath.Dir(daemonBinary(t))
	put := func(name string) {
		t.Helper()
		b, err := os.ReadFile(filepath.Join(built, name))
		if err != nil {
			t.Fatal(err)
		}
		if err = os.WriteFile(filepath.Join(install, name), b, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	put("open-conduit")
	if err := bundleHostPackages(install); err != nil {
		t.Fatal(err)
	}
	d.bin = filepath.Join(install, "open-conduit")
	d.start("")
	if _, err := d.submit("drill.complete"); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	d.until("the Work to say it waits for a toolbelt", 30*time.Second, func() bool {
		w, ok := d.work()
		if !ok {
			return false
		}
		w, err := d.c.Work(ctx, w.ID)
		return err == nil && w.State == "ready" && slices.ContainsFunc(w.Annotations, func(a client.Annotation) bool {
			return a.Name == "waiting" && strings.Contains(a.Value, "there is no os binary in ") && strings.Contains(a.Value, "/install")
		})
	})
	d.settle()
	w, _ := d.work()
	if xs := d.executions(w.ID); len(xs) != 0 || exists(filepath.Join(d.root, "launches")) {
		t.Fatalf("attempts %+v (ran: %v) without a toolbelt", xs, exists(filepath.Join(d.root, "launches")))
	}
	doctor, err := d.c.Doctor(ctx, false)
	if err != nil {
		t.Fatal(err)
	}
	c := check(doctor, "toolbelt")
	if doctor.State != "fail" || c.Status != "fail" || c.Code != "toolbelt_missing" || !strings.Contains(c.Detail, "there is no os binary in ") || !strings.Contains(c.Detail, "/install") || !slices.Equal(c.Items, []string{"drill/run"}) {
		t.Fatalf("doctor is %s: %+v", doctor.State, c)
	}

	d.kill()
	put("os")
	d.start("")
	d.waitState("completed")
	if doctor, err = d.c.Doctor(ctx, false); err != nil || check(doctor, "toolbelt").Status != "ok" {
		t.Fatalf("doctor with os in place: %+v (%v)", check(doctor, "toolbelt"), err)
	}
}
