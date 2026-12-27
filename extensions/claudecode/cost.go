package claudecode

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"path/filepath"
	"strings"
	"time"

	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/extensions/modelprovider"
)

// What a turn cost (#1949). claude prices a turn by its model's name, and when it
// doesn't know the name, as it can't know most of a gateway's, it uses another
// model's prices: Claude Code 2.1.311 has anthropic/claude-haiku-5.5 at 20 to 40
// times what OpenRouter lists. So a turn that went to another provider is priced
// from its tokens at the prices that provider lists. claude's own figure stands
// for a model it knows, and a turn that neither can price has no cost.

// modelUse is what a turn, or a part of one, used of a model.
type modelUse struct {
	Tokens
	// Write1h is the part of CacheCreation kept for an hour, which can cost
	// more, nil when claude didn't say.
	Write1h *int64
	// Searches are web searches the provider made.
	Searches int64
	// Cost is claude's own figure, nil when it gave none, and Known whether it
	// knows the model's price.
	Cost  *float64
	Known bool
	// Unsure says the turn's own part of Write1h or Searches can't be told from
	// the session's, whose earlier turns an older version recorded without them.
	Unsure bool
}

func (u modelUse) prompt() int64 { return u.Input + u.CacheRead + u.CacheCreation }

// modelDetail is what a session's totals keep of a model beside its tokens.
type modelDetail struct {
	Cost     *float64 `json:"cost,omitempty"`
	Write1h  *int64   `json:"write_1h,omitempty"`
	Searches int64    `json:"searches,omitempty"`
}

func amount(m map[string]any, k string) *float64 {
	if f, ok := m[k].(float64); ok {
		return &f
	}
	return nil
}

// modelUses reads claude's modelUsage.
func modelUses(raw map[string]map[string]any) map[string]modelUse {
	out := make(map[string]modelUse, len(raw))
	for model, t := range modelTokens(raw) {
		m := raw[model]
		u := modelUse{Tokens: t, Searches: num(m, "webSearchRequests"), Cost: amount(m, "costUSD"), Known: modelprovider.ClaudeKnowsPrice(model, m)}
		if amount(m, "cacheCreationEphemeral1hInputTokens") != nil {
			n := num(m, "cacheCreationEphemeral1hInputTokens")
			u.Write1h = &n
		}
		out[model] = u
	}
	return out
}

func details(uses map[string]modelUse) map[string]modelDetail {
	if len(uses) == 0 {
		return nil
	}
	out := make(map[string]modelDetail, len(uses))
	for model, u := range uses {
		out[model] = modelDetail{Cost: u.Cost, Write1h: u.Write1h, Searches: u.Searches}
	}
	return out
}

// usesSince takes the session's use before the turn off what it is now.
func usesSince(uses map[string]modelUse, prev *Totals) map[string]modelUse {
	out := make(map[string]modelUse, len(uses))
	for model, u := range uses {
		b := prev.Models[model]
		d, kept := prev.Detail[model]
		u.Input, u.Output, u.CacheRead, u.CacheCreation = u.Input-b.Input, u.Output-b.Output, u.CacheRead-b.CacheRead, u.CacheCreation-b.CacheCreation
		if u.Tokens == (Tokens{}) {
			continue
		}
		if _, before := prev.Models[model]; before {
			u.Unsure = !kept && (u.Searches > 0 || u.Write1h != nil && *u.Write1h > 0)
			u.Searches -= d.Searches
			if u.Cost != nil && d.Cost != nil {
				cost := *u.Cost - *d.Cost
				u.Cost = &cost
			} else {
				u.Cost = nil
			}
			switch {
			case u.Write1h == nil || !kept:
			case d.Write1h == nil:
				u.Write1h = nil
			default:
				n := *u.Write1h - *d.Write1h
				u.Write1h = &n
			}
		}
		out[model] = u
	}
	return out
}

// modelCall is one request a turn made. ended is when its answer was written, as
// near as the transcript has to when it was made.
type modelCall struct {
	model string
	ended time.Time
	modelUse
}

