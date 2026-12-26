package integration_test

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/domain"
	sl "github.com/open-conduit/open-conduit/extensions/slack"
	"github.com/open-conduit/open-conduit/internal/runtime"
)

const slAlerts = "C0ALERTS" // read before slChannel

// scan reads the source until a generation ends, complete or partial.
func (e *slEnv) scan() runtime.ReconcileResult {
	e.t.Helper()
	for i := 0; i < 500; i++ {
		res, err := e.ingress.Reconcile(context.Background(), slSource)
		if err != nil {
			e.t.Fatalf("scan: %v (%s)", err, res.ErrorCode)
		}
		if res.Complete || res.Partial {
			return res
		}
	}
	e.t.Fatal("the scan did not end")
	return runtime.ReconcileResult{}
}

func (e *slEnv) sourceStatus() runtime.IngressStatus {
	e.t.Helper()
	all, err := e.ingress.Inspect(context.Background())
	if err != nil {
		e.t.Fatal(err)
	}
	i := slices.IndexFunc(all, func(s runtime.IngressStatus) bool { return s.Name == slSource })
	if i < 0 {
		e.t.Fatalf("no source %s in %+v", slSource, all)
	}
	return all[i]
}

// scanCheck is doctor's reconcile_lag line.
func (e *slEnv) scanCheck() runtime.Check {
	e.t.Helper()
	checks := runtime.Diagnose(context.Background(), e.store, e.clock.Now(), runtime.DoctorOptions{Ingress: e.ingress})
	i := slices.IndexFunc(checks, func(c runtime.Check) bool { return c.Name == "reconcile_lag" })
	if i < 0 {
		e.t.Fatalf("no reconcile_lag in %+v", checks)
	}
	return checks[i]
}

// owns reports whether Work holds a thread of channel, with its message as
// input for a turn.
func (e *slEnv) owns(channel, thread string) bool {
	e.t.Helper()
	i := slices.IndexFunc(e.works(), func(w domain.Work) bool {
		return slices.Contains(w.CorrelationKeys, domain.CorrelationKey{Source: slNS, ExternalID: sl.ThreadKey(channel, thread)})
	})
	return i >= 0 && slices.Contains(e.queued(e.works()[i].ID), sl.TypeMessageHuman+":"+thread)
}

// A channel the bot was removed from costs the others nothing (#1413): a
// message no push delivered starts its turn, and doctor says what to do about
// the channel. The channel isn't taken as empty: nothing in it is reported
// absent, and what was missed there is found once the bot is back.
func TestSlackScanReadsPastAChannelItCannotRead(t *testing.T) {
	e := newSlackEnvWith(t, "", sl.IngressOptions{}, []string{slAlerts, slChannel}, []domain.Binding{{Name: "agent", Executor: "fixture"}},
		[]domain.Route{{Name: "threads", Handler: "slack", Binding: "agent", ActivePolicy: "queue"}})
	e.fake.Post(slAlerts, slAlice, "disk is filling up")
	e.sync()
	if res := e.scan(); !res.Complete {
		t.Fatalf("first scan: %+v", res)
	}
	e.route()
	read := e.sourceStatus()

	e.fake.RefuseReads(slAlerts, "", "not_in_channel")
	unseen := e.fake.Post(slAlerts, slAlice, "disk is full")
	missed := e.fake.Post(slChannel, slAlice, "is anybody there?")
	e.sync()
	if res := e.scan(); !res.Partial || len(res.Accepted) != 1 {
		t.Fatalf("scan with an unreadable channel: %+v", res)
	}
	e.route()
	if !e.owns(slChannel, missed) {
		t.Fatal("the missed message in the other channel got no turn")
	}
	if absent := e.events("core.ingress."); len(absent) != 0 {
		t.Fatalf("the unreadable channel was taken as empty: %+v", absent)
	}
	if s := e.sourceStatus(); s.Checkpoint != read.Checkpoint || s.LastError != "partial_snapshot" {
		t.Fatalf("status: %+v, checkpoint was %s", s, read.Checkpoint)
	}
	const said = "the bot isn't in C0ALERTS: invite it, or take the channel off the entry"
	if c := e.scanCheck(); c.Status != runtime.CheckWarn || c.Code != "scan_failing" || !strings.Contains(strings.Join(c.Items, "\n"), said) {
		t.Fatalf("doctor: %+v", c)
	}

	e.fake.RefuseReads(slAlerts, "", "")
	if res := e.scan(); !res.Complete || len(res.Accepted) != 1 {
		t.Fatalf("scan with the bot back: %+v", res)
	}
	e.route()
	if !e.owns(slAlerts, unseen) {
		t.Fatal("the message missed while the bot was out was never found")
	}
	if c := e.scanCheck(); c.Code != "current" {
		t.Fatalf("doctor once the bot is back: %+v", c)
	}
}

