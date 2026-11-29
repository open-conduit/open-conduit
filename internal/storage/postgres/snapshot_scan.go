package postgres

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"os"
	"slices"
	"strings"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/storage"
)

// A scanner reads a snapshot one line at a time and verifies it as it goes,
// so what it holds is one line, the previous row of the table it is in, and a
// few counters: never the state. It checks
//
//   - the header, each table's header and columns in order, and each table's
//     row count;
//   - every value's type and nullability, and each table's rows strictly in
//     its primary key's order, which makes those keys unique;
//   - every record decoding as its domain type and agreeing with the columns
//     kept beside it;
//   - what can be carried in constant space across records: every sequence
//     at or below the sequence counter, the audit ledger chaining from its
//     first record, and the correlations and artifact references matching
//     the Work's keys and the attempts' records, each compared as a
//     multiset digest;
//   - the versions in the header against the metadata rows, and at the end
//     the digest over every byte.
//
// The digest is known only at the end, so nothing may act on a row before the
// whole file has verified: Restore verifies first and loads in a second pass,
// inside a transaction a bad digest still rolls back. What needs a set of
// keys (foreign keys, the secondary unique keys, no Event both live and
// retired, a timer's revision against its version) is left to the server,
// which holds the tables' constraints and crossCheck, or to ReadSnapshot's
// index.
type scanner struct {
	r      *bufio.Reader
	hash   hash.Hash
	header snapshotHeader
	table  int  // index into snapshotTables of the table being read
	open   bool // a table's rows are being read
	rows   int
	prev   dumpRow
	v      verifier
	done   bool
	// pos is the bytes read so far, and at and raw the offset and line of
	// the row nextRow last returned.
	pos int64
	at  int64
	raw []byte
}

// verifier is what a scanner carries across rows and tables.
type verifier struct {
	meta               map[string]string
	counter            int64
	counters           int
	keys, correlations multiset
	refs, artifacts    multiset
	auditAfter         uint64
	auditPrev          string
}

// multiset is an order-independent digest of a collection of tuples: two
// collections with the same tuples, the same number of times, have the same
// one.
type multiset struct {
	sum uint64
	n   int64
}

func (m *multiset) add(fields ...string) {
	h := sha256.New()
	for _, f := range fields {
		var n [8]byte
		binary.BigEndian.PutUint64(n[:], uint64(len(f)))
		h.Write(n[:])
		h.Write([]byte(f))
	}
	m.sum += binary.BigEndian.Uint64(h.Sum(nil))
	m.n++
}

func newScanner(in io.Reader) (*scanner, error) {
	s := &scanner{r: bufio.NewReaderSize(in, 1<<16), hash: sha256.New(), table: -1, v: verifier{meta: map[string]string{}}}
	b, err := s.line()
	if err != nil {
		return nil, err
	}
	if err := strict(b, &s.header); err != nil {
		return nil, err
	}
	if s.header.Format != snapshotFormat || s.header.Version != snapshotVersion {
		return nil, badSnapshot("format %q version %d", s.header.Format, s.header.Version)
	}
	if s.header.Schema == 0 || s.header.Records == 0 {
		return nil, badSnapshot("its header names no versions")
	}
	return s, nil
}

// versions is what the header says the state is stored at.
func (s *scanner) versions() storage.StoredVersion {
	return storage.StoredVersion{Schema: s.header.Schema, Records: s.header.Records}
}

// line reads the next line, hashed.
func (s *scanner) line() ([]byte, error) {
	b, err := s.unhashed()
	if err != nil {
		return nil, err
	}
	s.hash.Write(b)
	return b, nil
}

// unhashed reads the next line without hashing it.
func (s *scanner) unhashed() ([]byte, error) {
	b, err := s.r.ReadBytes('\n')
	if errors.Is(err, io.EOF) {
		if len(b) == 0 {
			return nil, badSnapshot("it ends early")
		}
		return nil, badSnapshot("its last line is unterminated")
	}
	s.pos += int64(len(b))
	return b, err
}

