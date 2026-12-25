package github

import (
	"runtime"
	"strconv"
	"testing"
)

// The answers kept for conditional requests stay within both bounds, and
// one kept again counts once.
func TestConditionalCacheIsBounded(t *testing.T) {
	client := newTransport(nil, "api.github.com", nil, nil)
	defer runtime.KeepAlive(client) // its room goes with it
	tr := client.budgets.kept
	keep := func(key string, size int) { tr.store(&cached{key: key, body: make([]byte, size)}) }
	third := cacheBytes/3 - 1<<10
	for _, key := range []string{"a", "b", "c", "a"} {
		keep(key, third)
	}
	if tr.bytes != 3*third || tr.order.Len() != 3 {
		t.Fatalf("%d bytes in %d answers", tr.bytes, tr.order.Len())
	}
	keep("d", third)
	for key, want := range map[string]bool{"a": true, "b": false, "c": true, "d": true} {
		if got := tr.lookup(key) != nil; got != want {
			t.Errorf("%s kept: %v, want %v", key, got, want)
		}
	}
	for i := range cacheSize + 1 {
		keep(strconv.Itoa(i), 1)
	}
	if tr.order.Len() != cacheSize || tr.bytes != cacheSize || len(tr.cache) != cacheSize {
		t.Fatalf("%d bytes in %d answers", tr.bytes, tr.order.Len())
	}
}
