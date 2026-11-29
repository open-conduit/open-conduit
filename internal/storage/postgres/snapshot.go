package postgres

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/open-conduit/open-conduit/storage"
)

// A snapshot is a logical dump of one schema's rows, read in one REPEATABLE
// READ transaction, so it is one committed state. It is a file of JSON lines,
// self-contained and independent of the server it came from:
//
//	{"format":"open-conduit-postgres-snapshot","version":1,"schema":1,"records":2}
//	{"table":"metadata","columns":["key","value"]}
//	["record_format","2"]
//	...
//	{"rows":3}
//	... every table in snapshotTables' order ...
//	{"sha256":"<hex digest of every byte before this line>"}
//
// Values are JSON strings for text, numbers for integers, booleans, base64
// strings for bytes and RFC 3339 strings for times, and null only where the
// column allows it. A snapshot is verified as a whole before anything acts on
// it: the digest, every table present once in order with its columns, the row
// counts, the versions matching the metadata rows, and every record decoding
// as its domain type (snapshotState). Indexes aren't in it: a restore creates
// them.

const (
	snapshotFormat  = "open-conduit-postgres-snapshot"
	snapshotVersion = 1
)

type kind int

const (
	kText kind = iota
	kInt
	kBool
	kBytes
	kTime
	// kInt4 is an INTEGER column, read and written as kInt is.
	kInt4
)

func (k kind) sqlType() string {
	return [...]string{"text", "bigint", "boolean", "bytea", "timestamp with time zone", "integer"}[k]
}

type column struct {
	name     string
	kind     kind
	nullable bool
}

type tableSpec struct {
	name    string
	columns []column
	// order is the ORDER BY that makes the dump deterministic.
	order string
}

func (t tableSpec) columnList() string {
	names := make([]string, len(t.columns))
	for i, c := range t.columns {
		names[i] = c.name
	}
	return strings.Join(names, ",")
}

// spec builds a table's columns from "name:kind" items, a trailing ? making
// one nullable.
func spec(name, order string, items ...string) tableSpec {
	t := tableSpec{name: name, order: order}
	kinds := map[string]kind{"text": kText, "int": kInt, "int4": kInt4, "bool": kBool, "bytes": kBytes, "time": kTime}
	for _, item := range items {
		n, k, _ := strings.Cut(item, ":")
		c := column{name: n}
		if strings.HasSuffix(k, "?") {
			c.nullable, k = true, strings.TrimSuffix(k, "?")
		}
		c.kind = kinds[k]
		t.columns = append(t.columns, c)
	}
	return t
}

// snapshotTables are every table that holds state, in an order rows can be
// inserted in (parents first), with their columns as the schema makes them.
// writer holds nothing. The integrity check holds the schema to this.
var snapshotTables = []tableSpec{
	spec("metadata", "key", "key:text", "value:text"),
	spec("event_sequence", "id", "id:int4", "last:int"),
	spec("scopes", "id", "id:text", "parent_id:text?", "record:bytes"),
	spec("works", "id", "id:text", "scope_id:text", "parent_id:text?", "state:text", "kind:text", "source:text", "executor:text", "created_at:int", "updated_at:int", "record:bytes"),
	spec("correlations", "source,external_id", "source:text", "external_id:text", "work_id:text"),
	spec("events", "sequence", "sequence:int", "id:text", "source:text", "delivery_id:text", "type:text", "work_id:text", "execution_id:text", "key_source:text?", "key_id:text?", "routed:bool", "routed_work_id:text", "scope_id:text", "record:bytes"),
	spec("event_tombstones", "sequence", "id:text", "source:text", "delivery_id:text", "sequence:int", "record:bytes"),
	spec("executions", "id", "id:text", "work_id:text", "attempt:int", "active:bool", "record:bytes"),
	spec("execution_artifacts", "artifact_id,execution_id", "artifact_id:text", "execution_id:text"),
	spec("timer_versions", "id", "id:text", "revision:int"),
	spec("timers", "id", "id:text", "record:bytes"),
	spec("waits", "id", "id:text", "work_id:text", "execution_id:text", "active:bool", "record:bytes"),
	spec("kv", "namespace,key", "namespace:text", "key:bytes", "value:bytes"),
	spec("audit", "sequence", "sequence:int", "record:bytes"),
	spec("instance_lease", "id", "id:int4", "owner:text", "epoch:int", "expires_at:time?"),
}

type snapshotHeader struct {
	Format  string `json:"format"`
	Version int    `json:"version"`
	Schema  uint32 `json:"schema"`
	Records uint32 `json:"records"`
}

type tableHeader struct {
	Table   string   `json:"table"`
	Columns []string `json:"columns"`
}

type tableEnd struct {
	Rows *int `json:"rows"`
}

type snapshotEnd struct {
	SHA256 string `json:"sha256"`
}

// dumpRow is one row's values: string, int64, bool, []byte, time.Time or nil.
type dumpRow []any

// dump is the parsed content of a snapshot.
type dump struct {
	versions storage.StoredVersion
	rows     map[string][]dumpRow
}