func strict(b []byte, v any) error {
	d := json.NewDecoder(bytes.NewReader(b))
	d.DisallowUnknownFields()
	d.UseNumber()
	if err := d.Decode(v); err != nil {
		return badSnapshot("%v", err)
	}
	if d.More() {
		return badSnapshot("a line holds more than one value")
	}
	return nil
}

// nextTable starts the next table, or, after the last, reads the end and
// checks the digest and what is checked across the whole file: nil then.
func (s *scanner) nextTable() (*tableSpec, error) {
	if s.done {
		return nil, nil
	}
	for s.open {
		if _, _, ok, err := s.nextRow(); err != nil {
			return nil, err
		} else if !ok {
			break
		}
	}
	s.table++
	if s.table == len(snapshotTables) {
		return nil, s.finish()
	}
	t := &snapshotTables[s.table]
	b, err := s.line()
	if err != nil {
		return nil, err
	}
	var th tableHeader
	if err := strict(b, &th); err != nil {
		return nil, err
	}
	if th.Table != t.name || len(th.Columns) != len(t.columns) {
		return nil, badSnapshot("table %q where %s was due", th.Table, t.name)
	}
	for i, c := range t.columns {
		if th.Columns[i] != c.name {
			return nil, badSnapshot("%s has column %q where %s was due", t.name, th.Columns[i], c.name)
		}
	}
	s.open, s.rows, s.prev = true, 0, nil
	return t, nil
}

// nextRow reads the current table's next row, verified, with its record
// decoded (nil for a table without one). ok is false at the table's end.
func (s *scanner) nextRow() (row dumpRow, record any, ok bool, err error) {
	if !s.open {
		return nil, nil, false, nil
	}
	t := &snapshotTables[s.table]
	at := s.pos
	b, err := s.line()
	if err != nil {
		return nil, nil, false, err
	}
	if len(b) > 0 && b[0] == '{' {
		var end tableEnd
		if err := strict(b, &end); err != nil {
			return nil, nil, false, err
		}
		if end.Rows == nil || *end.Rows != s.rows {
			return nil, nil, false, badSnapshot("%s has %d rows, and says otherwise", t.name, s.rows)
		}
		s.open = false
		return nil, nil, false, nil
	}
	var raw []json.RawMessage
	if err := strict(b, &raw); err != nil {
		return nil, nil, false, err
	}
	if row, err = decodeRow(*t, raw); err != nil {
		return nil, nil, false, err
	}
	if s.prev != nil && compareKeys(*t, s.prev, row) >= 0 {
		return nil, nil, false, badSnapshot("%s's rows are out of order or repeat a key", t.name)
	}
	if record, err = s.v.row(t.name, row); err != nil {
		return nil, nil, false, err
	}
	s.prev = row
	s.rows++
	s.at, s.raw = at, b
	return row, record, true, nil
}

func (s *scanner) finish() error {
	// The digest line isn't part of what it hashes.
	digest := hex.EncodeToString(s.hash.Sum(nil))
	b, err := s.unhashed()
	if err != nil {
		return err
	}
	var end snapshotEnd
	if err := strict(b, &end); err != nil {
		return err
	}
	s.done = true
	return s.v.finish(s.header, end.SHA256, digest)
}

// compareKeys orders two rows of t by its order columns, as PostgreSQL's
// ORDER BY does over the "C" collation and bytea.
func compareKeys(t tableSpec, a, b dumpRow) int {
	for _, name := range strings.Split(t.order, ",") {
		i := slices.IndexFunc(t.columns, func(c column) bool { return c.name == name })
		if c := compareValues(a[i], b[i]); c != 0 {
			return c
		}
	}
	return 0
}

func compareValues(a, b any) int {
	switch x := a.(type) {
	case string:
		return strings.Compare(x, b.(string))
	case int64:
		y := b.(int64)
		switch {
		case x < y:
			return -1
		case x > y:
			return 1
		}
		return 0
	case []byte:
		return bytes.Compare(x, b.([]byte))
	}
	return 0
}

