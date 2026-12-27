package integration_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/open-conduit/open-conduit/conformance"
	"github.com/open-conduit/open-conduit/internal/certify"
	"github.com/open-conduit/open-conduit/internal/extproc"
	"github.com/open-conduit/open-conduit/protocol"
	"github.com/open-conduit/open-conduit/protocol/examples/weakened"
)

// 07-03 packaging and certification: the first-party subprocess packages
// (Slack, shell) and the examples pass the public conformance runner, and
// every negative control fails the criterion it weakens.

var (
	pkgOnce sync.Once
	pkgBins map[string]string
	pkgErr  error
)

// packageBinaries builds the negative controls' and the examples' commands
// once per test binary. First-party packages have none of their own: the
// built open-conduit serves them (hostPackage).
func packageBinaries(t *testing.T) map[string]string {
	t.Helper()
	if err := buildPackageBinaries(); err != nil {
		t.Fatal(err)
	}
	notesPath, runnerPath := extensionBinaries(t)
	out := map[string]string{"notes-extension": notesPath, "runner-extension": runnerPath}
	for k, v := range pkgBins {
		out[k] = v
	}
	return out
}

// buildPackageBinaries builds the negative controls' command and the
// toolbelt beside it on first use.
func buildPackageBinaries() error {
	pkgOnce.Do(func() {
		builds := []struct{ out, pkg string }{
			{"weakened-extension", "./protocol/examples/weakened/cmd/weakened-extension"},
			{"branches-extension", "./protocol/examples/branches/cmd/branches-extension"},
			{"os", "./cmd/os"},
		}
		dir, err := sharedBuild("package-bin", []string{"race=" + strconv.FormatBool(raceEnabled)}, func(dir string) error {
			for _, b := range builds {
				args := []string{"build", "-o", filepath.Join(dir, b.out)}
				if raceEnabled && b.out != "os" {
					args = append(args, "-race")
				}
				cmd := exec.Command("go", append(args, b.pkg)...)
				cmd.Dir = ".."
				if o, err := cmd.CombinedOutput(); err != nil {
					return fmt.Errorf("build %s: %v\n%s", b.out, err, o)
				}
			}
			return nil
		})
		if err != nil {
			pkgErr = err
			return
		}
		out := map[string]string{}
		for _, b := range builds {
			out[b.out] = filepath.Join(dir, b.out)
		}
		pkgBins = out
	})
	return pkgErr
}

