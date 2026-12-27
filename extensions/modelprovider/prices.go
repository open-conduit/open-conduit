package modelprovider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// A provider's own prices (#1949). An agent's CLI prices a turn by the model's
// name, and guesses when it doesn't know the name, as it can't know those of a
// gateway. A gateway that lists its prices with its models (GET
// <base>/v1/models, in the form OpenRouter gives them) says what it charges.
//
// A price is never guessed here either. What the list doesn't give, or gives in
// a form this doesn't know, has no price, and the turn then has no cost.

// PriceList is the prices a provider lists. A nil one has none.
type PriceList struct{ models map[string]*ModelPrice }

// ModelPrice is what a provider charges for one model.
type ModelPrice struct {
	base      rates
	overrides []override
}

// rates are prices in dollars, each nil when the provider names none.
type rates struct {
	input, output, read, write, write1h, search *float64
}

// over is r with the prices o names in place of its own.
func (r rates) over(o rates) rates {
	for _, p := range []struct{ into, from **float64 }{{&r.input, &o.input}, {&r.output, &o.output}, {&r.read, &o.read}, {&r.write, &o.write}, {&r.write1h, &o.write1h}, {&r.search, &o.search}} {
		if *p.from != nil {
			*p.into = *p.from
		}
	}
	return r
}

// override changes the prices of the requests it applies to: those with more
// prompt tokens than over, when it is set, made on one of days (any, when none)
// from start until end, in UTC as HHMM.
type override struct {
	rates
	over       *int64
	days       []string
	start, end *int
}

func (o override) appliesAt(at time.Time) bool {
	at = at.UTC()
	if len(o.days) > 0 && !slices.Contains(o.days, strings.ToLower(at.Weekday().String())) {
		return false
	}
	if o.start == nil && o.end == nil {
		return true
	}
	start, end, now := 0, 0, at.Hour()*100+at.Minute()
	if o.start != nil {
		start = *o.start
	}
	if o.end != nil {
		end = *o.end
	}
	if start < end {
		return start <= now && now < end
	}
	// It goes on past midnight, or until it.
	return now >= start || now < end
}

func (o override) timed() bool { return len(o.days) > 0 || o.start != nil || o.end != nil }

// Rate is what one request pays, in dollars a token, and a web search.
type Rate struct {
	Input, Output, CacheRead, CacheWrite, CacheWrite1h float64
	// Search is a web search's price, and Searches whether there is one.
	Search   float64
	Searches bool
}

// At is the rate of a request with so many prompt tokens, cached or not, made at
// a time. As the provider applies them, the overrides with no size go first, in
// order, and then the one with the largest size the request is over.
func (p *ModelPrice) At(prompt int64, at time.Time) Rate {
	r := p.base
	var largest *override
	for i, o := range p.overrides {
		switch {
		case !o.appliesAt(at):
		case o.over == nil:
			r = r.over(o.rates)
		case prompt > *o.over && (largest == nil || *o.over > *largest.over):
			largest = &p.overrides[i]
		}
	}
	if largest != nil {
		r = r.over(largest.rates)
	}
	// Tokens with no price of their own are charged as the input they are.
	out := Rate{Input: *r.input, Output: *r.output, CacheRead: *r.input, CacheWrite: *r.input}
	if r.read != nil {
		out.CacheRead = *r.read
	}
	if r.write != nil {
		out.CacheWrite = *r.write
	}
	out.CacheWrite1h = out.CacheWrite
	if r.write1h != nil {
		out.CacheWrite1h = *r.write1h
	}
	if r.search != nil {
		out.Search, out.Searches = *r.search, true
	}
	return out
}