// Direct messages turned on without reinstalling the app, so its token lacks
// im:read, cost the channels nothing (#1577): a message no push delivered
// starts its turn, and doctor says what to do.
func TestSlackScanReadsPastDirectMessagesItCannotList(t *testing.T) {
	e := newSlackEnv(t, `,"direct_messages":{"anyone":true}`, sl.IngressOptions{})
	if res := e.scan(); !res.Complete {
		t.Fatalf("first scan: %+v", res)
	}
	read := e.sourceStatus()

	const dm = "D0ALICE"
	e.fake.AddMember(dm, slAlice)
	e.fake.SetScopes(sl.BotScopes)
	missed := e.fake.Post(slChannel, slAlice, "is anybody there?")
	unseen := e.fake.Post(dm, slAlice, "can I ask you something?")
	e.sync()
	if res := e.scan(); !res.Partial || len(res.Accepted) != 1 {
		t.Fatalf("scan without im:read: %+v", res)
	}
	e.route()
	if !e.owns(slChannel, missed) {
		t.Fatal("the missed message in the channel got no turn")
	}
	if absent := e.events("core.ingress."); len(absent) != 0 {
		t.Fatalf("the direct messages were taken as none: %+v", absent)
	}
	if s := e.sourceStatus(); s.Checkpoint != read.Checkpoint || s.LastError != "partial_snapshot" {
		t.Fatalf("status: %+v, checkpoint was %s", s, read.Checkpoint)
	}
	items := strings.Join(e.scanCheck().Items, "\n")
	for _, said := range []string{"direct_messages: the app lacks the scope to list its direct messages (im:read)", "reinstall it from the manifest", "or turn direct_messages off"} {
		if !strings.Contains(items, said) {
			t.Fatalf("doctor doesn't say %q: %s", said, items)
		}
	}

	e.fake.SetScopes(nil) // the app is reinstalled
	if res := e.scan(); !res.Complete || len(res.Accepted) != 1 {
		t.Fatalf("scan once reinstalled: %+v", res)
	}
	e.route()
	if !e.owns(dm, unseen) {
		t.Fatal("the direct message missed in the meantime was never found")
	}
}

// A revoked token is no one channel's fault: the scan fails, and accepts
// nothing and names no channel.
func TestSlackScanFailsOnARevokedToken(t *testing.T) {
	e := newSlackEnv(t, "", sl.IngressOptions{})
	e.fake.Post(slChannel, slAlice, "hello?")
	e.sync()
	e.fake.RevokeToken("xoxb-test")
	res, err := e.ingress.Reconcile(context.Background(), slSource)
	if err == nil || res.ErrorCode != "provider_failed" || len(res.Accepted) != 0 {
		t.Fatalf("scan with a revoked token: %+v %v", res, err)
	}
	if s := e.sourceStatus(); s.LastError != "provider_failed" || s.Failure != nil && s.Failure.Code == "items_unread" {
		t.Fatalf("status: %+v %+v", s, s.Failure)
	}
	if got := e.events("slack."); len(got) != 0 {
		t.Fatalf("accepted %+v", got)
	}
}

// A channel whose threads hold more messages than the host takes in a page is
// scanned again once they are all remembered, when reading them costs no call
// (#1413).
func TestSlackScanOfABusyChannelFindsAMissedMessage(t *testing.T) {
	e := newSlackEnv(t, `,"start":"mention"`, sl.IngressOptions{})
	for i := 0; i < 200; i++ {
		root := e.fake.Post(slChannel, slBob, fmt.Sprintf("topic %d", i))
		for r := 0; r < 5; r++ {
			e.fake.Reply(slChannel, root, slAlice, fmt.Sprintf("reply %d", r))
		}
	}
	e.sync()
	if res := e.scan(); !res.Complete || len(res.Accepted) != 1200 {
		t.Fatalf("first scan: complete %v, accepted %d", res.Complete, len(res.Accepted))
	}
	missed := e.fake.Post(slChannel, slAlice, "<@UBOT> can you look at topic 7?")
	e.sync()
	before := e.fake.Calls("conversations.replies")
	if res := e.scan(); !res.Complete || len(res.Accepted) != 1 {
		t.Fatalf("second scan: complete %v, accepted %d", res.Complete, len(res.Accepted))
	}
	if n := e.fake.Calls("conversations.replies") - before; n != 0 {
		t.Fatalf("the second scan read %d threads again", n)
	}
	e.route()
	if !e.owns(slChannel, missed) {
		t.Fatal("the missed message got no turn")
	}
}

// One thread of more messages than a page holds is read to its end.
func TestSlackScanReadsAThreadLongerThanAPage(t *testing.T) {
	e := newSlackEnv(t, `,"start":"mention"`, sl.IngressOptions{})
	root := e.fake.Post(slChannel, slBob, "the long one")
	last := ""
	for i := 1; i < 1500; i++ {
		last = e.fake.Reply(slChannel, root, slAlice, fmt.Sprintf("reply %d", i))
	}
	e.sync()
	res := e.scan()
	if !res.Complete || len(res.Accepted) != 1500 {
		t.Fatalf("complete %v, accepted %d", res.Complete, len(res.Accepted))
	}
	if !slices.ContainsFunc(res.Accepted, func(a domain.AcceptedEvent) bool {
		return strings.HasPrefix(a.Event.DeliveryID, sl.ThreadKey(slChannel, root)+"/message/"+last+"@")
	}) {
		t.Fatal("the thread's last message wasn't read")
	}
}
