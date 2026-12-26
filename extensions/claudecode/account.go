package claudecode

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/extensions/modelprovider"
)

var _ extension.AccountExecutor = (*Executor)(nil)

// The families a Claude plan limits by themselves, by their rateLimitType.
var limitClasses = map[string]string{"seven_day_opus": "opus", "seven_day_sonnet": "sonnet"}

// modelClass is the family a model's use counts towards, "" for one that
// says none (a default, another provider's name).
func modelClass(model string) string {
	model = strings.ToLower(model)
	for _, family := range []string{"opus", "sonnet"} {
		if strings.Contains(model, family) {
			return family
		}
	}
	return ""
}

// cloudVars are the prefixes of the variables that select a cloud provider's
// account.
var cloudVars = []string{"AWS_", "AZURE_", "GOOGLE_", "GCLOUD_", "CLOUD_ML_", "ANTHROPIC_"}

// Account implements extension.AccountExecutor: the credential claude would
// prefer of those the binding gives it, at the endpoint it would send it to,
// else the login on this machine. A login is told by the account it names, as
// its tokens change by themselves.
func (e *Executor) Account(_ context.Context, r extension.AccountRequest) (extension.Account, error) {
	cfg, err := ParseConfig(r.Config.Data)
	if err != nil {
		return extension.Account{}, extension.ErrNoAccount
	}
	vars := e.hostVars(cfg, r.HostEnv)
	if err = cfg.bindingVars(vars, r.Secrets); err != nil {
		return extension.Account{}, extension.ErrNoAccount
	}
	a := extension.Account{Agent: "Claude Code", Class: modelClass(cfg.model(r.Work))}
	if name := cloudOf(vars); name != "" {
		parts := []string{"cloud", name}
		for _, k := range sortedKeys(vars) {
			if slices.ContainsFunc(cloudVars, func(prefix string) bool { return strings.HasPrefix(k, prefix) }) {
				parts = append(parts, k, vars[k])
			}
		}
		a.ID, a.Name = r.ID(parts...), cloudEnvs[name]
		return a, nil
	}
	base := endpointOf(vars)
	for _, name := range credentialEnvs {
		if vars[name] != "" {
			a.ID, a.Name = r.ID("credential", base, vars[name]), cfg.credentialName(name, r.Secrets)
			return a, nil
		}
	}
	if r.Container {
		return extension.Account{}, extension.ErrNoAccount
	}
	a.ID, a.Name = r.ID(append([]string{"login", base}, loginAccount(vars["CLAUDE_CONFIG_DIR"], vars["HOME"])...)...), "Claude login"
	return a, nil
}

// cloudOf is the variable that has claude use a cloud provider's credentials, ""
// when none does.
func cloudOf(vars map[string]string) string {
	for _, name := range sortedKeys(cloudEnvs) {
		if v := vars[name]; v != "" && v != "0" && !strings.EqualFold(v, "false") {
			return name
		}
	}
	return ""
}

// endpointOf is the API claude sends its requests to.
func endpointOf(vars map[string]string) string {
	if base := strings.TrimRight(vars[endpointEnv], "/"); base != "" {
		return base
	}
	return anthropicAPI
}

// service is what a sentence calls the provider a launch's turns ask
// (extension.Outage.Service).
func (e *Executor) service(cfg Config, r extension.RunRequest) string {
	vars := e.hostVars(cfg, r.Context.HostEnv)
	if cfg.bindingVars(vars, r.Context.Secrets) != nil {
		return ""
	}
	if name := cloudOf(vars); name != "" {
		return cloudEnvs[name]
	}
	return modelprovider.ServiceName(endpointOf(vars))
}

// billing is how the credential a launch signs in with is paid for
// (extension.AttributionBilling), "" when that can't be told: a login may be a
// plan's or a Console account's, and a provider that needs no key may be a model
// on this machine. A login's turn is on a plan when it is told of the plan's
// limits.
func (e *Executor) billing(cfg Config, r extension.RunRequest) string {
	vars := e.hostVars(cfg, r.Context.HostEnv)
	if cfg.bindingVars(vars, r.Context.Secrets) != nil {
		return ""
	}
	if cloudOf(vars) != "" {
		return extension.BillingMetered
	}
	switch {
	case vars[bearerEnv] != "":
		if cfg.Provider != nil && cfg.Provider.AuthTokenSecret == "" || endpointOf(vars) == anthropicAPI {
			return ""
		}
		return extension.BillingMetered
	case vars[blankedEnv] != "":
		return extension.BillingMetered
	case vars[planTokenEnv] != "":
		return extension.BillingPlan
	}
	return ""
}

// credentialName is what a person knows the credential in a variable by: the
// secret that gives it, the endpoint of a provider that needs none, else the
// variable.
func (c Config) credentialName(variable string, secrets map[string]string) string {
	if variable == bearerEnv && c.Provider != nil {
		if s := c.Provider.AuthTokenSecret; s != "" {
			return s
		}
		return c.apiHost()
	}
	for _, secret := range sortedKeys(secrets) {
		if !c.providerSecret(secret) && c.secretVariable(secret) == variable {
			return secret
		}
	}
	return variable
}

// loginAccount is what tells one Claude login from another: the account and
// organisation claude's own state names, else the directory it is kept in.
func loginAccount(configDir, home string) []string {
	if home == "" {
		home, _ = os.UserHomeDir()
	}
	state, dir := filepath.Join(home, ".claude.json"), filepath.Join(home, ".claude")
	if configDir != "" {
		state, dir = filepath.Join(configDir, ".claude.json"), configDir
	}
	var s struct {
		Account struct {
			Account      string `json:"accountUuid"`
			Organisation string `json:"organizationUuid"`
		} `json:"oauthAccount"`
	}
	if raw, err := os.ReadFile(state); err == nil && json.Unmarshal(raw, &s) == nil && s.Account.Account != "" {
		return []string{"account", s.Account.Account, s.Account.Organisation}
	}
	return []string{"dir", dir}
}
