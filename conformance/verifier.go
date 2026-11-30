package conformance

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
)

// CredentialClaims are what a test issuer signs into a credential: the
// subject, its groups and how long from the issuer's now it is valid for
// (negative for one that has already expired).
type CredentialClaims struct {
	Subject   string
	Groups    []string
	ExpiresIn time.Duration
}

// CredentialIssuer is a fake identity provider for one credential verifier
// type, never a real one: the trusted issuer config that trusts it, and
// the credentials it signs. The verifier's protocol (a JWT, a signed
// assertion) is the issuer's business, so the cases need only these.
type CredentialIssuer interface {
	// Config is the trusted issuer's config (schema
	// extension.IssuerConfigSchema), as an admin would give it.
	Config() domain.Payload
	// Now is the issuer's clock, the one the verifier reads.
	Now() time.Time
	// Sign returns a credential carrying c, signed as the issuer signs.
	Sign(c CredentialClaims) string
	// Forge returns a credential carrying c in the same form, signed by a
	// key the issuer's config doesn't trust.
	Forge(c CredentialClaims) string
}

// VerifierFactory returns a fresh verifier and the fake issuer its config
// trusts, for one case.
type VerifierFactory func(t testing.TB) (extension.CredentialVerifier, CredentialIssuer)

// VerifierCase is one case of a credential verifier: it accepts what its
// issuer signed, naming whom the issuer named until no later than the
// issuer said, and refuses everything else.
type VerifierCase struct {
	Name  string
	Check func(testing.TB, VerifierFactory) error
}

// maxVerifierLeeway is how far past a credential's own expiry a verifier
// may report it valid, for clock skew (oidc allows at most 5 minutes).
const maxVerifierLeeway = 5 * time.Minute

// VerifierCases are the shared cases a credential verifier must pass,
// whatever its issuer's protocol.
func VerifierCases() []VerifierCase {
	ctx := context.Background()
	verify := func(v extension.CredentialVerifier, iss CredentialIssuer, token string) (extension.VerifiedCredential, error) {
		return v.Verify(ctx, extension.CredentialCheck{Issuer: "conformance", Config: iss.Config(), Token: token})
	}
	refuses := func(v extension.CredentialVerifier, iss CredentialIssuer, what, token string) error {
		if got, err := verify(v, iss, token); err == nil {
			return fmt.Errorf("%s was accepted as %q", what, got.Subject)
		}
		return nil
	}
	alice := CredentialClaims{Subject: "alice", Groups: []string{"platform", "staff"}, ExpiresIn: time.Hour}
	return []VerifierCase{
		{"accepts_signed", func(t testing.TB, f VerifierFactory) error {
			v, iss := f(t)
			got, err := verify(v, iss, iss.Sign(alice))
			if err != nil {
				return fmt.Errorf("a credential the issuer signed was refused: %v", err)
			}
			if got.Subject != alice.Subject || !slices.Equal(got.Groups, alice.Groups) {
				return fmt.Errorf("verified %q in %v; want %q in %v", got.Subject, got.Groups, alice.Subject, alice.Groups)
			}
			now := iss.Now()
			if !got.ExpiresAt.After(now) || got.ExpiresAt.After(now.Add(alice.ExpiresIn+maxVerifierLeeway)) {
				return fmt.Errorf("verified until %s; want after %s and no later than the credential's expiry and %s leeway", got.ExpiresAt, now, maxVerifierLeeway)
			}
			return nil
		}},
		{"refuses_expired", func(t testing.TB, f VerifierFactory) error {
			v, iss := f(t)
			return refuses(v, iss, "a credential that expired an hour ago", iss.Sign(CredentialClaims{Subject: "alice", ExpiresIn: -time.Hour}))
		}},
		{"refuses_forged", func(t testing.TB, f VerifierFactory) error {
			v, iss := f(t)
			return refuses(v, iss, "a credential signed by a key the issuer doesn't trust", iss.Forge(alice))
		}},
		{"refuses_not_a_credential", func(t testing.TB, f VerifierFactory) error {
			v, iss := f(t)
			for _, token := range []string{"", "not-a-credential"} {
				if err := refuses(v, iss, fmt.Sprintf("%q", token), token); err != nil {
					return err
				}
			}
			return nil
		}},
	}
}

// RunVerifier runs VerifierCases against verifiers factory makes.
func RunVerifier(t *testing.T, factory VerifierFactory) {
	t.Helper()
	for _, c := range VerifierCases() {
		t.Run(c.Name, func(t *testing.T) {
			if err := c.Check(t, factory); err != nil {
				t.Fatal(err)
			}
		})
	}
}