// less is u without what calls used, false when they used more than it.
func (u modelUse) less(calls []modelCall) (modelUse, bool) {
	for _, c := range calls {
		u.Input, u.Output, u.CacheRead, u.CacheCreation = u.Input-c.Input, u.Output-c.Output, u.CacheRead-c.CacheRead, u.CacheCreation-c.CacheCreation
		if u.Write1h != nil && c.Write1h != nil {
			n := *u.Write1h - *c.Write1h
			u.Write1h = &n
		} else {
			u.Write1h = nil
		}
	}
	return u, u.Input >= 0 && u.Output >= 0 && u.CacheRead >= 0 && u.CacheCreation >= 0 && (u.Write1h == nil || *u.Write1h >= 0 && *u.Write1h <= u.CacheCreation)
}

// at is what u costs at a rate, false when that can't be told.
func (u modelUse) at(r modelprovider.Rate) (float64, bool) {
	if u.Unsure || u.Searches > 0 && !r.Searches {
		return 0, false
	}
	var long int64
	switch {
	case u.Write1h != nil:
		long = min(*u.Write1h, u.CacheCreation)
	case u.CacheCreation > 0 && r.CacheWrite != r.CacheWrite1h:
		return 0, false
	}
	return float64(u.Input)*r.Input + float64(u.Output)*r.Output + float64(u.CacheRead)*r.CacheRead +
		float64(u.CacheCreation-long)*r.CacheWrite + float64(long)*r.CacheWrite1h + float64(u.Searches)*r.Search, true
}

// priced is what u costs at a provider's price, between two times, false when
// that can't be told. A price can depend on the size of each request, its time of
// day or how long it had its input cached for. calls, read only when the whole
// can't be priced as one, are the requests there is a record of; the rest, such as a compaction, is priced when every request it could be made
// of has the one rate.
func priced(p *modelprovider.ModelPrice, u modelUse, calls func() []modelCall, from, to time.Time) (float64, bool) {
	if r, ok := p.Throughout(u.prompt(), from, to); ok {
		if cost, ok := u.at(r); ok {
			return cost, true
		}
	}
	made := calls()
	rest, ok := u.less(made)
	if !ok {
		return 0, false
	}
	sum := 0.0
	for _, c := range made {
		cost, ok := c.modelUse.at(p.At(c.prompt(), c.ended))
		if !ok {
			return 0, false
		}
		sum += cost
	}
	r, ok := p.Throughout(rest.prompt(), from, to)
	if !ok {
		if rest.Tokens != (Tokens{}) {
			return 0, false
		}
		r = p.At(0, from)
	}
	cost, ok := rest.at(r)
	return sum + cost, ok
}

// cost is what a turn cost, nil when it can't be told, and whose prices say so
// (extension.AttributionPrice).
func (turn turnRecord) cost(p parsed, prices *modelprovider.PriceList, ended time.Time) (*float64, string) {
	unknown, listed := false, false
	for model, u := range p.uses {
		unknown = unknown || !turn.knows(model, u)
		listed = listed || turn.Elsewhere && prices.Model(model) != nil
	}
	if !listed {
		// Without its models, a cost says nothing of whose prices it is at.
		if p.Cost == nil || unknown || len(p.uses) == 0 && turn.Elsewhere && *p.Cost != 0 {
			return nil, ""
		}
		return p.Cost, extension.PriceAgent
	}
	var all []modelCall
	read := false
	sum, whose := 0.0, extension.PriceProvider
	for model, u := range p.uses {
		if price := prices.Model(model); price != nil {
			calls := func() []modelCall {
				if !read {
					all, read = readCalls(turn.Transcripts, turn.StartedAt), true
				}
				var out []modelCall
				for _, c := range all {
					// The provider may answer with a fuller name than it was asked
					// for. In a turn on one model, every request was to that one.
					if len(p.uses) == 1 || c.model == model || prices.Model(c.model) == price {
						out = append(out, c)
					}
				}
				return out
			}
			if cost, ok := priced(price, u, calls, turn.StartedAt, ended); ok {
				sum += cost
				continue
			}
		}
		if !turn.knows(model, u) || u.Cost == nil {
			return nil, ""
		}
		sum, whose = sum+*u.Cost, extension.PriceAgent
	}
	return &sum, whose
}

// knows says whether claude knows what u's model costs. A version that doesn't
// say whether it does (costBasis) can know another provider's only by the names
// Anthropic gives its own.
func (turn turnRecord) knows(model string, u modelUse) bool {
	return u.Known && (!turn.Elsewhere || strings.Contains(strings.ToLower(model), "claude"))
}

