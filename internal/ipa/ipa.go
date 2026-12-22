// Package ipa implements Stage 3 pure-metadata whole-program fixed-point
// analysis over []*goir.RawSummary with zero IR mutation, producing a frozen
// read-only ProgramFacts snapshot for Stage 4-6 Early-Cutoff caching.
package ipa

import "github.com/xgo-dev/llgo/internal/goir"

// EscapeSummary captures interprocedural escape & aliasing facts for a function or interface method.
type EscapeSummary struct {
	noEscapeParamMask    uint64
	retAliasParamMask    uint64
	envFieldNoEscapeMask uint64
}

func (e EscapeSummary) ParamEscapes(idx int) bool       { return e.noEscapeParamMask&(1<<idx) == 0 }
func (e EscapeSummary) ParamAliasesReturn(idx int) bool { return e.retAliasParamMask&(1<<idx) != 0 }
func (e EscapeSummary) EnvFieldEscapes(idx int) bool    { return e.envFieldNoEscapeMask&(1<<idx) == 0 }

// FuncFacts is the frozen, read-only IPA view of one function symbol.
type FuncFacts struct {
	reachable         bool
	maySuspend        bool
	maySafepoint      bool
	noNormalSafepoint bool
	escape            EscapeSummary
}

func (f FuncFacts) Reachable() bool       { return f.reachable }
func (f FuncFacts) MaySuspend() bool      { return f.maySuspend }
func (f FuncFacts) MaySafepoint() bool    { return f.maySafepoint }
func (f FuncFacts) IsPureLeaf() bool      { return f.noNormalSafepoint }
func (f FuncFacts) Escape() EscapeSummary { return f.escape }

// IfaceSlotFacts is the frozen closed-world RTA/WPD view of one interface method slot.
type IfaceSlotFacts struct {
	monoTarget string
	biTargets  [2]string
	hasBi      bool
	escape     EscapeSummary
}

func (s IfaceSlotFacts) MonomorphicTarget() (string, bool)   { return s.monoTarget, s.monoTarget != "" }
func (s IfaceSlotFacts) BimorphicTargets() ([2]string, bool) { return s.biTargets, s.hasBi }
func (s IfaceSlotFacts) Escape() EscapeSummary               { return s.escape }

// ProgramFacts is the FROZEN, READ-ONLY output of Stage 3 whole-program IPA.
type ProgramFacts struct {
	funcs          map[string]FuncFacts
	ifaceSlots     map[string]IfaceSlotFacts
	factoryMethods map[string]string
	pkgSliceHash   map[string][32]byte
	hasCCallback   bool
}

func (p *ProgramFacts) Func(sym string) FuncFacts               { return p.funcs[sym] }
func (p *ProgramFacts) IfaceSlot(slotKey string) IfaceSlotFacts { return p.ifaceSlots[slotKey] }
func (p *ProgramFacts) HasCCallback() bool                      { return p.hasCCallback }
func (p *ProgramFacts) SliceHash(pkgPath string) [32]byte       { return p.pkgSliceHash[pkgPath] }

func (p *ProgramFacts) FactoryMethod(callSym, slotKey string) (string, bool) {
	m, ok := p.factoryMethods[callSym+"#"+slotKey]
	return m, ok
}

// Analyze runs the Stage 3 fixed-point over frozen L2 RawSummary slices (zero IR mutation),
// propagating FuncSummary.DirectCalls, IfaceCallSlots, HasIndirectCall, LocalSuspend,
// LocalSafepoint, HasLoop, Escape, FactoryReturnType, and BoxedImpls to compute exact
// Reachable, MaySuspend, MaySafepoint, IsPureLeaf, EscapeSummary, and RTA/WPD facts.
// Functions with HasIndirectCall == true (unknown function-value targets) conservatively
// propagate MaySafepoint = true and MaySuspend = true.
func Analyze(summaries []*goir.RawSummary) *ProgramFacts {
	panic("not implemented")
}
