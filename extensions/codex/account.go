package codex

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"maps"
	"path/filepath"
	"slices"
	"strings"

	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/extensions/modelprovider"
)

var _ extension.AccountExecutor = (*Executor)(nil)

// Account implements extension.AccountExecutor: the provider's key, the API
// key `codex exec` prefers, else the login in codex's home, each at the
// endpoint it is sent to. A login is told by the ChatGPT account it names, as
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
	a := extension.Account{Agent: "Codex"}
	if p := cfg.Provider; p != nil {
		a.ID, a.Name = r.ID("credential", strings.TrimRight(p.BaseURL, "/"), vars[providerKeyVar]), p.APIKeySecret
		if a.Name == "" {
			a.Name = p.ID
		}
		return a, nil
	}
	for _, arg := range cfg.ExtraArgs {
		if strings.Contains(arg, "model_provider") {
			return extension.Account{}, extension.ErrNoAccount
		}
	}
	base := endpointOf(vars)
	if key := vars[apiKeyVar]; key != "" {
		a.ID, a.Name = r.ID("credential", base, key), apiKeyVar
		for _, secret := range slices.Sorted(maps.Keys(r.Secrets)) {
			if cfg.secretVariable(secret) == apiKeyVar {
				a.Name = secret
				break
			}
		}
		return a, nil
	}
	if r.Container {
		return extension.Account{}, extension.ErrNoAccount
	}
	a.ID, a.Name = r.ID(loginAccount(codexHome([]string{"CODEX_HOME=" + vars["CODEX_HOME"], "HOME=" + vars["HOME"]}), base)...), "Codex login"
	return a, nil
}

// endpointOf is the API codex sends its requests to without a provider of the
// binding's.
func endpointOf(vars map[string]string) string {
	if base := strings.TrimRight(vars["OPENAI_BASE_URL"], "/"); base != "" {
		return base
	}
	return openAIAPI
}

// service is what a sentence calls the provider a launch's turns ask
// (extension.Outage.Service).
func (e *Executor) service(cfg Config, r extension.RunRequest) string {
	if p := cfg.Provider; p != nil {
		return modelprovider.ServiceName(p.BaseURL)
	}
	vars := e.hostVars(cfg, r.Context.HostEnv)
	if cfg.bindingVars(vars, r.Context.Secrets) != nil {
		return ""
	}
	return modelprovider.ServiceName(endpointOf(vars))
}

// billing is how the credential a launch signs in with is paid for
// (extension.AttributionBilling), "" when that can't be told, such as a provider
// that needs no key, which may be a model on this machine.
func (e *Executor) billing(cfg Config, r extension.RunRequest) string {
	if p := cfg.Provider; p != nil {
		if p.APIKeySecret == "" {
			return ""
		}
		return extension.BillingMetered
	}
	if slices.ContainsFunc(cfg.ExtraArgs, func(arg string) bool { return strings.Contains(arg, "model_provider") }) {
		return ""
	}
	vars := e.hostVars(cfg, r.Context.HostEnv)
	if cfg.bindingVars(vars, r.Context.Secrets) != nil {
		return ""
	}
	if vars[apiKeyVar] != "" {
		return extension.BillingMetered
	}
	if r.Context.Container != nil {
		return ""
	}
	switch loginAccount(codexHome([]string{"CODEX_HOME=" + vars["CODEX_HOME"], "HOME=" + vars["HOME"]}), endpointOf(vars))[0] {
	case "login":
		return extension.BillingPlan
	case "credential":
		return extension.BillingMetered
	}
	return ""
}

// loginAccount is what tells one `codex login` from another: the ChatGPT
// account and person its tokens name, or the API key it kept, else the
// directory it is kept in.
func loginAccount(home, base string) []string {
	var auth struct {
		APIKey string `json:"OPENAI_API_KEY"`
		Tokens struct {
			Account string `json:"account_id"`
			ID      string `json:"id_token"`
		} `json:"tokens"`
	}
	if readJSON(filepath.Join(home, "auth.json"), &auth) == nil {
		switch {
		case auth.Tokens.Account != "":
			return []string{"login", auth.Tokens.Account, subject(auth.Tokens.ID)}
		case auth.APIKey != "":
			return []string{"credential", base, auth.APIKey}
		}
	}
	return []string{"login-dir", home}
}

// subject is who an ID token is for, which tells two people of one ChatGPT
// workspace apart: each has their own limit. It is "" when the token doesn't
// say; the token is codex's own, so it isn't verified here.
func subject(token string) string {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return ""
	}
	b, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return ""
	}
	var claims struct {
		Subject string `json:"sub"`
	}
	_ = json.Unmarshal(b, &claims)
	return claims.Subject
}
