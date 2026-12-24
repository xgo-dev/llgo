package dag

import (
	"fmt"
	"sync"
	"testing"
)

func TestByteCacheFIFOEvictionReplaceAndBypass(t *testing.T) {
	c := NewByteCache[string, int](100)
	if !c.Put("a", 1, 40) || !c.Put("b", 2, 40) {
		t.Fatal("expected a and b to fit within 100B budget")
	}
	if c.UsedBytes() != 80 || c.Len() != 2 {
		t.Fatalf("UsedBytes=%d Len=%d, want 80/2", c.UsedBytes(), c.Len())
	}

	// Inserting c (30B) evicts oldest ("a") in FIFO order.
	if !c.Put("c", 3, 30) {
		t.Fatal("expected c to store after evicting a")
	}
	if _, ok := c.Get("a"); ok {
		t.Fatal("expected oldest entry a to be evicted")
	}
	if v, ok := c.Get("b"); !ok || v != 2 {
		t.Fatalf("b = (%d, %v), want (2, true)", v, ok)
	}
	if c.UsedBytes() != 70 {
		t.Fatalf("UsedBytes = %d, want 70", c.UsedBytes())
	}

	// Replacing b moves it to tail and updates resident bytes in O(1).
	if !c.Put("b", 22, 50) {
		t.Fatal("expected replacement b to fit")
	}
	if c.UsedBytes() != 80 {
		t.Fatalf("UsedBytes after replace = %d, want 80", c.UsedBytes())
	}
	// Inserting d (40B) now evicts c (now oldest), keeping replaced b.
	if !c.Put("d", 4, 40) {
		t.Fatal("expected d to fit after evicting c")
	}
	if _, ok := c.Get("c"); ok {
		t.Fatal("expected c to be evicted before recently replaced b")
	}
	if v, ok := c.Get("b"); !ok || v != 22 {
		t.Fatalf("replaced b = (%d, %v), want (22, true)", v, ok)
	}

	// Oversized entry bypasses storage and removes any prior entry for the same key.
	if c.Put("b", 999, 101) {
		t.Fatal("oversized entry must bypass storage")
	}
	if _, ok := c.Get("b"); ok {
		t.Fatal("prior entry for oversized replacement must be dropped")
	}

	// Disabled cache (maxBytes <= 0) always bypasses.
	disabled := NewByteCache[string, int](0)
	if disabled.Put("x", 1, 1) || disabled.Len() != 0 {
		t.Fatal("disabled cache must not retain entries")
	}

	// Concurrent stress under -race.
	var wg sync.WaitGroup
	for g := range 8 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := range 200 {
				k := fmt.Sprintf("k-%d-%d", id, i%25)
				c.Put(k, i, int64(10+(i%50)))
				_, _ = c.Get(k)
				if i%17 == 0 {
					c.Delete(k)
				}
			}
		}(g)
	}
	wg.Wait()
	if c.UsedBytes() > c.MaxBytes() || c.UsedBytes() < 0 {
		t.Fatalf("UsedBytes %d out of bounds [0, %d]", c.UsedBytes(), c.MaxBytes())
	}
}
