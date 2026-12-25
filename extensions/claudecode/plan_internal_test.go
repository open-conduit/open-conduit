package claudecode

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// What a turn on a claude.ai login gave with Claude Code 2.1.358, but for its
// IDs, and the readings made of it and of what else may come.
func TestPlanUsage(t *testing.T) {
	const real = `{"type":"rate_limit_event","rate_limit_info":{"status":"allowed","resetsAt":1798275600,"rateLimitType":"seven_day","overageStatus":"rejected","overageDisabledReason":"out_of_credits","isUsingOverage":false,"unifiedWindows":{"seven_day":{"utilization":0.51,"resetsAt":1798275600,"status":"allowed"}},"usageScopes":{"others":{"264d05e766ec":{"utilization":0.47,"resets_at":1798275600,"at_limit":false}}}},"uuid":"u","session_id":"s","written_at":"2026-12-25T13:29:08.097Z"}`
	const (
		week    = `{"id":"seven_day","name":"week","used_percent":51,"resets_at":"2026-12-26T09:00:00Z","length":604800000000000}`
		other   = `{"id":"264d05e766ec","used_percent":47,"resets_at":"2026-12-26T09:00:00Z"}`
		written = `"read_at":"2026-12-25T13:29:08.097Z"`
		ended   = `"read_at":"2026-12-25T13:30:00Z"`
	)
	event := func(info string) string { return `{"type":"rate_limit_event","rate_limit_info":` + info + `}` }
	for _, c := range []struct {
		name string
		out  []string
		want string
	}{
		{"a login's turn", []string{`{"type":"system"}`, real, `{"type":"result"}`}, `{` + written + `,"windows":[` + week + `,` + other + `]}`},
		{"no event", []string{`{"type":"result","result":"the rate_limit_event said"}`}, `null`},
		{"an event with no figures", []string{event(`{"status":"allowed"}`), event(`{}`), event(`null`)}, `null`},
		{"a reset and nothing else", []string{event(`{"status":"allowed","resetsAt":1798275600,"rateLimitType":"five_hour"}`)}, `null`},
		{"only what is in the published type", []string{event(`{"status":"allowed","rateLimitType":"five_hour","utilization":0.285,"resetsAt":1798210200}`)},
			`{` + ended + `,"windows":[{"id":"five_hour","name":"5 hours","used_percent":28.5,"resets_at":"2026-12-25T14:50:00Z","length":18000000000000}]}`},
		{"one model's week", []string{event(`{"unifiedWindows":{"seven_day_opus":{"utilization":1.02,"resetsAt":1798275600}}}`)},
			`{` + ended + `,"windows":[{"id":"seven_day_opus","name":"week","class":"opus","used_percent":102,"resets_at":"2026-12-26T09:00:00Z","length":604800000000000}]}`},
		{"a window with no name here", []string{event(`{"unifiedWindows":{"thirty_day":{"utilization":0.1}}}`)}, `{` + ended + `,"windows":[{"id":"thirty_day","used_percent":10}]}`},
		{"the last wins", []string{strings.ReplaceAll(real, "0.51", "0.5"), event(`{"unifiedWindows":{"seven_day":{"utilization":0.52,"resetsAt":1798275600}}}`), event(`{"rateLimitType":"seven_day","resetsAt":1798275600}`)},
			`{` + ended + `,"windows":[` + strings.ReplaceAll(week, "51", "52") + `,` + other + `]}`},
		{"odd figures beside good ones", []string{event(`{"unifiedWindows":{"seven_day":{"utilization":0.51,"resetsAt":1798275600},"five_hour":{"utilization":"half","resetsAt":[]},"seven_day_opus":7},"usageScopes":{"others":["x"]}}`)},
			`{` + ended + `,"windows":[` + week + `]}`},
		{"a reset that makes no sense", []string{event(`{"unifiedWindows":{"seven_day":{"utilization":0.51,"resetsAt":1e300}}}`)},
			`{` + ended + `,"windows":[{"id":"seven_day","name":"week","used_percent":51,"length":604800000000000}]}`},
		{"not an object", []string{event(`"allowed"`), event(`[1]`), `{"type":"rate_limit_event"`}, `null`},
	} {
		at := time.Date(2026, 12, 25, 13, 30, 0, 0, time.UTC)
		got, err := json.Marshal(planUsage(strings.Join(c.out, "\n"), at, at.Add(time.Minute)))
		if err != nil || string(got) != c.want {
			t.Errorf("%s:\n got %s (%v)\nwant %s", c.name, got, err, c.want)
		}
	}
}
