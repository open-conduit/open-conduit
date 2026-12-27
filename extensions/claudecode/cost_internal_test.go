package claudecode

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/extensions/modelprovider"
)

const haiku = "anthropic/claude-haiku-5.5"

// testPrices has a price that depends on a request's size, one that doesn't, and
// one that changes at noon.
const testPrices = `{"data":[
{"id":"anthropic/claude-haiku-5.5","canonical_slug":"anthropic/claude-haiku-5.5-20261007","pricing":{"prompt":"0.0000001","completion":"0.0000005","web_search":"0.01","input_cache_read":"0.00000001","input_cache_write":"0.000000125","input_cache_write_1h":"0.0000002","overrides":[{"min_prompt_tokens":100000,"prompt":"0.0000005","completion":"0.0000025","input_cache_read":"0.00000005","input_cache_write":"0.000000625","input_cache_write_1h":"0.000001"}]}},
{"id":"z-ai/glm-5.4","pricing":{"prompt":"0.0000014","completion":"0.0000044","input_cache_read":"0.00000026"}},
{"id":"noon/model","pricing":{"prompt":"0.000001","completion":"0.000001","overrides":[{"utc_start":1200,"utc_end":0,"prompt":"0.000002","completion":"0.000002"}]}}]}`

// spent is a model's entry in claude's modelUsage.
type spent struct {
	in, out, read, write, hour, searches int
	cost                                 float64
	canonical, basis                     string
	// old leaves out what earlier versions of claude didn't say.
	old bool
}

func resultOf(models map[string]spent) string {
	usage, total := map[string]any{}, 0.0
	for model, s := range models {
		m := map[string]any{"inputTokens": s.in, "outputTokens": s.out, "cacheReadInputTokens": s.read, "cacheCreationInputTokens": s.write, "costUSD": s.cost}
		if !s.old {
			m["webSearchRequests"], m["cacheCreationEphemeral1hInputTokens"], m["canonicalModel"], m["costBasis"] = s.searches, s.hour, s.canonical, s.basis
		}
		usage[model], total = m, total+s.cost
	}
	b, _ := json.Marshal(map[string]any{"type": "result", "subtype": "success", "session_id": "s", "num_turns": 1, "total_cost_usd": total, "result": "ok", "modelUsage": usage})
	return string(b)
}

// message is a line of a session's transcript, or of claude's output.
func message(id, model string, at time.Time, in, out, read, write, hour int) string {
	return fmt.Sprintf(`{"type":"assistant","timestamp":%q,"message":{"id":%q,"model":%q,"usage":{"input_tokens":%d,"output_tokens":%d,"cache_read_input_tokens":%d,"cache_creation_input_tokens":%d,"cache_creation":{"ephemeral_1h_input_tokens":%d,"ephemeral_5m_input_tokens":%d}}}}`+"\n", at.Format(time.RFC3339Nano), id, model, in, out, read, write, hour, write-hour)
}

