package conformance

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
)

// ReconcileHost is a host that reconciles one source. Step lets time pass
// until the source is next due and makes one page call; a page the host or
// the provider refuses is not Step's error. Accepted is every Event accepted
// so far, in order.
type ReconcileHost interface {
	Step() error
	Accepted() ([]domain.Event, error)
}

// ReconcileFactory registers an ingress with a fresh host.
type ReconcileFactory func(extension.Source, extension.Ingress) ReconcileHost

type ReconcileCase struct {
	Name  string
	Check func(ReconcileFactory) error
}

// ReconcileCases check that a host gets through a source that changes, stops
// answering or has an item it can't read, while it is being read.
func ReconcileCases() []ReconcileCase {
	return []ReconcileCase{
		{"item_changes_between_pages", reconcileItemChanges},
		{"item_changes_in_every_scan", reconcileAlwaysChanging},
		{"cursor_never_answers_again", reconcileDeadCursor},
		{"item_never_readable", reconcileUnreadItem},
	}
}

func RunReconcile(t *testing.T, factory ReconcileFactory) {
	t.Helper()
	for _, c := range ReconcileCases() {
		t.Run(c.Name, func(t *testing.T) {
			if err := c.Check(factory); err != nil {
				t.Fatal(err)
			}
		})
	}
}

const (
	reconcileFamily = "fixture.changed.v1"
	reconcileAbsent = "core.ingress.absent"
	// reconcileSteps bounds the page calls a host may take to get through.
	// A host may wait out an outage before it gives a cursor up.
	reconcileSteps = 200
)

var reconcileSource = extension.Source{Namespace: "fixture/list", ScopeID: "scope"}

type reconcileItem struct {
	id      string
	version int
}

// offsetList is a source that lists its live items two at a time by offset,
// so a change between two calls moves the later pages, as PagerDuty's does.
type offsetList struct {
	items []reconcileItem
	scans int
	// changes run in turn, one after each first page.
	changes []func(*offsetList)
	// always runs after every first page.
	always func(*offsetList)
	// refuse, when set, answers a call instead of the list.
	refuse func(extension.Scan) error
	// unread is an item the source lists but can't read.
	unread string
}

func (l *offsetList) Spec() extension.IngressSpec {
	return extension.IngressSpec{Families: []extension.EventFamily{{Type: reconcileFamily, ReDerivable: true}}}
}

func (l *offsetList) Push(context.Context, extension.Source, extension.Delivery) (extension.PushResult, error) {
	return extension.PushResult{}, nil
}

func (l *offsetList) Reconcile(_ context.Context, s extension.Scan) (extension.Snapshot, error) {
	if l.refuse != nil {
		if err := l.refuse(s); err != nil {
			return extension.Snapshot{}, err
		}
	}
	offset := 0
	if s.Cursor != "" {
		n, err := strconv.Atoi(s.Cursor)
		if err != nil {
			return extension.Snapshot{}, extension.ErrInvalid
		}
		offset = n
	}
	page := extension.Snapshot{ScanID: s.ScanID, Checkpoint: "read"}
	if page.ScanID == "" {
		l.scans++
		page.ScanID = "scan-" + strconv.Itoa(l.scans)
	}
	end := min(offset+2, len(l.items))
	for _, item := range l.items[min(offset, end):end] {
		if item.id == l.unread {
			page.Unread = append(page.Unread, extension.UnreadItem{ID: item.id, Code: "http_502", Message: "bad gateway"})
			continue
		}
		page.Observations = append(page.Observations, item.observation())
	}
	if end < len(l.items) {
		page.NextCursor = strconv.Itoa(end)
	} else {
		page.Complete = true
	}
	if s.Cursor == "" {
		if len(l.changes) > 0 {
			l.changes[0](l)
			l.changes = l.changes[1:]
		}
		if l.always != nil {
			l.always(l)
		}
	}
	return page, nil
}

func (i reconcileItem) delivery() string { return i.id + "@" + strconv.Itoa(i.version) }

func (i reconcileItem) observation() extension.Observation {
	at := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	return extension.Observation{ID: i.id, Version: strconv.Itoa(i.version), Event: domain.Event{
		ID: domain.ID("fixture-" + i.delivery()), Type: reconcileFamily, Source: reconcileSource.Namespace, DeliveryID: i.delivery(), OccurredAt: at, ReceivedAt: at,
		CorrelationKey: &domain.CorrelationKey{Source: reconcileSource.Namespace, ExternalID: i.id},
	}}
}

// touch gives the first item a new version and moves it to the end, as a
// list ordered by last change does.
func (l *offsetList) touch() {
	first := l.items[0]
	first.version++
	l.items = append(append([]reconcileItem(nil), l.items[1:]...), first)
}

func newOffsetList(ids ...string) *offsetList {
	l := &offsetList{}
	for _, id := range ids {
		l.items = append(l.items, reconcileItem{id, 1})
	}
	return l
}

