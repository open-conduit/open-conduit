package claudecode

import (
	"bufio"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"sync"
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
// near as there is to when it was made, zero when that isn't known.
type modelCall struct {
	id, model string
	ended     time.Time
	modelUse
	// Partial says how much it put out isn't known, and Output has none of it.
	Partial bool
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
		// After each, so that no sum of them overflows.
		if u.Input < 0 || u.Output < 0 || u.CacheRead < 0 || u.CacheCreation < 0 || u.Write1h != nil && (*u.Write1h < 0 || *u.Write1h > u.CacheCreation) {
			return u, false
		}
	}
	return u, true
}

// span is the least and the most something can have cost, the same when what it
// cost is known.
type span struct{ least, most float64 }

func (s span) known() bool { return s.least == s.most }

// between is what u costs at rates from low to high, false when the provider
// names no price for a part of it, or how much of that part there was can't be
// told.
func (u modelUse) between(low, high modelprovider.Rate) (span, bool) {
	if u.Unsure || u.Searches > 0 && !low.Searches {
		return span{}, false
	}
	var long int64
	if u.Write1h != nil {
		long = min(*u.Write1h, u.CacheCreation)
	} else {
		// Any of them may have been kept for the hour.
		low.CacheWrite, high.CacheWrite = min(low.CacheWrite, low.CacheWrite1h), max(high.CacheWrite, high.CacheWrite1h)
	}
	at := func(r modelprovider.Rate) float64 {
		return float64(u.Input)*r.Input + float64(u.Output)*r.Output + float64(u.CacheRead)*r.CacheRead +
			float64(u.CacheCreation-long)*r.CacheWrite + float64(long)*r.CacheWrite1h + float64(u.Searches)*r.Search
	}
	return span{at(low), at(high)}, true
}

