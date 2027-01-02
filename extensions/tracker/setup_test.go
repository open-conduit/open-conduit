package tracker

import (
	"encoding/json"
	"strings"
	"testing"
)

// Setup names a branch only for an agent with a checkout to have it in.
func TestSetupGivesABranchOnlyWithACheckout(t *testing.T) {
	for _, checkout := range []string{"", "/code/web"} {
		scope, err := json.Marshal(ScopeSpec{Type: "linear", Scope: "web", Connection: "linear", Checkout: checkout}.ScopeConfig())
		if err != nil {
			t.Fatal(err)
		}
		if got, want := strings.Contains(string(scope), `"branch":"agent/{key}"`), checkout != ""; got != want {
			t.Errorf("with checkout %q it names a branch: %v, want %v\n%s", checkout, got, want, scope)
		}
	}
}