// row checks one row of a table and what it adds across the file, and
// returns its decoded record.
func (v *verifier) row(table string, r dumpRow) (any, error) {
	mismatch := func(id any) error {
		return badSnapshot("the %s row %v doesn't agree with its record", table, id)
	}
	seq := func(n uint64) error {
		if n == 0 || int64(n) > v.counter {
			return badSnapshot("%s holds sequence %d, past the counter %d", table, n, v.counter)
		}
		return nil
	}
	switch table {
	case "metadata":
		v.meta[r[0].(string)] = r[1].(string)
	case "event_sequence":
		if r[0].(int64) != 1 || r[1].(int64) < 0 {
			return nil, badSnapshot("the sequence counter row is %v", []any(r))
		}
		v.counter = r[1].(int64)
		v.counters++
	case "scopes":
		sc, err := decodeRecord[domain.Scope](table, r[2])
		if err != nil {
			return nil, err
		}
		if string(sc.ID) != r[0] || string(sc.ParentID) != str(r[1]) {
			return nil, mismatch(r[0])
		}
		return sc, nil
	case "works":
		w, err := decodeRecord[domain.Work](table, r[9])
		if err != nil {
			return nil, err
		}
		if string(w.ID) != r[0] || string(w.ScopeID) != r[1] || string(w.ParentID) != str(r[2]) || string(w.State) != r[3] || w.Kind != r[4] ||
			storage.WorkSource(w) != r[5] || w.LatestExecutor != r[6] || w.CreatedAt.UnixNano() != r[7] || w.UpdatedAt.UnixNano() != r[8] {
			return nil, mismatch(r[0])
		}
		for _, k := range w.CorrelationKeys {
			v.keys.add(k.Source, k.ExternalID, string(w.ID))
		}
		return w, nil
	case "correlations":
		v.correlations.add(str(r[0]), str(r[1]), str(r[2]))
	case "events":
		a, err := decodeRecord[domain.AcceptedEvent](table, r[12])
		if err != nil {
			return nil, err
		}
		var ks, kid string
		if k := a.Event.CorrelationKey; k != nil {
			ks, kid = k.Source, k.ExternalID
		}
		if int64(a.Sequence) != r[0] || string(a.Event.ID) != r[1] || a.Event.Source != r[2] || a.Event.DeliveryID != r[3] || a.Event.Type != r[4] ||
			string(a.Event.WorkID) != r[5] || string(a.Event.ExecutionID) != r[6] || ks != str(r[7]) || kid != str(r[8]) ||
			a.Routed != r[9] || string(a.RoutedWorkID) != r[10] || string(a.ScopeID) != r[11] || a.Retired {
			return nil, mismatch(r[1])
		}
		if err := seq(a.Sequence); err != nil {
			return nil, err
		}
		return a, nil
	case "event_tombstones":
		a, err := decodeRecord[domain.AcceptedEvent](table, r[4])
		if err != nil {
			return nil, err
		}
		if string(a.Event.ID) != r[0] || a.Event.Source != r[1] || a.Event.DeliveryID != r[2] || int64(a.Sequence) != r[3] || !a.Retired {
			return nil, mismatch(r[0])
		}
		if err := seq(a.Sequence); err != nil {
			return nil, err
		}
		return a, nil
	case "executions":
		x, err := decodeRecord[domain.Execution](table, r[4])
		if err != nil {
			return nil, err
		}
		if string(x.ID) != r[0] || string(x.WorkID) != r[1] || int64(x.Attempt) != r[2] || x.Attempt == 0 || x.State.Terminal() == r[3] {
			return nil, mismatch(r[0])
		}
		var seen []string
		for _, ref := range x.AllArtifacts() {
			if ref.ID != "" && !slices.Contains(seen, ref.ID) {
				seen = append(seen, ref.ID)
				v.refs.add(ref.ID, string(x.ID))
			}
		}
		return x, nil
	case "execution_artifacts":
		v.artifacts.add(str(r[0]), str(r[1]))
	case "timer_versions":
		if r[1].(int64) <= 0 {
			return nil, badSnapshot("timer %s has version %d", str(r[0]), r[1])
		}
	case "timers":
		tm, err := decodeRecord[domain.Timer](table, r[1])
		if err != nil {
			return nil, err
		}
		if string(tm.ID) != r[0] {
			return nil, mismatch(r[0])
		}
		return tm, nil
	case "waits":
		w, err := decodeRecord[domain.Wait](table, r[4])
		if err != nil {
			return nil, err
		}
		if string(w.ID) != r[0] || string(w.WorkID) != r[1] || string(w.ExecutionID) != r[2] || (w.State == domain.WaitActive) != r[3] {
			return nil, mismatch(r[0])
		}
		return w, nil
	case "kv":
		if str(r[0]) == "" || len(r[1].([]byte)) == 0 {
			return nil, badSnapshot("a KV entry has an empty namespace or key")
		}
	case "audit":
		a, err := decodeRecord[domain.AuditRecord](table, r[1])
		if err != nil {
			return nil, err
		}
		if int64(a.Sequence) != r[0] {
			return nil, mismatch(r[0])
		}
		if v.auditAfter, v.auditPrev, err = domain.VerifyAuditChain(v.auditAfter, v.auditPrev, []domain.AuditRecord{a}); err != nil {
			return nil, badSnapshot("%v", err)
		}
		return a, nil
	case "instance_lease":
		if r[0].(int64) != 1 || str(r[1]) == "" || r[2].(int64) <= 0 {
			return nil, badSnapshot("the instance lease row is %v", []any(r))
		}
	}
	return nil, nil
}

