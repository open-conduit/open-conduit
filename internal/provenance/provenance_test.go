package provenance

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sigstore/sigstore-go/pkg/root"
	"github.com/sigstore/sigstore-go/pkg/testing/ca"
	"github.com/sigstore/sigstore-go/pkg/verify"
)

// testdata holds a real release's checksums.txt and its bundle (v6.10.0),
// and Sigstore's public-good trusted root as TUF served it then, so the
// check runs on real material without the network.
func testdata(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

var releaseWorkflow = Identity{
	Subject: "https://github.com/open-conduit/open-conduit/.github/workflows/release.yml@refs/heads/main",
	Issuer:  GitHubActions,
}

func publicGood(t *testing.T) root.TrustedMaterial {
	t.Helper()
	tr, err := root.NewTrustedRootFromJSON(testdata(t, "trusted_root.json"))
	if err != nil {
		t.Fatal(err)
	}
	return tr
}

func TestVerifyARealBundle(t *testing.T) {
	if err := Verify(publicGood(t), testdata(t, "checksums.txt.sigstore.json"), testdata(t, "checksums.txt"), releaseWorkflow); err != nil {
		t.Fatal(err)
	}
	// A regexp matches the whole subject, so a publisher can trust every
	// ref of one workflow.
	any := Identity{SubjectRegexp: `https://github\.com/open-conduit/open-conduit/\.github/workflows/release\.yml@refs/.*`, Issuer: GitHubActions}
	got, err := Signer(publicGood(t), testdata(t, "checksums.txt.sigstore.json"), testdata(t, "checksums.txt"), any)
	if err != nil || got != releaseWorkflow {
		t.Fatalf("signer %+v %v", got, err)
	}
}

// Each case changes one thing the positive case above relies on, and must
// be refused.
func TestVerifyRefuses(t *testing.T) {
	bundle, sums := testdata(t, "checksums.txt.sigstore.json"), testdata(t, "checksums.txt")
	other, err := ca.NewVirtualSigstore()
	if err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]struct {
		trusted  root.TrustedMaterial
		bundle   []byte
		artifact []byte
		id       Identity
	}{
		"a changed artifact":   {publicGood(t), bundle, append([]byte("0000  extra.tar.gz\n"), sums...), releaseWorkflow},
		"another subject":      {publicGood(t), bundle, sums, Identity{Subject: strings.Replace(releaseWorkflow.Subject, "refs/heads/main", "refs/heads/dev", 1), Issuer: GitHubActions}},
		"another repository":   {publicGood(t), bundle, sums, Identity{Subject: strings.Replace(releaseWorkflow.Subject, "open-conduit/open-conduit", "someone/open-conduit", 1), Issuer: GitHubActions}},
		"another issuer":       {publicGood(t), bundle, sums, Identity{Subject: releaseWorkflow.Subject, Issuer: "https://accounts.google.com"}},
		"no identity":          {publicGood(t), bundle, sums, Identity{}},
		"both subject forms":   {publicGood(t), bundle, sums, Identity{Subject: releaseWorkflow.Subject, SubjectRegexp: ".*", Issuer: GitHubActions}},
		"a partial regexp":     {publicGood(t), bundle, sums, Identity{SubjectRegexp: "https://github.com/open-conduit/open-conduit/", Issuer: GitHubActions}},
		"another trusted root": {other, bundle, sums, releaseWorkflow},
		"no trusted root":      {nil, bundle, sums, releaseWorkflow},
		"a bundle that isn't":  {publicGood(t), []byte(`{"mediaType": "nope"}`), sums, releaseWorkflow},
		"an empty bundle":      {publicGood(t), nil, sums, releaseWorkflow},
		"a truncated bundle":   {publicGood(t), bundle[:len(bundle)/2], sums, releaseWorkflow},
	} {
		t.Run(name, func(t *testing.T) {
			if err := Verify(c.trusted, c.bundle, c.artifact, c.id); err == nil {
				t.Fatal("verified")
			}
		})
	}
}

// A certificate has to carry a signed certificate timestamp from a log the
// trusted root names, which proves it was logged where its owner can see it.
func TestVerifyNeedsACertificateTimestamp(t *testing.T) {
	const missing = "failed to verify signed certificate timestamp"

	// The virtual CA puts none in its certificates. Without asking for one,
	// the same signature by the same identity verifies.
	vs, err := ca.NewVirtualSigstore()
	if err != nil {
		t.Fatal(err)
	}
	artifact := []byte("checksums")
	entity, err := vs.Sign(releaseWorkflow.Subject, releaseWorkflow.Issuer, artifact)
	if err != nil {
		t.Fatal(err)
	}
	lax, err := verify.NewVerifier(vs, verify.WithTransparencyLog(1), verify.WithObserverTimestamps(1))
	if err != nil {
		t.Fatal(err)
	}
	id, err := verify.NewShortCertificateIdentity(releaseWorkflow.Issuer, "", releaseWorkflow.Subject, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := lax.Verify(entity, verify.NewPolicy(verify.WithArtifact(bytes.NewReader(artifact)), verify.WithCertificateIdentity(id))); err != nil {
		t.Fatalf("something other than the timestamp is wrong with the signature: %v", err)
	}
	if _, err := verifyEntity(vs, entity, artifact, releaseWorkflow); err == nil || !strings.Contains(err.Error(), missing) {
		t.Fatalf("a certificate with no timestamp: %v", err)
	}

	// A real release's certificate has one, which counts only from a log
	// the root names.
	var saved map[string]json.RawMessage
	if err := json.Unmarshal(testdata(t, "trusted_root.json"), &saved); err != nil {
		t.Fatal(err)
	}
	if len(saved["ctlogs"]) == 0 {
		t.Fatal("the saved trusted root names no certificate transparency log")
	}
	delete(saved, "ctlogs")
	b, err := json.Marshal(saved)
	if err != nil {
		t.Fatal(err)
	}
	unlogged, err := root.NewTrustedRootFromJSON(b)
	if err != nil {
		t.Fatal(err)
	}
	if err := Verify(unlogged, testdata(t, "checksums.txt.sigstore.json"), testdata(t, "checksums.txt"), releaseWorkflow); err == nil || !strings.Contains(err.Error(), missing) {
		t.Fatalf("a timestamp from a log the root doesn't name: %v", err)
	}
}

// The TUF fetcher reports a status as TUF expects and stops at its limit.
func TestFetcher(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/missing" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte("0123456789"))
	}))
	defer srv.Close()
	f := &httpFetcher{ctx: context.Background(), client: srv.Client()}
	if b, err := f.DownloadFile(srv.URL+"/ok", 10, 0); err != nil || string(b) != "0123456789" {
		t.Fatalf("ok: %q %v", b, err)
	}
	if _, err := f.DownloadFile(srv.URL+"/ok", 9, 0); err == nil {
		t.Fatal("over the limit")
	}
	if _, err := f.DownloadFile(srv.URL+"/missing", 10, 0); err == nil || !strings.Contains(err.Error(), "404") {
		t.Fatalf("missing: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := (&httpFetcher{ctx: ctx, client: srv.Client()}).DownloadFile(srv.URL+"/ok", 10, 0); err == nil {
		t.Fatal("fetched on a cancelled context")
	}
}
