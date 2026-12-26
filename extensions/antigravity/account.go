package antigravity

import (
	"context"
	"maps"
	"slices"
	"strings"

	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/extensions/modelprovider"
)

var _ extension.AccountExecutor = (*Executor)(nil)

// Account implements extension.AccountExecutor: the Gemini API key at the
// endpoint it is sent to, else the sign-in of the CLI's home. Google's terms
// keep that sign-in's tokens to the CLI, so it is told by the home alone, and
// never by reading them: signing in as someone else there looks like the same
// account.
func (e *Executor) Account(_ context.Context, r extension.AccountRequest) (extension.Account, error) {
	cfg, err := ParseConfig(r.Config.Data)
	if err != nil {
		return extension.Account{}, extension.ErrNoAccount
	}
	vars := e.hostVars(cfg, r.HostEnv)
	if err = cfg.bindingVars(vars, r.Secrets); err != nil {
		return extension.Account{}, extension.ErrNoAccount
	}
	a := extension.Account{Agent: "Antigravity"}
	if key := vars[apiKeyVar]; key != "" {
		a.ID, a.Name = r.ID("credential", endpointOf(vars), key), apiKeyVar
		for _, secret := range slices.Sorted(maps.Keys(r.Secrets)) {
			if cfg.secretVariable(secret) == apiKeyVar {
				a.Name = secret
				break
			}
		}
		return a, nil
	}
	if r.Container || vars[adcVar] != "" || vars["HOME"] == "" {
		return extension.Account{}, extension.ErrNoAccount
	}
	a.ID, a.Name = r.ID("login-dir", vars["HOME"]), "Antigravity login"
	return a, nil
}

// endpointOf is the Gemini API the CLI calls with a key.
func endpointOf(vars map[string]string) string {
	if base := strings.TrimRight(vars[baseURLVar], "/"); base != "" {
		return base
	}
	return geminiAPI
}

// service is what a sentence calls the provider a launch's turns ask
// (extension.Outage.Service). Only a key is sent to an endpoint the binding can
// choose.
func (e *Executor) service(cfg Config, r extension.RunRequest) string {
	vars := e.hostVars(cfg, r.Context.HostEnv)
	if cfg.bindingVars(vars, r.Context.Secrets) != nil {
		return ""
	}
	if vars[apiKeyVar] == "" {
		return "Google"
	}
	return modelprovider.ServiceName(endpointOf(vars))
}
