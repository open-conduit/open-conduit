package github

import (
	"strings"
	"testing"
)

// The answers kept stay within the bound, dropping the least recently used,
// and one larger than the bound isn't kept at all.
func TestLRUIsBounded(t *testing.T) {
	c := lru[diffKey, pullDiff]{max: maxDiffCache}
	key := func(n int) diffKey { return diffKey{repo: "octo/widgets", number: n} }
	diff := func(size int) pullDiff { return pullDiff{files: []rawFile{{Patch: strings.Repeat("x", size)}}} }
	third := maxDiffCache/3 - 1<<10
	for n := 1; n <= 3; n++ {
		c.put(key(n), diff(third))
	}
	if _, ok := c.get(key(1)); !ok {
		t.Fatal("the first diff was dropped with room for it")
	}
	c.put(key(4), diff(third))
	for n, want := range map[int]bool{1: true, 2: false, 3: true, 4: true} {
		if _, ok := c.get(key(n)); ok != want {
			t.Errorf("diff %d kept: %v, want %v", n, ok, want)
		}
	}
	c.put(key(5), diff(maxDiffCache+1))
	if _, ok := c.get(key(5)); ok || c.size > maxDiffCache || len(c.order) != len(c.kept) {
		t.Fatalf("size %d, %d ordered, %d kept", c.size, len(c.order), len(c.kept))
	}
}