// priced is what u costs at a provider's price, between two times, false when it
// has none. A price can depend on the size of each request, its time of day or how
// long it had its input cached for. calls are the requests there is a record of,
// and are left out when they don't fit in u. The rest could have been requests of
// any size up to all of it.
func priced(p *modelprovider.ModelPrice, u modelUse, calls []modelCall, from, to time.Time) (span, bool) {
	rest, fits := u.less(calls)
	if !fits {
		rest, calls = u, nil
	}
	var sum span
	// The rates of the output that calls' own figures leave over.
	var every, partial []float64
	for _, c := range calls {
		began, ended := c.ended, c.ended
		if ended.IsZero() {
			began, ended = from, to
		}
		low, high := p.Between(c.prompt(), c.prompt(), began, ended)
		cost, ok := c.between(low, high)
		if !ok {
			return span{}, false
		}
		sum.least, sum.most = sum.least+cost.least, sum.most+cost.most
		every = append(every, low.Output, high.Output)
		if c.Partial {
			partial = append(partial, low.Output, high.Output)
		}
	}
	low, high := p.Between(0, rest.prompt(), from, to)
	switch {
	case rest.prompt() > 0:
		partial = append(partial, low.Output, high.Output)
	case len(partial) == 0:
		// No request but these, so one of them put out more than it says.
		partial = every
	}
	if len(partial) > 0 {
		low.Output, high.Output = slices.Min(partial), slices.Max(partial)
	}
	cost, ok := rest.between(low, high)
	return span{sum.least + cost.least, sum.most + cost.most}, ok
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
	transcript := sync.OnceValue(func() []modelCall { return readCalls(turn.Transcripts, turn.StartedAt) })
	sum, agents, most := 0.0, false, false
	for model, u := range p.uses {
		var cost span
		ok := false
		if price := prices.Model(model); price != nil {
			// The provider may answer with a fuller name than it was asked for. In a
			// turn on one model, every request was to that one.
			others := func(c modelCall) bool {
				return len(p.uses) > 1 && c.model != model && prices.Model(c.model) != price
			}
			own := func(calls []modelCall) []modelCall { return slices.DeleteFunc(slices.Clone(calls), others) }
			cost, ok = priced(price, u, nil, turn.StartedAt, ended)
			if ok && !cost.known() {
				calls := own(p.calls)
				if cost, ok = priced(price, u, calls, turn.StartedAt, ended); ok && !cost.known() {
					calls = filled(calls, own(transcript()))
					if _, fits := u.less(calls); fits {
						cost, ok = priced(price, u, calls, turn.StartedAt, ended)
					}
				}
			}
		}
		switch {
		case ok && cost.known():
			sum += cost.most
		case turn.knows(model, u) && u.Cost != nil:
			sum, agents = sum+*u.Cost, true
		case ok:
			sum, most = sum+cost.most, true
		default:
			return nil, ""
		}
	}
	switch {
	case most:
		return &sum, extension.PriceProviderMax
	case agents:
		return &sum, extension.PriceAgent
	}
	return &sum, extension.PriceProvider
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

// Where a turn's requests are found. claude's output has nearly all of them, each
// with its prompt tokens and its time, and with what it put out only as it was when
// it began. It can leave out a subagent's last request, which that one's transcript
// has. The transcripts have each request's whole output. A compaction is in neither.
//
// The output is the host's own record, and the agent can't write to it. It can
// write to the transcript, and what a turn cost counts against its budget. So the
// transcript only adds to what the output says, and only when all it says fits in
// the totals claude gave. A line that doesn't fit leaves the turn at the most it
// can have cost, never at nothing. One made to fit can still give output, and the
// requests the output leaves out, a cheaper of the provider's own rates.

// outputCalls is the requests in a turn's output.
func outputCalls(stdout string) []modelCall {
	var out []modelCall
	at := map[string]int{}
	for line := range strings.Lines(stdout) {
		if !strings.Contains(line, `"usage"`) {
			continue
		}
		c, ok := callOf([]byte(line))
		if !ok {
			continue
		}
		c.Output, c.Partial = 0, true
		if i, seen := at[c.id]; seen {
			out[i] = c
			continue
		}
		at[c.id] = len(out)
		out = append(out, c)
	}
	return out
}

// filled is calls with what a transcript adds to them.
func filled(calls, transcript []modelCall) []modelCall {
	said := make(map[string]modelCall, len(transcript))
	for _, c := range transcript {
		said[c.id] = c
	}
	had := make(map[string]bool, len(calls))
	out := make([]modelCall, 0, max(len(calls), len(transcript)))
	for _, c := range calls {
		had[c.id] = true
		if s, ok := said[c.id]; ok && s.Input == c.Input && s.CacheRead == c.CacheRead && s.CacheCreation == c.CacheCreation {
			c.Output, c.Partial = s.Output, false
		}
		out = append(out, c)
	}
	for _, c := range transcript {
		if !had[c.id] {
			out = append(out, c)
		}
	}
	return out
}

// readCalls reads the requests made since a time from a session's transcript, at
// one of paths, and its subagents', kept in a directory beside it that has the
// session's name.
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
	return slices.SortedFunc(maps.Values(calls), func(a, b modelCall) int {
		return cmp.Or(a.ended.Compare(b.ended), strings.Compare(a.id, b.id))
	})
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
		if c, ok := callOf(line); ok && !c.ended.Before(since) {
			// A message has a line for each of its blocks, and the ones written
			// before it ended have fewer tokens.
			if was, seen := calls[c.id]; !seen || c.Output >= was.Output {
				calls[c.id] = c
			}
		}
		if err != nil {
			return
		}
	}
}

// callOf reads the request a line of claude's output or a transcript is of.
func callOf(line []byte) (modelCall, bool) {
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
		return modelCall{}, false
	}
	u := m.Message.Usage
	c := modelCall{id: m.Message.ID, model: m.Message.Model, ended: m.At, modelUse: modelUse{Tokens: Tokens{Input: u.Input, Output: u.Output, CacheRead: u.Read, CacheCreation: u.Write}}}
	if u.Creation != nil {
		c.Write1h = u.Creation.Hour
	} else if u.Write == 0 {
		c.Write1h = new(int64)
	}
	// A message claude wrote itself has no prompt, and no request less than none.
	hour := int64(0)
	if c.Write1h != nil {
		hour = *c.Write1h
	}
	return c, min(c.Input, c.Output, c.CacheRead, c.CacheCreation, hour) >= 0 && max(c.Input, c.CacheRead, c.CacheCreation) > 0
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
