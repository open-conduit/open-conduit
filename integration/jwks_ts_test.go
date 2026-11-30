package integration_test

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/conformance"
	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/protocol"
)

// jwksBinary is the packaged TypeScript example jwks
// (protocol/examples/jwks), which `make ts-packages` lays out and
// OPEN_CONDUIT_TS_JWKS names (`make ts-verifier-check`). It needs Node, so
// the tests skip without it.
func jwksBinary(t *testing.T) string {
	t.Helper()
	dir := os.Getenv("OPEN_CONDUIT_TS_JWKS")
	if dir == "" {
		t.Skip("run with make ts-verifier-check")
	}
	return filepath.Join(dir, "jwks-extension")
}

// jwksIssuer is a fake identity provider, never a real one: an httptest
// server publishing one Ed25519 key as a JWKS, signing EdDSA tokens with
// it, and forging them under the same key ID with another.
type jwksIssuer struct {
	t            testing.TB
	url          string
	key, forgery ed25519.PrivateKey
}

func newJWKSIssuer(t testing.TB) *jwksIssuer {
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	_, forgery, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/keys" {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"keys": []map[string]string{
			{"kty": "OKP", "crv": "Ed25519", "kid": "k1", "use": "sig", "x": base64.RawURLEncoding.EncodeToString(pub)},
		}})
	}))
	t.Cleanup(srv.Close)
	return &jwksIssuer{t: t, url: srv.URL, key: key, forgery: forgery}
}

func (i *jwksIssuer) Config() domain.Payload {
	b, _ := json.Marshal(map[string]string{"issuer": i.url + "/", "audience": "open-conduit", "jwks_url": i.url + "/keys"})
	return domain.Payload{Schema: extension.IssuerConfigSchema, Data: b}
}

// Now is the real clock: the package reads its own, in its own process.
// The cases read it, and never wait on it.
func (i *jwksIssuer) Now() time.Time { return time.Now() }

func (i *jwksIssuer) sign(key ed25519.PrivateKey, c conformance.CredentialClaims) string {
	enc := base64.RawURLEncoding.EncodeToString
	claims := map[string]any{"iss": i.url + "/", "aud": "open-conduit", "sub": c.Subject, "exp": i.Now().Add(c.ExpiresIn).Unix()}
	if c.Groups != nil {
		claims["groups"] = c.Groups
	}
	h, _ := json.Marshal(map[string]string{"alg": "EdDSA", "kid": "k1"})
	b, _ := json.Marshal(claims)
	signed := enc(h) + "." + enc(b)
	return signed + "." + enc(ed25519.Sign(key, []byte(signed)))
}

func (i *jwksIssuer) Sign(c conformance.CredentialClaims) string  { return i.sign(i.key, c) }
func (i *jwksIssuer) Forge(c conformance.CredentialClaims) string { return i.sign(i.forgery, c) }

// jwksVerifier starts the package in mode under a real host and returns
// its verifier as the host reaches it: each Verify one credential.verify
// to the process.
func jwksVerifier(t testing.TB, bin string, mode ...string) (extension.CredentialVerifier, conformance.CredentialIssuer) {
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
	v, ok := r.Verifier("jwks")
	if !ok {
		t.Fatal("jwks declares no jwks verifier")
	}
	return v, newJWKSIssuer(t)
}

// The TypeScript verifier, served by the SDK in its own process, passes the
// shared verifier cases against a fake identity provider.
func TestTSJWKSVerifier(t *testing.T) {
	bin := jwksBinary(t)
	conformance.RunVerifier(t, func(t testing.TB) (extension.CredentialVerifier, conformance.CredentialIssuer) {
		return jwksVerifier(t, bin)
	})
}

// The negative controls: a verifier that ignores a token's expiry, or
// trusts any signature, fails the case its defect breaks.
func TestTSJWKSWeakenedVerifiersFail(t *testing.T) {
	bin := jwksBinary(t)
	for mode, fails := range map[string]string{"lax": "refuses_expired", "trusting": "refuses_forged"} {
		t.Run(mode, func(t *testing.T) {
			for _, c := range conformance.VerifierCases() {
				if c.Name != fails {
					continue
				}
				if c.Check(t, func(t testing.TB) (extension.CredentialVerifier, conformance.CredentialIssuer) {
					return jwksVerifier(t, bin, mode)
				}) == nil {
					t.Fatalf("the %s verifier passed %s", mode, fails)
				}
			}
		})
	}
}
