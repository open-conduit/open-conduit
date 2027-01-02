package introspection

import (
	"encoding/json"
	"slices"
	"strings"
	"time"

	"github.com/robfig/cron/v3"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
)

// Config is an entry's opaque config. An empty object enables reporting
// alone (03-08); each optional block adds one feature.
type Config struct {
	// Notes are the KV namespaces whose records (Note) sweep and triage
	// read besides NotesNamespace (none by default).
	Notes []string `json:"notes,omitempty"`
	// Sweep and Triage schedule the daily runs (absent: not scheduled; each
	// can still run by hand as ordinary Work).
	Sweep  *Schedule `json:"sweep,omitempty"`
	Triage *Schedule `json:"triage,omitempty"`
	// HostWatch takes readings of the machine (absent: off).
	HostWatch *HostWatch `json:"host_watch,omitempty"`
	// Telemetry writes the extension's telemetry events (reports, fixes,
	// host readings) to its telemetry log.
	Telemetry bool `json:"telemetry,omitempty"`
}

// over is c with a later entry of the same scope laid over it. A scope has one
// of each scheduled run and one host watch, so the later entry's stands where
// both have one: entries come root to leaf, so a child scope's own wins over
// what it inherits, as its binding of an inherited name does. Notes add up,
// and telemetry is on if either turns it on.
func (c Config) over(later Config) Config {
	c.Notes = slices.Concat(c.Notes, later.Notes)
	if later.Sweep != nil {
		c.Sweep = later.Sweep
	}
	if later.Triage != nil {
		c.Triage = later.Triage
	}
	if later.HostWatch != nil {
		c.HostWatch = later.HostWatch
	}
	c.Telemetry = c.Telemetry || later.Telemetry
	return c
}

// Land modes: how a sweep or triage lands its commit.
const (
	LandPush = "push"
	LandPR   = "pr"
)

// Schedule is when one of the daily runs happens and what its message says.
type Schedule struct {
	// Cron is a standard five-field cron; TimeZone is an IANA name (default UTC).
	Cron     string `json:"cron"`
	TimeZone string `json:"time_zone,omitempty"`
	// Rules are the sweep's rule files (CLAUDE.md, AGENTS.md, rule skills)
	// and Guide the file saying which rule goes where.
	Rules []string `json:"rules,omitempty"`
	Guide string   `json:"guide,omitempty"`
	// Land is pr (default) or push; Remote defaults to origin. A push lands
	// the agents' corrections on the main branch unreviewed, so it is an
	// explicit opt-in.
	Land   string `json:"land,omitempty"`
	Remote string `json:"remote,omitempty"`
	// FileIssues tells the triage to open or update an issue for each cause
	// it cannot fix instead of only writing them up.
	FileIssues bool `json:"file_issues,omitempty"`
}

// HostWatch configures the host readings.
type HostWatch struct {
	// IntervalSeconds between readings (default 60).
	IntervalSeconds int `json:"interval_seconds,omitempty"`
	// Load is the 1-minute load per CPU, Memory and Disk the percentages in
	// use, above which a reading is over (defaults 1.5, 90, 90).
	Load   float64 `json:"load,omitempty"`
	Memory float64 `json:"memory,omitempty"`
	Disk   float64 `json:"disk,omitempty"`
	// Disks are paths whose filesystems are watched besides the state
	// directory's.
	Disks []string `json:"disks,omitempty"`
}

// Thresholds are the watch's thresholds with defaults for any left out.
func (h HostWatch) Thresholds() (load, memory, disk float64) {
	pick := func(v, d float64) float64 {
		if v > 0 {
			return v
		}
		return d
	}
	return pick(h.Load, 1.5), pick(h.Memory, 90), pick(h.Disk, 90)
}

// Interval is the time between readings.
func (h HostWatch) Interval() time.Duration {
	if h.IntervalSeconds > 0 {
		return time.Duration(h.IntervalSeconds) * time.Second
	}
	return time.Minute
}

// NoteNamespaces are the namespaces sweep and triage read: the extension's
// own, then the entry's.
func (c Config) NoteNamespaces() []string {
	out := []string{NotesNamespace}
	for _, ns := range c.Notes {
		if !slices.Contains(out, ns) {
			out = append(out, ns)
		}
	}
	return out
}