// endpoint says whether a launch's turns go to a provider other than Anthropic,
// a cloud's aside, and where that one would list its prices, "" when its URL is
// one to keep out of the turn's record.
func (e *Executor) endpoint(cfg Config, r extension.RunRequest) (base string, elsewhere bool) {
	vars := e.hostVars(cfg, r.Context.HostEnv)
	if cfg.bindingVars(vars, r.Context.Secrets) != nil || cloudOf(vars) != "" {
		return "", false
	}
	base = endpointOf(vars)
	switch host, ok := providerHost(base); {
	case !ok:
		return "", true
	case host == anthropicHost:
		return "", false
	}
	return base, true
}

const (
	// maxTranscript bounds what is read of one transcript for a turn's calls,
	// and maxTranscripts how many a turn's subagents may have.
	maxTranscript  = 256 << 20
	maxTranscripts = 2000
)

var errEnough = errors.New("enough transcripts")

// readCalls reads the requests made since a time from a session's transcript, at
// one of paths, and its subagents', kept in a directory beside it that has the
// session's name. The output of a turn has them too, but with each one's output
// tokens as they were when it began.
//
// The agent can write to these files. What they say only splits up a use that
// claude reported itself, so they can't make a turn cost less than all of it
// would at the lowest rate.
func readCalls(paths []string, since time.Time) []modelCall {
	calls := map[string]modelCall{}
	for _, path := range paths {
		readTranscript(path, since, calls)
		n := 0
		_ = filepath.WalkDir(strings.TrimSuffix(path, ".jsonl"), func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return nil //nolint:nilerr // A directory that isn't there has no calls.
			}
			if d.Type().IsRegular() && filepath.Ext(p) == ".jsonl" {
				if n++; n > maxTranscripts {
					return errEnough
				}
				readTranscript(p, since, calls)
			}
			return nil
		})
	}
	out := make([]modelCall, 0, len(calls))
	for _, c := range calls {
		out = append(out, c)
	}
	return out
}

func readTranscript(path string, since time.Time, calls map[string]modelCall) {
	f, err := openUnfollowed(path)
	if err != nil {
		return
	}
	defer f.Close()
	if info, err := f.Stat(); err != nil || !info.Mode().IsRegular() {
		return
	}
	for r := bufio.NewReader(io.LimitReader(f, maxTranscript)); ; {
		line, err := r.ReadBytes('\n')
		if id, c, ok := callOf(line); ok && !c.ended.Before(since) {
			// A message has a line for each of its blocks, and the ones written
			// before it ended have fewer tokens.
			if was, seen := calls[id]; !seen || c.Output >= was.Output {
				calls[id] = c
			}
		}
		if err != nil {
			return
		}
	}
}

// callOf reads the request a line of a transcript is of, with its message's ID.
func callOf(line []byte) (string, modelCall, bool) {
	var m struct {
		Type    string    `json:"type"`
		At      time.Time `json:"timestamp"`
		Message struct {
			ID    string `json:"id"`
			Model string `json:"model"`
			Usage *struct {
				Input    int64 `json:"input_tokens"`
				Output   int64 `json:"output_tokens"`
				Read     int64 `json:"cache_read_input_tokens"`
				Write    int64 `json:"cache_creation_input_tokens"`
				Creation *struct {
					Hour *int64 `json:"ephemeral_1h_input_tokens"`
				} `json:"cache_creation"`
			} `json:"usage"`
		} `json:"message"`
	}
	if json.Unmarshal(line, &m) != nil || m.Type != "assistant" || m.Message.ID == "" || m.Message.Usage == nil {
		return "", modelCall{}, false
	}
	u := m.Message.Usage
	c := modelCall{model: m.Message.Model, ended: m.At, modelUse: modelUse{Tokens: Tokens{Input: u.Input, Output: u.Output, CacheRead: u.Read, CacheCreation: u.Write}}}
	if u.Creation != nil {
		c.Write1h = u.Creation.Hour
	} else if u.Write == 0 {
		c.Write1h = new(int64)
	}
	return m.Message.ID, c, true
}

// providerPrices is what the provider of a finished turn lists, nil when it has
// none, or none was asked for.
func (e *Executor) providerPrices(ctx context.Context, rn *run) *modelprovider.PriceList {
	var turn turnRecord
	if readJSON(filepath.Join(rn.records, "turn.json"), &turn) != nil || turn.PricesAt == "" {
		return nil
	}
	return e.prices.List(ctx, turn.PricesAt)
}
