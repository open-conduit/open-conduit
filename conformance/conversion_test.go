package conformance_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/conformance"
	"github.com/open-conduit/open-conduit/conformance/reference"
	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/storage"
)

func referenceSide(b storage.Backend) conformance.ConversionSide {
	return conformance.ConversionSide{Backend: b, Location: func(_ *testing.T, dir string) string { return dir }}
}

func TestReferenceConversion(t *testing.T) {
	conformance.RunConversion(t, conformance.ConversionHarness{
		Source: referenceSide(reference.NewBackend()),
		Target: referenceSide(reference.NewBackend()),
	})
}

// rewritten is the reference importer handed the dump as rewrite leaves
// it: an importer that stores something other than what it was given.
type rewritten struct {
	*reference.Backend
	rewrite func([]storage.Record) []storage.Record
}

func (r rewritten) Import(ctx context.Context, destination string, now time.Time, dump storage.Dump) error {
	var records []storage.Record
	if err := dump(func(rec storage.Record) error { records = append(records, rec); return nil }); err != nil {
		return err
	}
	out := r.rewrite(records)
	return r.Backend.Import(ctx, destination, now, func(emit func(storage.Record) error) error {
		for _, rec := range out {
			if err := emit(rec); err != nil {
				return err
			}
		}
		return nil
	})
}

func rewriting(f func([]storage.Record) []storage.Record) storage.Backend {
	return rewritten{reference.NewBackend(), f}
}

// closesGaps does what accepting the Events again through Tx would: the
// tombstones go, the live Events are numbered one after another and the
// counter is set to the last, closing the gaps retirement left.
func closesGaps(rs []storage.Record) []storage.Record {
	var n uint64
	var out []storage.Record
	for _, r := range rs {
		switch {
		case r.Event != nil && r.Event.Retired:
			continue
		case r.Event != nil:
			n++
			e := *r.Event
			e.Sequence = n
			r = storage.Record{Event: &e}
		}
		out = append(out, r)
	}
	c := *out[0].Counters
	c.Sequence = n
	out[0] = storage.Record{Counters: &c}
	return out
}

// resetsRevisions stores every record at revision 1, as a create would.
func resetsRevisions(rs []storage.Record) []storage.Record {
	for i, r := range rs {
		switch {
		case r.Work != nil:
			w := *r.Work
			w.Revision = 1
			rs[i] = storage.Record{Work: &w}
		case r.Execution != nil:
			x := *r.Execution
			x.Revision = 1
			rs[i] = storage.Record{Execution: &x}
		case r.Timer != nil:
			tm := *r.Timer
			tm.Revision = 1
			rs[i] = storage.Record{Timer: &tm}
		}
	}
	return rs
}

// restampsAudit appends the ledger again at the import's time, as
// AppendAudit would: a chain that verifies, but not the source's.
func restampsAudit(rs []storage.Record) []storage.Record {
	var last uint64
	var prev string
	for i, r := range rs {
		if r.Audit != nil {
			sealed, _ := domain.SealAudit(*r.Audit, last, prev, time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC))
			sealed.Hash = sealed.Digest()
			last, prev = sealed.Sequence, sealed.Hash
			rs[i] = storage.Record{Audit: &sealed}
		}
	}
	return rs
}

func dropping(drop func(storage.Record) bool) func([]storage.Record) []storage.Record {
	return func(rs []storage.Record) []storage.Record {
		var out []storage.Record
		for _, r := range rs {
			if !drop(r) {
				out = append(out, r)
			}
		}
		return out
	}
}

func weakenedReference(set func(*reference.Backend)) storage.Backend {
	b := reference.NewBackend()
	set(b)
	return b
}

func TestWeakenedImportersAreRejected(t *testing.T) {
	cases := []struct {
		control, name, diagnostic string
		target                    func() storage.Backend
	}{
		{"closes_sequence_gaps", "converted_state_allocates_above_the_source", "an Event accepted after the import got sequence", func() storage.Backend { return rewriting(closesGaps) }},
		{"closes_sequence_gaps", "converted_state_reads_and_dumps_as_the_source", "differs from the source's restore", func() storage.Backend { return rewriting(closesGaps) }},
		{"resets_revisions", "converted_state_reads_and_dumps_as_the_source", "differs from the source's restore", func() storage.Backend { return rewriting(resetsRevisions) }},
		{"restamps_audit_at", "converted_state_allocates_above_the_source", "the imported audit ledger ends at", func() storage.Backend { return rewriting(restampsAudit) }},
		{"drops_a_kv_namespace", "converted_state_allocates_above_the_source", "the import holds KV namespaces", func() storage.Backend {
			return rewriting(dropping(func(r storage.Record) bool { return r.KV != nil && r.KV.Namespace == "conversion.b" }))
		}},
		{"drops_timer_versions", "converted_state_allocates_above_the_source", "a Timer made again after the import got revision", func() storage.Backend {
			return rewriting(dropping(func(r storage.Record) bool { return r.TimerVersion != nil }))
		}},
		{"leaves_a_lease_live", "converted_state_allocates_above_the_source", "the imported Execution lease: lease still held", func() storage.Backend {
			return weakenedReference(func(b *reference.Backend) { b.KeepsLeases = true })
		}},
		{"writes_into_a_non_empty_target", "import_refuses_existing_state", "import over existing state", func() storage.Backend {
			return weakenedReference(func(b *reference.Backend) { b.Overwrites = true })
		}},
		{"leaves_partial_rows", "failed_import_leaves_nothing", "after a dump failed part way: the refused import left state", func() storage.Backend {
			return weakenedReference(func(b *reference.Backend) { b.Piecemeal = true })
		}},
		{"stores_what_it_cannot_read_back", "import_refuses_text_it_cannot_store_before_writing", "reading it", func() storage.Backend {
			return rewriting(dropping(func(r storage.Record) bool { return r.Work != nil && !r.HoldsValidText() }))
		}},
	}
	for _, negative := range cases {
		t.Run(negative.control+"/"+negative.name, func(t *testing.T) {
			for _, c := range conformance.ConversionCases() {
				if c.Name != negative.name {
					continue
				}
				err := c.Check(t, conformance.ConversionHarness{Source: referenceSide(reference.NewBackend()), Target: referenceSide(negative.target())})
				if err == nil || !strings.Contains(err.Error(), negative.diagnostic) {
					t.Fatalf("wanted conformance rejection containing %q, got %v", negative.diagnostic, err)
				}
				t.Logf("weakened importer rejected: %v", err)
				return
			}
			t.Fatal("negative control did not select a real conformance case")
		})
	}
}
