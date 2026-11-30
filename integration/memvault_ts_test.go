package integration_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/open-conduit/open-conduit/conformance"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/internal/config"
	"github.com/open-conduit/open-conduit/internal/extproc"
	"github.com/open-conduit/open-conduit/protocol"
)

// memvaultBinary is the packaged TypeScript example memvault
// (protocol/examples/memvault), which `make ts-packages` lays out and
// OPEN_CONDUIT_TS_MEMVAULT names (`make ts-secrets-check`). It needs Node,
// so the tests skip without it.
func memvaultBinary(t *testing.T) string {
	t.Helper()
	dir := os.Getenv("OPEN_CONDUIT_TS_MEMVAULT")
	if dir == "" {
		t.Skip("run with make ts-secrets-check")
	}
	return filepath.Join(dir, "memvault-extension")
}

// memvaultManifest is the manifest the binary prints for a fixture mode,
// whose command carries the mode.
func memvaultManifest(bin string, mode ...string) (protocol.Manifest, error) {
	raw, err := exec.Command(bin, append([]string{"package-manifest"}, mode...)...).Output()
	if err != nil {
		return protocol.Manifest{}, fmt.Errorf("%s package-manifest: %w", bin, err)
	}
	return protocol.ParseManifest(raw)
}

// memvaultWriter starts the vault in mode under a real host and returns
// its secret scheme as the host reaches it: each call one secret.serve,
// secret.store or secret.delete to the process.
func memvaultWriter(t testing.TB, bin string, mode ...string) (conformance.WritableSecretProvider, string) {
	m, err := memvaultManifest(bin, mode...)
	if err != nil {
		t.Fatal(err)
	}
	e := newExtEnv(t.(*testing.T))
	o := e.options(m.Name)
	o.Configure = nil
	r := e.load(e.install(m, bin), e.deps(), o)
	p, ok := r.SecretProvider("memvault")
	if !ok {
		t.Fatal("memvault declares no memvault scheme")
	}
	w, ok := p.(conformance.WritableSecretProvider)
	if !ok {
		t.Fatal("memvault's scheme is not writable")
	}
	return w, "memvault"
}

// The TypeScript vault, served by the SDK in its own process, passes the
// shared write cases: what it stores it serves back, and it never touches
// another store owner's values.
func TestTSMemvaultSecretWriter(t *testing.T) {
	bin := memvaultBinary(t)
	conformance.RunSecretWriter(t, func(t testing.TB) (conformance.WritableSecretProvider, string) {
		return memvaultWriter(t, bin)
	})
}

// The negative controls: a vault that ignores a write, or replaces and
// deletes another owner's value, fails the same cases.
func TestTSMemvaultWeakenedWritersFail(t *testing.T) {
	bin := memvaultBinary(t)
	for _, mode := range []string{"ignoring", "careless"} {
		t.Run(mode, func(t *testing.T) {
			failed := false
			for _, c := range conformance.SecretWriterCases() {
				if c.Check(t, func(t testing.TB) (conformance.WritableSecretProvider, string) {
					return memvaultWriter(t, bin, mode)
				}) != nil {
					failed = true
				}
			}
			if !failed {
				t.Fatalf("the %s vault passed the secret writer cases", mode)
			}
		})
	}
}

// The host's read cases, through the SDK: each case's provider is asked
// once, when the host's resolver asks, and its answer scripts a fixture
// process (memvault-extension scripted) that the resolver then reaches
// over the wire. So a value, a refusal, an unsafe code, a failure carrying
// secret text and an empty answer each cross as the SDK sends them, and
// the host must still pass on only what was served.
func TestTSMemvaultSecretHost(t *testing.T) {
	bin := memvaultBinary(t)
	e := newExtEnv(t)
	var started atomic.Int64
	conformance.RunSecretHost(t, func(p extension.SecretProvider) conformance.SecretHost {
		scripted := scriptedOverTheWire{p: p, start: func(ctx context.Context, script []byte) (extension.SecretProvider, error) {
			m, err := memvaultManifest(bin, "scripted", string(script))
			if err != nil {
				return nil, err
			}
			found, err := installAt(filepath.Join(t.TempDir(), fmt.Sprint(started.Add(1))), m, bin)
			if err != nil {
				return nil, err
			}
			o := e.options(fmt.Sprintf("fixture-%d", started.Load()))
			o.Configure = nil
			r, err := extproc.Load(ctx, found, e.deps(), o)
			if err != nil {
				return nil, err
			}
			t.Cleanup(func() { _ = r.Process().Close() })
			sp, ok := r.SecretProvider(conformance.SecretScheme)
			if !ok {
				return nil, errors.New("the scripted fixture declares no " + conformance.SecretScheme + " scheme")
			}
			return sp, nil
		}}
		return resolverOver{&config.Resolver{Providers: func(scheme string) (extension.SecretProvider, string, bool) {
			return scripted, "fixture", scheme == conformance.SecretScheme
		}}}
	})
	// Nor does the SDK log what a failing provider's error said.
	logs, _ := filepath.Glob(filepath.Join(e.state, "logs", "extensions", "*"))
	for _, path := range logs {
		if b, _ := os.ReadFile(path); strings.Contains(string(b), "hunter2") {
			t.Errorf("%s holds a provider's secret error text:\n%s", filepath.Base(path), b)
		}
	}
}

type resolverOver struct{ r *config.Resolver }

func (h resolverOver) Resolve(ctx context.Context, ref string) (string, string) {
	v, err := h.r.Resolve(ctx, ref)
	return v, config.SecretCode(err)
}

// scriptedOverTheWire asks p what to answer, then has a scripted fixture
// process answer it.
type scriptedOverTheWire struct {
	p     extension.SecretProvider
	start func(context.Context, []byte) (extension.SecretProvider, error)
}

func (s scriptedOverTheWire) Serve(ctx context.Context, r extension.SecretRequest) (string, error) {
	value, err := s.p.Serve(ctx, r)
	script := map[string]string{"value": value}
	var refused *extension.SecretRefusal
	switch {
	case errors.As(err, &refused):
		script["refusal"] = refused.Code
	case err != nil:
		script["error"] = err.Error()
	}
	raw, _ := json.Marshal(script)
	wire, err := s.start(ctx, raw)
	if err != nil {
		return "", err
	}
	return wire.Serve(ctx, r)
}

// installAt lays out m in dir beside a link to bin, as install does,
// returning errors rather than failing the test: it runs inside a case.
func installAt(dir string, m protocol.Manifest, bin string) (extproc.Found, error) {
	dir = filepath.Join(dir, m.Name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return extproc.Found{}, err
	}
	if err := os.Symlink(bin, filepath.Join(dir, filepath.Base(m.Command[0]))); err != nil {
		return extproc.Found{}, err
	}
	raw, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return extproc.Found{}, err
	}
	if err := os.WriteFile(filepath.Join(dir, protocol.ManifestFile), raw, 0o644); err != nil {
		return extproc.Found{}, err
	}
	parsed, err := protocol.ParseManifest(raw)
	if err != nil {
		return extproc.Found{}, err
	}
	return extproc.Found{Dir: dir, Manifest: parsed, Raw: raw}, nil
}
