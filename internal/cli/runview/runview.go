// Package runview renders unified run history records as plain text. The
// same row, detail and log selection serve every executor; nothing here
// branches on executor, work kind or domain payloads.
package runview

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/charmbracelet/x/ansi"

	"github.com/open-conduit/open-conduit/client"
	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
)

// LogArtifact selects the run's log: the first text artifact, else the first.
func LogArtifact(r client.Run) (client.Artifact, bool) {
	for _, a := range r.Artifacts {
		if strings.HasPrefix(a.MediaType, "text/") {
			return a, true
		}
	}
	if len(r.Artifacts) > 0 {
		return r.Artifacts[0], true
	}
	return client.Artifact{}, false
}

// maxField is the most of one field a view prints.
const maxField = 4 << 10

// Printable is one line of text from an agent or a service as a terminal
// only prints it: without escape sequences or other control characters. A
// tab is a space.
func Printable(s string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case r == '\t':
			return ' '
		case unicode.IsControl(r):
			return -1
		}
		return r
	}, ansi.Strip(s))
}

// plain is free text as the one printable line a field shows.
func plain(s string) string { return extension.Clip(ansi.Strip(s), maxField) }

// Fit truncates or pads to n runes, as plain text.
func Fit(s string, n int) string {
	r := []rune(Printable(s))
	s = string(r)
	if len(r) > n {
		if n <= 1 {
			return string(r[:n])
		}
		return string(r[:n-1]) + "…"
	}
	return s + strings.Repeat(" ", n-len(r))
}

// ShortTime renders an RFC 3339 time in local time, month to second.
func ShortTime(s string) string {
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return ""
	}
	return t.Local().Format("01-02 15:04:05")
}

// Duration renders an attempt's elapsed time; live attempts count from start.
func Duration(r client.Run, now time.Time) string {
	if r.DurationMS > 0 || r.FinishedAt != "" {
		return (time.Duration(r.DurationMS) * time.Millisecond).Truncate(time.Millisecond).String()
	}
	if t, err := time.Parse(time.RFC3339Nano, r.StartedAt); err == nil {
		return now.Sub(t).Truncate(time.Second).String() + "…"
	}
	return ""
}

// Outcome renders the outcome kind and summary, or the live state.
func Outcome(r client.Run) string {
	if r.Outcome == nil {
		if r.WaitID != "" && r.State == "parked" {
			return "waiting on " + r.WaitID
		}
		if r.TurnTimeLimit() {
			return TurnTimeLimit
		}
		if r.NoCapacity() {
			return NoCapacity
		}
		if r.NoSecret() {
			return NoSecret
		}
		return ""
	}
	if r.UsageLimited() {
		return UsageLimited
	}
	if r.Unanswered() {
		return Unanswered
	}
	if r.Erased != nil {
		return r.Outcome.Kind + ": " + r.Erased.String()
	}
	if r.Outcome.Summary == "" {
		return r.Outcome.Kind
	}
	return r.Outcome.Kind + ": " + plain(r.Outcome.Summary)
}

// Answer is what a turn hands back to the person who gave the task: its
// result, else the write-up for the operator an agent may end its turn with.
// It is as the agent wrote it, so print each of its lines through Printable.
func Answer(r client.Run) string {
	if r.Outcome == nil || r.Outcome.Data == nil {
		return ""
	}
	data := r.Outcome.Data
	if turn, _ := domain.TurnOf(&domain.Outcome{Data: domain.Payload{Schema: data.Schema, Data: data.Data}}); turn.HasResult() {
		var text string
		var b bytes.Buffer
		if json.Unmarshal(turn.Result, &text) != nil && json.Indent(&b, turn.Result, "", "  ") == nil {
			text = string(client.PlainJSON(b.Bytes()))
		}
		if text = strings.TrimSpace(text); text != "" {
			return text
		}
	}
	var end struct {
		Report string `json:"report"`
	}
	if json.Unmarshal(data.Data, &end) != nil {
		return ""
	}
	return strings.TrimSpace(end.Report)
}

// TurnTimeLimit is the outcome of a run whose turn ended at its time limit
// and whose Work carried on (client.Run.TurnTimeLimit).
const TurnTimeLimit = "turn ended at its time limit"

// NoCapacity is the outcome of a run that found no room to start and whose
// Work is tried again (client.Run.NoCapacity).
const NoCapacity = "never started: no runner was free"