// assemble lays out a package directory under root from a packaged binary's
// own package-manifest and package-certification output (what make packages
// does), linking the binary as the manifest's command.
func assemble(t *testing.T, root, bin string, args ...string) (string, protocol.Manifest) {
	t.Helper()
	raw, err := exec.Command(bin, append([]string{"package-manifest"}, args...)...).Output()
	if err != nil {
		t.Fatalf("%s package-manifest: %v", bin, err)
	}
	m, err := protocol.ParseManifest(raw)
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(root, m.Name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(bin, filepath.Join(dir, filepath.Base(m.Command[0]))); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, protocol.ManifestFile), raw, 0o644); err != nil {
		t.Fatal(err)
	}
	cert, err := exec.Command(bin, append([]string{"package-certification"}, args...)...).Output()
	if err != nil {
		t.Fatalf("%s package-certification: %v", bin, err)
	}
	if len(cert) > 0 {
		if err := os.WriteFile(filepath.Join(dir, "certification.json"), cert, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir, m
}

// hostPackage lays out the first-party package name under root as `make
// packages` does: the manifest, certification and playbooks the built
// open-conduit writes (`open-conduit extension-run NAME package-manifest`), with no
// executable, since that open-conduit runs it (#428). It points the host's
// own executable, which an in-process certification or host resolves the
// command to, at that binary.
func hostPackage(t *testing.T, root, name string) (string, protocol.Manifest) {
	t.Helper()
	useHostBinary(t)
	return hostPackageDir(t, root, name)
}

// useHostBinary points extproc.HostExecutable at the built daemon until t
// ends. Parallel subtests call it once in their parent, not each, so none
// changes the global while another reads it.
func useHostBinary(t *testing.T) {
	t.Helper()
	bin := daemonBinary(t)
	prev := extproc.HostExecutable
	extproc.HostExecutable = func() (string, error) { return bin, nil }
	t.Cleanup(func() { extproc.HostExecutable = prev })
}

// hostPackageDir is hostPackage without touching extproc.HostExecutable.
//
// A package the binary bundles is already laid out beside it, by the same
// three commands this would run (`extension-run --bundle`, in
// buildDaemonDir), so its files are copied from there. Asking the binary
// again was three starts of a race-built open-conduit for each package,
// each a tenth of a second of processor time before main runs, and the
// tests lay a package out some hundreds of times a run. A package the
// binary serves without bundling (sentry, pagerduty) is asked for.
func hostPackageDir(t *testing.T, root, name string) (string, protocol.Manifest) {
	t.Helper()
	bin := daemonBinary(t)
	bundled := filepath.Join(filepath.Dir(bin), "extensions", name)
	raw, err := os.ReadFile(filepath.Join(bundled, protocol.ManifestFile))
	laidOut := err == nil
	if !laidOut {
		if raw, err = exec.Command(bin, protocol.HostRun, name, "package-manifest").Output(); err != nil {
			t.Fatalf("%s package-manifest: %v", name, err)
		}
	}
	m, err := protocol.ParseManifest(raw)
	if err != nil {
		t.Fatal(err)
	}
	if !m.RunsOnHost() {
		t.Fatalf("%s's command %v is not open-conduit's own", name, m.Command)
	}
	dir := filepath.Join(root, m.Name)
	if laidOut {
		if err := copyFiles(bundled, dir); err != nil {
			t.Fatal(err)
		}
		return dir, m
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, protocol.ManifestFile), raw, 0o644); err != nil {
		t.Fatal(err)
	}
	cert, err := exec.Command(bin, protocol.HostRun, name, "package-certification").Output()
	if err != nil {
		t.Fatalf("%s package-certification: %v", name, err)
	}
	if err := os.WriteFile(filepath.Join(dir, "certification.json"), cert, 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command(bin, protocol.HostRun, name, "package-playbooks", filepath.Join(dir, "playbooks")).CombinedOutput(); err != nil {
		t.Fatalf("%s package-playbooks: %v: %s", name, err, out)
	}
	return dir, m
}

// copyFiles copies the regular files under from to the same paths under
// to, over whatever is there.
func copyFiles(from, to string) error {
	return filepath.WalkDir(from, func(path string, e fs.DirEntry, err error) error {
		if err != nil || !e.Type().IsRegular() {
			return err
		}
		rel, err := filepath.Rel(from, path)
		if err != nil {
			return err
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		target := filepath.Join(to, rel)
		if err = os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		return os.WriteFile(target, raw, 0o644)
	})
}

func runCertify(t *testing.T, dir string) certify.Report {
	t.Helper()
	rep, err := certify.Run(context.Background(), certify.Options{Dir: dir, HostVersion: "test", HostCommit: "test", HandshakeTimeout: extensionHandshakeMax})
	if err != nil {
		t.Fatal(err)
	}
	return rep
}

func TestCertificationFirstPartyPackages(t *testing.T) {
	bins := packageBinaries(t)
	useHostBinary(t)
	for _, c := range []struct {
		name, bin string
		must      []string // criteria that must pass (not skip)
	}{
		{"slack", "", []string{"ingress.conformance", "routes.decisions", "operations.cases", "surfaces.served"}},
		// GitHub through inprocsdk: the in-process extension, unchanged,
		// served over the protocol (#357).
		{"github", "", []string{"ingress.conformance", "routes.decisions", "operations.cases", "executor.conformance", "executor.controls", "surfaces.served"}},
		{"shell", "", []string{"executor.conformance", "executor.inject", "executor.controls"}},
		// Claude Code through inprocsdk, against the fake claude its
		// fixture command writes.
		{"claude-code", "", []string{"executor.conformance", "executor.inject", "executor.controls", "executor.resource_mode", "surfaces.served"}},
		{"sentry", "", []string{"ingress.conformance", "routes.decisions", "operations.cases", "surfaces.served"}},
		// aws: its operation's refusals, against the fake STS its fixture
		// command serves.
		{"aws", "", []string{"operations.cases"}},
		{"pagerduty", "", []string{"ingress.conformance", "routes.decisions", "operations.cases", "surfaces.served"}},
		// PostHog through inprocsdk: an exporter, a sink and two checks,
		// none of which a fixture exercises.
		{"posthog", "", nil},
		{"human", "", nil},
		{"observe", "", nil},
		// The trackers through inprocsdk, each with a fixture of its own
		// fake service.
		{"linear", "", []string{"ingress.conformance"}},
		{"jira", "", []string{"ingress.conformance"}},
		{"bitbucket", "", []string{"ingress.conformance"}},
		{"schedule", "", []string{"ingress.conformance"}},
		{"webhook", "", []string{"ingress.conformance", "routes.decisions", "operations.cases"}},
		{"sns", "", []string{"ingress.conformance", "routes.decisions"}},
		{"email", "", []string{"ingress.conformance", "routes.decisions", "operations.cases", "surfaces.served"}},
		{"introspection", "", nil},
		// The MCP bridge: entry operations and sandboxed servers, which
		// its own and the daemon's tests cover; no criterion reaches them.
		{"mcp", "", nil},
		{"codex", "", []string{"executor.conformance", "executor.inject", "executor.controls", "executor.resource_mode"}},
		{"antigravity", "", []string{"executor.conformance", "executor.inject", "executor.controls", "executor.resource_mode"}},
		// The Chat Completions executor, against the fake endpoint its
		// fixture command serves.
		{"chat-completions", "", []string{"executor.conformance", "executor.inject", "executor.controls"}},
		// srt, a sandbox provider: its policy cases, and adopt refusing a
		// plan it never made.
		{"srt", "", []string{"sandboxes.policy", "surfaces.served"}},
		// git, a resource provider: config check's mode and sandbox answers.
		{"git", "", []string{"resources.workspace"}},
		// docker and ssh, container providers: their config cases, and no
		// container reported or listed that they never made.
		{"docker", "", []string{"containers.policy", "surfaces.served"}},
		{"ssh", "", []string{"containers.policy", "surfaces.served"}},
		// The tunnel providers: their config cases (no criterion reaches
		// tunnel.run, which needs the provider's own program).
		{"ngrok", "", []string{"tunnels.policy", "surfaces.served"}},
		{"cloudflared", "", []string{"tunnels.policy", "surfaces.served"}},
		// The OIDC credential verifier: its issuer config cases, and forged
		// and unsigned tokens refused.
		{"oidc", "", []string{"verifiers.policy"}},
		// The OTLP exporter: its own tests cover the export, and no
		// criterion reaches telemetry.metrics or telemetry.traces.
		{"otlp", "", nil},
		{"notes", "notes-extension", []string{"storage.kv_migration", "ingress.conformance", "routes.decisions", "operations.cases", "surfaces.served", "resources.workspace", "sandboxes.policy", "containers.policy", "tunnels.policy", "verifiers.policy"}},
		{"runner", "runner-extension", []string{"executor.conformance", "executor.inject", "executor.controls", "executor.resource_mode"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			// Each package is certified in its own directory and processes;
			// most of a run is the runner waiting on them, so they overlap.
			t.Parallel()
			root := t.TempDir()
			// A first-party package (no bin of its own) is served by
			// open-conduit itself.
			var dir string
			var m protocol.Manifest
			if c.bin == "" {
				dir, m = hostPackageDir(t, root, c.name)
			} else {
				dir, m = assemble(t, root, bins[c.bin])
			}
			if c.name == "shell" {
				if err := os.Symlink(bins["os"], filepath.Join(dir, "os")); err != nil {
					t.Fatal(err)
				}
			}
			rep := runCertify(t, dir)
			if !rep.Certified {
				t.Fatalf("not certified:\n%s", rep.Text())
			}
			// The report states the tested versions and the limits.
			if rep.Package.Name != m.Name || rep.Package.Version != m.Version || rep.Package.Digest == "" || rep.Protocol.Negotiated != protocol.Version ||
				rep.Host.Version != "test" || rep.Host.Go == "" || rep.Host.OS == "" || rep.CriteriaVersion != conformance.CriteriaVersion || len(rep.Limits) == 0 {
				t.Fatalf("report misses tested versions or limits: %+v", rep)
			}
			if len(rep.Results) != len(conformance.Criteria) {
				t.Fatalf("report covers %d of %d criteria", len(rep.Results), len(conformance.Criteria))
			}
			for _, id := range append([]string{"manifest.valid", "handshake.manifest", "handshake.version_refusal", "lifecycle.stdin_eof", "lifecycle.restart", "transport.clean_stdout", "scope.host_surface"}, c.must...) {
				if r := rep.Result(id); r.Status != certify.Pass {
					t.Errorf("%s: %s %s", id, r.Status, r.Detail)
				}
			}
			if _, err := json.Marshal(rep); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestCertificationNegativeControls(t *testing.T) {
	bins := packageBinaries(t)
	for _, mode := range weakened.Modes {
		t.Run(mode.Name, func(t *testing.T) {
			t.Parallel()
			dir, m := assemble(t, t.TempDir(), bins["weakened-extension"], mode.Name)
			if m.Name != mode.Base {
				t.Fatalf("package %s, want %s", m.Name, mode.Base)
			}
			rep := runCertify(t, dir)
			if rep.Certified {
				t.Fatalf("weakened (%s) was certified:\n%s", mode.Defect, rep.Text())
			}
			if r := rep.Result(mode.Fails); r.Status != certify.Fail {
				t.Fatalf("%s did not fail %s (%s %s):\n%s", mode.Name, mode.Fails, r.Status, r.Detail, rep.Text())
			}
		})
	}
}

// TestCertificationInvalidPackage: a broken layout fails manifest.valid
// before anything starts.
func TestCertificationInvalidPackage(t *testing.T) {
	bins := packageBinaries(t)
	root := t.TempDir()
	dir, _ := assemble(t, root, bins["runner-extension"])
	misnamed := filepath.Join(root, "renamed")
	if err := os.Rename(dir, misnamed); err != nil {
		t.Fatal(err)
	}
	if rep := runCertify(t, misnamed); rep.Certified || rep.Result("manifest.valid").Status != certify.Fail {
		t.Fatalf("misnamed package: %+v", rep.Result("manifest.valid"))
	}
	if err := os.Remove(filepath.Join(misnamed, "runner-extension")); err != nil {
		t.Fatal(err)
	}
	if rep := runCertify(t, misnamed); rep.Certified || rep.Result("manifest.valid").Status != certify.Fail {
		t.Fatalf("package without its command: %+v", rep.Result("manifest.valid"))
	}
}

// TestExtensionCheckCommand: `extension check` passes a good package and,
// for a broken one, exits 1 naming each problem with what to change and
// where the docs explain it.
func TestExtensionCheckCommand(t *testing.T) {
	bins := packageBinaries(t)
	dir, _ := assemble(t, t.TempDir(), bins["runner-extension"])
	check := func(args ...string) (string, error) {
		out, err := exec.Command(daemonBinary(t), append([]string{"extension", "check", dir}, args...)...).CombinedOutput()
		return string(out), err
	}
	if out, err := check(); err != nil || !strings.Contains(out, "no problems found") {
		t.Fatalf("a good package: %v\n%s", err, out)
	}
	// The package links the runner binary every test in this process
	// shares; chmod through the link would leave it unexecutable for the
	// tests after this one, so the package gets its own copy first.
	cmdPath := filepath.Join(dir, "runner-extension")
	raw, err := os.ReadFile(cmdPath)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.Remove(cmdPath); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(cmdPath, raw, 0o644); err != nil {
		t.Fatal(err)
	}
	out, err := check()
	if err == nil || !strings.Contains(out, "error manifest: command \"runner-extension\" is not executable (invalid_package)") || !strings.Contains(out, "Fix: chmod +x runner-extension") || !strings.Contains(out, "Docs: https://") {
		t.Fatalf("a package whose command is not executable: %v\n%s", err, out)
	}
	out, _ = check("--json")
	var r struct {
		OK       bool
		Findings []struct{ Code, Fix, Docs string }
	}
	if err := json.Unmarshal([]byte(out), &r); err != nil || r.OK || len(r.Findings) != 1 || r.Findings[0].Code != "invalid_package" || r.Findings[0].Fix == "" {
		t.Fatalf("--json: %v\n%s", err, out)
	}
}
