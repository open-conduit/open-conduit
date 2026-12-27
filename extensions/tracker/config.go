package tracker

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/open-conduit/open-conduit/extension"
)

var (
	idPattern   = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,62}$`)
	attrPattern = regexp.MustCompile(`^[a-z][a-z0-9_]{0,62}$`)
)

// Strict decodes JSON rejecting unknown fields and trailing data; an empty
// document is an empty object.
func Strict(data []byte, out any) error {
	if len(bytes.TrimSpace(data)) == 0 {
		data = []byte("{}")
	}
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	if err := d.Decode(out); err != nil {
		return err
	}
	if d.More() {
		return errors.New("trailing data")
	}
	return nil
}

// Labels are the projected and admission labels.
type Labels struct {
	Claimed string   `json:"claimed,omitempty"`
	Help    string   `json:"help,omitempty"`
	Review  string   `json:"review,omitempty"`
	Done    string   `json:"done,omitempty"`
	Skip    []string `json:"skip,omitempty"`
	Require []string `json:"require,omitempty"`
}

// DefaultLabels are the labels a scope uses unless it names its own.
func DefaultLabels() Labels {
	return Labels{Claimed: "agent-in-progress", Help: "agent-needs-help", Review: "ready-for-review", Done: "might-be-done",
		Skip: []string{"backlog", "human", "milestone"}}
}

func (l Labels) merge(base Labels) Labels {
	pick := func(a, b string) string {
		if a != "" {
			return a
		}
		return b
	}
	out := Labels{Claimed: pick(l.Claimed, base.Claimed), Help: pick(l.Help, base.Help), Review: pick(l.Review, base.Review),
		Done: pick(l.Done, base.Done), Skip: l.Skip, Require: l.Require}
	if out.Skip == nil {
		out.Skip = base.Skip
	}
	return out
}

// Statuses are the projected status labels; they are excluded from issue
// observations so status projection never generates input.
func (l Labels) Statuses() []string { return []string{l.Help, l.Review, l.Done} }

// Named is one label and the config field that gives it, as a JSON pointer
// within the entry's config.
type Named struct{ Path, Label string }

// Named are all the labels, for a tracker to check against its own rules.
func (l Labels) Named() []Named {
	out := []Named{{"/labels/claimed", l.Claimed}, {"/labels/help", l.Help}, {"/labels/review", l.Review}, {"/labels/done", l.Done}}
	for i, s := range l.Skip {
		out = append(out, Named{extension.ConfigPointer("labels", "skip", i), s})
	}
	for i, s := range l.Require {
		out = append(out, Named{extension.ConfigPointer("labels", "require", i), s})
	}
	return out
}

// Status maps a projected status onto its label.
func (l Labels) Status(status string) string {
	switch status {
	case "help":
		return l.Help
	case "review":
		return l.Review
	case "done":
		return l.Done
	}
	return ""
}

// TransitionStates are the states the projector can move an issue's workflow
// status for: the claimed, building, review, help, done and finished
// fields.
var TransitionStates = []string{"claimed", "building", "review", "help", "done", "finished"}

// Projection controls label, transition and comment convergence.
type Projection struct {
	Disabled      bool `json:"disabled,omitempty"`
	VerifySeconds int  `json:"verify_seconds,omitempty"`
	DryRun        bool `json:"dry_run,omitempty"`
}

// Common is the part of every tracker entry the kit owns. Tracker packages
// embed it in their entry config beside their own fields.
type Common struct {
	// Namespace is the stable source identity and correlation-key source.
	Namespace string `json:"namespace"`
	// Scope must be the containing scope (an ingress entry).
	Scope  string  `json:"scope"`
	Labels *Labels `json:"labels,omitempty"`
	// Admit is whose issues start Work and whose comments its agent hears
	// (default: the team's own people, and anyone the service says nothing
	// about).
	Admit *Admit `json:"admit,omitempty"`
	// Transitions name the workflow status to move the issue to for each
	// state (claimed, building, review, help, done, finished); a missing
	// state leaves the status alone.
	Transitions        map[string]string `json:"transitions,omitempty"`
	ClosedHorizonHours int               `json:"closed_horizon_hours,omitempty"`
	// ReconcileSeconds is how often this entry reconciles (default
	// settings.reconcile_seconds), from 1 up to closed_horizon_hours.
	ReconcileSeconds int        `json:"reconcile_seconds,omitempty"`
	Projection       Projection `json:"projection,omitempty"`
	// FailureComment is what the entry says on an issue whose agent failed
	// and won't try again.
	FailureComment FailureComment `json:"failure_comment,omitempty"`
	// WebhookSecret names a selected scope secret used to verify deliveries.
	WebhookSecret string `json:"webhook_secret,omitempty"`
	// ManageWebhook lets the host create or re-point the tracker's webhook
	// at the listener's public URL (needs admin permission on the service).
	ManageWebhook bool `json:"manage_webhook,omitempty"`
}

// Settings is a parsed, defaulted entry (the kit's view).
type Settings struct {
	// Type is the tracker type ("linear", "jira"): the event family and
	// operation prefix.
	Type, Namespace, Scope string
	// Keys are the team or project keys ("ENG") the entry reads the issues
	// of, which each tracker sets from its own field.
	Keys   []string
	Labels Labels
	// Authors are the admitted kinds of author (Admit), nil for the default.
	Authors        []string
	Transitions    map[string]string
	ClosedHorizon  time.Duration
	Reconcile      time.Duration
	Projection     Projection
	FailureComment FailureComment
	VerifyInterval time.Duration
	WebhookSecret  string
	ManageWebhook  bool
}

func validNamespace(ns string) bool {
	return ns != "" && len(ns) <= 1024 && !strings.HasPrefix(ns, "core.") && !strings.ContainsAny(ns, " \t\r\n")
}

// Settings validates and defaults the common part of an entry, and adds to ce
// each of its fields that is wrong. With checkSecrets, webhook_secret must name
// one of secretNames.
func (c Common) Settings(ce *extension.ConfigError, typ string, secretNames []string, checkSecrets bool) Settings {
	if !validNamespace(c.Namespace) {
		ce.Add("/namespace", "invalid_namespace", "namespace must be a stable secret-free identifier outside core.*")
	}
	if !idPattern.MatchString(c.Scope) {
		ce.Add("/scope", "invalid_scope", "scope must be a scope id")
	}
	s := Settings{Type: typ, Namespace: c.Namespace, Scope: c.Scope, Labels: DefaultLabels(), ClosedHorizon: 168 * time.Hour,
		Projection: c.Projection, FailureComment: c.FailureComment, VerifyInterval: 15 * time.Minute, WebhookSecret: c.WebhookSecret, ManageWebhook: c.ManageWebhook,
		Transitions: map[string]string{}}
	s.Authors = c.Admit.parse(ce)
	if c.Labels != nil {
		s.Labels = c.Labels.merge(DefaultLabels())
	}
	for _, l := range s.Labels.Named() {
		if strings.TrimSpace(l.Label) == "" || len(l.Label) > 100 {
			ce.Add(l.Path, "invalid_label", "labels must be nonempty names of at most 100 bytes")
		}
	}
	for _, state := range slices.Sorted(maps.Keys(c.Transitions)) {
		at := extension.ConfigPointer("transitions", state)
		if !slices.Contains(TransitionStates, state) {
			ce.Add(at, "unknown_state", "transitions keys are "+strings.Join(TransitionStates, ", "))
			continue
		}
		status := strings.TrimSpace(c.Transitions[state])
		if status == "" || len(status) > 200 {
			ce.Add(at, "invalid_status", "a transition names a workflow status, of at most 200 bytes")
		}
		s.Transitions[state] = status
	}
	if c.ClosedHorizonHours != 0 {
		if c.ClosedHorizonHours < 1 || c.ClosedHorizonHours > 24*365 {
			ce.Add("/closed_horizon_hours", "out_of_range", "closed_horizon_hours must be 1-8760")
		} else {
			s.ClosedHorizon = time.Duration(c.ClosedHorizonHours) * time.Hour
		}
	}
	if c.ReconcileSeconds != 0 {
		// A pass looks back only the horizon, so a longer gap loses closes.
		if c.ReconcileSeconds < 1 || c.ReconcileSeconds > 365*24*3600 || time.Duration(c.ReconcileSeconds)*time.Second > s.ClosedHorizon {
			ce.Add("/reconcile_seconds", "out_of_range", "reconcile_seconds must be at least 1 and within closed_horizon_hours")
		}
		s.Reconcile = time.Duration(c.ReconcileSeconds) * time.Second
	}
	if c.Projection.VerifySeconds != 0 {
		if c.Projection.VerifySeconds < 10 || c.Projection.VerifySeconds > 86400 {
			ce.Add("/projection/verify_seconds", "out_of_range", "projection.verify_seconds must be 10-86400")
		}
		s.VerifyInterval = time.Duration(c.Projection.VerifySeconds) * time.Second
	}
	c.FailureComment.check(ce)
	if c.ManageWebhook && c.WebhookSecret == "" {
		ce.Add("/webhook_secret", "missing_webhook_secret", "manage_webhook needs webhook_secret")
	}
	if c.WebhookSecret != "" && checkSecrets && !slices.Contains(secretNames, c.WebhookSecret) {
		ce.Add("/webhook_secret", "secret_not_selected", "webhook_secret must name a selected secret (secret_names)")
	}
	return s
}

// ParseLenient reads only the common part of an entry (ignoring the tracker's
// own fields), for route evaluation over scope metadata.
func ParseLenient(typ string, data []byte) (Settings, error) {
	var c Common
	if err := json.Unmarshal(data, &c); err != nil {
		return Settings{}, err
	}
	ce := &extension.ConfigError{}
	s := c.Settings(ce, typ, nil, false)
	return s, ce.Err()
}

// RouteConfig is the opaque config of a tracker route. Match narrows the
// issues the route claims by their attributes (multi-scope routing: one
// entry per scope, each claiming the issues its match selects); every listed
// attribute must have one of its values. "labels", "status", "title" and the
// tracker's own attributes (team, project, priority, assignee, components,
// custom fields) are available. Values compare case-insensitively.
type RouteConfig struct {
	Match map[string][]string `json:"match,omitempty"`
}

// ParseRoute decodes and validates a route config. Its refusal is an
// *extension.ConfigError naming every field that is wrong.
func ParseRoute(data []byte) (RouteConfig, error) {
	var r RouteConfig
	if err := extension.DecodeConfig(data, &r); err != nil {
		return r, err
	}
	ce := &extension.ConfigError{}
	for _, name := range slices.Sorted(maps.Keys(r.Match)) {
		if !attrPattern.MatchString(name) {
			ce.Add(extension.ConfigPointer("match", name), "invalid_attribute", "match is keyed by attribute names, lower-case letters, digits and _, such as labels or status")
			continue
		}
		if len(r.Match[name]) == 0 {
			ce.Add(extension.ConfigPointer("match", name), "missing_values", "an attribute to match needs at least one value")
		}
		for i, v := range r.Match[name] {
			if strings.TrimSpace(v) == "" || len(v) > 200 {
				ce.Add(extension.ConfigPointer("match", name, i), "invalid_value", "match values must be 1-200 bytes and not blank")
			}
		}
	}
	return r, ce.Err()
}

// ValidateRoute is the config.Registry route-config validator.
func ValidateRoute(data json.RawMessage) error {
	_, err := ParseRoute(data)
	return err
}

// Matches reports whether an issue payload satisfies the match.
func (r RouteConfig) Matches(p IssuePayload) bool {
	names := make([]string, 0, len(r.Match))
	for n := range r.Match {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, name := range names {
		var have []string
		switch name {
		case "labels":
			have = p.Labels
		case "status":
			have = []string{p.Status}
		case "title":
			have = []string{p.Title}
		default:
			have = p.Attrs[name]
		}
		found := false
		for _, want := range r.Match[name] {
			for _, h := range have {
				found = found || strings.EqualFold(strings.TrimSpace(h), strings.TrimSpace(want))
			}
		}
		if !found {
			return false
		}
	}
	return true
}

// SplitKeys parses a list of upper-case keys ("ENG", "OPS") with a pattern.
func SplitKeys(keys []string, pattern *regexp.Regexp) ([]string, error) {
	var out []string
	seen := map[string]bool{}
	for _, k := range keys {
		k = strings.ToUpper(strings.TrimSpace(k))
		if k == "" {
			continue
		}
		if !pattern.MatchString(k) {
			return nil, fmt.Errorf("%q is not a valid key", k)
		}
		if !seen[k] {
			seen[k] = true
			out = append(out, k)
		}
	}
	if len(out) == 0 {
		return nil, errors.New("no keys")
	}
	return out, nil
}

// ConfigKeys is SplitKeys for the list of keys at path of an entry's config. It
// adds to ce each that is wrong, and a list without any; what says what the
// list takes.
func ConfigKeys(ce *extension.ConfigError, path string, keys []string, pattern *regexp.Regexp, what string) []string {
	var good []string
	bad := false
	for i, k := range keys {
		if k = strings.ToUpper(strings.TrimSpace(k)); k != "" && !pattern.MatchString(k) {
			ce.Add(path+extension.ConfigPointer(i), "invalid_key", what)
			bad = true
			continue
		}
		good = append(good, k)
	}
	out, err := SplitKeys(good, pattern)
	if err != nil && !bad {
		ce.Add(path, "missing_keys", what)
	}
	return out
}
