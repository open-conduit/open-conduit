package bootstrap

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/internal/config"
)

// The CLI's local secret store holds to the daemon policy
// OPEN_CONDUIT_POLICY names, as the daemon's store does: a store it leaves
// out is refused, and a default write goes to the one it allows.
func TestStoreSecretFollowsThePolicy(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	configPath := filepath.Join(dir, "config.json")
	policy := filepath.Join(dir, "policy.json")
	write := func(text string) {
		t.Helper()
		if err := os.WriteFile(policy, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("OPEN_CONDUIT_POLICY", policy)
	write(`{"version":1,"secret_schemes":["vault"]}`)
	for _, store := range []string{"", config.StoreKeyring, config.StoreFile} {
		if _, _, err := StoreSecret(ctx, configPath, "api", "v", store); !errors.Is(err, config.ErrStorePolicy) || !strings.Contains(err.Error(), "OPEN_CONDUIT_POLICY") {
			t.Fatalf("store %q under a provider-only policy: %v", store, err)
		}
	}
	if _, err := os.Stat(config.SecretsPath(configPath)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a refused write left a secrets file: %v", err)
	}
	// Negative control: a policy allowing the file takes the default write
	// there, never trying the keyring it leaves out.
	write(`{"version":1,"secret_schemes":["file"]}`)
	ref, fellBack, err := StoreSecret(ctx, configPath, "api", "v", "")
	if err != nil || ref != "file:api" || fellBack {
		t.Fatalf("file only: %s %v %v", ref, fellBack, err)
	}
	if b, err := os.ReadFile(config.SecretsPath(configPath)); err != nil || !strings.Contains(string(b), `"api": "v"`) {
		t.Fatalf("secrets file: %s %v", b, err)
	}
	write(`not json`)
	if _, _, err := StoreSecret(ctx, configPath, "api", "v", config.StoreFile); err == nil {
		t.Fatal("an unreadable policy was taken as none")
	}
}
