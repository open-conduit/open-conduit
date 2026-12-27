package modelprovider_test

import (
	"context"
	"errors"
	"io"
	"math"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/extensions/modelprovider"
)

// Entries of OpenRouter's list as it gave them on 27 December 2026, cut to what
// is read, with some that can't be priced.
const listed = `{"data":[
{"id":"anthropic/claude-haiku-5.5","canonical_slug":"anthropic/claude-haiku-5.5-20261007","pricing":{"prompt":"0.0000001","completion":"0.0000005","web_search":"0.01","input_cache_read":"0.00000001","input_cache_write":"0.000000125","input_cache_write_1h":"0.0000002","overrides":[{"min_prompt_tokens":100000,"prompt":"0.0000005","completion":"0.0000025","input_cache_read":"0.00000005","input_cache_write":"0.000000625","input_cache_write_1h":"0.000001"}]}},
{"id":"anthropic/claude-haiku-5.5:batch","canonical_slug":"anthropic/claude-haiku-5.5-20261007","pricing":{"prompt":"0.00000005","completion":"0.00000025"}},
{"id":"deepseek/flash","canonical_slug":"deepseek/flash-1","pricing":{"prompt":"0.00000015","completion":"0.0000006","input_cache_read":"0.000000003","overrides":[{"utc_days":["monday","tuesday","wednesday","thursday","friday"],"utc_start":100,"utc_end":400,"prompt":"0.0000003","completion":"0.0000012","input_cache_read":"0.000000006"},{"utc_start":2200,"utc_end":0,"prompt":"0.0000001"}]}},
{"id":"z-ai/glm-5.4","canonical_slug":"z-ai/glm-5.4-20261202","pricing":{"prompt":"0.0000014","completion":"0.0000044"}},
{"id":"openrouter/auto","pricing":{"prompt":"-1","completion":"-1"}},
{"id":"odd/condition","pricing":{"prompt":"1","completion":"1","overrides":[{"min_unit_index":5,"prompt":"2"}]}},
{"id":"odd/request","pricing":{"prompt":"1","completion":"1","request":"0.1"}},
{"id":"odd/reasoning","pricing":{"prompt":"1","completion":"1","internal_reasoning":"3"}},
{"id":"odd/words","pricing":{"prompt":"cheap","completion":"1"}},
{"id":"no/price"}]}`

func prices(t *testing.T) *modelprovider.PriceList {
	t.Helper()
	l, err := modelprovider.ParsePrices([]byte(listed))
	if err != nil {
		t.Fatal(err)
	}
	return l
}

// A model is found by the names it is asked for by, and one whose price can't be
// worked out from tokens has none.
func TestPriceListNames(t *testing.T) {
	l := prices(t)
	for name, want := range map[string]float64{
		"anthropic/claude-haiku-5.5": 1e-7, "anthropic/claude-haiku-5.5[1m]": 1e-7, "Anthropic/Claude-Haiku-5.5-20261007": 1e-7,
		"anthropic/claude-haiku-5.5:batch": 5e-8, "z-ai/glm-5.4": 1.4e-6,
	} {
		if p := l.Model(name); p == nil || p.At(0, time.Time{}).Input != want {
			t.Errorf("%s: %+v, want an input price of %g", name, p, want)
		}
	}
	for _, name := range []string{"z-ai/glm-5.4:nitro", "claude-haiku-5.5", "openrouter/auto", "odd/condition", "odd/request", "odd/reasoning", "odd/words", "no/price", ""} {
		if l.Model(name) != nil {
			t.Errorf("%q has a price", name)
		}
	}
	if (*modelprovider.PriceList)(nil).Model("z-ai/glm-5.4") != nil {
		t.Error("no list has a price")
	}
	if _, err := modelprovider.ParsePrices([]byte("<html>")); err == nil {
		t.Error("a page was read as a list")
	}
}

// The rate depends on a request's size and its time, and is only one rate for all
// of a turn's requests when neither could have changed it.
func TestPriceOfARequest(t *testing.T) {
	l := prices(t)
	tuesday := time.Date(2026, 12, 22, 0, 0, 0, 0, time.UTC)
	at := func(h, m int) time.Time {
		return tuesday.Add(time.Duration(h)*time.Hour + time.Duration(m)*time.Minute)
	}
	haiku, flash, glm := l.Model("anthropic/claude-haiku-5.5"), l.Model("deepseek/flash"), l.Model("z-ai/glm-5.4")
	for _, c := range []struct {
		name   string
		price  *modelprovider.ModelPrice
		prompt int64
		at     time.Time
		want   float64
	}{
		{"at the threshold", haiku, 100_000, at(1, 0), 1e-7},
		{"over it", haiku, 100_001, at(1, 0), 5e-7},
		{"before the window", flash, 1, at(0, 59), 1.5e-7},
		{"as it begins", flash, 1, at(1, 0), 3e-7},
		{"as it ends", flash, 1, at(4, 0), 1.5e-7},
		{"until midnight", flash, 1, at(23, 59), 1e-7},
		{"on a Sunday", flash, 1, at(1, 0).AddDate(0, 0, 5), 1.5e-7},
	} {
		if got := c.price.At(c.prompt, c.at).Input; got != c.want {
			t.Errorf("%s: %g, want %g", c.name, got, c.want)
		}
	}
	if r := glm.At(1, tuesday); r.CacheRead != 1.4e-6 || r.CacheWrite != 1.4e-6 || r.CacheWrite1h != 1.4e-6 || r.Searches {
		t.Errorf("tokens with no price of their own aren't charged as input: %+v", r)
	}
	for _, c := range []struct {
		name     string
		price    *modelprovider.ModelPrice
		prompt   int64
		from, to time.Time
		want     bool
	}{
		{"none could be over the threshold", haiku, 100_000, at(0, 0), at(9, 0), true},
		{"one could be", haiku, 100_001, at(0, 0), at(9, 0), false},
		{"between windows", flash, 1 << 40, at(4, 0), at(21, 59), true},
		{"over a whole window", flash, 1, at(0, 30), at(5, 0), false},
		{"into one", flash, 1, at(21, 30), at(22, 0), false},
		{"the same all along", glm, 1 << 40, at(0, 0), at(90, 0), true},
	} {
		if low, high := c.price.Between(0, c.prompt, c.from, c.to); (low == high) != c.want {
			t.Errorf("%s: from %+v to %+v, want one rate %v", c.name, low, high, c.want)
		}
	}
	if low, high := haiku.Between(0, 100_001, at(0, 0), at(0, 0)); low != haiku.At(0, at(0, 0)) || high != haiku.At(100_001, at(0, 0)) {
		t.Errorf("requests of any size are charged from %+v to %+v", low, high)
	}
	if low, high := haiku.Between(150_000, 150_000, at(0, 0), at(9, 0)); low != high || low != haiku.At(150_000, at(0, 0)) {
		t.Errorf("a request of a known size is charged from %+v to %+v", low, high)
	}
	// A clock that was never set mustn't have every minute since looked at.
	if low, high := flash.Between(1, 1, time.Time{}, at(0, 0)); low.Input != 1e-7 || high.Input != 3e-7 {
		t.Errorf("at any time, a request is charged from %g to %g", low.Input, high.Input)
	}
}

