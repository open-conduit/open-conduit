package integration_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/extensions/tracker"
	"github.com/open-conduit/open-conduit/internal/runtime"
)

// limitedService is a tracker that rate limits reading one issue's comments.
type limitedService struct {
	tracker.Service
	now   func() time.Time
	key   string
	until time.Time
}

func (s *limitedService) Comments(ctx context.Context, key string) ([]tracker.Comment, error) {
	if key == s.key && s.now().Before(s.until) {
		return nil, &tracker.RateLimitError{Until: s.until}
	}
	return s.Service.Comments(ctx, key)
}

// A scan the tracker rate limits is put off until the limit lifts, and isn't a
// failure of the source. It then goes on from the same page with nothing left
// out, be that of an issue the entry lists or of one it follows for its Work.
func TestTrackerRateLimitPutsAScanOff(t *testing.T) {
	for typ, fake := range map[string]func(*testing.T, *ghClock) *trackerFake{"linear": linearFake, "jira": jiraFake} {
		for name, moved := range map[string]bool{"listed": false, "followed": true} {
			t.Run(typ+"/"+name, func(t *testing.T) {
				limit := &limitedService{}
				e := newTrackerEnv(t, func(t *testing.T, clock *ghClock) *trackerFake {
					f := fake(t, clock)
					open := f.service
					f.service = func(now func() time.Time) tracker.Service {
						limit.Service, limit.now = open(now), now
						return limit
					}
					return f
				}, false)
				one, two := e.claimed(e.f.key1), e.claimed(e.f.key2)
				keys := []string{e.f.key1, e.f.key2}
				if moved {
					for i, to := range []string{"OPS-70", "OPS-71"} {
						e.f.relocate(keys[i], to)
						keys[i] = to
					}
					e.sync()
				}
				for _, key := range keys {
					e.f.comment(key, "Ada", "Blue, please.")
				}

				limit.key, limit.until = keys[1], e.clock.Now().Add(20*time.Minute)
				var res runtime.ReconcileResult
				for range 10 {
					var err error
					if res, err = e.ingress.Reconcile(context.Background(), e.source); err != nil || res.Complete || res.ErrorCode != "" {
						t.Fatalf("rate-limited scan: %+v %v", res, err)
					}
					if !res.Deferred.IsZero() {
						break
					}
				}
				if !res.Deferred.Equal(limit.until) {
					t.Fatalf("put off until %s, want %s", res.Deferred, limit.until)
				}
				for _, c := range runtime.Diagnose(context.Background(), e.store, e.clock.Now(), runtime.DoctorOptions{Ingress: e.ingress}) {
					if c.Name == "reconcile_lag" && (c.Code != "current" || !strings.Contains(strings.Join(c.Items, " "), "paced by the provider until")) {
						t.Errorf("doctor: %+v", c)
					}
				}

				e.clock.Add(20 * time.Minute)
				e.sync()
				e.news("the first issue's", one, ".issue.open", ".comment.human")
				e.news("the second issue's", two, ".issue.open", ".comment.human")
			})
		}
	}
}
