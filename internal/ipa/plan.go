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
	EnableLoopPreempt   bool // Enable cooperative loop-backedge preemption analysis & lowering when UsesGoSpawn, C callbacks, or open-world plugins are reachable
	NeedPCLNBackground  bool // Entry startup spawns background external PCLN preloader (PCLNExternal + PCLNLoadBackground)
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
	h.Write([]byte("llgo-ipa-plan-v5\x00"))
	h.Write(opts.BuildConfigSalt[:])
	if opts.PluginHostOpenWorld {
		h.Write([]byte{1})
	} else {
		h.Write([]byte{0})
	}
	if opts.EnableLoopPreempt {
		h.Write([]byte{1})
	} else {
		h.Write([]byte{0})
	}
	if opts.NeedPCLNBackground {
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

// ProgramCaps controls 3-level IPA reachability and tiered runtime startup:
//   - Level 1 (MethodMetadataObservable): concrete UncommonType method
//     metadata (Mcount, Xcount, Name, Mtyp) is observable (e.g. NumMethod),
//     without forcing uncalled method bodies to remain callable.
//   - Level 2 (NeedsAllMethodTables): arbitrary concrete method bodies may be
//     invoked dynamically (Method / MethodByName / Methods / unbounded dynamic
//     interface assert / open-world plugin host).
type ProgramCaps struct {
	UsesReflect, UsesMethodMetadata, UsesDynamicIfaceAssert, PluginHostOpenWorld bool
	UnboundedDynamicIfaceAssert, UsesDynamicIfaceMethod                          bool
	NeedsTypeLinks, UsesStructOf, UsesDirectTypeLinks, UsesReflectTypeSynth      bool
	RuntimeInitFlags                                                             goir.RuntimeInitFlags
}

func (c ProgramCaps) NeedsAllMethodTables() bool {
	return c.UsesReflect || c.UnboundedDynamicIfaceAssert || c.PluginHostOpenWorld || c.UsesDynamicIfaceMethod
}

// MethodMetadataObservable reports Level 1 IPA reachability: whether concrete
// UncommonType method metadata (Mcount, Xcount, Name, Mtyp) must be preserved
// even when uncalled method bodies stay pruned.
func (c ProgramCaps) MethodMetadataObservable() bool {
	return c.UsesMethodMetadata || c.NeedsAllMethodTables()
}

func (c *ProgramCaps) include(u goir.ReachUses) {
	c.UsesReflect = c.UsesReflect || u.UsesReflect
	c.UsesMethodMetadata = c.UsesMethodMetadata || u.UsesMethodMetadata
	if u.UsesDynamicIfaceAssert {
		c.UsesDynamicIfaceAssert = true
		c.UnboundedDynamicIfaceAssert = true
	}
	c.NeedsTypeLinks = c.NeedsTypeLinks || u.UsesTypeLinks || u.UsesStructOf || u.UsesDirectTypeLinks
	c.UsesStructOf = c.UsesStructOf || u.UsesStructOf
	c.UsesDirectTypeLinks = c.UsesDirectTypeLinks || u.UsesDirectTypeLinks
	c.UsesReflectTypeSynth = c.UsesReflectTypeSynth || u.UsesReflectTypeSynth || u.UsesTypeLinks || u.UsesStructOf || u.UsesDirectTypeLinks
	c.UsesDynamicIfaceMethod = c.UsesDynamicIfaceMethod || u.UsesDynamicIfaceMethod
	c.RuntimeInitFlags |= u.RuntimeInit
}

func (c *ProgramCaps) includeFunc(u goir.ReachUses, hasBoundedMethodNames bool) {
	c.UsesReflect = c.UsesReflect || u.UsesReflect
	c.UsesMethodMetadata = c.UsesMethodMetadata || u.UsesMethodMetadata
	if u.UsesDynamicIfaceAssert {
		c.UsesDynamicIfaceAssert = true
		if !hasBoundedMethodNames {
			c.UnboundedDynamicIfaceAssert = true
		}
	}
	c.NeedsTypeLinks = c.NeedsTypeLinks || u.UsesTypeLinks || u.UsesStructOf || u.UsesDirectTypeLinks
	c.UsesStructOf = c.UsesStructOf || u.UsesStructOf
	c.UsesDirectTypeLinks = c.UsesDirectTypeLinks || u.UsesDirectTypeLinks
	c.UsesReflectTypeSynth = c.UsesReflectTypeSynth || u.UsesReflectTypeSynth || u.UsesTypeLinks || u.UsesStructOf || u.UsesDirectTypeLinks
	c.UsesDynamicIfaceMethod = c.UsesDynamicIfaceMethod || u.UsesDynamicIfaceMethod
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
	for k := range p.pkgSliceHash {
		n += 64 + int64(len(k))
	}
	if len(p.detailRaw) > 0 && !p.detailDecoded {
		return n + int64(len(p.detailRaw))*4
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
	for k := range p.funcSigNoSuspend {
		n += 32 + int64(len(k))
	}
	for k := range p.funcSigNoPanic {
		n += 32 + int64(len(k))
	}
	for _, mk := range p.liveMethodNames {
		n += 16 + int64(len(mk))
	}
	for tk := range p.visibleTypes {
		n += 32 + int64(len(tk))
	}
	for k := range p.pkgSliceHash {
		n += 64 + int64(len(k))
	}
	return n
}

type planCacheNode struct {
	key   [32]byte
	facts *ProgramFacts
	size  int64
	prev  *planCacheNode
	next  *planCacheNode
}

// PlanCache is a concurrency-safe, byte-bounded FIFO cache mapping PlanKey
// digests to frozen *ProgramFacts snapshots. Entries whose estimated resident
// size exceeds maxBytes bypass storage without evicting existing entries.
type PlanCache struct {
	mu       sync.Mutex
	maxBytes int64
	curBytes int64
	entries  map[[32]byte]*planCacheNode
	head     *planCacheNode // Oldest entry (evicted first)
	tail     *planCacheNode // Newest entry
}

// NewPlanCache returns a FIFO plan cache bounded by maxBytes.
// A non-positive maxBytes disables caching.
func NewPlanCache(maxBytes int64) *PlanCache {
	return &PlanCache{maxBytes: maxBytes}
}

func (c *PlanCache) unlink(n *planCacheNode) {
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

func (c *PlanCache) pushBack(n *planCacheNode) {
	n.prev = c.tail
	n.next = nil
	if c.tail != nil {
		c.tail.next = n
	} else {
		c.head = n
	}
	c.tail = n
}

// Get returns the cached frozen ProgramFacts for key, if present.
func (c *PlanCache) Get(key [32]byte) (*ProgramFacts, bool) {
	if c == nil || c.maxBytes <= 0 {
		return nil, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	n, ok := c.entries[key]
	if !ok {
		return nil, false
	}
	return n.facts, true
}

// Put stores facts under key when its estimated size fits within the cache
// budget, evicting oldest entries in FIFO order as needed. Re-putting an
// existing key updates it in place and moves it to the back of the FIFO list
// with zero stale queue growth. Returns true if stored, or false if caching is
// disabled, facts is nil, or the entry exceeds maxBytes (bypassing storage).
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
		c.entries = make(map[[32]byte]*planCacheNode)
	}
	var node *planCacheNode
	if prev, ok := c.entries[key]; ok {
		c.unlink(prev)
		c.curBytes -= prev.size
		delete(c.entries, key)
		prev.facts = facts
		prev.size = size
		node = prev
	} else {
		node = &planCacheNode{key: key, facts: facts, size: size}
	}
	for c.curBytes+size > c.maxBytes && c.head != nil {
		old := c.head
		c.unlink(old)
		delete(c.entries, old.key)
		c.curBytes -= old.size
	}
	c.pushBack(node)
	c.entries[key] = node
	c.curBytes += size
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
