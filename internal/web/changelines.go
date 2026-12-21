package web

import (
	"bytes"
	"encoding/json"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/open-conduit/open-conduit/client"
)

// changeLine is one place in the configuration a change touches and the
// values it adds there and removes: what the operator reads before
// approving, whatever the change's title says it does. The lines come from
// the edits alone and name every value that differs, so nothing a change
// grants is only behind the disclosure that holds the raw edits. Core does
// not pick out which values are grants: an extension's config can grant
// something core knows nothing of.
type changeLine struct {
	Where   string
	Added   []string
	Removed []string
	// Note says what differs when no value does, such as the order of a list.
	Note string
}

// changeLines are the lines of a change's edits, one per place, in the
// order the edits first touch them.
func changeLines(edits []client.CandidateEdit) []changeLine {
	var out []changeLine
	at := map[string]int{}
	line := func(path []string) *changeLine {
		where := placeName(path)
		i, ok := at[where]
		if !ok {
			i = len(out)
			at[where] = i
			out = append(out, changeLine{Where: where})
		}
		return &out[i]
	}
	for _, e := range edits {
		before, okBefore := decoded(e.Before)
		after, okAfter := decoded(e.After)
		path := editPath(e.Pointer, before, after)
		was, is := map[string]*place{}, map[string]*place{}
		if okBefore {
			flatten(path, before, was)
		}
		if okAfter {
			flatten(path, after, is)
		}
		keys := make([]string, 0, len(was)+len(is))
		for k := range is {
			keys = append(keys, k)
		}
		for k := range was {
			if is[k] == nil {
				keys = append(keys, k)
			}
		}
		sort.Strings(keys)
		found := false
		for _, k := range keys {
			a, b := was[k], is[k]
			if a == nil {
				a = &place{path: b.path}
			}
			if b == nil {
				b = &place{path: a.path}
			}
			added, removed := without(b.values, a.values), without(a.values, b.values)
			if len(added) == 0 && len(removed) == 0 {
				continue
			}
			found = true
			l := line(a.path)
			l.Added, l.Removed = append(l.Added, added...), append(l.Removed, removed...)
		}
		if !found {
			// Nothing to list must never read as nothing to approve.
			l := line(path)
			switch {
			case !okBefore && !okAfter:
				l.Note = "removed"
			case bytes.Equal(compactJSON(e.Before), compactJSON(e.After)):
				l.Note = "set to a value that reads the same here"
			default:
				l.Note = "same values in another order"
			}
		}
	}
	return out
}

// place is one place's values: a scalar's one, or a list's.
type place struct {
	path   []string
	values []string
}

// flatten reads v at path as its places: an object's members each on their
// own, a list of scalars as one place, and a list of objects by their id or
// name, which is then not repeated as a value.
func flatten(path []string, v any, out map[string]*place) {
	put := func(path []string, value string) {
		k := strings.Join(path, "\x00")
		if out[k] == nil {
			out[k] = &place{path: slices.Clone(path)}
		}
		out[k].values = append(out[k].values, value)
	}
	switch x := v.(type) {
	case map[string]any:
		key, by := named(x)
		wrote := false
		for k, m := range x {
			if by != "" && k == by && len(path) > 0 && path[len(path)-1] == key {
				continue
			}
			wrote = true
			flatten(append(slices.Clone(path), k), m, out)
		}
		if !wrote {
			put(path, "{}")
		}
	case []any:
		if len(x) == 0 {
			put(path, "[]")
		}
		for i, m := range x {
			switch e := m.(type) {
			case map[string]any:
				key, by := named(e)
				if by == "" {
					key = strconv.Itoa(i)
				}
				flatten(append(slices.Clone(path), key), e, out)
			case []any:
				flatten(append(slices.Clone(path), strconv.Itoa(i)), e, out)
			default:
				put(path, scalar(m))
			}
		}
	default:
		put(path, scalar(v))
	}
}

// named is the id or name an object goes by in a list, and which it is.
func named(m map[string]any) (value, by string) {
	for _, k := range []string{"id", "name"} {
		if s, ok := m[k].(string); ok && s != "" {
			return s, k
		}
	}
	return "", ""
}

// scalar is a value as text: a string as it is, unless that would read as
// another value or as nothing.
func scalar(v any) string {
	s, ok := v.(string)
	if !ok || s == "" || strings.TrimSpace(s) != s || json.Valid([]byte(s)) {
		b, _ := json.Marshal(v)
		return string(b)
	}
	return s
}

// without is the values of a that b lacks, counting repeats.
func without(a, b []string) []string {
	left := map[string]int{}
	for _, v := range b {
		left[v]++
	}
	var out []string
	for _, v := range a {
		if left[v] > 0 {
			left[v]--
			continue
		}
		out = append(out, v)
	}
	return out
}

// editPath is the pointer's path, where a value added to a list goes by its
// own id or name, or, a scalar, is one of the list's values.
func editPath(pointer string, before, after any) []string {
	var path []string
	for _, p := range strings.Split(strings.TrimPrefix(pointer, "/"), "/") {
		path = append(path, strings.ReplaceAll(strings.ReplaceAll(p, "~1", "/"), "~0", "~"))
	}
	last := path[len(path)-1]
	if _, err := strconv.Atoi(last); err != nil && last != "-" || len(path) == 1 {
		return path
	}
	v := after
	if v == nil {
		v = before
	}
	switch x := v.(type) {
	case map[string]any:
		if key, by := named(x); by != "" {
			path[len(path)-1] = key
		}
	case []any:
	default:
		return path[:len(path)-1]
	}
	return path
}

// placeName is a path in words: "scope slack › binding agent › operations".
func placeName(path []string) string {
	var out []string
	for i := 0; i < len(path); i++ {
		word := ""
		switch {
		case i == 0:
			word = map[string]string{"scopes": "scope", "connections": "connection"}[path[0]]
		case i == 2 && path[0] == "scopes":
			word = map[string]string{"bindings": "binding", "routes": "route", "extensions": "extension"}[path[2]]
		}
		if word != "" && i+1 < len(path) {
			i++
			word += " " + path[i]
		} else {
			word = path[i]
		}
		out = append(out, word)
	}
	return strings.Join(out, " › ")
}

// decoded is a JSON value with its numbers as written, or false when there
// is none.
func decoded(raw json.RawMessage) (any, bool) {
	if len(raw) == 0 || string(raw) == "null" {
		return nil, false
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	var v any
	if d.Decode(&v) != nil {
		return string(raw), true
	}
	return v, true
}

func compactJSON(raw json.RawMessage) []byte {
	var b bytes.Buffer
	if json.Compact(&b, raw) != nil {
		return raw
	}
	return b.Bytes()
}
