package slack

import (
	"context"
	"encoding/json"
	"reflect"
	"slices"
	"sync/atomic"
	"time"

	"github.com/open-conduit/open-conduit/extension"
)

// What a registered entry takes from an apply without a restart (issue
// #1351): the channels it watches, which bindings may post in them, whom it
// admits, what it says of a failed run, and when an earlier daemon stopped for
// good.

// liveSettings are a registered entry's settings, one set for everything that
// runs the entry. An apply so reaches all of it at once: the ingress never
// takes a message in a channel the projector won't answer in.
type liveSettings struct{ p atomic.Pointer[Settings] }

func live(s Settings) *liveSettings {
	l := &liveSettings{}
	l.set(s)
	return l
}

func (l *liveSettings) get() Settings  { return *l.p.Load() }
func (l *liveSettings) set(s Settings) { l.p.Store(&s) }

// following is s with what an entry takes from next, its new config, without
// a restart.
func (s Settings) following(next Settings) Settings {
	s.Channels, s.Post, s.FollowUp, s.AdmitExternal = next.Channels, next.Post, next.FollowUp, next.AdmitExternal
	s.FailureReplies, s.FailureText, s.FailureTexts = next.FailureReplies, next.FailureText, next.FailureTexts
	s.EarlierStopped = next.EarlierStopped
	return s
}

// Reaches reports whether the entry acts in channel: one it watches, or any
// direct message, which the channel list doesn't name. Nothing is claimed in
// or posted to a channel the list has lost, whatever Work still holds a
// thread there.
func (s Settings) Reaches(channel string) bool { return IsDirect(channel) || s.Watches(channel) }

// follow moves a registered entry to now, its settings with what following
// takes from the applied config. A channel taken away stops at once,
// whatever comes of the rest. An added one is taken only once its start point
// is recorded, as when an entry registers: until then the next apply tries
// again. A callback that arrives meanwhile waits, so it is either refused in
// time to count for the start point or taken.
func (x *Extension) follow(ctx context.Context, s *source, now Settings) error {
	had := s.settings.get()
	if reflect.DeepEqual(had, now) {
		return nil
	}
	kept := now
	kept.Channels = slices.DeleteFunc(slices.Clone(now.Channels), func(ch string) bool { return !had.Watches(ch) })
	x.changing.Lock()
	defer x.changing.Unlock()
	s.settings.set(kept)
	if err := x.recordStarts(ctx, now, s.name, s.connection); err != nil {
		return err
	}
	s.settings.set(now)
	if x.h.Log != nil {
		x.h.Log.Info("slack entry took its changed settings", "name", s.name, "channels", len(now.Channels),
			"added", len(now.Channels)-len(kept.Channels), "removed", len(had.Channels)-len(kept.Channels))
	}
	return nil
}

// refusedReach is how long before a channel is registered a message refused
// there still counts for its start point: as long as the request that carried
// it stays fresh, and so can be delivered again as it was. Anything older is
// the channel's history.
const refusedReach = MaxSkew

// maxRefused bounds the refused messages remembered.
const maxRefused = 1000

// turnedAway is a message a webhook route refused (421) because no entry it
// serves watched the message's channel.
type turnedAway struct {
	route, team, channel string
	at                   time.Time // when it was written
}

// recordRefused remembers a refused callback that carries a new message. It
// is kept in memory only: a daemon that restarts registers the channel then.
func (x *Extension) recordRefused(route, team, channel string, d extension.Delivery) {
	var cb callback
	if json.Unmarshal(d.Body, &cb) != nil || cb.Event.Type != "message" || cb.Event.Subtype == "message_changed" || cb.Event.Subtype == "message_deleted" {
		return
	}
	at, ok := TSTime(cb.Event.TS)
	if !ok {
		return
	}
	oldest := x.now().Add(-refusedReach)
	x.mu.Lock()
	defer x.mu.Unlock()
	x.refused = slices.DeleteFunc(append(x.refused, turnedAway{route, team, channel, at}), func(r turnedAway) bool { return r.at.Before(oldest) })
	if n := len(x.refused) - maxRefused; n > 0 {
		x.refused = slices.Delete(x.refused, 0, n)
	}
}

// refusedStarts are when the earliest message lately refused was written, by
// start point, on the routes that serve the entry: its own and its
// connection's. A channel first registered now starts no later (Register), so
// the message is claimed when it is delivered again or a scan finds it.
func (x *Extension) refusedStarts(settings Settings, name, conn string) map[string]time.Time {
	oldest := x.now().Add(-refusedReach)
	x.mu.Lock()
	defer x.mu.Unlock()
	out := map[string]time.Time{}
	for _, r := range x.refused {
		if r.team != settings.Team || r.route != name && r.route != Type+"/"+conn || r.at.Before(oldest) {
			continue
		}
		ch := startChannel(r.channel)
		if t, ok := out[ch]; !ok || r.at.Before(t) {
			out[ch] = r.at
		}
	}
	return out
}
