package ipa

import (
	"crypto/sha256"
	"encoding/binary"
	"maps"
	"slices"
	"sync"

	"github.com/xgo-dev/llgo/internal/goir"
)

// PlanOptions identifies the entry variant and requested safe-stdlib policy.
// Analyze may retain all functions only after resolving every external or
// bodyless reference in a selected reachable standard library package.
type PlanOptions struct {
	EntryID             string
	KeepAllSafeStd      []string
	PluginHostOpenWorld bool // Host loads dynamic plugins; preserves all method tables & disables closed-world devirt/nosuspend on open slots
	BuildConfigSalt     [32]byte
}

// PlanKey runs from L2 index records, before loading summaries. Dependency
// keys are resolved graph IDs (including test variants). Input digests come
// from RawSummary.Digest. The build salt covers compiler and analysis schema.
func PlanKey(deps map[string][32]byte, entry [32]byte, opts PlanOptions) [32]byte {
	keep := slices.Clone(opts.KeepAllSafeStd)
	slices.Sort(keep)
	keep = slices.Compact(keep)
	h := sha256.New()
	h.Write([]byte("llgo-ipa-plan-v1\x00"))
	h.Write(opts.BuildConfigSalt[:])
	if opts.PluginHostOpenWorld {
		h.Write([]byte{1})
	} else {
		h.Write([]byte{0})
	}
	h.Write(entry[:])
	writeCount := func(n int) {
		var buf [8]byte
		binary.LittleEndian.PutUint64(buf[:], uint64(n))
		h.Write(buf[:])
	}
	writeString := func(s string) {
		writeCount(len(s))
		h.Write([]byte(s))
	}
	writeString(opts.EntryID)
	writeCount(len(keep))
	for _, id := range keep {
		writeString(id)
	}
	writeCount(len(deps))
	for _, id := range slices.Sorted(maps.Keys(deps)) {
		writeString(id)
		digest := deps[id]
		h.Write(digest[:])
	}
	return [32]byte(h.Sum(nil))
}

// PkgFacts records the decisions actually consumed when emitting a package.
// PrunedInitStmts are ascending indices into its canonical init statement list.
type PkgFacts struct {
	Reachable, ReachableInit, InitPure, KeepAllSafeStd bool
	PrunedInitStmts                                    []uint32
	// InitCalls lists foreign initializers called by this package, in emission order.
	InitCalls []string
}

// ProgramCaps controls method-table emission and tiered runtime startup.
type ProgramCaps struct {
	UsesReflect, UsesDynamicIfaceAssert, PluginHostOpenWorld bool
	RuntimeInitFlags                                         goir.RuntimeInitFlags
}

func (c ProgramCaps) NeedsAllMethodTables() bool {
	return c.UsesReflect || c.UsesDynamicIfaceAssert || c.PluginHostOpenWorld
}

func (c *ProgramCaps) include(u goir.ReachUses) {
	c.UsesReflect = c.UsesReflect || u.UsesReflect
	c.UsesDynamicIfaceAssert = c.UsesDynamicIfaceAssert || u.UsesDynamicIfaceAssert
	c.RuntimeInitFlags |= u.RuntimeInit
}

func (p *ProgramFacts) ProgramCaps() ProgramCaps { return p.caps }

// PkgFacts returns an isolated copy of the package's pruning decisions.
func (p *ProgramFacts) PkgFacts(path string) (PkgFacts, bool) {
	facts, ok := p.packages[path]
	facts.PrunedInitStmts = slices.Clone(facts.PrunedInitStmts)
	facts.InitCalls = slices.Clone(facts.InitCalls)
	return facts, ok
}

