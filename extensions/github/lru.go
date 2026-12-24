package github

import (
	"slices"
	"sync"
)

// sized is what an lru keeps: it says roughly how many bytes it takes.
type sized interface{ size() int }

// lru keeps the answers last read that never change (what a commit holds,
// what changed between two), up to max bytes, so reading one a page at a
// time asks GitHub for it once. It only saves requests: an answer it has
// dropped is read again. The caller checks that the Work may read the
// repository before asking it.
type lru[K comparable, V sized] struct {
	max int

	mu    sync.Mutex
	size  int
	order []K // least recently used first
	kept  map[K]V
}

func (c *lru[K, V]) get(k K) (V, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	v, ok := c.kept[k]
	if ok {
		c.drop(k)
		c.order = append(c.order, k)
	}
	return v, ok
}

func (c *lru[K, V]) put(k K, v V) {
	c.mu.Lock()
	defer c.mu.Unlock()
	size := v.size()
	if _, ok := c.kept[k]; ok || size > c.max {
		return
	}
	for len(c.order) > 0 && c.size+size > c.max {
		old := c.order[0]
		c.size -= c.kept[old].size()
		delete(c.kept, old)
		c.drop(old)
	}
	if c.kept == nil {
		c.kept = map[K]V{}
	}
	c.kept[k], c.size, c.order = v, c.size+size, append(c.order, k)
}

func (c *lru[K, V]) drop(k K) {
	c.order = slices.DeleteFunc(c.order, func(o K) bool { return o == k })
}