// NoSecret is the outcome of a run a secret its binding needs wasn't stored for
// and whose Work is held until it is (client.Run.NoSecret).
const NoSecret = "never started: a secret it needs wasn't stored"

// UsageLimited is the outcome of a run its account's usage limit stopped and
// whose Work is held until that lifts (client.Run.UsageLimited).
const UsageLimited = "stopped at the account's usage limit"

// Unanswered is the outcome of a run that a service it needs didn't answer and
// whose Work is held until it does (client.Run.Unanswered).
const Unanswered = "stopped: a service it needs didn't answer"

// TriggerText renders the trigger type, preferring the resumed segment's.
func TriggerText(r client.Run) string {
	t := r.Trigger
	if r.CurrentTrigger != nil {
		t = r.CurrentTrigger
	}
	if t == nil {
		return r.TriggerID
	}
	return t.Type
}

// Header is the column header shared by every run row.
const Header = "STATE      ATT BINDING      EXECUTOR     WORK KIND            TRIGGER                STARTED        DURATION   OUTCOME"

// Row renders one run; it is identical for every executor.
func Row(r client.Run, now time.Time) string {
	return Fit(r.State, 10) + " " + Fit(strconv.FormatUint(uint64(r.Attempt), 10), 3) + " " + Fit(r.ExecutorBinding, 12) + " " + Fit(r.Executor, 12) + " " + Fit(r.WorkKind, 20) + " " + Fit(TriggerText(r), 22) + " " + Fit(ShortTime(r.StartedAt), 14) + " " + Fit(Duration(r, now), 10) + " " + Outcome(r)
}

func usageText(u *client.Usage) string {
	if u == nil {
		return ""
	}
	var parts []string
	if u.InputTokens != nil {
		parts = append(parts, fmt.Sprintf("in %d", *u.InputTokens))
	}
	if u.OutputTokens != nil {
		parts = append(parts, fmt.Sprintf("out %d", *u.OutputTokens))
	}
	if u.CachedTokens != nil {
		parts = append(parts, fmt.Sprintf("cached %d", *u.CachedTokens))
	}
	if u.Cost != nil {
		cost := fmt.Sprintf("cost %.4f %s", *u.Cost, u.Currency)
		if u.Attribution[extension.AttributionBilling] == extension.BillingPlan {
			cost += " at API prices, on a plan"
		}
		parts = append(parts, cost)
	}
	return strings.Join(parts, ", ")
}