// dumpTo writes the state q reads as a snapshot to w. q is a transaction
// that sees one committed state. A table the state lacks (state from before
// the instance lease) is written empty.
func dumpTo(ctx context.Context, q *sql.Tx, schema string, w io.Writer) error {
	versions, err := storedVersions(ctx, q)
	if err != nil {
		return err
	}
	present := map[string]bool{}
	rows, err := q.QueryContext(ctx, `SELECT tablename FROM pg_tables WHERE schemaname=$1`, schema)
	if err != nil {
		return mapError(err)
	}
	for rows.Next() {
		var name string
		if err = rows.Scan(&name); err != nil {
			rows.Close()
			return mapError(err)
		}
		present[name] = true
	}
	if err = errors.Join(rows.Err(), rows.Close()); err != nil {
		return mapError(err)
	}
	hash := sha256.New()
	out := bufio.NewWriterSize(io.MultiWriter(w, hash), 1<<16)
	line := func(v any) error {
		b, err := json.Marshal(v)
		if err != nil {
			return err
		}
		if _, err = out.Write(b); err != nil {
			return err
		}
		return out.WriteByte('\n')
	}
	if err = line(snapshotHeader{Format: snapshotFormat, Version: snapshotVersion, Schema: versions.Schema, Records: versions.Records}); err != nil {
		return err
	}
	for _, t := range snapshotTables {
		names := make([]string, len(t.columns))
		for i, c := range t.columns {
			names[i] = c.name
		}
		if err = line(tableHeader{Table: t.name, Columns: names}); err != nil {
			return err
		}
		n := 0
		if present[t.name] {
			if n, err = dumpTable(ctx, q, t, line); err != nil {
				return fmt.Errorf("postgres: reading %s: %w", t.name, err)
			}
		}
		if err = line(tableEnd{Rows: &n}); err != nil {
			return err
		}
	}
	if err = out.Flush(); err != nil {
		return err
	}
	b, err := json.Marshal(snapshotEnd{SHA256: hex.EncodeToString(hash.Sum(nil))})
	if err != nil {
		return err
	}
	_, err = w.Write(append(b, '\n'))
	return err
}

func dumpTable(ctx context.Context, q *sql.Tx, t tableSpec, line func(any) error) (int, error) {
	rows, err := q.QueryContext(ctx, "SELECT "+t.columnList()+" FROM "+t.name+" ORDER BY "+t.order)
	if err != nil {
		return 0, mapError(err)
	}
	defer rows.Close()
	n := 0
	dest := make([]any, len(t.columns))
	for rows.Next() {
		for i, c := range t.columns {
			switch c.kind {
			case kText:
				dest[i] = new(sql.NullString)
			case kInt, kInt4:
				dest[i] = new(sql.NullInt64)
			case kBool:
				dest[i] = new(sql.NullBool)
			case kBytes:
				dest[i] = new([]byte)
			case kTime:
				dest[i] = new(sql.NullTime)
			}
		}
		if err = rows.Scan(dest...); err != nil {
			return n, mapError(err)
		}
		values := make([]any, len(t.columns))
		for i := range t.columns {
			switch v := dest[i].(type) {
			case *sql.NullString:
				if v.Valid {
					values[i] = v.String
				}
			case *sql.NullInt64:
				if v.Valid {
					values[i] = v.Int64
				}
			case *sql.NullBool:
				if v.Valid {
					values[i] = v.Bool
				}
			case *[]byte:
				if *v != nil {
					values[i] = base64.StdEncoding.EncodeToString(*v)
				}
			case *sql.NullTime:
				if v.Valid {
					values[i] = v.Time.UTC().Format(time.RFC3339Nano)
				}
			}
		}
		if err = line(values); err != nil {
			return n, err
		}
		n++
	}
	return n, mapError(rows.Err())
}

// errSnapshot is a snapshot that isn't whole or isn't one.
var errSnapshot = errors.New("postgres: not a valid snapshot")

func badSnapshot(format string, args ...any) error {
	return fmt.Errorf("%w: "+format, append([]any{errSnapshot}, args...)...)
}

// readDump reads and verifies the snapshot at path.
func readDump(path string) (*dump, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return parseDump(f)
}

