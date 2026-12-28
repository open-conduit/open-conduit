package storage_test

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/storage"
)

type task struct {
	Left bool `json:"left"`
}

var tasks = storage.Unfinished[task]{Namespace: "ns", Prefix: "task/", Is: func(t task) bool { return t.Left }}

// tasksOf runs fn in a transaction, and then gives the keys List finds.
func tasksOf(t *testing.T, s storage.Store, fn func(storage.Tx) error) []string {
	t.Helper()
	keys := []string{}
	if err := s.Transact(context.Background(), storage.Guard{}, func(tx storage.Tx) error {
		if fn != nil {
			if err := fn(tx); err != nil {
				return err
			}
		}
		rows, err := tasks.List(tx)
		for _, r := range rows {
			if !r.Record.Left {
				t.Errorf("%s is finished", r.Key)
			}
			keys = append(keys, r.Key)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return keys
}

// The unfinished records are found before and after Build, whichever way a
// record came to be so: kept before there was an index, put, finished, deleted,
// or finished by a write that goes round Put.
func TestUnfinished(t *testing.T) {
	ctx := context.Background()
	s := &kvStore{kv: map[string]string{}}
	want := map[string]bool{}
	for i := range 240 { // more than one transaction indexes
		key := fmt.Sprintf("task/%03d", i)
		s.kv["ns/"+key] = fmt.Sprintf(`{"left":%t}`, i%2 == 0)
		if i%2 == 0 {
			want[key] = true
		}
	}
	s.kv["ns/task/bad"], s.kv["ns/other/1"] = "not a task", `{"left":true}`
	is := func(when string, fn func(storage.Tx) error) {
		t.Helper()
		if got := tasksOf(t, s, fn); !reflect.DeepEqual(got, slices.Sorted(maps.Keys(want))) {
			t.Fatalf("%s: %d found, want %d: %q", when, len(got), len(want), got)
		}
	}
	is("before it is built", nil)
	want["task/new"] = true
	is("put before it is built", func(tx storage.Tx) error { return tasks.Put(tx, "task/new", task{Left: true}) })
	for range 2 {
		if err := tasks.Build(ctx, s, time.Now); err != nil {
			t.Fatal(err)
		}
		is("built", nil)
	}
	want["task/001"] = true
	delete(want, "task/000")
	delete(want, "task/002")
	is("put and deleted", func(tx storage.Tx) error {
		return errors.Join(tasks.Put(tx, "task/001", task{Left: true}), tasks.Put(tx, "task/000", task{}), tasks.Delete(tx, "task/002"))
	})
	delete(want, "task/004")
	if err := storage.EditJSON(ctx, s, time.Now, "ns", "task/", func(key string, r *task) bool {
		r.Left = r.Left && key != "task/004"
		return key == "task/004"
	}); err != nil {
		t.Fatal(err)
	}
	is("finished round Put", nil)
	if entry, ok := s.kv["ns/unfinished/task/004"]; ok {
		t.Fatalf("the entry of a finished record stays: %s", entry)
	}
	if s.most > 50 {
		t.Fatalf("a transaction wrote %d records", s.most)
	}
}
