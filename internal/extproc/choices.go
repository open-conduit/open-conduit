package extproc

import (
	"context"
	"slices"
	"time"

	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/protocol"
)

// choicesTimeout bounds choice.list, which may resolve a secret and read
// several pages from the outside service.
const choicesTimeout = 20 * time.Second

// Choices asks the package what a field of one of its entries can name
// (choice.list). ErrUnsupported means its manifest declares no choices for
// the field. A list that can't be shown is refused whole: one with a part
// left out would pass for everything there is.
func (r *Remote) Choices(ctx context.Context, q extension.ChoiceQuery) (extension.ChoiceList, error) {
	if !slices.ContainsFunc(r.m.Provides.Extensions, func(d protocol.ExtensionDecl) bool { return d.Type == q.Type && slices.Contains(d.Choices, q.Field) }) {
		return extension.ChoiceList{}, extension.ErrUnsupported
	}
	ctx, cancel := context.WithTimeout(ctx, choicesTimeout)
	defer cancel()
	var res protocol.ChoiceListResult
	if err := r.p.Call(ctx, "choice.list", protocol.ChoiceListParams{ScopeID: string(q.Scope), Type: q.Type, Entry: q.Entry, Field: q.Field}, &res); err != nil {
		return extension.ChoiceList{}, err
	}
	l := res.Extension()
	if l.Validate() != nil {
		return extension.ChoiceList{}, &extension.OperationError{Code: "choices_invalid", Message: "the extension answered with a list the host can't show"}
	}
	return l, nil
}