// EstimatedBytes returns a deterministic resident memory estimate in bytes for
// p, used by PlanCache for byte-bounded FIFO admission. Safe for concurrent
// calls on frozen ProgramFacts snapshots.
func (p *ProgramFacts) EstimatedBytes() int64 {
	if p == nil {
		return 0
	}
	var n int64 = 256
	for k, pk := range p.packages {
		n += 64 + int64(len(k)) + int64(len(pk.PrunedInitStmts))*4
		for _, sym := range pk.InitCalls {
			n += 16 + int64(len(sym))
		}
	}
	for k, ff := range p.funcs {
		n += 96 + int64(len(k)) + int64(len(ff.escape.retSlotParamMasks))*8
	}
	for k, sf := range p.ifaceSlots {
		n += 112 + int64(len(k)) + int64(len(sf.monoTarget)) +
			int64(len(sf.biTargets[0])) + int64(len(sf.biTargets[1])) +
			int64(len(sf.escape.retSlotParamMasks))*8
	}
	for k, tgt := range p.factoryMethods {
		n += 80 + int64(len(k.CallSym)) + int64(len(k.SlotKey)) + int64(len(tgt))
	}
	for k, inl := range p.inlineSummaries {
		n += 160 + int64(len(k)) + int64(len(inl.Sym)) + int64(len(inl.FactoryReturnType)) +
			int64(len(inl.Escape.RetSlotParamMasks))*8
		for _, s := range inl.DataRefs {
			n += 16 + int64(len(s))
		}
		for _, s := range inl.DirectCalls {
			n += 16 + int64(len(s))
		}
		for _, s := range inl.IfaceCallSlots {
			n += 16 + int64(len(s))
		}
	}
	for k := range p.pkgSliceHash {
		n += 64 + int64(len(k))
	}
	return n
}

type planCacheEntry struct {
	facts *ProgramFacts
	size  int64
	seq   uint64
}

type planQueueItem struct {
	key [32]byte
	seq uint64
}

// PlanCache is a concurrency-safe, byte-bounded FIFO cache mapping PlanKey
// digests to frozen *ProgramFacts snapshots. Entries whose estimated resident
// size exceeds maxBytes bypass storage without evicting existing entries.
type PlanCache struct {
	mu       sync.Mutex
	maxBytes int64
	curBytes int64
	nextSeq  uint64
	entries  map[[32]byte]planCacheEntry
	queue    []planQueueItem
	head     int
}

// NewPlanCache returns a FIFO plan cache bounded by maxBytes.
// A non-positive maxBytes disables caching.
func NewPlanCache(maxBytes int64) *PlanCache {
	return &PlanCache{maxBytes: maxBytes}
}

// Get returns the cached frozen ProgramFacts for key, if present.
func (c *PlanCache) Get(key [32]byte) (*ProgramFacts, bool) {
	if c == nil || c.maxBytes <= 0 {
		return nil, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.entries[key]
	if !ok {
		return nil, false
	}
	return e.facts, true
}

// Put stores facts under key when its estimated size fits within the cache
// budget, evicting oldest entries in FIFO order as needed. Returns true if
// stored, or false if caching is disabled, facts is nil, or the entry exceeds
// maxBytes (bypassing storage).
func (c *PlanCache) Put(key [32]byte, facts *ProgramFacts) bool {
	if c == nil || c.maxBytes <= 0 || facts == nil {
		return false
	}
	size := facts.EstimatedBytes()
	if size <= 0 {
		size = 1
	}
	if size > c.maxBytes {
		return false
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries == nil {
		c.entries = make(map[[32]byte]planCacheEntry)
	}
	if prev, ok := c.entries[key]; ok {
		c.curBytes -= prev.size
		delete(c.entries, key)
	}
	for c.curBytes+size > c.maxBytes && c.head < len(c.queue) {
		item := c.queue[c.head]
		c.head++
		if e, ok := c.entries[item.key]; ok && e.seq == item.seq {
			delete(c.entries, item.key)
			c.curBytes -= e.size
		}
	}
	c.nextSeq++
	seq := c.nextSeq
	c.entries[key] = planCacheEntry{facts: facts, size: size, seq: seq}
	c.curBytes += size
	c.queue = append(c.queue, planQueueItem{key: key, seq: seq})
	if c.head > 64 && c.head*2 >= len(c.queue) {
		rem := copy(c.queue, c.queue[c.head:])
		clear(c.queue[rem:])
		c.queue = c.queue[:rem]
		c.head = 0
	}
	return true
}

// Len reports the number of currently cached plans.
func (c *PlanCache) Len() int {
	if c == nil {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.entries)
}

// Bytes reports the current estimated resident bytes stored in the cache.
func (c *PlanCache) Bytes() int64 {
	if c == nil {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.curBytes
}
