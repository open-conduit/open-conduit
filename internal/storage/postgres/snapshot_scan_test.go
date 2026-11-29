package postgres

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"testing"
)

// lockstep generates a valid snapshot of rows KV entries on demand, and
// refuses to produce entry i until the reader has handed back all but
// allowance of the entries before it. A verifier that held the rows, or read
// the file whole before acting, would need the generator to run ahead and
// trips it; one that streams never does.
type lockstep struct {
	rows, allowance int
	consumed        *int
	buf             bytes.Buffer
	hash            hash.Hash
	table, emitted  int
	ended           bool
}

var errReadAhead = errors.New("the reader ran ahead of what it had consumed")

func newLockstep(rows, allowance int, consumed *int) *lockstep {
	g := &lockstep{rows: rows, allowance: allowance, consumed: consumed, hash: sha256.New(), table: -1}
	g.line(snapshotHeader{Format: snapshotFormat, Version: snapshotVersion, Schema: SchemaVersion, Records: RecordFormat})
	return g
}

func (g *lockstep) line(v any) {
	b, _ := json.Marshal(v)
	b = append(b, '\n')
	g.hash.Write(b)
	g.buf.Write(b)
}

// fill produces the next piece of the file.
func (g *lockstep) fill() error {
	if g.table >= 0 && snapshotTables[g.table].name == "kv" && g.emitted < g.rows {
		if g.emitted-*g.consumed > g.allowance {
			return errReadAhead
		}
		g.line([]any{"lockstep.kv", base64.StdEncoding.EncodeToString(fmt.Appendf(nil, "k%09d", g.emitted)), base64.StdEncoding.EncodeToString([]byte("v"))})
		g.emitted++
		if g.emitted == g.rows {
			n := g.rows
			g.line(tableEnd{Rows: &n})
		}
		return nil
	}
	g.table++
	if g.table == len(snapshotTables) {
		b, _ := json.Marshal(snapshotEnd{SHA256: hex.EncodeToString(g.hash.Sum(nil))})
		g.buf.Write(append(b, '\n'))
		g.ended = true
		return nil
	}
	t := snapshotTables[g.table]
	names := make([]string, len(t.columns))
	for i, c := range t.columns {
		names[i] = c.name
	}
	g.line(tableHeader{Table: t.name, Columns: names})
	var rows [][]any
	switch t.name {
	case "metadata":
		rows = [][]any{{"record_format", fmt.Sprint(RecordFormat)}, {"schema_version", fmt.Sprint(SchemaVersion)}}
	case "event_sequence":
		rows = [][]any{{1, 0}}
	case "kv":
		return nil
	}
	for _, r := range rows {
		g.line(r)
	}
	n := len(rows)
	g.line(tableEnd{Rows: &n})
	return nil
}

func (g *lockstep) Read(p []byte) (int, error) {
	for g.buf.Len() == 0 {
		if g.ended {
			return 0, io.EOF
		}
		if err := g.fill(); err != nil {
			return 0, err
		}
	}
	return g.buf.Read(p)
}

// Verification holds a bounded window of rows however long the snapshot is:
// it hands back each row before it reads far past it. Restore loads through
// the same scanner, pulled by COPY, and the integrity check and a snapshot's
// read-back verify through it.
func TestVerificationStreams(t *testing.T) {
	const rows, allowance = 200_000, 4_096
	consumed := 0
	versions, err := scanDump(newLockstep(rows, allowance, &consumed), func(t *tableSpec, _ dumpRow, _ any) error {
		if t.name == "kv" {
			consumed++
		}
		return nil
	})
	if err != nil {
		t.Fatalf("a streaming verification of %d rows: %v", rows, err)
	}
	if consumed != rows || versions.Records != RecordFormat {
		t.Fatalf("handed back %d rows at %+v, want %d", consumed, versions, rows)
	}
}

// The control: a reader that takes the file whole before acting needs the
// generator to run ahead, which it refuses.
func TestVerificationStreamsControl(t *testing.T) {
	consumed := 0
	if _, err := io.ReadAll(newLockstep(200_000, 4_096, &consumed)); !errors.Is(err, errReadAhead) {
		t.Fatalf("reading the generated snapshot whole: %v, want %v", err, errReadAhead)
	}
}