type answering func(*http.Request) (*http.Response, error)

func (f answering) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// A provider is asked at most once an hour, with no key, and its last list stands
// for a day while it doesn't answer.
func TestPriceBookAsksSeldom(t *testing.T) {
	now := time.Date(2026, 12, 27, 9, 0, 0, 0, time.UTC)
	asked, status := 0, 200
	b := modelprovider.PriceBook{Now: func() time.Time { return now }, HTTP: &http.Client{Transport: answering(func(r *http.Request) (*http.Response, error) {
		asked++
		if r.URL.String() != "https://openrouter.ai/api/v1/models" || r.Header.Get("Authorization") != "" {
			t.Errorf("asked %s with %v", r.URL, r.Header)
		}
		if status == 0 {
			return nil, errors.New("no route")
		}
		return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(listed))}, nil
	})}}
	step := func(name string, after time.Duration, answer int, wantAsked int, want bool) {
		t.Helper()
		now, status = now.Add(after), answer
		got := b.List(context.Background(), "https://openrouter.ai/api/").Model("z-ai/glm-5.4") != nil
		if got != want || asked != wantAsked {
			t.Errorf("%s: priced %v after asking %d times, want %v after %d", name, got, asked, want, wantAsked)
		}
	}
	step("it is down", 0, 503, 1, false)
	step("and left alone", 30*time.Second, 200, 1, false)
	step("then asked again", 30*time.Second, 200, 2, true)
	step("within the hour", 59*time.Minute, 200, 2, true)
	step("it goes away", time.Hour, 0, 3, true)
	step("and a day has passed", 24*time.Hour, 0, 4, false)
}

// claude's own figure is believed only for a model it says it knows, and for a
// gateway's name only when it took it for that very model. Each is as Claude Code
// 2.1.311 or 2.1.358 answered.
func TestClaudeKnowsPrice(t *testing.T) {
	for _, c := range []struct {
		model, canonical, basis string
		want                    bool
	}{
		{"anthropic/claude-haiku-5.5", "anthropic/claude-haiku-5.5", "unknown", false},
		{"anthropic/claude-haiku-5.5", "claude-haiku-5-5", "list", true},
		{"anthropic/claude-haiku-5.5-20261007", "claude-haiku-5-5", "list", true},
		{"anthropic/claude-sonnet-5.5", "claude-sonnet-5", "list", false},
		{"anthropic/claude-sonnet-4.5", "claude-sonnet-4-0", "list", false},
		{"claude-sonnet-4-20250514", "claude-sonnet-4-0", "list", true},
		{"claude-fable-5-2", "claude-fable-5-2", "unknown", false},
		{"us.anthropic.claude-sonnet-4-5-20250929-v1:0", "claude-sonnet-4-5", "list", true},
		{"arn:aws:bedrock:us-east-1:1:application-inference-profile/x", "claude-sonnet-4-5", "list", true},
		{"claude-opus-4-8", "", "", true},
		{"anthropic/claude-opus-4.8", "", "", false},
	} {
		use := map[string]any{"costUSD": 1.0}
		if c.basis != "" {
			use["costBasis"], use["canonicalModel"] = c.basis, c.canonical
		}
		if got := modelprovider.ClaudeKnowsPrice(c.model, use); got != c.want {
			t.Errorf("%s as %s (%s): %v", c.model, c.canonical, c.basis, got)
		}
	}
	end := func(basis string) string {
		return modelprovider.RenderActivity(`{"type":"result","subtype":"success","num_turns":3,"total_cost_usd":0.9268,"modelUsage":{"z-ai/glm-5.4":{"costUSD":0.9268,"canonicalModel":"glm-5-4","costBasis":"` + basis + `"}}}`)
	}
	if got := end("unknown"); got != "turn ended (success, 3 model turns)\n" {
		t.Errorf("a guess is shown: %s", got)
	}
	if got := end("list"); !strings.Contains(got, "$0.9268 at API prices") {
		t.Errorf("a known price isn't shown: %s", got)
	}
	if math.Abs(prices(t).Model("anthropic/claude-haiku-5.5").At(100_001, time.Time{}).Output-2.5e-6) > 1e-15 {
		t.Error("the dearer rate has the wrong output price")
	}
}
