package chatcompletions

import (
	"context"
	"net/url"
	"strings"

	"github.com/open-conduit/open-conduit/extension"
)

var _ extension.AccountExecutor = (*Executor)(nil)

// Account implements extension.AccountExecutor: the key a binding sends, at
// the endpoint it sends it to, or the endpoint alone for one that needs none.
func (e *Executor) Account(_ context.Context, r extension.AccountRequest) (extension.Account, error) {
	cfg, err := ParseConfig(r.Config.Data)
	if err != nil {
		return extension.Account{}, extension.ErrNoAccount
	}
	name, key := cfg.APIKeySecret, ""
	if name != "" {
		if key = r.Secrets[name]; key == "" {
			return extension.Account{}, extension.ErrNoAccount
		}
	} else if u, err := url.Parse(cfg.BaseURL); err == nil {
		name = u.Host
	}
	return extension.Account{ID: r.ID(strings.TrimRight(cfg.BaseURL, "/"), key), Name: name}, nil
}