// parseDump reads and verifies a snapshot from in.
func parseDump(in io.Reader) (*dump, error) {
	r := bufio.NewReaderSize(in, 1<<16)
	hash := sha256.New()
	next := func() ([]byte, error) {
		b, err := r.ReadBytes('\n')
		if errors.Is(err, io.EOF) {
			if len(b) == 0 {
				return nil, badSnapshot("it ends early")
			}
			return nil, badSnapshot("its last line is unterminated")
		}
		return b, err
	}
	strict := func(b []byte, v any) error {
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
	b, err := next()
	if err != nil {
		return nil, err
	}
	hash.Write(b)
	var h snapshotHeader
	if err := strict(b, &h); err != nil {
		return nil, err
	}
	if h.Format != snapshotFormat || h.Version != snapshotVersion {
		return nil, badSnapshot("format %q version %d", h.Format, h.Version)
	}
	d := &dump{versions: storage.StoredVersion{Schema: h.Schema, Records: h.Records}, rows: map[string][]dumpRow{}}
	for _, t := range snapshotTables {
		if b, err = next(); err != nil {
			return nil, err
		}
		hash.Write(b)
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
		rows := []dumpRow{}
		for {
			if b, err = next(); err != nil {
				return nil, err
			}
			hash.Write(b)
			if len(b) > 0 && b[0] == '{' {
				var end tableEnd
				if err := strict(b, &end); err != nil {
					return nil, err
				}
				if end.Rows == nil || *end.Rows != len(rows) {
					return nil, badSnapshot("%s has %d rows, and says otherwise", t.name, len(rows))
				}
				break
			}
			var raw []json.RawMessage
			if err := strict(b, &raw); err != nil {
				return nil, err
			}
			v, err := decodeRow(t, raw)
			if err != nil {
				return nil, err
			}
			rows = append(rows, v)
		}
		d.rows[t.name] = rows
	}
	if b, err = next(); err != nil {
		return nil, err
	}
	var end snapshotEnd
	if err := strict(b, &end); err != nil {
		return nil, err
	}
	if end.SHA256 != hex.EncodeToString(hash.Sum(nil)) {
		return nil, badSnapshot("its digest doesn't match its content")
	}
	if _, err := r.ReadByte(); !errors.Is(err, io.EOF) {
		return nil, badSnapshot("there is data after its end")
	}
	meta := map[string]string{}
	for _, v := range d.rows["metadata"] {
		meta[v[0].(string)] = v[1].(string)
	}
	records := "1"
	if v, ok := meta["record_format"]; ok {
		records = v
	}
	if meta["schema_version"] != fmt.Sprint(h.Schema) || records != fmt.Sprint(h.Records) || h.Schema == 0 || h.Records == 0 {
		return nil, badSnapshot("its header's versions are not its metadata's")
	}
	return d, nil
}

func decodeRow(t tableSpec, raw []json.RawMessage) (dumpRow, error) {
	if len(raw) != len(t.columns) {
		return nil, badSnapshot("a row of %s has %d values", t.name, len(raw))
	}
	out := make(dumpRow, len(raw))
	for i, c := range t.columns {
		if string(raw[i]) == "null" {
			if !c.nullable {
				return nil, badSnapshot("%s.%s is null", t.name, c.name)
			}
			continue
		}
		var err error
		switch c.kind {
		case kText:
			var s string
			err = json.Unmarshal(raw[i], &s)
			out[i] = s
		case kInt, kInt4:
			var n json.Number
			d := json.NewDecoder(bytes.NewReader(raw[i]))
			d.UseNumber()
			if err = d.Decode(&n); err == nil {
				out[i], err = n.Int64()
			}
		case kBool:
			var v bool
			err = json.Unmarshal(raw[i], &v)
			out[i] = v
		case kBytes:
			var s string
			if err = json.Unmarshal(raw[i], &s); err == nil {
				out[i], err = base64.StdEncoding.DecodeString(s)
			}
		case kTime:
			var s string
			if err = json.Unmarshal(raw[i], &s); err == nil {
				out[i], err = time.Parse(time.RFC3339Nano, s)
			}
		}
		if err != nil {
			return nil, badSnapshot("%s.%s: %v", t.name, c.name, err)
		}
	}
	return out, nil
}

// publishSnapshot writes a snapshot with write into a private file beside
// path, verifies it by reading it back whole, and publishes it at path only
// if nothing is there (fs.ErrExist otherwise).
func publishSnapshot(path string, write func(io.Writer) error) error {
	if _, err := os.Lstat(path); err == nil {
		return fmt.Errorf("postgres: snapshot %s: %w", path, fs.ErrExist)
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, ".postgres-snapshot-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	if err = f.Chmod(0o600); err == nil {
		if err = write(f); err == nil {
			err = f.Sync()
		}
	}
	if err = errors.Join(err, f.Close()); err != nil {
		return err
	}
	if _, err = readDump(tmp); err != nil {
		return fmt.Errorf("postgres: the snapshot written didn't verify: %w", err)
	}
	if err = os.Link(tmp, path); err != nil {
		return err
	}
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

// snapshot publishes the committed state as a snapshot at path, then calls
// read over the same transaction, so read sees exactly what was copied.
func (s *Store) snapshot(ctx context.Context, path string, read func(storage.Tx) error) error {
	tx, err := s.db.BeginTx(context.WithoutCancel(ctx), &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return mapError(err)
	}
	defer tx.Rollback()
	if err = publishSnapshot(path, func(w io.Writer) error { return dumpTo(ctx, tx, s.loc.schema, w) }); err != nil {
		return err
	}
	if read == nil {
		return nil
	}
	t := &transaction{tx: tx, ctx: ctx, now: time.Now(), live: true}
	defer func() { t.live = false }()
	return read(storage.ReadOnly(t))
}

// Snapshot implements storage.Database.
func (s *Store) Snapshot(ctx context.Context, path string, read func(storage.Tx) error) error {
	return s.snapshot(ctx, path, read)
}
