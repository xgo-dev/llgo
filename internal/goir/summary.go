package goir

import (
	"cmp"
	"crypto/sha256"
	"encoding/json"
	"maps"
	"slices"
)

// RuntimeInitFlags names optional runtime startup services.
type RuntimeInitFlags uint8

const (
	UsesAlloc RuntimeInitFlags = 1 << iota
	UsesConcurrency
	UsesArgs
	UsesPanic
	AllRuntimeInit = UsesAlloc | UsesConcurrency | UsesArgs | UsesPanic
)

// ReachUses is recorded on functions and init statements so the fixed point
// can combine capabilities from reachable code only.
type ReachUses struct {
	UsesReflect, UsesDynamicIfaceAssert bool
	RuntimeInit                         RuntimeInitFlags
}

// InitStmtSummary describes one initializer in canonical source order.
// Pure means that skipping it preserves observable effects if its outputs
// are unused. Defines and Refs use qualified symbol identities.
type InitStmtSummary struct {
	ReachUses
	Pure          bool
	Defines, Refs []string
}

// ReachSummary records local Stage 2 inputs, before any binary-specific
// pruning. A missing record requires conservative initialization and RTTI.
type ReachSummary struct {
	ReachUses
	Imports, AsmRefs []string
	// SymbolRefs holds outgoing references of static globals and method tables.
	SymbolRefs map[string][]string
	InitPure   bool
	InitStmts  []InitStmtSummary
}

func (r *ReachSummary) clone() *ReachSummary {
	if r == nil {
		return nil
	}
	out := *r
	out.Imports = slices.Clone(r.Imports)
	out.AsmRefs = slices.Clone(r.AsmRefs)
	out.SymbolRefs = maps.Clone(r.SymbolRefs)
	for sym, refs := range r.SymbolRefs {
		out.SymbolRefs[sym] = slices.Clone(refs)
	}
	out.InitStmts = slices.Clone(r.InitStmts)
	for i, stmt := range r.InitStmts {
		out.InitStmts[i].Defines = slices.Clone(stmt.Defines)
		out.InitStmts[i].Refs = slices.Clone(stmt.Refs)
	}
	return &out
}

// Digest identifies the metadata read by IPA. Store it in the L2 index
// beside the encoded summary so looking up a plan never decodes GoIR.
// The zero digest denotes a missing summary. Hash identifies the enclosing
// artifact and is excluded. Initializer order is significant. References
// and interface implementations are sets.
func (s *RawSummary) Digest() [32]byte {
	if s == nil {
		return [32]byte{}
	}
	raw := cloneRawSummary(s)
	raw.Hash = [32]byte{}
	order := func(names []string) []string {
		if len(names) == 0 {
			return nil
		}
		slices.Sort(names)
		return slices.Compact(names)
	}
	for i := range raw.Funcs {
		f := &raw.Funcs[i]
		f.DirectCalls = order(f.DirectCalls)
		f.IfaceCallSlots = order(f.IfaceCallSlots)
		f.DataRefs = order(f.DataRefs)
		if !f.InlineCandidate {
			f.InlineBodyHash = [32]byte{}
		}
	}
	slices.SortFunc(raw.Funcs, func(a, b FuncSummary) int { return cmp.Compare(a.Sym, b.Sym) })
	slices.SortFunc(raw.BoxedImpls, func(a, b IfaceImpl) int {
		return cmp.Or(cmp.Compare(a.SlotKey, b.SlotKey), cmp.Compare(a.ConcreteMethod, b.ConcreteMethod))
	})
	raw.BoxedImpls = slices.Compact(raw.BoxedImpls)
	if len(raw.BoxedImpls) == 0 {
		raw.BoxedImpls = nil
	}
	if r := raw.Reach; r != nil {
		r.Imports, r.AsmRefs = order(r.Imports), order(r.AsmRefs)
		if len(r.SymbolRefs) == 0 {
			r.SymbolRefs = nil
		}
		for sym, refs := range r.SymbolRefs {
			r.SymbolRefs[sym] = order(refs)
		}
		if len(r.InitStmts) == 0 {
			r.InitStmts = nil
		}
		for i := range r.InitStmts {
			r.InitStmts[i].Defines = order(r.InitStmts[i].Defines)
			r.InitStmts[i].Refs = order(r.InitStmts[i].Refs)
		}
	}
	// Fields are scalars, UTF-8 symbol names and slices of such records.
	encoded, err := json.Marshal(raw)
	if err != nil {
		panic(err)
	}
	return sha256.Sum256(encoded)
}
