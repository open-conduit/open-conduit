package integration_test

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/open-conduit/open-conduit/conformance"
	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/protocol"
	"github.com/open-conduit/open-conduit/protocol/artifactstore"
	"github.com/open-conduit/open-conduit/storage"
)

// shelfBinary is the packaged TypeScript example shelf
// (protocol/examples/shelf), which `make ts-packages` lays out and
// OPEN_CONDUIT_TS_SHELF names (`make ts-storage-check`). It needs Node, so
// the tests skip without it.
func shelfBinary(t *testing.T) string {
	t.Helper()
	dir := os.Getenv("OPEN_CONDUIT_TS_SHELF")
	if dir == "" {
		t.Skip("run with make ts-storage-check")
	}
	return filepath.Join(dir, "shelf-extension")
}

// shelfDestination starts the package in mode under a real host and
// returns its backup destination as the host reaches it, each target a
// fresh directory: every Put, List, Files and Read crosses the protocol to
// the process.
func shelfDestination(t testing.TB, bin string, mode ...string) conformance.BackupHarness {
	raw, err := exec.Command(bin, append([]string{"package-manifest"}, mode...)...).Output()
	if err != nil {
		t.Fatalf("%s package-manifest: %v", bin, err)
	}
	m, err := protocol.ParseManifest(raw)
	if err != nil {
		t.Fatal(err)
	}
	e := newExtEnv(t.(*testing.T))
	o := e.options(m.Name)
	o.Configure = nil
	r := e.load(e.install(m, bin), e.deps(), o)
	d, ok := r.BackupDestination("shelf")
	if !ok {
		t.Fatal("shelf declares no shelf backup destination")
	}
	root := t.TempDir()
	n := 0
	return conformance.BackupHarness{Destination: d, Target: func(testing.TB) extension.BackupTarget {
		n++
		cfg, _ := json.Marshal(map[string]string{"dir": filepath.Join(root, fmt.Sprintf("target-%d", n))})
		return extension.BackupTarget{Name: "nas", Config: domain.Payload{Schema: extension.BackupDestinationConfigSchema, Data: cfg}}
	}}
}

// The TypeScript destination, served by the SDK in its own process,
// passes the shared backup destination cases.
func TestTSShelfBackup(t *testing.T) {
	bin := shelfBinary(t)
	conformance.RunBackup(t, func(t testing.TB) conformance.BackupHarness {
		return shelfDestination(t, bin)
	})
}

// The negative control: a destination whose reads come back changed fails
// the round trip.
func TestTSShelfCorruptingBackupFails(t *testing.T) {
	bin := shelfBinary(t)
	for _, c := range conformance.BackupCases() {
		if c.Name != "put_files_read_back_whole" {
			continue
		}
		if c.Check(t, func(t testing.TB) conformance.BackupHarness { return shelfDestination(t, bin, "corrupting") }) == nil {
			t.Fatal("the corrupting destination passed put_files_read_back_whole")
		}
	}
}

// shelfArtifacts is the TypeScript store as storage.json names it, started
// by the host's own provider client (artifactstore.Command).
func shelfArtifacts(bin string, mode ...string) conformance.ArtifactHarness {
	return conformance.ArtifactHarness{
		Backend:  artifactstore.Command(bin, append([]string{"artifact-provider"}, mode...)...),
		Location: func(t *testing.T, dir string) string { return filepath.Join(dir, "artifacts") },
		Corrupt: func(t *testing.T, location string, ref storage.ArtifactRef) {
			path := filepath.Join(location, "data", ref.ID)
			b, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			b[0] ^= 0xff
			if err := os.WriteFile(path, b, 0o600); err != nil {
				t.Fatal(err)
			}
		},
		Nested: func(location string) string { return filepath.Join(location, "inner") },
	}
}

// The TypeScript store, served by the SDK in its own process, passes the
// artifact suite, its ownership marker included, through the host's client.
func TestTSShelfArtifacts(t *testing.T) {
	conformance.RunArtifacts(t, shelfArtifacts(shelfBinary(t)))
}

// The negative control: a store that answers a commit but keeps nothing
// fails the suite's first case.
func TestTSShelfLosingArtifactsFail(t *testing.T) {
	h := shelfArtifacts(shelfBinary(t), "losing")
	for _, c := range conformance.ArtifactCases() {
		if c.Name == "commit_returns_size_media_type_and_digest" && c.Check(t, h) == nil {
			t.Fatal("the losing store passed commit_returns_size_media_type_and_digest")
		}
	}
}