// ParseConfig decodes and validates an entry's config. Its refusal is an
// *extension.ConfigError naming every field that is wrong.
func ParseConfig(data json.RawMessage) (Config, error) {
	var c Config
	if err := extension.DecodeConfig(data, &c); err != nil {
		return c, err
	}
	ce := &extension.ConfigError{}
	for i, ns := range c.Notes {
		if ns == "" || len(ns) > 128 || strings.HasPrefix(ns, "core.") || strings.ContainsAny(ns, " /\t\r\n") {
			ce.Add(extension.ConfigPointer("notes", i), "invalid_namespace", "notes takes namespaces of at most 128 characters, without spaces or slashes, not starting core.")
		}
	}
	if s := c.Sweep; s != nil {
		ce.Merge("/"+WorkSweep, s.validate())
		if s.FileIssues {
			ce.Add("/"+WorkSweep+"/file_issues", "triage_setting", "file_issues is a triage setting")
		}
	}
	if s := c.Triage; s != nil {
		ce.Merge("/"+WorkTriage, s.validate())
		if len(s.Rules) > 0 {
			ce.Add("/"+WorkTriage+"/rules", "sweep_setting", "rules is a sweep setting")
		}
		if s.Guide != "" {
			ce.Add("/"+WorkTriage+"/guide", "sweep_setting", "guide is a sweep setting")
		}
	}
	if h := c.HostWatch; h != nil {
		if h.IntervalSeconds < 0 || h.IntervalSeconds > 0 && h.IntervalSeconds < 5 {
			ce.Add("/host_watch/interval_seconds", "out_of_range", "interval_seconds must be at least 5")
		}
		if h.Load < 0 {
			ce.Add("/host_watch/load", "out_of_range", "load must not be negative")
		}
		if h.Memory < 0 || h.Memory > 100 {
			ce.Add("/host_watch/memory", "out_of_range", "memory is a percentage, 0 to 100")
		}
		if h.Disk < 0 || h.Disk > 100 {
			ce.Add("/host_watch/disk", "out_of_range", "disk is a percentage, 0 to 100")
		}
		for i, d := range h.Disks {
			if d == "" {
				ce.Add(extension.ConfigPointer("host_watch", "disks", i), "empty_path", "a disk is a path on the filesystem to watch")
			}
		}
	}
	return c, ce.Err()
}

// validate is what is wrong with the schedule, each at its field's JSON pointer
// within it.
func (s *Schedule) validate() *extension.ConfigError {
	ce := &extension.ConfigError{}
	if _, err := cron.ParseStandard(s.Cron); err != nil || strings.HasPrefix(strings.TrimSpace(s.Cron), "@every") {
		ce.Add("/cron", "invalid_cron", "cron must be a standard five-field schedule (minute hour day-of-month month day-of-week), such as 0 6 * * *")
	}
	if _, err := s.Location(); err != nil {
		ce.Add("/time_zone", "unknown_time_zone", "time_zone must be an IANA time zone name, such as Europe/London")
	}
	if s.Land != "" && s.Land != LandPush && s.Land != LandPR {
		ce.Add("/land", "unknown_land", "land must be "+LandPR+" or "+LandPush)
	}
	if strings.ContainsAny(s.Remote, " \t\r\n") {
		ce.Add("/remote", "invalid_remote", "remote must be a git remote's name, without spaces")
	}
	if strings.ContainsAny(s.Guide, "\r\n") {
		ce.Add("/guide", "invalid_path", "guide must be a file's path on one line")
	}
	for i, r := range s.Rules {
		if r == "" || strings.ContainsAny(r, "\r\n") {
			ce.Add(extension.ConfigPointer("rules", i), "invalid_path", "rules must be files' paths, each on one line")
		}
	}
	return ce
}

// Location is the schedule's time zone.
func (s Schedule) Location() (*time.Location, error) {
	if s.TimeZone == "" {
		return time.UTC, nil
	}
	return time.LoadLocation(s.TimeZone)
}

// ValidateExtension validates an `introspection` entry: its config and no
// secrets.
func ValidateExtension(config json.RawMessage, secretNames []string) error {
	if len(secretNames) > 0 {
		return extension.Invalid("", "takes_no_secrets", "an introspection entry takes no secrets; remove its secret_names")
	}
	_, err := ParseConfig(config)
	return err
}

// scopeEntry is the effective `introspection` entries of a scope as one
// (core.config.scope.v1 metadata): ok only when the scope is enabled and has
// one.
func scopeEntry(scope domain.Scope) (Config, bool) {
	c, enabled, ok := storedEntry(scope)
	return c, ok && enabled
}

// storedEntry is a stored scope's `introspection` entries as one config
// (Config.over), if it has any, and whether the scope is enabled. An invalid
// entry reads as an empty config.
func storedEntry(scope domain.Scope) (Config, bool, bool) {
	var meta struct {
		Enabled    bool `json:"enabled"`
		Extensions []struct {
			Type   string          `json:"type"`
			Config json.RawMessage `json:"config"`
		} `json:"extensions"`
	}
	if len(scope.Config.Data) == 0 || json.Unmarshal(scope.Config.Data, &meta) != nil {
		return Config{}, false, false
	}
	var out Config
	found := false
	for _, x := range meta.Extensions {
		if x.Type == Type {
			out, found = out.over(entryConfig(x.Config)), true
		}
	}
	return out, meta.Enabled, found
}

// entryConfig is one entry's config, empty when it is invalid.
func entryConfig(raw json.RawMessage) Config {
	c, err := ParseConfig(raw)
	if err != nil {
		return Config{}
	}
	return c
}

// Enabled reports whether the effective scope (core.config.scope.v1
// metadata) is enabled and has an `introspection` entry.
func Enabled(scope domain.Scope) bool {
	_, ok := scopeEntry(scope)
	return ok
}
