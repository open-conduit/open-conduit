package claudecode

import (
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/open-conduit/open-conduit/extension"
)

// planWindows are the limits of a Claude plan we know, by the name Claude
// Code's rate_limit_event gives them. Any other is kept under its own.
var planWindows = map[string]struct {
	name   string
	length time.Duration
}{
	"five_hour":        {"5 hours", 5 * time.Hour},
	"seven_day":        {"week", 7 * 24 * time.Hour},
	"seven_day_opus":   {"week", 7 * 24 * time.Hour},
	"seven_day_sonnet": {"week", 7 * 24 * time.Hour},
}

// planUsage is how much of its plan the turn was told is used, from the
// rate_limit_events in its output, nil when none gives a figure (an API key's
// turn). ended is when the output was last written, for an event that doesn't
// say when it was.
//
// Of the event, only status, resetsAt, rateLimitType and utilization are in
// the published type (@anthropic-ai/claude-agent-sdk). unifiedWindows and
// usageScopes, which have every window rather than one, aren't, so everything
// is read as something that may be missing or have changed. The last event that
// says how much of a window is used has its say on it.
func planUsage(stdout string, ended, now time.Time) *extension.PlanUsage {
	windows := map[string]extension.PlanWindow{}
	var read time.Time
	for _, line := range strings.Split(stdout, "\n") {
		if !strings.Contains(line, `"rate_limit_event"`) {
			continue
		}
		var ev struct {
			Type      string `json:"type"`
			WrittenAt any    `json:"written_at"`
			Info      fields `json:"rate_limit_info"`
		}
		if json.Unmarshal([]byte(line), &ev) != nil || ev.Type != "rate_limit_event" {
			continue
		}
		found := map[string]extension.PlanWindow{}
		add := func(id string, w fields, resets string) {
			x := planWindow(id, w, resets)
			if x.UsedPercent == nil {
				x.UsedPercent = found[id].UsedPercent
			}
			if x.ResetsAt == nil {
				x.ResetsAt = found[id].ResetsAt
			}
			found[id] = x
		}
		if id, _ := ev.Info["rateLimitType"].(string); id != "" {
			add(id, ev.Info, "resetsAt")
		}
		for id, w := range ev.Info.within("usageScopes").within("others") {
			if w, ok := w.(map[string]any); ok {
				add(id, w, "resets_at")
			}
		}
		for id, w := range ev.Info.within("unifiedWindows") {
			if w, ok := w.(map[string]any); ok {
				add(id, w, "resetsAt")
			}
		}
		told := false
		for id, w := range found {
			if told = told || w.UsedPercent != nil; w.UsedPercent != nil || windows[id].UsedPercent == nil {
				windows[id] = w
			}
		}
		if !told {
			continue
		}
		if read = ended; timeOf(ev.WrittenAt) != nil {
			read = *timeOf(ev.WrittenAt)
		}
	}
	p := extension.PlanUsage{ReadAt: read}
	for _, w := range windows {
		p.Windows = append(p.Windows, w)
	}
	// The longest known first, as what is likeliest to matter.
	sort.Slice(p.Windows, func(i, j int) bool {
		a, b := p.Windows[i], p.Windows[j]
		if a.Length != b.Length {
			return a.Length > b.Length
		}
		return a.ID < b.ID
	})
	p, ok := p.Clean(now)
	if !ok {
		return nil
	}
	return &p
}

// fields is a JSON object of claude's whose shape isn't promised.
type fields map[string]any

func (f fields) within(name string) fields {
	m, _ := f[name].(map[string]any)
	return m
}

func planWindow(id string, f fields, resets string) extension.PlanWindow {
	known := planWindows[id]
	w := extension.PlanWindow{ID: id, Name: known.name, Class: limitClasses[id], Length: known.length, ResetsAt: timeOf(f[resets])}
	if u, ok := f["utilization"].(float64); ok {
		// A fraction, which a float turns into 28.999999999999996.
		percent := math.Round(u*100*100) / 100
		w.UsedPercent = &percent
	}
	return w
}

// timeOf reads a time given as Unix seconds or in RFC 3339, nil when it is
// neither.
func timeOf(v any) *time.Time {
	switch v := v.(type) {
	case float64:
		if v > 0 && v < 1<<40 {
			t := time.Unix(int64(v), 0).UTC()
			return &t
		}
	case string:
		if t, err := time.Parse(time.RFC3339Nano, v); err == nil {
			t = t.UTC()
			return &t
		}
	}
	return nil
}

// outputEnded is when claude last wrote to its output, now when that can't be
// told.
func (rn *run) outputEnded(now time.Time) time.Time {
	info, err := os.Stat(filepath.Join(rn.records, "out.jsonl"))
	if err != nil {
		return now
	}
	return info.ModTime()
}
