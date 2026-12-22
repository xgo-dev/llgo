// Package ipa implements Stage 3 pure-metadata whole-program fixed-point
// analysis over []*goir.RawSummary with zero IR mutation, producing a frozen
// read-only ProgramFacts snapshot for Stage 4-6 Early-Cutoff caching.
//
// Cache Soundness Contract (SliceHash):
//   - Stage 1 (L1 ExportData) and Stage 2 (Canonical goir + L2 RawSummary) are
//     program-independent and 100% shared across all binaries/tests (e.g. a.test & b.test).
//   - Stage 4-7 outputs (Opt goir, Coro goir, lir.CGU, .o/.bc) depend on closed-world
//     assumptions and are keyed by ProgramFacts.SliceHash(pkgPath), which hashes EVERY
//     whole-program fact consumed when compiling pkgPath:
//     1. Each IfaceSlotFacts for every IfaceCallSlots entry invoked by pkgPath;
//     2. Each callee FuncFacts (MaySuspend, MaySafepoint, IsPureLeaf, Escape) and
//     FactoryMethod for every DirectCalls target referenced by pkgPath;
//     3. Each own function's resolved FuncFacts (Reachable, MaySuspend, MaySafepoint, IsPureLeaf);
//     4. Whole-program codegen flags affecting pkgPath (HasCCallback) + buildConfigSalt.
package ipa

import (
	"crypto/sha256"
	"encoding/binary"
	"slices"

	"github.com/xgo-dev/llgo/internal/goir"
)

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

// ComputeSliceHash deterministically hashes ALL closed-world assumptions in p
// consumed when compiling pkg's Stage 4-7 artifacts. Two builds (such as a.test
// and b.test sharing package p) may reuse p's .o/.bc if and only if their
// ComputeSliceHash values match.
func (p *ProgramFacts) ComputeSliceHash(pkg *goir.RawSummary, buildConfigSalt [32]byte) [32]byte {
	h := sha256.New()
	h.Write(buildConfigSalt[:])
	writeStr := func(s string) {
		var n [4]byte
		binary.LittleEndian.PutUint32(n[:], uint32(len(s)))
		h.Write(n[:])
		h.Write([]byte(s))
	}
	writeBool := func(b bool) {
		if b {
			h.Write([]byte{1})
		} else {
			h.Write([]byte{0})
		}
	}
	writeFuncFacts := func(sym string, ff FuncFacts) {
		writeStr(sym)
		writeBool(ff.reachable)
		writeBool(ff.maySuspend)
		writeBool(ff.maySafepoint)
		writeBool(ff.noNormalSafepoint)
		var buf [24]byte
		binary.LittleEndian.PutUint64(buf[0:8], ff.escape.noEscapeParamMask)
		binary.LittleEndian.PutUint64(buf[8:16], ff.escape.retAliasParamMask)
		binary.LittleEndian.PutUint64(buf[16:24], ff.escape.envFieldNoEscapeMask)
		h.Write(buf[:])
	}

	writeStr(pkg.PkgPath)
	writeBool(p.hasCCallback)

	ownSyms := make([]string, 0, len(pkg.Funcs))
	calleeSet := make(map[string]struct{})
	slotSet := make(map[string]struct{})
	for i := range pkg.Funcs {
		fs := &pkg.Funcs[i]
		ownSyms = append(ownSyms, fs.Sym)
		for _, c := range fs.DirectCalls {
			calleeSet[c] = struct{}{}
		}
		for _, sl := range fs.IfaceCallSlots {
			slotSet[sl] = struct{}{}
		}
	}
	slices.Sort(ownSyms)
	for _, sym := range ownSyms {
		writeFuncFacts(sym, p.Func(sym))
	}

	callees := make([]string, 0, len(calleeSet))
	for c := range calleeSet {
		callees = append(callees, c)
	}
	slices.Sort(callees)
	for _, c := range callees {
		writeFuncFacts(c, p.Func(c))
	}

	slots := make([]string, 0, len(slotSet))
	for sl := range slotSet {
		slots = append(slots, sl)
	}
	slices.Sort(slots)
	for _, sl := range slots {
		writeStr(sl)
		sf := p.IfaceSlot(sl)
		writeStr(sf.monoTarget)
		if sf.monoTarget != "" {
			// Hash full resolved callee facts (MaySuspend/MaySafepoint/Escape) so a
			// calling-convention or behavior change on a devirtualized target invalidates .o!
			writeFuncFacts(sf.monoTarget, p.Func(sf.monoTarget))
		}
		writeBool(sf.hasBi)
		if sf.hasBi {
			writeStr(sf.biTargets[0])
			writeFuncFacts(sf.biTargets[0], p.Func(sf.biTargets[0]))
			writeStr(sf.biTargets[1])
			writeFuncFacts(sf.biTargets[1], p.Func(sf.biTargets[1]))
		}
		var buf [24]byte
		binary.LittleEndian.PutUint64(buf[0:8], sf.escape.noEscapeParamMask)
		binary.LittleEndian.PutUint64(buf[8:16], sf.escape.retAliasParamMask)
		binary.LittleEndian.PutUint64(buf[16:24], sf.escape.envFieldNoEscapeMask)
		h.Write(buf[:])
		for _, c := range callees {
			if fm, ok := p.FactoryMethod(c, sl); ok {
				writeStr(c)
				writeStr(fm)
				writeFuncFacts(fm, p.Func(fm))
			}
		}
	}

	var out [32]byte
	h.Sum(out[:0])
	return out
}

// Analyze runs the Stage 3 fixed-point over frozen L2 RawSummary slices (zero IR mutation),
// propagating FuncSummary.DirectCalls, IfaceCallSlots, HasIndirectCall, LocalSuspend,
// LocalSafepoint, HasLoop, Escape, FactoryReturnType, and BoxedImpls to compute exact
// Reachable, MaySuspend, MaySafepoint, IsPureLeaf, EscapeSummary, RTA/WPD facts, and
// per-package SliceHash assumption digests.
// Functions with HasIndirectCall == true (unknown function-value targets) conservatively
// propagate MaySafepoint = true and MaySuspend = true.
func Analyze(summaries []*goir.RawSummary, buildConfigSalt [32]byte) *ProgramFacts {
	panic("not implemented")
}