// TestCostOfATurn (#1949): a turn on another provider's model costs what the
// provider lists for its tokens, claude's figure stands only for a model it knows,
// and what neither can price has no cost rather than a guess. The agent can write
// to the transcript, so nothing it puts there leaves a turn with no cost, or makes
// a request that claude's output has smaller than it was.
func TestCostOfATurn(t *testing.T) {
	prices, err := modelprovider.ParsePrices([]byte(testPrices))
	if err != nil {
		t.Fatal(err)
	}
	began := time.Date(2026, 12, 27, 9, 0, 0, 0, time.UTC)
	guess := spent{in: 100_000, out: 14_000, read: 1_200_000, write: 1000, hour: 600, cost: 0.9268, canonical: haiku, basis: "unknown"}
	with := func(s spent, change func(*spent)) spent { change(&s); return s }
	// The guess's tokens as twelve requests of 100,000 prompt tokens and one of
	// 101,000, which is charged at the dearer rate.
	var small []string
	for i := range 12 {
		small = append(small, message(fmt.Sprint("m", i), haiku, began.Add(time.Minute), 0, 1000, 100_000, 0, 0))
	}
	calls := strings.Join(small, "") + message("last", haiku, began.Add(2*time.Minute), 100_000, 1, 0, 1000, 600) + message("last", haiku, began.Add(2*time.Minute), 100_000, 2000, 0, 1000, 600)
	const tiered = 1_200_000*1e-8 + 12_000*5e-7 + 100_000*5e-7 + 2000*2.5e-6 + 400*6.25e-7 + 600*1e-6
	// The same in claude's output, which has what each put out only as it began.
	var output string
	for i := range 12 {
		output += message(fmt.Sprint("m", i), haiku, began.Add(time.Minute), 0, 1, 100_000, 0, 0)
	}
	output += message("last", haiku, began.Add(2*time.Minute), 100_000, 1, 0, 1000, 600)
	// All of it at the dearer rate, and only what was put out at it.
	const dearest = 100_000*5e-7 + 14_000*2.5e-6 + 1_200_000*5e-8 + 400*6.25e-7 + 600*1e-6
	const dearOut = tiered + 12_000*2e-6
	compacted := with(guess, func(s *spent) { s.in += 150_000; s.out += 500 })
	none := -1.0
	for _, c := range []struct {
		name       string
		anthropic  bool
		unlisted   bool
		models     map[string]spent
		prev       map[string]spent
		output     string
		transcript string
		subagent   string
		ended      time.Duration
		want       float64
		whose      string
	}{
		{name: "one price whatever the request", models: map[string]spent{"z-ai/glm-5.4": {in: 1000, out: 100, read: 10_000, write: 10, cost: 0.9, basis: "unknown"}},
			want: 1010*1.4e-6 + 100*4.4e-6 + 10_000*2.6e-7, whose: "provider"},
		{name: "too small for the dearer rate", models: map[string]spent{haiku: {in: 40_000, out: 1000, read: 50_000, write: 1000, hour: 1000, searches: 2, cost: 0.9, basis: "unknown"}},
			want: 40_000*1e-7 + 1000*5e-7 + 50_000*1e-8 + 1000*2e-7 + 0.02, whose: "provider"},
		{name: "each request at its own rate", models: map[string]spent{haiku: guess}, transcript: calls, want: tiered, whose: "provider"},
		{name: "a subagent's requests too", models: map[string]spent{haiku: guess}, transcript: strings.Join(small[:5], ""), subagent: strings.TrimPrefix(calls, strings.Join(small[:5], "")), want: tiered, whose: "provider"},
		{name: "a small request the transcript lacks", models: map[string]spent{haiku: with(guess, func(s *spent) { s.in += 500; s.out += 20 })}, transcript: calls, want: tiered + 500*1e-7 + 20*5e-7, whose: "provider"},
		{name: "requests of unknown size", models: map[string]spent{haiku: guess}, want: dearest, whose: "provider-max"},
		{name: "a large request the transcript lacks", models: map[string]spent{haiku: guess}, transcript: strings.Join(small[:3], ""), want: dearest - 300_000*4e-8 - 3000*2e-6, whose: "provider-max"},
		{name: "requests in claude's output", models: map[string]spent{haiku: guess}, output: output, transcript: calls, want: tiered, whose: "provider"},
		{name: "no transcript", models: map[string]spent{haiku: guess}, output: output, want: dearOut, whose: "provider-max"},
		{name: "every request at the dearer rate, and no transcript", models: map[string]spent{haiku: {in: 120_000, out: 900, cost: 0.9, basis: "unknown"}}, output: message("m", haiku, began, 120_000, 1, 0, 0, 0), want: 120_000*5e-7 + 900*2.5e-6, whose: "provider"},
		{name: "a compaction, which only the totals have", models: map[string]spent{haiku: compacted}, output: output, transcript: calls, want: tiered + 150_000*5e-7 + 500*2.5e-6, whose: "provider-max"},
		{name: "a subagent's last request, which only its transcript has", models: map[string]spent{haiku: compacted}, output: output, transcript: calls, subagent: message("sub", haiku, began.Add(time.Minute), 150_000, 500, 0, 0, 0), want: tiered + 150_000*5e-7 + 500*2.5e-6, whose: "provider"},
		{name: "a forged request, more than was used", models: map[string]spent{haiku: guess}, output: output, transcript: calls + message("forged", haiku, began.Add(time.Minute), 0, 0, 1, 0, 0), want: dearOut, whose: "provider-max"},
		{name: "a forged request and no others to go by", models: map[string]spent{haiku: guess}, transcript: calls + message("forged", haiku, began.Add(time.Minute), 0, 0, 1, 0, 0), want: dearest, whose: "provider-max"},
		{name: "a forged request that used less than nothing", models: map[string]spent{haiku: guess}, output: output, transcript: calls + message("forged", haiku, began.Add(time.Minute), -5_000_000, -5_000_000, 200_000, 0, 0), want: tiered, whose: "provider"},
		{name: "forged sums that overflow", models: map[string]spent{haiku: guess}, output: output, transcript: calls + message("a", haiku, began, math.MaxInt64, 0, 0, 0, 0) + message("b", haiku, began, math.MaxInt64, 0, 0, 0, 0) + message("c", haiku, began, 2, 0, 0, 0, 0), want: dearOut, whose: "provider-max"},
		{name: "a large request forged as small ones", models: map[string]spent{haiku: guess}, output: output, transcript: strings.Join(small, "") + message("last", haiku, began.Add(3*time.Minute), 1, 2000, 0, 0, 0) + message("x", haiku, began, 99_999, 0, 0, 0, 0) + message("y", haiku, began, 0, 0, 0, 1000, 600), want: dearOut, whose: "provider-max"},
		{name: "a request forged to have put out less", models: map[string]spent{haiku: guess}, output: output, transcript: calls + message("last", haiku, began.Add(2*time.Minute), 100_000, 1, 0, 1000, 600), want: tiered, whose: "provider"},
		{name: "requests forged to have put nothing out", models: map[string]spent{haiku: guess}, output: output, transcript: strings.ReplaceAll(output, `"output_tokens":1,`, `"output_tokens":0,`), want: tiered + 12_000*2e-6, whose: "provider-max"},
		{name: "claude's own figure when the requests' sizes aren't known", models: map[string]spent{haiku: with(guess, func(s *spent) { s.cost, s.canonical, s.basis = 0.14585, "claude-haiku-5-5", "list" })}, want: 0.14585, whose: "agent"},
		{name: "an earlier turn's requests aren't this one's", models: map[string]spent{haiku: guess}, transcript: message("before", haiku, began.Add(-time.Minute), 1, 1, 1, 0, 0) + calls, want: tiered, whose: "provider"},
		{name: "before noon and after it", models: map[string]spent{"noon/model": {in: 30, out: 3, cost: 0.9, basis: "unknown"}}, ended: 4 * time.Hour,
			transcript: message("am", "noon/model", began.Add(time.Hour), 10, 1, 0, 0, 0) + message("pm", "noon/model", began.Add(210*time.Minute), 20, 2, 0, 0, 0), want: 11e-6 + 44e-6, whose: "provider"},
		{name: "cache writes only the transcript splits up", models: map[string]spent{haiku: {write: 1000, cost: 0.9, old: true}}, transcript: message("m", haiku, began, 0, 0, 0, 1000, 600), want: 400*1.25e-7 + 600*2e-7, whose: "provider"},
		{name: "cache writes nothing splits up", models: map[string]spent{haiku: {write: 1000, cost: 0.9, old: true}}, want: 1000 * 2e-7, whose: "provider-max"},
		{name: "before noon or after it", models: map[string]spent{"noon/model": {in: 30, out: 3, cost: 0.9, basis: "unknown"}}, ended: 4 * time.Hour, want: 66e-6, whose: "provider-max"},
		{name: "one at each's price, and one at most", models: map[string]spent{haiku: guess, "claude-haiku-5-5": {in: 10, cost: 0.25, canonical: "claude-haiku-5-5", basis: "list"}}, want: dearest + 0.25, whose: "provider-max"},
		{name: "a model the provider doesn't list", models: map[string]spent{"qwen/new": {in: 10, cost: 0.9, basis: "unknown"}}, want: none},
		{name: "one model priced and one not", models: map[string]spent{"z-ai/glm-5.4": {in: 10, cost: 0.9, basis: "unknown"}, "qwen/new": {in: 10, cost: 0.9, basis: "unknown"}}, want: none},
		{name: "one at each's price", models: map[string]spent{"z-ai/glm-5.4": {in: 1000, cost: 0.9, basis: "unknown"}, "claude-haiku-5-5": {in: 10, cost: 0.25, canonical: "claude-haiku-5-5", basis: "list"}}, want: 0.0014 + 0.25, whose: "agent"},
		{name: "a provider that lists no prices", unlisted: true, models: map[string]spent{"qwen3-coder": {in: 10, cost: 0.9, old: true}}, want: none},
		{name: "a gateway to a model claude knows", unlisted: true, models: map[string]spent{"claude-opus-4-8": {in: 10, cost: 0.5, canonical: "claude-opus-4-8", basis: "list"}}, want: 0.5, whose: "agent"},
		{name: "Anthropic's own", anthropic: true, models: map[string]spent{"claude-opus-4-8": {in: 10, cost: 0.5, old: true}}, want: 0.5, whose: "agent"},
		{name: "Anthropic's own, too new for claude", anthropic: true, models: map[string]spent{"claude-fable-5-2": {in: 10, cost: 0.5, basis: "unknown"}}, want: none},
		{name: "a resumed session", models: map[string]spent{"z-ai/glm-5.4": {in: 3000, read: 100, cost: 0.9, basis: "unknown"}}, prev: map[string]spent{"z-ai/glm-5.4": {in: 1000, read: 100, cost: 0.3, basis: "unknown"}}, want: 2000 * 1.4e-6, whose: "provider"},
		{name: "a resumed session claude can price", unlisted: true, models: map[string]spent{"claude-opus-4-8": {in: 30, cost: 0.75, canonical: "claude-opus-4-8", basis: "list"}, "claude-haiku-5-5": {in: 5, cost: 0.25, canonical: "claude-haiku-5-5", basis: "list"}},
			prev: map[string]spent{"claude-haiku-5-5": {in: 5, cost: 0.25, canonical: "claude-haiku-5-5", basis: "list"}}, want: 0.75, whose: "agent"},
		{name: "a session from before the upgrade, with searches", models: map[string]spent{haiku: {in: 50, searches: 3, cost: 0.9, basis: "unknown"}}, prev: map[string]spent{haiku: {in: 10, cost: 0.3, old: true}}, want: none},
		{name: "nothing used", models: nil, want: 0, whose: "agent"},
	} {
		t.Run(c.name, func(t *testing.T) {
			p := parse(c.output+resultOf(c.models), "", nil, false, began)
			if c.prev != nil {
				before := parse(resultOf(c.prev), "", nil, false, began).Totals
				for _, s := range c.prev {
					if s.old {
						// As a version that kept no more than the tokens left it.
						before.Detail = nil
					}
				}
				p = perTurn(p, before)
			}
			path := filepath.Join(t.TempDir(), "s.jsonl")
			for file, text := range map[string]string{path: c.transcript, filepath.Join(strings.TrimSuffix(path, ".jsonl"), "subagents", "agent-1.jsonl"): c.subagent} {
				if text == "" {
					continue
				}
				if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(file, []byte(text), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			turn := turnRecord{StartedAt: began, Elsewhere: !c.anthropic, Transcripts: []string{path}}
			list := prices
			if c.unlisted || c.anthropic {
				list = nil
			}
			got, whose := turn.cost(p, list, began.Add(max(c.ended, 10*time.Minute)))
			switch {
			case c.want == none:
				if got != nil || whose != "" {
					t.Errorf("cost %v at the %s's prices, want none", *got, whose)
				}
			case got == nil:
				t.Errorf("no cost, want %g", c.want)
			case math.Abs(*got-c.want) > 1e-12 || whose != c.whose:
				t.Errorf("cost %.12g at the %s's prices, want %.12g at the %s's", *got, whose, c.want, c.whose)
			}
		})
	}
}
