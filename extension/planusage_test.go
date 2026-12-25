package extension_test

import (
	"encoding/json"
	"math"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/extension"
)

func TestPlanUsageClean(t *testing.T) {
	now := time.Date(2026, 12, 25, 13, 30, 0, 0, time.UTC)
	percent := func(p float64) *float64 { return &p }
	at := func(t time.Time) *time.Time { return &t }
	week := extension.PlanWindow{ID: "seven_day", Name: "week", UsedPercent: percent(62), ResetsAt: at(now.Add(20 * time.Hour)), Length: 7 * 24 * time.Hour}
	odd := func(change func(*extension.PlanWindow)) extension.PlanWindow {
		w := week
		w.ID = "odd"
		change(&w)
		return w
	}
	for name, c := range map[string]struct {
		in   extension.PlanWindow
		want *extension.PlanWindow
	}{
		"over 100":         {odd(func(w *extension.PlanWindow) { w.UsedPercent = percent(130) }), ptr(odd(func(w *extension.PlanWindow) { w.UsedPercent = percent(130) }))},
		"no percent":       {odd(func(w *extension.PlanWindow) { w.UsedPercent = nil }), ptr(odd(func(w *extension.PlanWindow) { w.UsedPercent = nil }))},
		"negative percent": {odd(func(w *extension.PlanWindow) { w.UsedPercent = percent(-1) }), ptr(odd(func(w *extension.PlanWindow) { w.UsedPercent = nil }))},
		"no number":        {odd(func(w *extension.PlanWindow) { w.UsedPercent = percent(math.NaN()) }), ptr(odd(func(w *extension.PlanWindow) { w.UsedPercent = nil }))},
		"infinite":         {odd(func(w *extension.PlanWindow) { w.UsedPercent = percent(math.Inf(1)) }), ptr(odd(func(w *extension.PlanWindow) { w.UsedPercent = nil }))},
		"reset in the year 30000": {odd(func(w *extension.PlanWindow) { w.ResetsAt = at(time.Date(30000, 1, 1, 0, 0, 0, 0, time.UTC)) }),
			ptr(odd(func(w *extension.PlanWindow) { w.ResetsAt = nil }))},
		"reset at zero":       {odd(func(w *extension.PlanWindow) { w.ResetsAt = at(time.Time{}) }), ptr(odd(func(w *extension.PlanWindow) { w.ResetsAt = nil }))},
		"negative length":     {odd(func(w *extension.PlanWindow) { w.Length = -1 }), ptr(odd(func(w *extension.PlanWindow) { w.Length = 0 }))},
		"unprintable name":    {odd(func(w *extension.PlanWindow) { w.Name = "we\x1bek" }), ptr(odd(func(w *extension.PlanWindow) { w.Name = "" }))},
		"unprintable class":   {odd(func(w *extension.PlanWindow) { w.Class = "op\nus" }), nil},
		"no ID":               {odd(func(w *extension.PlanWindow) { w.ID = "" }), nil},
		"long ID":             {odd(func(w *extension.PlanWindow) { w.ID = strings.Repeat("x", extension.MaxAccountField+1) }), nil},
		"an ID already there": {week, nil},
		"says nothing":        {extension.PlanWindow{ID: "odd", Length: time.Hour}, nil},
	} {
		want := []extension.PlanWindow{week}
		if c.want != nil {
			want = append(want, *c.want)
		}
		got, ok := extension.PlanUsage{ReadAt: now, Windows: []extension.PlanWindow{week, c.in}}.Clean(now)
		if !ok || !got.ReadAt.Equal(now) || !reflect.DeepEqual(got.Windows, want) {
			t.Errorf("%s: %+v (%v), want %+v", name, got.Windows, ok, want)
		}
		if _, err := json.Marshal(got); err != nil {
			t.Errorf("%s can't be kept: %v", name, err)
		}
	}

	var many extension.PlanUsage
	many.ReadAt = now.Add(time.Hour)
	for i := range extension.MaxPlanWindows + 5 {
		w := week
		w.ID = strconv.Itoa(i)
		many.Windows = append(many.Windows, w)
	}
	if got, ok := many.Clean(now); !ok || len(got.Windows) != extension.MaxPlanWindows || !got.ReadAt.Equal(now) {
		t.Errorf("kept %d windows read at %v (%v), want %d read by now", len(got.Windows), got.ReadAt, ok, extension.MaxPlanWindows)
	}
	for name, none := range map[string]extension.PlanUsage{
		"nothing":            {},
		"no time":            {Windows: []extension.PlanWindow{week}},
		"no windows":         {ReadAt: now},
		"nothing about use":  {ReadAt: now, Windows: []extension.PlanWindow{odd(func(w *extension.PlanWindow) { w.UsedPercent = nil })}},
		"nothing but an odd": {ReadAt: now, Windows: []extension.PlanWindow{odd(func(w *extension.PlanWindow) { w.UsedPercent = percent(-3) })}},
	} {
		if got, ok := none.Clean(now); ok {
			t.Errorf("%s is a reading: %+v", name, got)
		}
	}
}

func ptr[T any](v T) *T { return &v }

func TestPlanWindowOver(t *testing.T) {
	read := time.Date(2026, 12, 25, 13, 30, 0, 0, time.UTC)
	reset := read.Add(2 * time.Hour)
	for _, c := range []struct {
		name  string
		w     extension.PlanWindow
		after time.Duration
		want  bool
	}{
		{"before its reset", extension.PlanWindow{ResetsAt: &reset, Length: time.Hour}, 119 * time.Minute, false},
		{"at its reset", extension.PlanWindow{ResetsAt: &reset}, 2 * time.Hour, true},
		{"no reset, within its length", extension.PlanWindow{Length: 5 * time.Hour}, 4 * time.Hour, false},
		{"no reset, past its length", extension.PlanWindow{Length: 5 * time.Hour}, 5 * time.Hour, true},
		{"neither known", extension.PlanWindow{}, 1000 * time.Hour, false},
	} {
		if got := c.w.Over(read, read.Add(c.after)); got != c.want {
			t.Errorf("%s: over %v", c.name, got)
		}
	}
}
