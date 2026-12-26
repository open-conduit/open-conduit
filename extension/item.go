package extension

import (
	"encoding/json"
	"strings"

	"github.com/open-conduit/open-conduit/domain"
)

// workItem is the part of a Work's context, whatever its schema, that names
// the item the Work is on.
type workItem struct {
	Item string `json:"item"`
}

// ItemContext is a context (RouteDecision.Context) for Work on item, an
// external ID in its source's own form. A route that may start several Works on
// one item, each under a key of its own, gives it to those whose key isn't the
// item's: only the extension that makes the keys knows which are of one item.
// An extension with more to say in a Work's context sets `item` beside it.
func ItemContext(schema, item string) domain.Payload {
	data, _ := json.Marshal(workItem{Item: item})
	return domain.Payload{Schema: schema, Data: data}
}

// ItemOf is the item w is on: the one its context names (ItemContext), else
// its subject's own key (domain.SubjectKey), and "" for Work with neither.
// What all Work on an item shares is named after it, such as the branch an
// executor asks for, so the next Work finds what the last one left there.
func ItemOf(w domain.Work) string {
	var c workItem
	if json.Unmarshal(w.Context.Data, &c) == nil && strings.TrimSpace(c.Item) != "" {
		return c.Item
	}
	k, _ := domain.SubjectKey(w.CorrelationKeys)
	return k.ExternalID
}
