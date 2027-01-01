package github

import (
	"encoding/json"
	"sync/atomic"
)

// What a registered entry takes from an apply without a restart (#2024): whom
// it admits, its labels, whether it tracks pull requests and how often it is
// read.

// liveSettings are a registered entry's settings, one set for everything that
// runs the entry. An apply so reaches all of it at once: the projector never
// puts a label on an issue that the ingress doesn't know for its own.
type liveSettings struct{ p atomic.Pointer[Settings] }

func live(s Settings) *liveSettings {
	l := &liveSettings{}
	l.set(s)
	return l
}

func (l *liveSettings) get() Settings  { return *l.p.Load() }
func (l *liveSettings) set(s Settings) { l.p.Store(&s) }

// following is s with what an entry takes from now, its current config,
// without a restart. The rest stays as the entry was registered, which is what
// its client and its hook run with.
func (s Settings) following(now Settings) Settings {
	s.Authors, s.Commenters, s.Forks = now.Authors, now.Commenters, now.Forks
	s.Labels, s.TrackPulls, s.Reconcile = now.Labels, now.TrackPulls, now.Reconcile
	return s
}

// followed are the config fields whose change asks for no restart: those
// following takes, and read_repos, which every use reads from the stored
// config (Tools.readLists).
var followed = []string{"labels", "read_repos", "reconcile_seconds", "track_pull_requests"}

// registeredConfig is what a registration keeps of an entry's config, so that
// a change to it waits for a restart: all but what is followed.
func registeredConfig(config json.RawMessage) string {
	var fields map[string]json.RawMessage
	if json.Unmarshal(config, &fields) != nil {
		return string(config)
	}
	for _, f := range followed {
		delete(fields, f)
	}
	out, err := json.Marshal(fields)
	if err != nil {
		return string(config)
	}
	return string(out)
}
