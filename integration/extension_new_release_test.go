package integration_test

import (
	"archive/zip"
	"bytes"
	"debug/buildinfo"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

const coreModule = "github.com/open-conduit/open-conduit"

// testExtensionNewRelease runs `extension new` as a released binary does,
// with no --replace: the go.mod it writes has to name a version of this
// module that Go accepts, which a release's own number (v7.18.0) isn't
// (#1331). Go then fetches that version as it would from the module proxy,
// here a directory that serves this checkout under the version the binary
// was stamped with, and tidies, builds and vets the package.
// testExtensionNew runs the rest of the repository's make check.
func testExtensionNewRelease(t *testing.T) {
	root, err := filepath.Abs("..")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, ".git")); err != nil {
		t.Skip("not a git checkout, so Go has no commit to stamp the binary with")
	}
	tmp := t.TempDir()

	// Stamped with a release number, as .goreleaser.yaml does, and with no
	// commit, so what the package requires can only come from Go's own
	// stamp. Built without the race flags, as the package repositories of
	// TestScaffoldedRepositories' other tests do, so the compile is shared.
	bin := filepath.Join(tmp, "open-conduit")
	build := exec.Command("go", "build", "-ldflags", "-X main.version=7.18.0 -X main.commit=unknown", "-o", bin, "./cmd/open-conduit")
	build.Dir, build.Env = root, append(offlineEnv(), "GOFLAGS=")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	info, err := buildinfo.ReadFile(bin)
	if err != nil {
		t.Fatal(err)
	}
	// +dirty is a checkout with uncommitted changes.
	version, _, _ := strings.Cut(info.Main.Version, "+")
	if version == "" || version == "(devel)" {
		t.Fatalf("Go stamped the binary with no version of this module (%q)", info.Main.Version)
	}

	// A module cache of the test's own, so the version served here never
	// reaches the one this machine builds from. That one's downloads serve
	// the few other modules a package needs.
	proxy := filepath.Join(tmp, "proxy")
	serveCheckout(t, root, proxy, version)
	modcache, err := exec.Command("go", "env", "GOMODCACHE").Output()
	if err != nil {
		t.Fatal(err)
	}
	downloads := filepath.Join(strings.TrimSpace(string(modcache)), "cache", "download")
	env := append(offlineEnv(), "GOMODCACHE="+filepath.Join(tmp, "modcache"), "GOFLAGS=-mod=mod -modcacherw",
		"GOPROXY=file://"+filepath.ToSlash(proxy)+",file://"+filepath.ToSlash(downloads))
	run := func(cwd, name string, args ...string) string {
		t.Helper()
		cmd := exec.Command(name, args...)
		cmd.Dir, cmd.Env = cwd, env
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%s %s: %v\n%s", name, strings.Join(args, " "), err, out)
		}
		return string(out)
	}

	dir := filepath.Join(tmp, "acme")
	run(root, bin, "extension", "new", "acme", "--dir", dir)
	gomod, err := os.ReadFile(filepath.Join(dir, "go.mod"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(gomod), coreModule+" "+version+"\n") || strings.Contains(string(gomod), "replace") {
		t.Errorf("go.mod does not require %s %s:\n%s", coreModule, version, gomod)
	}
	run(dir, "go", "build", "./...")
	run(dir, "go", "vet", "./...")

	// The control: the release's number in its place, which is what
	// `extension new` once wrote.
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte(strings.Replace(string(gomod), version, "v7.18.0", 1)), 0o644); err != nil {
		t.Fatal(err)
	}
	tidy := exec.Command("go", "mod", "tidy")
	tidy.Dir, tidy.Env = dir, env
	if out, err := tidy.CombinedOutput(); err == nil || !strings.Contains(string(out), "should be v0 or v1, not v7") {
		t.Errorf("go mod tidy with v7.18.0: %v\n%s", err, out)
	}
}

// serveCheckout lays out proxy as a module proxy (GOPROXY=file://) that has
// the checkout at root as the core module's one version: its go.mod and the
// packages an extension is built from. The daemon's two commands, which the
// package's go.mod names as tools, are empty there. Tidying the real ones
// wants every module their dependencies' tests import, which the module
// cache this checkout builds from doesn't hold, and tests don't fetch.
func serveCheckout(t *testing.T, root, proxy, version string) {
	t.Helper()
	gomod, err := os.ReadFile(filepath.Join(root, "go.mod"))
	if err != nil {
		t.Fatal(err)
	}
	files := map[string][]byte{
		"go.mod":                   gomod,
		"cmd/open-conduit/main.go": []byte("package main\n\nfunc main() {}\n"),
		"cmd/os/main.go":           []byte("package main\n\nfunc main() {}\n"),
	}
	for _, dir := range []string{"client", "domain", "extension", "extensiontest", "observability", "protocol", "storage"} {
		err := filepath.WalkDir(filepath.Join(root, dir), func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() && d.Name() == "node_modules" {
				return filepath.SkipDir
			}
			if !d.Type().IsRegular() || strings.HasSuffix(p, "_test.go") {
				return nil
			}
			rel, err := filepath.Rel(root, p)
			if err != nil {
				return err
			}
			files[filepath.ToSlash(rel)], err = os.ReadFile(p)
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	var archive bytes.Buffer
	z := zip.NewWriter(&archive)
	for name, body := range files {
		w, err := z.Create(coreModule + "@" + version + "/" + name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write(body); err != nil {
			t.Fatal(err)
		}
	}
	if err := z.Close(); err != nil {
		t.Fatal(err)
	}
	at := filepath.Join(proxy, filepath.FromSlash(coreModule), "@v")
	if err := os.MkdirAll(at, 0o755); err != nil {
		t.Fatal(err)
	}
	for ext, body := range map[string][]byte{".mod": gomod, ".info": []byte(`{"Version":"` + version + `"}`), ".zip": archive.Bytes()} {
		if err := os.WriteFile(filepath.Join(at, version+ext), body, 0o644); err != nil {
			t.Fatal(err)
		}
	}
}
