package ipa

import (
	"crypto/sha256"
	"encoding/binary"
	"maps"
	"slices"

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
