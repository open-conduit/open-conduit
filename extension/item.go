package extension

import (
	"encoding/json"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/open-conduit/open-conduit/domain"
)

// workItem is the part of a Work's context, whatever its schema, that names
// the item the Work is on and says how to refer to it.
type workItem struct {
	Item string   `json:"item"`
	Ref  *ItemRef `json:"ref,omitempty"`
}

// ItemRef is how something made for a Work's item elsewhere, such as a pull
// request on another service, refers to the item so that the item's own service
// links the two. The extension that started the Work gives it (RefContext),
// since only it knows what its service links by. The one that makes the thing
// writes it (RefOf, AddTo) and needn't know what kind of item it is.
type ItemRef struct {
	// Key is the item as people write it ("ENG-12").
	Key string `json:"key"`
	// Text is the whole reference, on one line ("Closes ENG-12").
	Text string `json:"text"`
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

// RefContext is ItemContext that also says how to refer to the item, as `ref`.
func RefContext(schema, item string, ref ItemRef) domain.Payload {
	data, _ := json.Marshal(workItem{Item: item, Ref: &ref})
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

// RefOf is how to refer to the item w is on, false when its context doesn't
// say (RefContext), or not on one line.
func RefOf(w domain.Work) (ItemRef, bool) {
	var c struct {
		Ref ItemRef `json:"ref"`
	}
	if json.Unmarshal(w.Context.Data, &c) != nil {
		return ItemRef{}, false
	}
	r := ItemRef{Key: strings.TrimSpace(c.Ref.Key), Text: strings.TrimSpace(c.Ref.Text)}
	if r.Key == "" || r.Text == "" || strings.ContainsAny(r.Key+r.Text, "\r\n") {
		return ItemRef{}, false
	}
	return r, true
}

// In reports whether text names the item: its key, in any case, that isn't
// part of a longer one ("ENG-12" isn't in "ENG-123").
func (r ItemRef) In(text string) bool {
	text, key := strings.ToLower(text), strings.ToLower(r.Key)
	inWord := func(c rune) bool { return unicode.IsLetter(c) || unicode.IsDigit(c) }
	for from := 0; key != ""; {
		i := strings.Index(text[from:], key)
		if i < 0 {
			break
		}
		i += from
		before, _ := utf8.DecodeLastRuneInString(text[:i])
		after, _ := utf8.DecodeRuneInString(text[i+len(key):])
		if !inWord(before) && !inWord(after) {
			return true
		}
		from = i + len(key)
	}
	return false
}

// AddTo ends text with the reference on a line of its own, unless text names
// the item already: its writer then chose how to refer to it.
func (r ItemRef) AddTo(text string) string {
	if r.In(text) {
		return text
	}
	return strings.TrimLeft(strings.TrimRight(text, " \t\r\n")+"\n\n"+r.Text, "\n")
}
