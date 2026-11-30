package storage

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
)

func TestRecordKindIsExactlyOne(t *testing.T) {
	if k := (Record{Work: &domain.Work{}}).Kind(); k != RecordWork {
		t.Fatalf("a Work record is %v", k)
	}
	if k := (Record{}).Kind(); k != RecordNone {
		t.Fatalf("an empty record is %v", k)
	}
	if k := (Record{Work: &domain.Work{}, Scope: &domain.Scope{}}).Kind(); k != RecordNone {
		t.Fatalf("a record holding two kinds is %v", k)
	}
}

func TestDumpCheckerHoldsDumpOrder(t *testing.T) {
	counters := Record{Counters: &Counters{Sequence: 3}}
	work := func(id domain.ID) Record { return Record{Work: &domain.Work{ID: id}} }
	ev := func(seq uint64) Record { return Record{Event: &domain.AcceptedEvent{Sequence: seq}} }
	kv := func(ns, key string) Record { return Record{KV: &KVRecord{Namespace: ns, Key: key}} }
	child := func(id, parent domain.ID) Record { return Record{Work: &domain.Work{ID: id, ParentID: parent}} }
	scope := func(id, parent domain.ID) Record { return Record{Scope: &domain.Scope{ID: id, ParentID: parent}} }
	good := []Record{
		counters, scope("s", ""), scope("z", ""), scope("a", "z"),
		work("b"), work("z"), child("a", "z"), child("c", "z"), child("b-1", "a"),
		ev(1), ev(3),
		{TimerVersion: &TimerVersion{ID: "t"}}, {Timer: &domain.Timer{ID: "t"}},
		kv("a", "z"), kv("b", "a"), {Audit: &domain.AuditRecord{Sequence: 1}},
	}
	var c DumpChecker
	for _, r := range good {
		if err := c.Check(r); err != nil {
			t.Fatalf("%s: %v", r, err)
		}
	}
	if err := c.Done(); err != nil || c.Records() != len(good) {
		t.Fatalf("done after %d records: %v", c.Records(), err)
	}
	for name, rs := range map[string][]Record{
		"no counters first":    {work("a")},
		"counters twice":       {counters, counters},
		"a repeated ID":        {counters, work("a"), work("a")},
		"IDs out of order":     {counters, work("b"), work("a")},
		"kinds out of order":   {counters, ev(1), work("a")},
		"an event above":       {counters, ev(4)},
		"kv keys out of order": {counters, kv("a", "b"), kv("a", "a")},
		"no kind":              {counters, {}},
	} {
		var c DumpChecker
		var err error
		for _, r := range rs {
			if err = c.Check(r); err != nil {
				break
			}
		}
		if !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: got %v, want ErrInvalid", name, err)
		}
	}
	var empty DumpChecker
	if err := empty.Done(); !errors.Is(err, ErrInvalid) {
		t.Fatalf("an empty dump: got %v, want ErrInvalid", err)
	}
}

func TestRecordHoldsValidText(t *testing.T) {
	for _, r := range []Record{
		{Work: &domain.Work{ID: "w\x00"}},
		{Event: &domain.AcceptedEvent{Event: domain.Event{ID: "e"}, Disposition: "\xff"}},
		{KV: &KVRecord{Namespace: "n\x00"}},
		{TimerVersion: &TimerVersion{ID: "\xff"}},
	} {
		if r.HoldsValidText() {
			t.Errorf("%s holds valid text", r)
		}
	}
	// KV keys and audit records may hold any bytes.
	for _, r := range []Record{
		{KV: &KVRecord{Namespace: "n", Key: "\x00\xff"}},
		{Audit: &domain.AuditRecord{Action: "\x00"}},
		{Work: &domain.Work{ID: "w"}},
	} {
		if !r.HoldsValidText() {
			t.Errorf("%s does not hold valid text", r)
		}
	}
}

type plainBackend struct{ Backend }

type dumpingBackend struct{ Backend }

func (dumpingBackend) Dump(context.Context, string, time.Time, func(Record) error) error { return nil }

type importingBackend struct{ Backend }

func (importingBackend) Import(context.Context, string, time.Time, Dump) error { return nil }

var registerConverters sync.Once

func TestConverterNeedsBothContracts(t *testing.T) {
	registerConverters.Do(func() {
		RegisterBackend("convert-test-plain", plainBackend{})
		RegisterBackend("convert-test-dumper", dumpingBackend{})
		RegisterBackend("convert-test-importer", importingBackend{})
	})
	if _, _, err := Converter("convert-test-dumper", "convert-test-importer"); err != nil {
		t.Fatalf("a dumper to an importer: %v", err)
	}
	for _, c := range []struct{ source, target, want string }{
		{"convert-test-plain", "convert-test-importer", "convert-test-plain backend can't dump"},
		{"convert-test-dumper", "convert-test-plain", "convert-test-plain backend can't import"},
		{"convert-test-missing", "convert-test-importer", `no backend "convert-test-missing"`},
		{"convert-test-dumper", "convert-test-missing", `no backend "convert-test-missing"`},
	} {
		_, _, err := Converter(c.source, c.target)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s to %s: got %v, want %q", c.source, c.target, err, c.want)
		}
	}
}
