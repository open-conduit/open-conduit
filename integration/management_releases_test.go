package integration_test

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/open-conduit/open-conduit/client"
	"github.com/open-conduit/open-conduit/internal/cli/upgrade"
	"github.com/open-conduit/open-conduit/internal/management"
)

// fakeReleases is the daemon's release installer: latest is the latest
// release, installed what Install was asked to put in place.
type fakeReleases struct {
	mu        sync.Mutex
	latest    string
	installed []string
}

func (f *fakeReleases) Latest(context.Context) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.latest, nil
}

func (f *fakeReleases) Install(_ context.Context, v string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.installed = append(f.installed, v)
	return nil
}

// Newer is the CLI's comparison, as the daemon's own is.
func (f *fakeReleases) Newer(running, latest string) bool { return upgrade.Newer(running, latest) }

// release makes v the latest release.
func (f *fakeReleases) release(v string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.latest = v
}

func (f *fakeReleases) installs() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.installed...)
}

// Installing a release replaces the daemon's binary, so the host checks it
// as it checks the other administrative routes: view and operate are
// refused before anything is installed, admin installs, a stale version
// installs nothing, and every call that reaches it is in the operator
// trail.
func TestManagementInstallReleaseNeedsAdmin(t *testing.T) {
	ctx := context.Background()
	h := newManagementHarness(t)
	for _, role := range []string{"view", "operate"} {
		path := filepath.Join(h.state, role+".token")
		h.mustCLI(nil, "auth", "add", "olly-"+role, "--role", role, "--out", path)
		f, err := client.ReadTokenFile(path)
		if err != nil {
			t.Fatal(err)
		}
		c, err := client.New(h.endpoint, f.Token)
		if err != nil {
			t.Fatal(err)
		}
		var api *client.Error
		if _, err = c.InstallRelease(ctx, "1.0.0", "k-"+role); !errors.As(err, &api) || api.Status != 403 || api.Code != "forbidden_role" {
			t.Fatalf("%s install: %v", role, err)
		}
		if n := h.releases.installs(); len(n) != 0 {
			t.Fatalf("%s install put %v in place before it was refused", role, n)
		}
	}
	admin := h.operatorClient()
	if _, err := admin.InstallRelease(ctx, "0.9.5", "k-stale"); apiCode(err) != "stale_release" || !strings.Contains(err.Error(), "1.0.0") || len(h.releases.installs()) != 0 {
		t.Fatalf("stale install = %v, installed %v", err, h.releases.installs())
	}
	got, err := admin.InstallRelease(ctx, "1.0.0", "k-admin")
	if err != nil || got.Version != "1.0.0" {
		t.Fatalf("admin install = %+v, %v", got, err)
	}
	if n := h.releases.installs(); len(n) != 1 || n[0] != "1.0.0" {
		t.Fatalf("installed %v", n)
	}
	outcomes := map[string]int{}
	for _, r := range h.observed.named("operator.release_installed") {
		if r.Attributes["operator.actor"] != "operator:local" {
			t.Fatalf("actor: %+v", r)
		}
		outcomes[r.Attributes["operator.target"]+" "+r.Attributes["operator.outcome"]]++
	}
	if outcomes["1.0.0 ok"] != 1 || outcomes["0.9.5 stale_release"] != 1 || len(outcomes) != 2 {
		t.Fatalf("operator trail: %v", outcomes)
	}
}

// The latest release is installed only when it is later than the one the
// daemon runs: GitHub's latest can be an older one, when a release was
// taken down or marked latest by hand.
func TestManagementInstallReleaseOnlyNewer(t *testing.T) {
	ctx := context.Background()
	h := newManagementHarness(t)
	admin := h.operatorClient()
	for _, latest := range []string{"0.8.9", "0.9.0-rc.1", harnessVersion} {
		h.releases.release(latest)
		_, err := admin.InstallRelease(ctx, latest, "k-"+latest)
		if apiCode(err) != "not_newer" || !strings.Contains(err.Error(), latest) || !strings.Contains(err.Error(), harnessVersion+" this daemon is running") {
			t.Fatalf("install %s over %s = %v", latest, harnessVersion, err)
		}
		if n := h.releases.installs(); len(n) != 0 {
			t.Fatalf("installed %v over %s", n, harnessVersion)
		}
	}
	h.releases.release("0.9.1")
	if got, err := admin.InstallRelease(ctx, "0.9.1", "k-newer"); err != nil || got.Version != "0.9.1" {
		t.Fatalf("install a newer release = %+v, %v", got, err)
	}
	if n := h.releases.installs(); len(n) != 1 || n[0] != "0.9.1" {
		t.Fatalf("installed %v", n)
	}
	outcomes := map[string]int{}
	for _, r := range h.observed.named("operator.release_installed") {
		outcomes[r.Attributes["operator.target"]+" "+r.Attributes["operator.outcome"]]++
	}
	if outcomes["0.8.9 not_newer"] != 1 || outcomes["0.9.1 ok"] != 1 || len(outcomes) != 4 {
		t.Fatalf("operator trail: %v", outcomes)
	}
}

// With updates off the daemon installs nothing, even for an admin.
func TestManagementInstallReleaseUpdatesOff(t *testing.T) {
	h := newHarness(t, managementConfig, nil, nil, false, nil)
	if _, err := h.operatorClient().InstallRelease(context.Background(), "1.0.0", "k"); apiCode(err) != "updates_off" {
		t.Fatalf("install with updates off = %v", err)
	}
	if n := h.releases.installs(); len(n) != 0 {
		t.Fatalf("installed %v with updates off", n)
	}
}

var _ management.Releases = (*fakeReleases)(nil)
