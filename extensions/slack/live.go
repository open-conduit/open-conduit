package slack

import (
	"context"
	"reflect"
	"slices"
	"sync/atomic"
)

// What a registered entry takes from an apply without a restart (issue
// #1351): the channels it watches, and which bindings may post in them.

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
	s.Channels, s.Post, s.FollowUp = next.Channels, next.Post, next.FollowUp
	return s
}

// Reaches reports whether the entry acts in channel: one it watches, or any
// direct message, which the channel list doesn't name. Nothing is claimed in
// or posted to a channel the list has lost, whatever Work still holds a
// thread there.
func (s Settings) Reaches(channel string) bool { return IsDirect(channel) || s.Watches(channel) }

// follow moves a registered entry to now, its settings with the channels and
// post grants of the applied config. A channel taken away stops at once,
// whatever comes of the rest. An added one is taken only once its start point
// is recorded, as when an entry registers: until then the next apply tries
// again.
func (x *Extension) follow(ctx context.Context, s *source, now Settings) error {
	had := s.settings.get()
	if reflect.DeepEqual(had, now) {
		return nil
	}
	kept := now
	kept.Channels = slices.DeleteFunc(slices.Clone(now.Channels), func(ch string) bool { return !had.Watches(ch) })
	s.settings.set(kept)
	if err := x.recordStarts(ctx, now); err != nil {
		return err
	}
	s.settings.set(now)
	if x.h.Log != nil {
		x.h.Log.Info("slack entry changed its channels", "name", s.name, "channels", len(now.Channels),
			"added", len(now.Channels)-len(kept.Channels), "removed", len(had.Channels)-len(kept.Channels))
	}
	return nil
}
