package postgres

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"hash"
	"io"
	"iter"
	"slices"
	"sort"
	"strings"
)

// snapshotBlock is about how many bytes of a table's rows one entry of its
// index covers, and so what a read of one row reads. A larger one makes the
// index smaller and each lookup slower.
const snapshotBlock = 64 << 10

// snapshotTable reads one table of a verified snapshot from the file. The
// scan holds a table's rows to its primary key's order, so the file is
// already an index of them: what is held in memory is where each block of
// rows starts and the key it starts at, a few bytes for each thousand of the
// file, and not anything for each row.
//
// It isn't safe for concurrent use, as a Tx isn't.
type snapshotTable struct {
	spec *tableSpec
	f    io.ReaderAt
	// key is the primary key's columns, in its order.
	key    []int
	blocks []rowBlock
	// sum is the digest so far of the last block, while the table is indexed.
	sum hash.Hash
	// held is the block last read: rows are mostly read in order.
	held *heldBlock
}

// rowBlock is whole rows that follow each other in the file, and the digest
// of their lines when they were verified.
type rowBlock struct {
	first []any // the first row's key
	at    int64
	n     int
	sum   [sha256.Size]byte
}

// heldBlock is a block read back, its rows decoded as they are asked for.
type heldBlock struct {
	i     int
	lines [][]byte
	rows  []dumpRow
}

func newSnapshotTable(f io.ReaderAt, spec *tableSpec) *snapshotTable {
	t := &snapshotTable{spec: spec, f: f, sum: sha256.New()}
	for _, name := range strings.Split(spec.order, ",") {
		t.key = append(t.key, slices.IndexFunc(spec.columns, func(c column) bool { return c.name == name }))
	}
	return t
}

// add indexes the table's next row. The table can be read once seal is called.
func (t *snapshotTable) add(row dumpRow, line rowLine) {
	last := len(t.blocks) - 1
	if last < 0 || t.blocks[last].n >= snapshotBlock {
		t.seal()
		first := make([]any, len(t.key))
		for i, c := range t.key {
			first[i] = row[c]
		}
		t.blocks = append(t.blocks, rowBlock{first: first, at: line.at})
		t.sum.Reset()
		last++
	}
	t.sum.Write(line.raw)
	t.blocks[last].n += len(line.raw)
}

func (t *snapshotTable) seal() {
	if n := len(t.blocks); n > 0 {
		t.sum.Sum(t.blocks[n-1].sum[:0])
	}
}

// block reads block i back from the file, holding it to the digest it had
// when it was verified, so a file changed since is refused.
func (t *snapshotTable) block(i int) (*heldBlock, error) {
	if t.held != nil && t.held.i == i {
		return t.held, nil
	}
	b := t.blocks[i]
	raw := make([]byte, b.n)
	if _, err := t.f.ReadAt(raw, b.at); err != nil {
		return nil, fmt.Errorf("postgres: reading the snapshot: %w", err)
	}
	if sha256.Sum256(raw) != b.sum {
		return nil, badSnapshot("it changed after it was verified")
	}
	lines := bytes.SplitAfter(bytes.TrimSuffix(raw, []byte("\n")), []byte("\n"))
	t.held = &heldBlock{i: i, lines: lines, rows: make([]dumpRow, len(lines))}
	return t.held, nil
}

func (t *snapshotTable) row(b *heldBlock, i int) (dumpRow, error) {
	if b.rows[i] == nil {
		var raw []json.RawMessage
		if err := strict(b.lines[i], &raw); err != nil {
			return nil, err
		}
		row, err := decodeRow(*t.spec, raw)
		if err != nil {
			return nil, err
		}
		b.rows[i] = row
	}
	return b.rows[i], nil
}

// compare orders a row's key against key, which may be only its first columns.
func (t *snapshotTable) compare(row dumpRow, key []any) int {
	for i, v := range key {
		if c := compareValues(row[t.key[i]], v); c != 0 {
			return c
		}
	}
	return 0
}

// from is the rows whose key is at or past key, in its order: every row, with
// no key. key may be only the key's first columns. A row is the reader's to
// look at and not to change.
func (t *snapshotTable) from(key ...any) iter.Seq2[dumpRow, error] {
	return func(yield func(dumpRow, error) bool) {
		// The first of them may be inside the block before the first that
		// starts at or past key.
		first := max(0, sort.Search(len(t.blocks), func(i int) bool {
			for j, v := range key {
				if c := compareValues(t.blocks[i].first[j], v); c != 0 {
					return c > 0
				}
			}
			return true
		})-1)
		for i := first; i < len(t.blocks); i++ {
			b, err := t.block(i)
			if err != nil {
				yield(nil, err)
				return
			}
			j := 0
			if i == first && len(key) > 0 {
				j = sort.Search(len(b.lines), func(j int) bool {
					if err != nil {
						return true
					}
					var row dumpRow
					row, err = t.row(b, j)
					return err != nil || t.compare(row, key) >= 0
				})
				if err != nil {
					yield(nil, err)
					return
				}
			}
			for ; j < len(b.lines); j++ {
				row, err := t.row(b, j)
				if !yield(row, err) || err != nil {
					return
				}
			}
		}
	}
}

// under is the rows whose key's first columns are key.
func (t *snapshotTable) under(key ...any) iter.Seq2[dumpRow, error] {
	return func(yield func(dumpRow, error) bool) {
		for row, err := range t.from(key...) {
			if err == nil && t.compare(row, key) != 0 || !yield(row, err) {
				return
			}
		}
	}
}

// find is the first row whose key, or its first columns, is key; nil when
// there is none.
func (t *snapshotTable) find(key ...any) (dumpRow, error) {
	for row, err := range t.under(key...) {
		return row, err
	}
	return nil, nil
}
