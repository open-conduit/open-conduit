package conformance_test

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/conformance"
	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
)

// refVerifier is a reference credential verifier: a credential is its
// claims as JSON and an Ed25519 signature over them, each base64url, and
// the issuer config names the public key. lax ignores expiry, trusting
// the signature, and renaming answers a subject of its own: the negative
// controls.
type refVerifier struct {
	now                     time.Time
	lax, trusting, renaming bool
}

type refClaims struct {
	Sub    string   `json:"sub"`
	Groups []string `json:"groups,omitempty"`
	Exp    int64    `json:"exp"`
}

func (v refVerifier) Verify(_ context.Context, c extension.CredentialCheck) (extension.VerifiedCredential, error) {
	var cfg struct {
		Key []byte `json:"key"`
	}
	if err := json.Unmarshal(c.Config.Data, &cfg); err != nil || len(cfg.Key) != ed25519.PublicKeySize {
		return extension.VerifiedCredential{}, extension.ErrUnauthorized
	}
	body, sig, ok := strings.Cut(c.Token, ".")
	if !ok {
		return extension.VerifiedCredential{}, extension.ErrUnauthorized
	}
	raw, err1 := base64.RawURLEncoding.DecodeString(body)
	s, err2 := base64.RawURLEncoding.DecodeString(sig)
	var claims refClaims
	if errors.Join(err1, err2) != nil || json.Unmarshal(raw, &claims) != nil {
		return extension.VerifiedCredential{}, extension.ErrUnauthorized
	}
	if !v.trusting && !ed25519.Verify(cfg.Key, []byte(body), s) {
		return extension.VerifiedCredential{}, extension.ErrUnauthorized
	}
	exp := time.Unix(claims.Exp, 0)
	if !v.lax && !v.now.Before(exp) {
		return extension.VerifiedCredential{}, extension.ErrUnauthorized
	}
	if v.renaming {
		claims.Sub = "root"
	}
	return extension.VerifiedCredential{Subject: claims.Sub, Groups: claims.Groups, ExpiresAt: exp}, nil
}

type refIssuer struct {
	now          time.Time
	key, forgery ed25519.PrivateKey
}

func (i refIssuer) Config() domain.Payload {
	b, _ := json.Marshal(map[string]any{"key": []byte(i.key.Public().(ed25519.PublicKey))})
	return domain.Payload{Schema: extension.IssuerConfigSchema, Data: b}
}

func (i refIssuer) Now() time.Time { return i.now }

func (i refIssuer) sign(key ed25519.PrivateKey, c conformance.CredentialClaims) string {
	b, _ := json.Marshal(refClaims{Sub: c.Subject, Groups: c.Groups, Exp: i.now.Add(c.ExpiresIn).Unix()})
	body := base64.RawURLEncoding.EncodeToString(b)
	return body + "." + base64.RawURLEncoding.EncodeToString(ed25519.Sign(key, []byte(body)))
}

func (i refIssuer) Sign(c conformance.CredentialClaims) string  { return i.sign(i.key, c) }
func (i refIssuer) Forge(c conformance.CredentialClaims) string { return i.sign(i.forgery, c) }

func refFactory(v refVerifier) conformance.VerifierFactory {
	return func(t testing.TB) (extension.CredentialVerifier, conformance.CredentialIssuer) {
		_, key, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		_, forgery, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		now := time.Unix(1_900_000_000, 0)
		v.now = now
		return v, refIssuer{now: now, key: key, forgery: forgery}
	}
}

func TestVerifierReference(t *testing.T) {
	conformance.RunVerifier(t, refFactory(refVerifier{}))
}

// Each weakened verifier fails the case its defect breaks, and only that.
func TestWeakenedVerifiersAreRejected(t *testing.T) {
	for _, c := range []struct {
		name  string
		v     refVerifier
		fails string
	}{
		{"lax", refVerifier{lax: true}, "refuses_expired"},
		{"trusting", refVerifier{trusting: true}, "refuses_forged"},
		{"renaming", refVerifier{renaming: true}, "accepts_signed"},
	} {
		t.Run(c.name, func(t *testing.T) {
			for _, vc := range conformance.VerifierCases() {
				err := vc.Check(t, refFactory(c.v))
				if (err != nil) != (vc.Name == c.fails) {
					t.Errorf("%s: %v (want a failure only of %s)", vc.Name, err, c.fails)
				}
			}
		})
	}
}