// Between is the least and the most each part of a request could be charged at,
// of those with so many prompt tokens, from least to most, made between two times.
// They are the same when every such request has the one rate.
func (p *ModelPrice) Between(least, most int64, from, to time.Time) (low, high Rate) {
	sizes, timed := []int64{least}, false
	for _, o := range p.overrides {
		if o.over != nil && *o.over >= least && *o.over < most {
			sizes = append(sizes, *o.over+1)
		}
		timed = timed || o.timed()
	}
	// Prices come round again each week.
	if week := 7 * 24 * time.Hour; to.Sub(from) > week {
		to = from.Add(week)
	}
	low = p.At(least, from)
	high = low
	for at := from; ; at = at.Truncate(time.Minute).Add(time.Minute) {
		if at.After(to) {
			at = to
		}
		for _, n := range sizes {
			r := p.At(n, at)
			low, high = low.with(r, math.Min), high.with(r, math.Max)
		}
		if !timed || !at.Before(to) {
			return low, high
		}
	}
}

// with is r with each price the one pick chooses of its own and o's.
func (r Rate) with(o Rate, pick func(a, b float64) float64) Rate {
	return Rate{
		Input: pick(r.Input, o.Input), Output: pick(r.Output, o.Output), CacheRead: pick(r.CacheRead, o.CacheRead),
		CacheWrite: pick(r.CacheWrite, o.CacheWrite), CacheWrite1h: pick(r.CacheWrite1h, o.CacheWrite1h),
		Search: pick(r.Search, o.Search), Searches: r.Searches && o.Searches,
	}
}

// Model is the price of a model by the name a turn ran it under, nil when the
// provider lists none. A name with a suffix that says how to choose who serves
// it (":nitro") isn't listed, and has none.
func (l *PriceList) Model(name string) *ModelPrice {
	if l == nil {
		return nil
	}
	// Claude Code's own mark for a larger context, which it doesn't send.
	return l.models[strings.TrimSuffix(strings.ToLower(name), "[1m]")]
}

// ParsePrices reads a provider's list of models. One that names no prices gives
// a list with none.
func ParsePrices(data []byte) (*PriceList, error) {
	var body struct {
		Data []struct {
			ID      string                     `json:"id"`
			Slug    string                     `json:"canonical_slug"`
			Pricing map[string]json.RawMessage `json:"pricing"`
		} `json:"data"`
	}
	if err := json.Unmarshal(data, &body); err != nil {
		return nil, errors.New("the provider's list of models can't be read")
	}
	l := &PriceList{models: map[string]*ModelPrice{}}
	slugs := map[string]*ModelPrice{}
	for _, m := range body.Data {
		price := parsePrice(m.Pricing)
		if price == nil || m.ID == "" {
			continue
		}
		l.models[strings.ToLower(m.ID)] = price
		// A slug is one version of a model, which its variants (":batch") and the
		// aliases for the latest one ("~maker/latest") share.
		if m.Slug != "" && !strings.ContainsAny(m.ID, ":~") {
			slugs[strings.ToLower(m.Slug)] = price
		}
	}
	for slug, price := range slugs {
		if l.models[slug] == nil {
			l.models[slug] = price
		}
	}
	return l, nil
}

// parsePrice is one model's price, nil when it has none this can work with.
func parsePrice(in map[string]json.RawMessage) *ModelPrice {
	base, ok := parseRates(in)
	if !ok || base.input == nil || base.output == nil {
		return nil
	}
	p := &ModelPrice{base: base}
	// What these change can't be told from a turn's tokens.
	for _, name := range []string{"request", "discount"} {
		if v, ok := number(in[name]); !ok || v != nil && *v != 0 {
			return nil
		}
	}
	if v, ok := number(in["internal_reasoning"]); !ok || v != nil && *v != *base.output {
		return nil
	}
	var overrides []map[string]json.RawMessage
	if raw := in["overrides"]; raw != nil && json.Unmarshal(raw, &overrides) != nil {
		return nil
	}
	for _, raw := range overrides {
		o, ok := parseOverride(raw)
		if !ok {
			return nil
		}
		p.overrides = append(p.overrides, o)
	}
	return p
}

