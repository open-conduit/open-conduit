package integration_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/extensions/github/githubtest"
)

// TestDaemonDoctorNamesAnEntryThatNeedsARestart: an apply that changes a
// github entry in a way it takes only at a restart makes doctor warn, name the
// entry and say what to do, until the config goes back or the daemon restarts.
// The extension reports it on every configure and its log says it once each
// time it begins (#1663).
func TestDaemonDoctorNamesAnEntryThatNeedsARestart(t *testing.T) {
	fake := githubtest.New("octo/widgets", "tok")
	defer fake.Close()
	t.Setenv("OC_TEST_GITHUB_TOKEN", "tok")
	d := newDrill(t)
	// every is a config whose entry is read every so many seconds, 0 for the
	// default.
	every := func(seconds int) []byte {
		cfg := githubDaemonConfig(fake.URL)
		if seconds == 0 {
			return cfg
		}
		return bytes.Replace(cfg, []byte(`"repo":"octo/widgets"`), fmt.Appendf(nil, `"reconcile_seconds":%d,"repo":"octo/widgets"`, seconds), 1)
	}
	if err := os.WriteFile(d.config, every(0), 0o600); err != nil {
		t.Fatal(err)
	}
	d.start("")
	ctx := context.Background()
	// doctor is the github check's status and code, and its items.
	doctor := func() (string, string) {
		r, err := d.c.Doctor(ctx, false)
		if err != nil {
			return err.Error(), ""
		}
		c := check(r, "github")
		return c.Status + " " + c.Code, strings.Join(c.Items, "\n")
	}
	apply := func(next []byte) {
		t.Helper()
		current, err := d.c.Config(ctx)
		if err != nil {
			t.Fatal(err)
		}
		v, err := d.c.ValidateConfig(ctx, json.RawMessage(next))
		if err != nil {
			t.Fatal(err)
		}
		if _, err = d.c.ApplyConfigText(ctx, next, v.CandidateHash, current.Generation, "restart-"+current.Generation); err != nil {
			t.Fatal(err)
		}
	}
	well := func() bool {
		state, items := doctor()
		return state == "ok ok" && !strings.Contains(items, "restart")
	}
	warned := func() bool {
		state, items := doctor()
		return state == "warn restart_required" && strings.Contains(items, "github/eng/widgets") && strings.Contains(items, "restart the daemon")
	}
	logged := func() int {
		b, err := os.ReadFile(filepath.Join(d.state, "logs", "extensions", "github.log"))
		if err != nil {
			t.Fatal(err)
		}
		return bytes.Count(b, []byte(`"code":"restart_required"`))
	}

	d.until("doctor to find nothing wrong", 30*time.Second, well)
	apply(every(120))
	d.until("doctor to ask for a restart", 30*time.Second, warned)
	// Another change is another configure, with the same to report.
	apply(every(180))
	d.until("doctor to go on asking", 30*time.Second, warned)
	apply(every(0))
	d.until("the warning to go with the change", 30*time.Second, well)
	apply(every(240))
	d.until("doctor to ask again", 30*time.Second, warned)
	d.until("the second report in the log", 30*time.Second, func() bool { return logged() >= 2 })
	if n := logged(); n != 2 {
		t.Errorf("the extension's log says a restart is needed %d times, want once each time it began", n)
	}
	d.kill()
	d.start("")
	d.until("the warning to go with a restart", 30*time.Second, well)
}
