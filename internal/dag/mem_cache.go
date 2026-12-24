package dag

import "sync"

type fifoNode[K comparable, V any] struct {
	key        K
	val        V
	sizeBytes  int64
	prev, next *fifoNode[K, V]
}

// ByteCache is a thread-safe bounded FIFO in-memory cache with O(1) lookup,
// replacement, and eviction (backing the 256 MiB L1/L2 package cache and the
// 64 MiB IPA plan cache described in Proposal 07). Entries larger than MaxBytes
// (or any entry when MaxBytes <= 0) bypass storage cleanly.
type ByteCache[K comparable, V any] struct {
	mu       sync.Mutex
	maxBytes int64
	used     int64
	entries  map[K]*fifoNode[K, V]
	head     *fifoNode[K, V] // Oldest entry (evicted first)
	tail     *fifoNode[K, V] // Newest entry
}

// NewByteCache creates a bounded FIFO cache holding at most maxBytes.
// A non-positive maxBytes disables caching.
func NewByteCache[K comparable, V any](maxBytes int64) *ByteCache[K, V] {
	return &ByteCache[K, V]{
		maxBytes: maxBytes,
		entries:  make(map[K]*fifoNode[K, V]),
	}
}

func (c *ByteCache[K, V]) MaxBytes() int64 {
	if c == nil {
		return 0
	}
	return c.maxBytes
}

func (c *ByteCache[K, V]) UsedBytes() int64 {
	if c == nil {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.used
}

func (c *ByteCache[K, V]) Len() int {
	if c == nil {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.entries)
}

func (c *ByteCache[K, V]) Get(key K) (V, bool) {
	var zero V
	if c == nil {
		return zero, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if n, ok := c.entries[key]; ok {
		return n.val, true
	}
	return zero, false
}

// Put inserts or replaces key with an estimated resident footprint of sizeBytes.
// Returns true if the entry was stored, or false if the cache is disabled or
// sizeBytes exceeds MaxBytes (oversized bypass; any prior entry for key is removed).
func (c *ByteCache[K, V]) Put(key K, val V, sizeBytes int64) bool {
	if c == nil || c.maxBytes <= 0 {
		return false
	}
	sizeBytes = max(sizeBytes, 0)
	c.mu.Lock()
	defer c.mu.Unlock()

	if old, ok := c.entries[key]; ok {
		c.unlinkLocked(old)
		delete(c.entries, key)
		c.used -= old.sizeBytes
	}
	if sizeBytes > c.maxBytes {
		return false
	}
	for c.head != nil && c.used+sizeBytes > c.maxBytes {
		evict := c.head
		c.unlinkLocked(evict)
		delete(c.entries, evict.key)
		c.used -= evict.sizeBytes
	}
	node := &fifoNode[K, V]{
		key:       key,
		val:       val,
		sizeBytes: sizeBytes,
	}
	c.appendLocked(node)
	c.entries[key] = node
	c.used += sizeBytes
	return true
}

func (c *ByteCache[K, V]) Delete(key K) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if old, ok := c.entries[key]; ok {
		c.unlinkLocked(old)
		delete(c.entries, key)
		c.used -= old.sizeBytes
	}
}

func (c *ByteCache[K, V]) Clear() {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	clear(c.entries)
	c.head = nil
	c.tail = nil
	c.used = 0
}

func (c *ByteCache[K, V]) appendLocked(n *fifoNode[K, V]) {
	n.prev = c.tail
	n.next = nil
	if c.tail != nil {
		c.tail.next = n
	} else {
		c.head = n
	}
	c.tail = n
}

func (c *ByteCache[K, V]) unlinkLocked(n *fifoNode[K, V]) {
	if n.prev != nil {
		n.prev.next = n.next
	} else {
		c.head = n.next
	}
	if n.next != nil {
		n.next.prev = n.prev
	} else {
		c.tail = n.prev
	}
	n.prev = nil
	n.next = nil
}