func parseOverride(in map[string]json.RawMessage) (o override, ok bool) {
	if o.rates, ok = parseRates(in); !ok {
		return o, false
	}
	for name, raw := range in {
		var err error
		switch name {
		case "min_prompt_tokens":
			err = json.Unmarshal(raw, &o.over)
		case "utc_days":
			err = json.Unmarshal(raw, &o.days)
		case "utc_start":
			err = json.Unmarshal(raw, &o.start)
		case "utc_end":
			err = json.Unmarshal(raw, &o.end)
		default:
			// A price is a string. Anything else is a condition this doesn't
			// know, so when the prices apply can't be told.
			if len(raw) == 0 || raw[0] != '"' {
				return o, false
			}
		}
		if err != nil {
			return o, false
		}
	}
	return o, true
}

// parseRates reads the prices a turn pays. A negative one is a router's, whose
// requests are charged at the prices of whichever model it chose.
func parseRates(in map[string]json.RawMessage) (r rates, ok bool) {
	for name, into := range map[string]**float64{"prompt": &r.input, "completion": &r.output, "input_cache_read": &r.read, "input_cache_write": &r.write, "input_cache_write_1h": &r.write1h, "web_search": &r.search} {
		v, ok := number(in[name])
		if !ok || v != nil && *v < 0 {
			return rates{}, false
		}
		*into = v
	}
	return r, true
}

// number reads a price, a string or a number, nil when there is none.
func number(raw json.RawMessage) (*float64, bool) {
	if len(raw) == 0 || string(raw) == "null" {
		return nil, true
	}
	var s string
	if json.Unmarshal(raw, &s) != nil {
		s = string(raw)
	}
	v, err := strconv.ParseFloat(s, 64)
	return &v, err == nil
}

const (
	// pricesFresh is how long a provider's list is used before it is asked
	// again, and pricesKept how long the last one stands while it doesn't
	// answer.
	pricesFresh = time.Hour
	pricesKept  = 24 * time.Hour
	// pricesRetry is how long a provider that gave no list is left alone.
	pricesRetry   = time.Minute
	pricesTimeout = 10 * time.Second
	// maxPrices bounds a list. OpenRouter's was 1 MB in December 2026.
	maxPrices = 32 << 20
)

// PriceBook keeps the prices providers list, asking each no more than once an
// hour. Its zero value is ready to use.
type PriceBook struct {
	// HTTP asks, and Now is the clock (defaults: a client of its own, time.Now).
	HTTP *http.Client
	Now  func() time.Time

	mu    sync.Mutex
	lists map[string]*pricesOf
}

type pricesOf struct {
	mu        sync.Mutex
	list      *PriceList
	at, tried time.Time
}

// List is the prices the provider at a base URL lists, nil when it can't be had.
// It is asked without a key: the list is public where there is one, and a key
// needn't outlive the turn it was for.
func (b *PriceBook) List(ctx context.Context, base string) *PriceList {
	now := time.Now
	if b.Now != nil {
		now = b.Now
	}
	b.mu.Lock()
	if b.lists == nil {
		b.lists = map[string]*pricesOf{}
	}
	p := b.lists[base]
	if p == nil {
		p = &pricesOf{}
		b.lists[base] = p
	}
	b.mu.Unlock()
	p.mu.Lock()
	defer p.mu.Unlock()
	t := now()
	if p.list != nil && t.Sub(p.at) < pricesFresh || !p.tried.IsZero() && t.Sub(p.tried) < pricesRetry {
		return p.list
	}
	list, err := b.fetch(ctx, base)
	switch {
	case err == nil:
		p.list, p.at, p.tried = list, t, time.Time{}
	case ctx.Err() != nil:
		// The caller gave up, which says nothing about the provider.
	default:
		p.tried = t
		if t.Sub(p.at) >= pricesKept {
			p.list = nil
		}
	}
	return p.list
}

func (b *PriceBook) fetch(ctx context.Context, base string) (*PriceList, error) {
	ctx, cancel := context.WithTimeout(ctx, pricesTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(base, "/")+"/v1/models", nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "open-conduit")
	client := b.HTTP
	if client == nil {
		client = &http.Client{}
	}
	res, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("the provider answered %d", res.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(res.Body, maxPrices+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxPrices {
		return nil, errors.New("the provider's list of models is too large")
	}
	return ParsePrices(data)
}
