package chatcompletions

import (
	"encoding/json"
	"fmt"
	"io"
	"math"

	"github.com/open-conduit/open-conduit/protocol"
)

// KeyLimitsSchema is the data of doctor's chat-completions-auth: KeyLimits.
const KeyLimitsSchema = "open-conduit.chat-completions.key_limits.v1"

// KeyLimits is the spending limit of each binding's key, as its provider
// gave it to this check: every binding the check tried, in the config's
// order.
type KeyLimits struct {
	Keys []KeyLimit `json:"keys"`
}

// KeyLimit is one binding's key. A figure is there only when the provider
// gave it, so one that is missing isn't known.
type KeyLimit struct {
	ScopeID string `json:"scope_id"`
	Binding string `json:"binding"`
	SpendingLimit
}

// SpendingLimit is the most a key may spend. Limit says whether there is
// one, apart from the figures, so that nothing takes a limit that isn't
// known for no limit.
type SpendingLimit struct {
	// Limit is set, none or unknown.
	Limit        string   `json:"limit"`
	LimitUSD     *float64 `json:"limit_usd,omitempty"`
	RemainingUSD *float64 `json:"remaining_usd,omitempty"`
	// Resets is daily, weekly, monthly or never.
	Resets string `json:"resets,omitempty"`
}

const (
	LimitSet     = "set"
	LimitNone    = "none"
	LimitUnknown = "unknown"
)

const resetsNever = "never"

// maxKeyReply bounds what is read of a provider's description of a key.
const maxKeyReply = 256 << 10

// openRouterLimit reads the key's own limit from OpenRouter's GET /key
// (getCurrentKey in https://openrouter.ai/openapi.json): a null limit is
// none, and a reply without a limit it can read is unknown. It takes nothing
// else from the reply, whose label shows part of the key, and so passes on
// no text but the periods it knows.
func openRouterLimit(body io.Reader) SpendingLimit {
	unknown := SpendingLimit{Limit: LimitUnknown}
	raw, err := io.ReadAll(io.LimitReader(body, maxKeyReply))
	if err != nil {
		return unknown
	}
	// Raw, to tell a null from a field that isn't there.
	var reply struct {
		Data struct {
			Limit     json.RawMessage `json:"limit"`
			Remaining json.RawMessage `json:"limit_remaining"`
			Reset     json.RawMessage `json:"limit_reset"`
		} `json:"data"`
	}
	if json.Unmarshal(raw, &reply) != nil {
		return unknown
	}
	if string(reply.Data.Limit) == "null" {
		return SpendingLimit{Limit: LimitNone}
	}
	limit := dollars(reply.Data.Limit)
	if limit == nil || *limit < 0 {
		return unknown
	}
	out := SpendingLimit{Limit: LimitSet, LimitUSD: limit, RemainingUSD: dollars(reply.Data.Remaining)}
	if string(reply.Data.Reset) == "null" {
		out.Resets = resetsNever
		return out
	}
	var reset string
	if json.Unmarshal(reply.Data.Reset, &reset) == nil {
		switch reset {
		case "daily", "weekly", "monthly":
			out.Resets = reset
		}
	}
	return out
}

// dollars is a JSON number, or nil for anything else.
func dollars(raw json.RawMessage) *float64 {
	var v *float64
	if json.Unmarshal(raw, &v) != nil {
		return nil
	}
	return v
}

// String is the limit in words, for doctor's line about the binding.
func (l SpendingLimit) String() string {
	switch l.Limit {
	case LimitNone:
		return "no spending limit"
	case LimitSet:
		if l.LimitUSD == nil {
			break
		}
		out := "limit " + usd(*l.LimitUSD)
		if l.RemainingUSD != nil {
			out += ", " + usd(*l.RemainingUSD) + " left"
		}
		switch l.Resets {
		case "":
		case resetsNever:
			out += ", never resets"
		default:
			out += ", resets " + l.Resets
		}
		return out
	}
	return "spending limit not known"
}

// usd is an amount as $20 or $14.50.
func usd(v float64) string {
	sign := ""
	if v < 0 {
		sign, v = "-", -v
	}
	if v == math.Trunc(v) {
		return fmt.Sprintf("%s$%.0f", sign, v)
	}
	return fmt.Sprintf("%s$%.2f", sign, v)
}

// payload is the limits as a check's data.
func (l KeyLimits) payload() *protocol.Payload {
	raw, err := json.Marshal(l)
	if err != nil {
		return nil
	}
	return &protocol.Payload{Schema: KeyLimitsSchema, Data: raw}
}
