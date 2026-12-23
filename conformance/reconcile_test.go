package conformance_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/conformance"
	"github.com/open-conduit/open-conduit/conformance/reference"
	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
)

// listHost is a reference host over the diff oracle. Its flags weaken it.
type listHost struct {
	adapter  extension.Ingress
	scan     extension.Scan
	set      reference.ObservationSet
	read     map[string]string // the current generation's items and versions
	failures int
	accepted []domain.Event

	refusesChange   bool // refuses a page whose item changed since an earlier one
	neverRestarts   bool // keeps asking for a page that fails
	alwaysCertifies bool // takes a scan that overlapped a change or left items unread as exhaustive
	refusesUnread   bool // refuses a page with an item that couldn't be read
}

func (h *listHost) Accepted() ([]domain.Event, error) { return h.accepted, nil }

func (h *listHost) restart() {
	h.scan = extension.Scan{Source: h.scan.Source}
	h.set = reference.ObservationSet{Current: h.set.Current}
	h.read, h.failures = map[string]string{}, 0
}

func (h *listHost) fail() {
	if h.failures++; h.failures >= 3 && !h.neverRestarts {
		h.restart()
	}
}

func (h *listHost) Step() error {
	page, err := h.adapter.Reconcile(context.Background(), h.scan)
	if err != nil {
		h.fail()
		return nil
	}
	for _, o := range page.Observations {
		if v, ok := h.read[o.ID]; ok && v != o.Version && h.refusesChange {
			h.fail()
			return nil
		}
	}
	if len(page.Unread) > 0 && h.refusesUnread {
		h.fail()
		return nil
	}
	known := h.set.Current
	changed, absent, err := h.set.Page(page)
	if err != nil {
		h.fail()
		return nil
	}
	h.failures = 0
	for _, o := range page.Observations {
		h.read[o.ID] = o.Version
	}
	h.scan.ScanID, h.scan.Cursor = page.ScanID, page.NextCursor
	if !page.Complete {
		return nil
	}
	if h.alwaysCertifies {
		absent = nil
		for id := range known {
			if _, ok := h.read[id]; !ok {
				absent = append(absent, id)
			}
		}
	}
	h.accepted = append(h.accepted, changed...)
	for _, id := range absent {
		data, _ := json.Marshal(map[string]string{"item": id})
		h.accepted = append(h.accepted, domain.Event{Type: "core.ingress.absent", Data: domain.Payload{Data: data}})
	}
	h.restart()
	return nil
}

func listHosts(weaken func(*listHost)) conformance.ReconcileFactory {
	return func(source extension.Source, adapter extension.Ingress) conformance.ReconcileHost {
		h := &listHost{adapter: adapter, scan: extension.Scan{Source: source}, read: map[string]string{}}
		weaken(h)
		return h
	}
}

func TestReferenceReconcile(t *testing.T) {
	conformance.RunReconcile(t, listHosts(func(*listHost) {}))
}

func TestWeakenedReconcileIsRejected(t *testing.T) {
	for _, tc := range []struct {
		name, diagnostic string
		weaken           func(*listHost)
	}{
		{"item_changes_between_pages", "source stuck: an item that changed between pages", func(h *listHost) { h.refusesChange, h.neverRestarts = true, true }},
		{"item_changes_between_pages", "still in the source reported absent", func(h *listHost) { h.alwaysCertifies = true }},
		// Starting again is not enough for a source that is never still.
		{"item_changes_in_every_scan", "source stuck", func(h *listHost) { h.refusesChange = true }},
		{"cursor_never_answers_again", "source stuck", func(h *listHost) { h.neverRestarts = true }},
		{"item_never_readable", "source stuck: a change beside an item", func(h *listHost) { h.refusesUnread = true }},
		{"item_never_readable", "still in the source reported absent", func(h *listHost) { h.alwaysCertifies = true }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			found := false
			for _, c := range conformance.ReconcileCases() {
				if c.Name != tc.name {
					continue
				}
				found = true
				if err := c.Check(listHosts(tc.weaken)); err == nil || !strings.Contains(err.Error(), tc.diagnostic) {
					t.Fatalf("weakened host not detected: %v", err)
				}
			}
			if !found {
				t.Fatal("negative control did not select a shared case")
			}
		})
	}
}
