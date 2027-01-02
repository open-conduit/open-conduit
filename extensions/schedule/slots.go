package schedule

import (
	"fmt"
	"time"
)

// Slot is one timed occurrence: its instant and its wall-clock name. The
// name is the slot identity ("2026-10-25 01:30 Europe/London" for cron,
// the same for at with a time zone, "2026-10-25 05:17" for at without one,
// which is UTC): a repeated wall-clock time on the
// night the clocks go back has two instants and one name. The instant gives
// each occurrence its stable delivery identity.
type Slot struct {
	At   time.Time
	Name string
}

func cronName(t time.Time, loc *time.Location) string {
	return t.In(loc).Format("2006-01-02 15:04") + " " + loc.String()
}

// atName names an at slot. Without a time zone the name has none: timers
// already armed have that name.
func (j Job) atName(t time.Time, loc *time.Location) string {
	if j.TimeZone == "" {
		return t.UTC().Format("2006-01-02 15:04")
	}
	return cronName(t, loc)
}

// atTime is the instant of an at time on the day that is days after now's, in
// now's location. As for a daily cron, a time the clocks skip that day has none
// and one they repeat is its first. time.Date promises neither.
func atTime(hm string, now time.Time, days int) (time.Time, bool) {
	hh, mm, ok := parseHM(hm)
	if !ok {
		return time.Time{}, false
	}
	t := time.Date(now.Year(), now.Month(), now.Day()+days, hh, mm, 0, 0, now.Location())
	if t.Hour() != hh || t.Minute() != mm {
		return time.Time{}, false
	}
	if start, _ := t.ZoneBounds(); !start.IsZero() {
		_, offset := t.Zone()
		_, before := start.Add(-time.Second).Zone()
		if first := t.Add(time.Duration(offset-before) * time.Second); first.Before(start) && first.Hour() == hh && first.Minute() == mm {
			return first, true
		}
	}
	return t, true
}

// Label names a timed run for its record.
func (j Job) Label(s Slot) string {
	switch {
	case j.Cron != "":
		return "cron " + s.Name
	case len(j.At) > 0:
		if j.TimeZone != "" {
			return "at " + s.Name
		}
		return "at " + s.Name + " UTC"
	case j.EveryMinutes > 0:
		return fmt.Sprintf("every %dm", j.EveryMinutes)
	}
	return s.Name
}

// Latest is the latest of a timed job's slots at or before now and strictly
// within six hours of it: a slot missed by six hours or
// more waits for the next. A skipped wall-clock time on the night the clocks
// go forward has no slot; a repeated one has two instants with one name.
func Latest(j Job, now time.Time) (Slot, bool) {
	if j.Cron != "" {
		sched, err := j.Schedule()
		if err != nil {
			return Slot{}, false
		}
		loc, err := j.Location()
		if err != nil {
			return Slot{}, false
		}
		// The cron library only steps forward, so step from six hours ago.
		var latest time.Time
		for t := sched.Next(now.Add(-CatchUp).In(loc)); !t.IsZero() && !t.After(now); t = sched.Next(t) {
			latest = t
		}
		if latest.IsZero() {
			return Slot{}, false
		}
		return Slot{At: latest.UTC(), Name: cronName(latest, loc)}, true
	}
	loc, err := j.Location()
	if err != nil {
		return Slot{}, false
	}
	var latest time.Time
	for _, hm := range j.At {
		for back := 0; back <= 1; back++ {
			if t, ok := atTime(hm, now.In(loc), -back); ok && !t.After(now) && now.Sub(t) < CatchUp && t.After(latest) {
				latest = t
			}
		}
	}
	if latest.IsZero() {
		return Slot{}, false
	}
	return Slot{At: latest.UTC(), Name: j.atName(latest, loc)}, true
}

// Next is a timed job's first slot strictly after after whose name differs
// from last, the slot that ran last. Skipping the same name makes the one
// repeated wall-clock time of a daily schedule run once, as a
// single last slot would (a schedule within the hour, like */30, still runs at
// the repeated times whose name differs from the one just run).
func Next(j Job, after time.Time, last string) (Slot, bool) {
	if j.Cron != "" {
		sched, err := j.Schedule()
		if err != nil {
			return Slot{}, false
		}
		loc, err := j.Location()
		if err != nil {
			return Slot{}, false
		}
		t := sched.Next(after.In(loc))
		for i := 0; i < 16 && !t.IsZero() && cronName(t, loc) == last; i++ {
			t = sched.Next(t)
		}
		if t.IsZero() || cronName(t, loc) == last {
			return Slot{}, false
		}
		return Slot{At: t.UTC(), Name: cronName(t, loc)}, true
	}
	loc, err := j.Location()
	if err != nil {
		return Slot{}, false
	}
	var best time.Time
	for _, hm := range j.At {
		// Tomorrow's can be one the clocks skip, and today's the one that ran.
		for day := 0; day <= 3; day++ {
			t, ok := atTime(hm, after.In(loc), day)
			if ok && t.After(after) && j.atName(t, loc) != last && (best.IsZero() || t.Before(best)) {
				best = t
			}
		}
	}
	if best.IsZero() {
		return Slot{}, false
	}
	return Slot{At: best.UTC(), Name: j.atName(best, loc)}, true
}