func (v *verifier) finish(h snapshotHeader, said, digest string) error {
	if said != digest {
		return badSnapshot("its digest doesn't match its content")
	}
	records := "1"
	if r, ok := v.meta["record_format"]; ok {
		records = r
	}
	if v.meta["schema_version"] != fmt.Sprint(h.Schema) || records != fmt.Sprint(h.Records) {
		return badSnapshot("its header's versions are not its metadata's")
	}
	if v.counters != 1 {
		return badSnapshot("the sequence counter is missing")
	}
	if v.keys != v.correlations {
		return badSnapshot("the correlations don't match the Work's keys")
	}
	if v.refs != v.artifacts {
		return badSnapshot("the artifact references don't match the attempts' records")
	}
	return nil
}

// rowLine is where a row is in a snapshot: its offset and its line, newline
// included.
type rowLine struct {
	at  int64
	raw []byte
}

// scanDump verifies the snapshot in as a stream, calling each, when set, with
// every row, its record and its line as it is read. each sees rows before the
// digest has been checked, so whatever it does must be undone when scanDump
// fails.
func scanDump(in io.Reader, each func(t *tableSpec, row dumpRow, record any, line rowLine) error) (storage.StoredVersion, error) {
	s, err := newScanner(in)
	if err != nil {
		return storage.StoredVersion{}, err
	}
	for {
		t, err := s.nextTable()
		if err != nil {
			return storage.StoredVersion{}, err
		}
		if t == nil {
			break
		}
		for {
			row, record, ok, err := s.nextRow()
			if err != nil {
				return storage.StoredVersion{}, err
			}
			if !ok {
				break
			}
			if each != nil {
				if err := each(t, row, record, rowLine{at: s.at, raw: s.raw}); err != nil {
					return storage.StoredVersion{}, err
				}
			}
		}
	}
	if _, err := s.r.ReadByte(); !errors.Is(err, io.EOF) {
		return storage.StoredVersion{}, badSnapshot("there is data after its end")
	}
	return s.versions(), nil
}

// verifySnapshot verifies the snapshot at path as a stream, holding none of
// its rows, and returns the versions it is stored at.
func verifySnapshot(path string) (storage.StoredVersion, error) {
	f, err := os.Open(path)
	if err != nil {
		return storage.StoredVersion{}, err
	}
	defer f.Close()
	return scanDump(f, nil)
}
