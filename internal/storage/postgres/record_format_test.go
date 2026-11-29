package postgres

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/domain"
)

var updateRecordFields = flag.Bool("update-record-fields", false, "rewrite testdata/record_fields.txt (needs a RecordFormat bump when the fields changed)")

// storedRecords are the record types the store encodes as JSON.
var storedRecords = []any{domain.Scope{}, domain.Work{}, domain.AcceptedEvent{}, domain.Execution{}, domain.Timer{}, domain.Wait{}, domain.AuditRecord{}}

// recordFields lists every JSON field path of the given types.
func recordFields(values ...any) []string {
	var out []string
	marshaler := reflect.TypeFor[json.Marshaler]()
	var walk func(prefix string, t reflect.Type, seen map[reflect.Type]bool)
	walk = func(prefix string, t reflect.Type, seen map[reflect.Type]bool) {
		for t.Kind() == reflect.Pointer || t.Kind() == reflect.Slice || t.Kind() == reflect.Array || t.Kind() == reflect.Map {
			if t.Kind() == reflect.Slice && t.Elem().Kind() == reflect.Uint8 {
				return
			}
			t = t.Elem()
		}
		if t.Kind() != reflect.Struct || t.Implements(marshaler) || reflect.PointerTo(t).Implements(marshaler) || seen[t] {
			return
		}
		seen[t] = true
		defer delete(seen, t)
		for i := range t.NumField() {
			f := t.Field(i)
			if !f.IsExported() {
				continue
			}
			tag, _, _ := strings.Cut(f.Tag.Get("json"), ",")
			if tag == "-" {
				continue
			}
			if f.Anonymous && tag == "" {
				walk(prefix, f.Type, seen)
				continue
			}
			name := f.Name
			if tag != "" {
				name = tag
			}
			out = append(out, prefix+name+" "+f.Type.Kind().String())
			walk(prefix+name+".", f.Type, seen)
		}
	}
	for _, v := range values {
		t := reflect.TypeOf(v)
		walk(t.Name()+".", t, map[reflect.Type]bool{})
	}
	slices.Sort(out)
	return out
}

// TestRecordFieldsArePinned ties the stored record fields to RecordFormat, so
// a field change can't ship without the bump that stops older binaries
// rewriting the records.
func TestRecordFieldsArePinned(t *testing.T) {
	golden := filepath.Join("testdata", "record_fields.txt")
	got := recordFields(storedRecords...)
	header := fmt.Sprintf("format %d", RecordFormat)
	want := append([]string{header}, got...)
	b, err := os.ReadFile(golden)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(b)), "\n")
	if len(b) > 0 && slices.Equal(lines, want) {
		return
	}
	pinnedHeader := ""
	if len(b) > 0 {
		pinnedHeader = lines[0]
	}
	fieldsChanged := len(b) == 0 || !slices.Equal(lines[1:], got)
	if fieldsChanged && pinnedHeader == header {
		t.Fatalf("the stored record fields changed but RecordFormat is still %d: bump RecordFormat in store.go, then run go test ./internal/storage/postgres -run TestRecordFieldsArePinned -update-record-fields", RecordFormat)
	}
	if !*updateRecordFields {
		t.Fatalf("%s is out of date (pinned %q, now %q): run go test ./internal/storage/postgres -run TestRecordFieldsArePinned -update-record-fields", golden, pinnedHeader, header)
	}
	if err = os.WriteFile(golden, []byte(strings.Join(want, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

// TestRecordFieldsNoticeANewField is the pin's negative control.
func TestRecordFieldsNoticeANewField(t *testing.T) {
	type grown struct {
		domain.Scope
		Added string
	}
	before, after := recordFields(domain.Scope{}), recordFields(grown{})
	for i := range after {
		after[i] = strings.Replace(after[i], "grown.", "Scope.", 1)
	}
	if slices.Equal(before, after) || !slices.Contains(after, "Scope.Added string") {
		t.Fatalf("an added field went unnoticed: %v", after)
	}
}
