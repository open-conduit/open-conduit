package runtime

import (
	"fmt"
	"slices"
	"strings"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/storage"
)

// keyOwners are the names of the extensions whose source namespaces an
// execution may not name keys in: those registered here and those the host
// knows of otherwise (ToolbeltOptions.Extensions), such as one with routes
// and no operations.
func (t *Toolbelt) keyOwners() []string {
	t.mu.RLock()
	owners := make([]string, 0, len(t.registrations))
	for name := range t.registrations {
		owners = append(owners, name)
	}
	t.mu.RUnlock()
	if t.options.Extensions != nil {
		owners = append(owners, t.options.Extensions()...)
	}
	slices.Sort(owners)
	return slices.Compact(owners)
}

// checkChildKeysInTx refuses child Work a key that isn't an execution's to
// give. Whoever holds a key takes the news that arrives on it, so a key in an
// extension's namespace, held by other Work or by none yet, is given only by
// that extension's routes and operations, and one in the core's (a Work's
// lineage key) only by the core. An ingress source's namespace is the
// operator's to choose, so it needn't begin with its extension's name: the
// ingress record says it is taken, whether or not its extension is running.
//
// Any other namespace is the caller's to use. An operator creating Work has
// authority of their own (Control.CreateWork) and isn't held to this.
func checkChildKeysInTx(tx storage.Tx, owners []string, keys []domain.CorrelationKey) error {
	for _, k := range keys {
		if k.Source == "core" || strings.HasPrefix(k.Source, "core.") || strings.HasPrefix(k.Source, "core/") {
			return keyNotYours(k, "Open Conduit itself")
		}
		for _, owner := range owners {
			if ownedNamespace(k.Source, owner, "/") {
				return keyNotYours(k, "the "+owner+" extension")
			}
		}
		taken, err := hasKey(tx, sourceNamespace(extension.Source{Namespace: k.Source}), "state")
		if err != nil {
			return err
		}
		if taken {
			return keyNotYours(k, "an extension's entry")
		}
	}
	return nil
}

func keyNotYours(k domain.CorrelationKey, owner string) error {
	return &extension.OperationError{Code: extension.CodeKeyNotYours, Message: fmt.Sprintf("the correlation key %s is in a namespace that belongs to %s, and only its owner gives Work a key there: leave correlation_keys out, or use a source of your own. Nothing was created", keyText(k), owner)}
}