// reconcileUntil steps the host until it has accepted want.
func reconcileUntil(h ReconcileHost, what string, want func(changed, absent map[string]bool) bool) error {
	for n := 0; n < reconcileSteps; n++ {
		if err := h.Step(); err != nil {
			return err
		}
		changed, absent, err := reconcileAccepted(h)
		if err != nil {
			return err
		}
		if want(changed, absent) {
			return nil
		}
	}
	return fmt.Errorf("source stuck: %s not accepted within %d page calls", what, reconcileSteps)
}

// reconcileAccepted is the changes accepted, by delivery, and the items
// reported absent.
func reconcileAccepted(h ReconcileHost) (changed, absent map[string]bool, err error) {
	events, err := h.Accepted()
	if err != nil {
		return nil, nil, err
	}
	changed, absent = map[string]bool{}, map[string]bool{}
	for _, e := range events {
		if e.Type != reconcileAbsent {
			changed[e.DeliveryID] = true
			continue
		}
		var gone struct {
			Item string `json:"item"`
		}
		if err := json.Unmarshal(e.Data.Data, &gone); err != nil {
			return nil, nil, err
		}
		absent[gone.Item] = true
	}
	return changed, absent, nil
}

// reconcileItemChanges: once every item is known, a changes after the first
// page is read and moves to the last page. That page then has a's new
// version and not c, which moved to the page already read. a's change must
// arrive, and c, still there, must not be reported absent; an item that
// really goes afterwards must be.
func reconcileItemChanges(factory ReconcileFactory) error {
	l := newOffsetList("a", "b", "c", "d")
	h := factory(reconcileSource, l)
	if err := reconcileUntil(h, "the first scan", func(changed, _ map[string]bool) bool { return changed["d@1"] }); err != nil {
		return err
	}
	l.changes = []func(*offsetList){(*offsetList).touch}
	if err := reconcileUntil(h, "an item that changed between pages", func(changed, _ map[string]bool) bool { return changed["a@2"] }); err != nil {
		return err
	}
	if _, absent, err := reconcileAccepted(h); err != nil || len(absent) != 0 {
		return fmt.Errorf("items still in the source reported absent: %v %v", absent, err)
	}
	l.items = l.items[1:] // b goes
	if err := reconcileUntil(h, "an item that went", func(_, absent map[string]bool) bool { return absent["b"] }); err != nil {
		return err
	}
	if _, absent, err := reconcileAccepted(h); err != nil || len(absent) != 1 {
		return fmt.Errorf("items still in the source reported absent: %v %v", absent, err)
	}
	return nil
}

// reconcileAlwaysChanging: a source so busy that every scan overlaps a
// change still has its changes accepted.
func reconcileAlwaysChanging(factory ReconcileFactory) error {
	l := newOffsetList("a", "b", "c", "d")
	l.always = (*offsetList).touch
	h := factory(reconcileSource, l)
	if err := reconcileUntil(h, "every item of a source that keeps changing", func(changed, _ map[string]bool) bool {
		return changed["a@2"] && changed["b@2"] && changed["c@2"] && changed["d@2"]
	}); err != nil {
		return err
	}
	if _, absent, err := reconcileAccepted(h); err != nil || len(absent) != 0 {
		return fmt.Errorf("items still in the source reported absent: %v %v", absent, err)
	}
	return nil
}

// reconcileDeadCursor: a cursor the provider will never answer again (it
// expired, say) costs the scan it belongs to, not the source.
func reconcileDeadCursor(factory ReconcileFactory) error {
	l := newOffsetList("a", "b", "c", "d")
	l.refuse = func(s extension.Scan) error {
		if s.ScanID == "scan-1" && s.Cursor != "" {
			return &extension.OperationError{Code: "cursor_expired", Message: "the cursor has expired"}
		}
		return nil
	}
	return reconcileUntil(factory(reconcileSource, l), "a source whose cursor expired", func(changed, _ map[string]bool) bool {
		return changed["a@1"] && changed["d@1"]
	})
}

// reconcileUnreadItem: an item the provider can't read, on the first page,
// costs the source nothing else: the others' changes arrive, and the item,
// known from before, isn't reported absent. Once it reads again its change
// arrives, and an item that really went is reported.
func reconcileUnreadItem(factory ReconcileFactory) error {
	l := newOffsetList("a", "b", "c", "d")
	h := factory(reconcileSource, l)
	if err := reconcileUntil(h, "the first scan", func(changed, _ map[string]bool) bool { return changed["d@1"] }); err != nil {
		return err
	}
	l.unread = "a"
	l.items[0].version++
	l.items[3].version++
	if err := reconcileUntil(h, "a change beside an item that can't be read", func(changed, _ map[string]bool) bool { return changed["d@2"] }); err != nil {
		return err
	}
	if _, absent, err := reconcileAccepted(h); err != nil || len(absent) != 0 {
		return fmt.Errorf("items still in the source reported absent: %v %v", absent, err)
	}
	l.unread = ""
	l.items = append(l.items[:1:1], l.items[2:]...) // b goes
	if err := reconcileUntil(h, "an item that can be read again", func(changed, absent map[string]bool) bool { return changed["a@2"] && absent["b"] }); err != nil {
		return err
	}
	if _, absent, err := reconcileAccepted(h); err != nil || len(absent) != 1 {
		return fmt.Errorf("items still in the source reported absent: %v %v", absent, err)
	}
	return nil
}