// Detail renders the full record of one run and the Work's attempts.
func Detail(r client.Run, attempts []client.Run, now time.Time) string {
	var b strings.Builder
	line := func(k, v string) {
		if v = plain(v); v != "" {
			fmt.Fprintf(&b, "  %-18s %s\n", k, v)
		}
	}
	b.WriteString("Run " + r.ID + "\n")
	line("work", r.WorkID+" ("+r.WorkKind+", "+r.WorkState+")")
	line("scope", r.ScopeID)
	if t := r.Trigger; t != nil {
		line("trigger", t.Type+" from "+t.Source+" ["+t.ID+"]")
	}
	if t := r.CurrentTrigger; t != nil {
		line("resumed by", t.Type+" from "+t.Source+" ["+t.ID+"]")
	}
	line("binding", r.ExecutorBinding)
	line("executor", r.Executor)
	line("config generation", r.ConfigGeneration)
	line("attempt", strconv.FormatUint(uint64(r.Attempt), 10)+" (lease epoch "+r.Lease.Epoch+")")
	line("state", r.State+" / work "+r.WorkState)
	line("outcome", Outcome(r))
	line("started", ShortTime(r.StartedAt))
	line("finished", ShortTime(r.FinishedAt))
	line("duration", Duration(r, now))
	line("deadline", ShortTime(r.Deadline))
	line("usage", usageText(r.Usage))
	if ws := r.Workspace; ws != nil {
		v := strings.TrimSpace(ws.Kind + " " + ws.Dir)
		if ws.Summary != "" {
			v += " (" + ws.Summary + ")"
		}
		line("workspace", v)
	}
	for _, l := range r.Losses {
		v := l.Summary
		if v == "" {
			v = l.Reason + " work went with " + l.Site
		}
		line("lost", v)
	}
	// The sandbox each segment ran under, once per change of plan.
	var last string
	for _, g := range r.Segments {
		if g.Sandbox != nil && g.Sandbox.Digest != last {
			last = g.Sandbox.Digest
			line("sandbox", g.Sandbox.Summary+" ("+short(last)+")")
		}
		if c := g.Container; c != nil && c.Digest+c.Daemon != last {
			last = c.Digest + c.Daemon
			line("container", fmt.Sprintf("%s (%s), image %s, daemon %s", c.Summary, short(c.Digest), c.Image, c.Daemon))
		}
	}
	// Each segment's launch, phase by phase.
	for _, g := range r.Segments {
		if len(g.Launch) == 0 {
			continue
		}
		label := "launch"
		if g.Relaunched {
			label = "relaunch"
		}
		line(label, LaunchPhases(g.Launch, now))
	}
	for _, g := range r.Segments {
		line("missing output", g.OutputError)
	}
	line("inputs", strconv.Itoa(r.Inputs))
	line("wait", r.WaitID)
	if rt := r.Retry; rt != nil {
		v := fmt.Sprintf("failures %d", rt.FailureCount)
		if rt.EligibleAt != "" {
			v += ", eligible " + ShortTime(rt.EligibleAt)
		}
		if rt.Blocked {
			v += ", blocked (" + rt.BlockedReason + ")"
		}
		if rt.Exhausted {
			v += ", exhausted"
		}
		line("retry", v)
	}
	if !r.ResourceExcluded && (r.State == "failed" || r.State == "cancelled") {
		line("resource", "stop not yet confirmed")
	}
	line("retention", r.Retention.State+map[bool]string{true: " " + ShortTime(r.Retention.ExpiredAt), false: ""}[r.Retention.ExpiredAt != ""])
	line("trace", r.TraceID)
	if len(r.Artifacts) > 0 {
		b.WriteString("\nArtifacts\n")
		for _, a := range r.Artifacts {
			fmt.Fprintf(&b, "  %s  %s  %d bytes\n", a.ID, a.MediaType, a.Size)
		}
	}
	if len(attempts) > 0 {
		b.WriteString("\nAttempts for this work\n  " + Header + "\n")
		for _, a := range attempts {
			marker := "  "
			if a.ID == r.ID {
				marker = "> "
			}
			b.WriteString(marker + Row(a, now) + "\n")
		}
	}
	return b.String()
}

// WorkLabel is the human name of Work: the first annotation an extension
// gives it (not the runtime's own, such as a capacity wait), with an
// "owner/repo#12" reference shortened to "repo#12", else its first
// correlation key, else its ID.
func WorkLabel(w client.Work) string {
	for _, a := range w.Annotations {
		if a.Value == "" || a.Source == "runtime" {
			continue
		}
		if repo, ref, ok := strings.Cut(a.Value, "#"); ok && !strings.ContainsAny(a.Value, " :") {
			return repo[strings.LastIndex(repo, "/")+1:] + "#" + ref
		}
		return a.Value
	}
	// The lineage key names only the Work itself, so it is no label.
	for _, k := range w.CorrelationKeys {
		if k.Source != domain.LineageSource {
			return k.Source + " " + k.ExternalID
		}
	}
	if w.Erased != nil {
		return w.Erased.String()
	}
	// Work started by hand or asked for by an agent has neither; the
	// title its context gives, when it gives one, names it.
	if w.Context != nil {
		var c struct {
			Title string `json:"title"`
		}
		if json.Unmarshal(w.Context.Data, &c) == nil && strings.TrimSpace(c.Title) != "" {
			return strings.TrimSpace(c.Title)
		}
	}
	return w.ID
}

// short is a sandbox digest cut to its first twelve hex digits.
func short(digest string) string {
	d := strings.TrimPrefix(digest, "sha256:")
	if len(d) > 12 {
		d = d[:12]
	}
	return "sha256:" + d
}

// LaunchPhases is a segment's launch in one line: each phase with how long
// it took, and its outcome when it didn't succeed ("running" for one that
// hasn't ended).
func LaunchPhases(phases []client.LaunchPhase, now time.Time) string {
	parts := make([]string, 0, len(phases))
	for _, p := range phases {
		name := p.Name
		if p.Step != "" {
			name += ": " + p.Step
		}
		part := name + " " + p.Took(now).Round(time.Millisecond).String()
		switch {
		case p.EndedAt == "":
			part += " (running)"
		case p.Outcome != "" && p.Outcome != "ok":
			part += " (" + p.Outcome + ")"
		}
		parts = append(parts, part)
	}
	return strings.Join(parts, ", ")
}
