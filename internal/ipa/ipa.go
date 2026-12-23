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
//     1. Each IfaceSlotFacts (and its devirtualized mono/bi target FuncFacts) for
//     every IfaceCallSlots entry invoked directly or via inlined callees;
//     2. Each callee FuncFacts (MaySuspend, MaySafepoint, IsPureLeaf, Escape),
//     InlineBodyHash (for InlineCandidate callees, closed transitively over their
//     own DirectCalls/IfaceCallSlots), and FactoryMethod targets;
//     3. Each own function's resolved FuncFacts (Reachable, MaySuspend, MaySafepoint, IsPureLeaf);
//     4. Package initialization and retention decisions, NeedsAllMethodTables,
//     HasCCallback and buildConfigSalt. Runtime startup flags belong to the
//     configuration of the CGU that emits entry startup.
package ipa

import (
	"cmp"
	"crypto/sha256"
	"encoding/binary"
	"slices"
	"sync"

	"github.com/xgo-dev/llgo/internal/goir"
)

// EscapeSummary captures escape, read-only, and per-return-slot aliasing facts
// published by Stage 3 IPA for a function (normalized from its Stage 2
// goir.LocalEscape summary) or a closed-world interface method slot (computed
// as the sound lattice meet across all live concrete implementations of that
// slot). Stage 4 escape analysis applies these summaries against SSA call-site
// arguments.
//
// Its zero value (known == false) represents a missing, unreachable, or
// unresolved summary (such as an unindexed external callee, a pruned function,
// or an open-world / shared-stdlib interface slot) and answers every query
// conservatively: every parameter and closure-env field escapes, may be
// mutated, lacks exact return-slot precision, and may alias any non-negative
// return slot. Summaries constructed from a real goir.LocalEscape via
// escapeSummaryFromLocal set known == true.
type EscapeSummary struct {
	known                bool
	noEscapeParamMask    uint64
	readOnlyParamMask    uint64
	retAliasParamMask    uint64
	retSlotParamMasks    []uint64
	envFieldNoEscapeMask uint64
}

func escapeSummaryFromLocal(e goir.LocalEscape) EscapeSummary {
	end := len(e.RetSlotParamMasks)
	for end > 0 && e.RetSlotParamMasks[end-1] == 0 {
		end--
	}
	var slots []uint64
	if end > 0 {
		slots = slices.Clone(e.RetSlotParamMasks[:end])
	}
	return EscapeSummary{
		known:                true,
		noEscapeParamMask:    e.NoEscapeParamMask,
		readOnlyParamMask:    e.ReadOnlyParamMask,
		retAliasParamMask:    e.RetAliasParamMask,
		retSlotParamMasks:    slots,
		envFieldNoEscapeMask: e.EnvFieldNoEscapeMask,
	}
}

// Known reports whether e came from an analyzed summary rather than the
// conservative missing-summary fallback.
func (e EscapeSummary) Known() bool { return e.known }

func (e EscapeSummary) ParamEscapes(idx int) bool {
	if !e.known || idx < 0 || idx >= 64 {
		return true
	}
	return e.noEscapeParamMask&(1<<idx) == 0
}
func (e EscapeSummary) ParamReadOnly(idx int) bool {
	if !e.known || idx < 0 || idx >= 64 {
		return false
	}
	return e.readOnlyParamMask&(1<<idx) != 0
}
func (e EscapeSummary) ParamAliasesReturn(idx int) bool {
	if idx < 0 {
		return false
	}
	if !e.known || idx >= 64 {
		return true
	}
	if e.retAliasParamMask&(1<<idx) != 0 {
		return true
	}
	bit := uint64(1) << idx
	for _, m := range e.retSlotParamMasks {
		if m&bit != 0 {
			return true
		}
	}
	return false
}

// HasExactReturnSlots reports whether per-return-slot aliasing precision is
// available for paramIdx. It returns false when the summary is missing
// (!e.known), when paramIdx is outside the 64-parameter bitmask range, or when
// coarse RetAliasParamMask marks paramIdx as aliasing a return value without
// any corresponding per-slot bit in RetSlotParamMasks (in which case
// ParamAliasesReturnSlot conservatively returns true for every non-negative
// retSlot).
func (e EscapeSummary) HasExactReturnSlots(paramIdx int) bool {
	if !e.known || paramIdx < 0 || paramIdx >= 64 {
		return false
	}
	bit := uint64(1) << paramIdx
	if e.retAliasParamMask&bit == 0 {
		return true
	}
	for _, m := range e.retSlotParamMasks {
		if m&bit != 0 {
			return true
		}
	}
	return false
}

// ParamAliasesReturnSlot reports whether paramIdx may alias return slot
// retSlot. When the summary is missing (!e.known), paramIdx >= 64, or coarse
// RetAliasParamMask marks paramIdx without exact per-slot bits in
// RetSlotParamMasks (HasExactReturnSlots(paramIdx) == false), it conservatively
// returns true for every non-negative retSlot so callers never drop escaping
// pointers from missing or coarse summaries.
func (e EscapeSummary) ParamAliasesReturnSlot(paramIdx, retSlot int) bool {
	if paramIdx < 0 || retSlot < 0 {
		return false
	}
	if !e.known || paramIdx >= 64 {
		return true
	}
	bit := uint64(1) << paramIdx
	if !e.HasExactReturnSlots(paramIdx) {
		return e.retAliasParamMask&bit != 0
	}
	if retSlot >= len(e.retSlotParamMasks) {
		return false
	}
	return e.retSlotParamMasks[retSlot]&bit != 0
}
func (e EscapeSummary) EnvFieldEscapes(idx int) bool {
	if !e.known || idx < 0 || idx >= 64 {
		return true
	}
	return e.envFieldNoEscapeMask&(1<<idx) == 0
}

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

// FactoryKey uniquely identifies one (factory callee, interface method slot) devirtualization edge
// without runtime string concatenation.
type FactoryKey struct {
	CallSym string
	SlotKey string
}

type factorySlotEdge struct {
	slot   string
	target string
}

type factoryCallEdge struct {
	call   string
	target string
}

// ProgramFacts is the FROZEN, READ-ONLY output of Stage 3 whole-program IPA.
type ProgramFacts struct {
	packages        map[string]PkgFacts
	caps            ProgramCaps
	funcs           map[string]FuncFacts
	ifaceSlots      map[string]IfaceSlotFacts
	factoryMethods  map[FactoryKey]string
	factoryIdxOnce  sync.Once
	factoryByCall   map[string][]factorySlotEdge
	factoryBySlot   map[string][]factoryCallEdge // Pre-sorted by call for deterministic hashing
	inlineSummaries map[string]goir.FuncSummary  // Frozen summaries for InlineCandidate callees (transitive inline closure)
	pkgSliceHash    map[string][32]byte
	hasCCallback    bool
}

// unknownFuncFacts is the conservative fallback returned for any symbol
// missing from ProgramFacts.funcs (such as unindexed external functions or
// unresolved targets). Func(sym), propagateDirectCalls, and ComputeSliceHash
// all share this fallback so call-site queries, transitive propagation, and
// cache keys agree on every unknown callee.
var unknownFuncFacts = FuncFacts{
	maySuspend:   true,
	maySafepoint: true,
}

// Func returns the resolved FuncFacts for sym. If p is nil, sym is missing
// from p, or Analyze proved sym unreachable (Reachable() == false), Func
// returns conservative unknownFuncFacts (Reachable=false, MaySuspend=true,
// MaySafepoint=true, IsPureLeaf=false, Escape().Known()==false) so consumers
// never mistake an unknown or pruned function for a pure leaf even if they do
// not inspect Reachable() first. Callers should still check Reachable() to
// distinguish live functions from pruned dead code.
func (p *ProgramFacts) Func(sym string) FuncFacts {
	if p == nil {
		return unknownFuncFacts
	}
	if ff, ok := p.funcs[sym]; ok {
		return ff
	}
	return unknownFuncFacts
}
func (p *ProgramFacts) IfaceSlot(slotKey string) IfaceSlotFacts { return p.ifaceSlots[slotKey] }
func (p *ProgramFacts) HasCCallback() bool                      { return p.hasCCallback }
func (p *ProgramFacts) SliceHash(pkgPath string) [32]byte       { return p.pkgSliceHash[pkgPath] }

// IsSharedStdPkg reports whether pkgPath is compiled under the shared-stdlib
// cache policy (KeepAllSafeStd). Shared stdlib packages intentionally opt out of
// entry-specific closed-world devirtualization, factory devirtualization,
// exported-interface escape specialization, and method-table pruning themselves,
// allowing one L3 object artifact to be reused across entries whenever all
// consumed direct-callee call facts and other codegen inputs (such as
// HasCCallback and build configuration) match (the normal case when the full
// safe-stdlib dependency closure is listed in KeepAllSafeStd). If a shared
// package calls a non-shared package whose resolved FuncFacts change, or a
// whole-program codegen flag such as HasCCallback changes, ComputeSliceHash
// invalidates that shared package automatically for soundness.
func (p *ProgramFacts) IsSharedStdPkg(pkgPath string) bool {
	return p != nil && p.packages[pkgPath].KeepAllSafeStd
}

// IfaceSlotForPkg returns the interface slot facts permitted when compiling
// pkgPath. For shared stdlib packages (IsSharedStdPkg), returns an empty
// IfaceSlotFacts so Stage 4-6 codegen and ComputeSliceHash consume the exact
// same conservative assumptions across entries.
func (p *ProgramFacts) IfaceSlotForPkg(pkgPath, slotKey string) IfaceSlotFacts {
	if p == nil || p.IsSharedStdPkg(pkgPath) {
		return IfaceSlotFacts{}
	}
	return p.ifaceSlots[slotKey]
}

// FactoryMethodForPkg returns the factory-devirtualized target permitted when
// compiling pkgPath (always false for shared stdlib packages).
func (p *ProgramFacts) FactoryMethodForPkg(pkgPath, callSym, slotKey string) (string, bool) {
	if p == nil || p.IsSharedStdPkg(pkgPath) {
		return "", false
	}
	return p.FactoryMethod(callSym, slotKey)
}

// NeedsAllMethodTablesForPkg reports whether pkgPath must retain full method
// tables. Shared stdlib packages conservatively return true so one cached `.o`
// works for both reflect-using and reflect-free entries.
func (p *ProgramFacts) NeedsAllMethodTablesForPkg(pkgPath string) bool {
	if p == nil || p.IsSharedStdPkg(pkgPath) {
		return true
	}
	return p.caps.NeedsAllMethodTables()
}

// InlineCandidate returns a cloned FuncSummary for sym if and only if Stage 3
// IPA recorded sym as an inline candidate in the exact candidate table hashed
// by ComputeSliceHash. Cross-package inlining MUST consult InlineCandidate so
// Stage 4 never expands a callee body omitted from callers' SliceHash.
func (p *ProgramFacts) InlineCandidate(sym string) (goir.FuncSummary, bool) {
	if p == nil {
		return goir.FuncSummary{}, false
	}
	fs, ok := p.inlineSummaries[sym]
	if !ok || !fs.InlineCandidate {
		return goir.FuncSummary{}, false
	}
	fs.DataRefs = slices.Clone(fs.DataRefs)
	fs.DirectCalls = slices.Clone(fs.DirectCalls)
	fs.IfaceCallSlots = slices.Clone(fs.IfaceCallSlots)
	fs.Escape.RetSlotParamMasks = slices.Clone(fs.Escape.RetSlotParamMasks)
	return fs, true
}

func (p *ProgramFacts) FactoryMethod(callSym, slotKey string) (string, bool) {
	if len(p.factoryMethods) == 0 {
		return "", false
	}
	m, ok := p.factoryMethods[FactoryKey{CallSym: callSym, SlotKey: slotKey}]
	return m, ok
}

// ensureFactoryIndex builds read-only bidirectional adjacency indexes over
// existing factoryMethods entries once (thread-safe across concurrent Stage 4-7
// workers). When factoryMethods is empty, returns (nil, nil) with zero allocations.
func (p *ProgramFacts) ensureFactoryIndex() (map[string][]factorySlotEdge, map[string][]factoryCallEdge) {
	if len(p.factoryMethods) == 0 {
		return nil, nil
	}
	p.factoryIdxOnce.Do(func() {
		byCall := make(map[string][]factorySlotEdge)
		bySlot := make(map[string][]factoryCallEdge)
		for k, target := range p.factoryMethods {
			byCall[k.CallSym] = append(byCall[k.CallSym], factorySlotEdge{slot: k.SlotKey, target: target})
			bySlot[k.SlotKey] = append(bySlot[k.SlotKey], factoryCallEdge{call: k.CallSym, target: target})
		}
		for sl := range bySlot {
			slices.SortFunc(bySlot[sl], func(a, b factoryCallEdge) int {
				return cmp.Compare(a.call, b.call)
			})
		}
		p.factoryByCall = byCall
		p.factoryBySlot = bySlot
	})
	return p.factoryByCall, p.factoryBySlot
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
	writeEscape := func(es EscapeSummary) {
		writeBool(es.known)
		var buf [36]byte
		binary.LittleEndian.PutUint64(buf[0:8], es.noEscapeParamMask)
		binary.LittleEndian.PutUint64(buf[8:16], es.readOnlyParamMask)
		binary.LittleEndian.PutUint64(buf[16:24], es.retAliasParamMask)
		binary.LittleEndian.PutUint64(buf[24:32], es.envFieldNoEscapeMask)
		end := len(es.retSlotParamMasks)
		for end > 0 && es.retSlotParamMasks[end-1] == 0 {
			end--
		}
		binary.LittleEndian.PutUint32(buf[32:36], uint32(end))
		h.Write(buf[:])
		var slotBuf [8]byte
		for i := range end {
			binary.LittleEndian.PutUint64(slotBuf[:], es.retSlotParamMasks[i])
			h.Write(slotBuf[:])
		}
	}
	writeFuncFacts := func(sym string, ff FuncFacts) {
		writeStr(sym)
		writeBool(ff.reachable)
		writeBool(ff.maySuspend)
		writeBool(ff.maySafepoint)
		writeBool(ff.noNormalSafepoint)
		writeEscape(ff.escape)
	}

	writeStr(pkg.PkgPath)
	writeBool(p.hasCCallback)
	facts, present := p.packages[pkg.PkgPath]
	writeBool(present)
	writeBool(facts.Reachable)
	writeBool(facts.ReachableInit)
	writeBool(facts.InitPure)
	writeBool(facts.KeepAllSafeStd)
	var n [4]byte
	binary.LittleEndian.PutUint32(n[:], uint32(len(facts.PrunedInitStmts)))
	h.Write(n[:])
	for _, stmt := range facts.PrunedInitStmts {
		binary.LittleEndian.PutUint32(n[:], stmt)
		h.Write(n[:])
	}
	binary.LittleEndian.PutUint32(n[:], uint32(len(facts.InitCalls)))
	h.Write(n[:])
	for _, sym := range facts.InitCalls {
		writeStr(sym)
	}
	writeBool(p.NeedsAllMethodTablesForPkg(pkg.PkgPath))

	sharedStd := facts.KeepAllSafeStd
	ownSyms := make([]string, 0, len(pkg.Funcs))
	calleeSet := make(map[string]struct{})
	slotSet := make(map[string]struct{})
	expandedInline := make(map[string]bool)

	var calleeQueue []string
	var slotQueue []string
	addCallee := func(sym string) {
		if sym == "" {
			return
		}
		if _, exists := calleeSet[sym]; !exists {
			calleeSet[sym] = struct{}{}
			calleeQueue = append(calleeQueue, sym)
		}
	}
	addSlot := func(sl string) {
		if sl == "" || sharedStd {
			// Shared stdlib packages intentionally do not consume entry-specific
			// IfaceSlotFacts or FactoryMethod edges (see IfaceSlotForPkg /
			// FactoryMethodForPkg), so slotSet remains empty for them.
			return
		}
		if _, exists := slotSet[sl]; !exists {
			slotSet[sl] = struct{}{}
			slotQueue = append(slotQueue, sl)
		}
	}

	for i := range pkg.Funcs {
		fs := &pkg.Funcs[i]
		ownSyms = append(ownSyms, fs.Sym)
		for _, c := range fs.DirectCalls {
			addCallee(c)
		}
		for _, sl := range fs.IfaceCallSlots {
			addSlot(sl)
		}
	}

	// Transitively close over cross-package inline candidates, devirtualized
	// targets (e.g. p.Run -> inlined q.Wrap -> r.Step), and factory edges using
	// adaptive smaller-side intersection against the pre-indexed adjacency maps:
	//   - Callee side scans min(deg(c), |S|);
	//   - Slot side scans min(deg(s), |C|).
	// Total factory-edge inspection work is bounded by:
	//   O(sum_{c in C} min(deg(c), |S|) + sum_{s in S} min(deg(s), |C|))
	// avoiding both the |C| x |S| Cartesian product on sparse graphs AND full global
	// fan-in scans when a single popular slot has many unrelated factories.
	var byCall map[string][]factorySlotEdge
	var bySlot map[string][]factoryCallEdge
	if !sharedStd {
		byCall, bySlot = p.ensureFactoryIndex()
	}
	for len(calleeQueue) > 0 || len(slotQueue) > 0 {
		for len(calleeQueue) > 0 {
			c := calleeQueue[0]
			calleeQueue = calleeQueue[1:]
			if !expandedInline[c] {
				if inl, ok := p.inlineSummaries[c]; ok && inl.InlineCandidate {
					expandedInline[c] = true
					for _, sub := range inl.DirectCalls {
						addCallee(sub)
					}
					for _, sl := range inl.IfaceCallSlots {
						addSlot(sl)
					}
				}
			}
			if edges := byCall[c]; len(edges) > 0 && len(slotSet) > 0 {
				if len(edges) <= len(slotSet) {
					for _, edge := range edges {
						if _, ok := slotSet[edge.slot]; ok {
							addCallee(edge.target)
						}
					}
				} else {
					for sl := range slotSet {
						if tgt, ok := p.factoryMethods[FactoryKey{CallSym: c, SlotKey: sl}]; ok {
							addCallee(tgt)
						}
					}
				}
			}
		}
		for len(slotQueue) > 0 {
			sl := slotQueue[0]
			slotQueue = slotQueue[1:]
			sf := p.IfaceSlot(sl)
			if sf.monoTarget != "" {
				addCallee(sf.monoTarget)
			}
			if sf.hasBi {
				addCallee(sf.biTargets[0])
				addCallee(sf.biTargets[1])
			}
			if edges := bySlot[sl]; len(edges) > 0 && len(calleeSet) > 0 {
				if len(edges) <= len(calleeSet) {
					for _, edge := range edges {
						if _, ok := calleeSet[edge.call]; ok {
							addCallee(edge.target)
						}
					}
				} else {
					for c := range calleeSet {
						if tgt, ok := p.factoryMethods[FactoryKey{CallSym: c, SlotKey: sl}]; ok {
							addCallee(tgt)
						}
					}
				}
			}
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
		if inl, ok := p.inlineSummaries[c]; ok && inl.InlineCandidate {
			writeBool(true)
			h.Write(inl.InlineBodyHash[:])
		} else {
			writeBool(false)
		}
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
			writeFuncFacts(sf.monoTarget, p.Func(sf.monoTarget))
		}
		writeBool(sf.hasBi)
		if sf.hasBi {
			writeStr(sf.biTargets[0])
			writeFuncFacts(sf.biTargets[0], p.Func(sf.biTargets[0]))
			writeStr(sf.biTargets[1])
			writeFuncFacts(sf.biTargets[1], p.Func(sf.biTargets[1]))
		}
		writeEscape(sf.escape)
		// Both branches iterate matching factory edges in identical ascending CallSym
		// order (bySlot[sl] is pre-sorted by call; callees is already sorted), while
		// scanning only min(deg(sl), |C|) entries.
		if edges := bySlot[sl]; len(edges) > 0 && len(callees) > 0 {
			if len(edges) <= len(callees) {
				for _, edge := range edges {
					if _, ok := calleeSet[edge.call]; ok {
						writeStr(edge.call)
						writeStr(edge.target)
						writeFuncFacts(edge.target, p.Func(edge.target))
					}
				}
			} else {
				for _, c := range callees {
					if tgt, ok := p.factoryMethods[FactoryKey{CallSym: c, SlotKey: sl}]; ok {
						writeStr(c)
						writeStr(tgt)
						writeFuncFacts(tgt, p.Func(tgt))
					}
				}
			}
		}
	}

	var out [32]byte
	h.Sum(out[:0])
	return out
}

// propagateDirectCalls propagates MaySuspend and MaySafepoint transitively
// backward along DirectCalls in O(V + E) time using a reverse-edge worklist,
// independent of summary or function order. Any direct call to an unknown
// symbol missing from p.funcs conservatively marks its caller as
// (MaySuspend=true, MaySafepoint=true) so unresolved external callees can
// never silently produce false negatives. Shared by both
// NewFactsFromSummariesWithOptions and whole-program RTA solvers.
func (p *ProgramFacts) propagateDirectCalls(summaries []*goir.RawSummary) bool {
	callersOf := make(map[string][]string, len(p.funcs))
	leafLocal := make(map[string]bool, len(p.funcs))
	queue := make([]string, 0, len(p.funcs))
	inQueue := make(map[string]bool, len(p.funcs))
	enqueue := func(sym string) {
		if !inQueue[sym] {
			inQueue[sym] = true
			queue = append(queue, sym)
		}
	}

	anyChanged := false
	for _, s := range summaries {
		if s == nil {
			continue
		}
		for i := range s.Funcs {
			fs := &s.Funcs[i]
			leafLocal[fs.Sym] = fs.IsLocallyPureLeaf()
			for _, callee := range fs.DirectCalls {
				if callee == "" {
					continue
				}
				cf, known := p.funcs[callee]
				if !known {
					cf = p.Func(callee)
					ff := p.funcs[fs.Sym]
					origSusp, origSP := ff.maySuspend, ff.maySafepoint
					ff.maySuspend = ff.maySuspend || cf.maySuspend
					ff.maySafepoint = ff.maySafepoint || cf.maySafepoint || cf.maySuspend
					if ff.maySuspend != origSusp || ff.maySafepoint != origSP || ff.noNormalSafepoint {
						ff.noNormalSafepoint = !ff.maySafepoint && leafLocal[fs.Sym]
						p.funcs[fs.Sym] = ff
						anyChanged = true
					}
					continue
				}
				callersOf[callee] = append(callersOf[callee], fs.Sym)
				if cf.maySuspend || cf.maySafepoint {
					enqueue(callee)
				}
			}
			if ff := p.funcs[fs.Sym]; ff.maySuspend || ff.maySafepoint {
				enqueue(fs.Sym)
			}
		}
	}

	// Each function has two monotone boolean facts (maySuspend, maySafepoint)
	// that only transition false -> true, so each node is dequeued at most twice
	// and total edge visits are bounded by 2 * E.
	for head := 0; head < len(queue); head++ {
		callee := queue[head]
		inQueue[callee] = false
		cf := p.funcs[callee]
		for _, caller := range callersOf[callee] {
			ff := p.funcs[caller]
			origSusp, origSP := ff.maySuspend, ff.maySafepoint
			ff.maySuspend = ff.maySuspend || cf.maySuspend
			ff.maySafepoint = ff.maySafepoint || cf.maySafepoint || cf.maySuspend
			if ff.maySuspend != origSusp || ff.maySafepoint != origSP {
				ff.noNormalSafepoint = !ff.maySafepoint && leafLocal[caller]
				p.funcs[caller] = ff
				anyChanged = true
				enqueue(caller)
			}
		}
	}
	return anyChanged
}

// seedFactsFromSummaries populates initial per-package, capability, inline
// candidate, and local function facts from summaries without running
// propagateDirectCalls or ComputeSliceHash. When unresolvedIfaceConservative is
// true (used by NewFactsFromSummariesWithOptions before full RTA), every
// function containing an unresolved IfaceCallSlots entry conservatively seeds
// MaySuspend=true and MaySafepoint=true.
func seedFactsFromSummaries(summaries []*goir.RawSummary, opts PlanOptions, unresolvedIfaceConservative bool) *ProgramFacts {
	sharedStd := make(map[string]bool, len(opts.KeepAllSafeStd))
	for _, sp := range opts.KeepAllSafeStd {
		sharedStd[sp] = true
	}
	pf := &ProgramFacts{
		packages:        make(map[string]PkgFacts, len(summaries)),
		caps:            ProgramCaps{PluginHostOpenWorld: opts.PluginHostOpenWorld},
		funcs:           make(map[string]FuncFacts),
		ifaceSlots:      make(map[string]IfaceSlotFacts),
		inlineSummaries: make(map[string]goir.FuncSummary),
		pkgSliceHash:    make(map[string][32]byte, len(summaries)),
	}
	for _, s := range summaries {
		if s == nil {
			continue
		}
		isShared := sharedStd[s.PkgPath]
		// Until the reachability pass proves pruning safe, retain every package
		// and initializer. Missing local metadata enables every runtime service.
		pkg := PkgFacts{Reachable: true, ReachableInit: true, KeepAllSafeStd: isShared}
		if r := s.Reach; r != nil {
			pkg.InitPure = r.InitPure
			pf.caps.include(r.ReachUses)
			for _, stmt := range r.InitStmts {
				pf.caps.include(stmt.ReachUses)
			}
		} else {
			pf.caps = ProgramCaps{
				UsesReflect:            true,
				UsesDynamicIfaceAssert: true,
				PluginHostOpenWorld:    opts.PluginHostOpenWorld,
				RuntimeInitFlags:       goir.AllRuntimeInit,
			}
		}
		pf.packages[s.PkgPath] = pkg
		if s.HasCCallback {
			pf.hasCCallback = true
		}
		for i := range s.Funcs {
			fs := s.Funcs[i]
			pf.caps.include(fs.ReachUses)
			unresolvedIface := len(fs.IfaceCallSlots) > 0 &&
				(unresolvedIfaceConservative || opts.PluginHostOpenWorld || isShared)
			maySusp := fs.LocalSuspend || fs.HasIndirectCall || unresolvedIface
			maySP := fs.LocalSafepoint || maySusp
			pf.funcs[fs.Sym] = FuncFacts{
				reachable:         true,
				maySuspend:        maySusp,
				maySafepoint:      maySP,
				noNormalSafepoint: !maySP && fs.IsLocallyPureLeaf(),
				escape:            escapeSummaryFromLocal(fs.Escape),
			}
			if fs.InlineCandidate {
				cp := fs
				cp.DataRefs = slices.Clone(fs.DataRefs)
				cp.DirectCalls = slices.Clone(fs.DirectCalls)
				cp.IfaceCallSlots = slices.Clone(fs.IfaceCallSlots)
				cp.Escape.RetSlotParamMasks = slices.Clone(fs.Escape.RetSlotParamMasks)
				pf.inlineSummaries[fs.Sym] = cp
			}
		}
	}
	// Retained initializers can allocate. Concurrency and reflection also
	// require panic setup (and the allocator) even without an explicit panic.
	if len(pf.packages) != 0 || pf.caps.RuntimeInitFlags&goir.UsesPanic != 0 {
		pf.caps.RuntimeInitFlags |= goir.UsesAlloc
	}
	if pf.caps.UsesReflect || pf.caps.RuntimeInitFlags&goir.UsesConcurrency != 0 {
		pf.caps.RuntimeInitFlags |= goir.UsesPanic | goir.UsesAlloc
	}
	return pf
}

// NewFactsFromSummaries indexes L2 RawSummary metadata (including cross-package
// InlineCandidate entries and per-package SliceHash digests) into a frozen
// ProgramFacts snapshot suitable for wiring Stage 3 -> Stage 4 contracts prior
// to full RTA/escape fixed-point implementation in Analyze.
func NewFactsFromSummaries(summaries []*goir.RawSummary, buildConfigSalt [32]byte) *ProgramFacts {
	return NewFactsFromSummariesWithOptions(summaries, PlanOptions{BuildConfigSalt: buildConfigSalt})
}

// NewFactsFromSummariesWithOptions behaves like NewFactsFromSummaries while
// honoring PlanOptions.KeepAllSafeStd and PlanOptions.PluginHostOpenWorld.
// Because full closed-world RTA has not run yet, every unresolved interface
// call and every direct call whose target summary is missing is seeded
// conservatively as (MaySuspend=true, MaySafepoint=true) and propagated
// transitively backward across DirectCalls in O(V + E) time.
func NewFactsFromSummariesWithOptions(summaries []*goir.RawSummary, opts PlanOptions) *ProgramFacts {
	pf := seedFactsFromSummaries(summaries, opts, true)
	pf.propagateDirectCalls(summaries)
	for _, s := range summaries {
		if s == nil {
			continue
		}
		pf.pkgSliceHash[s.PkgPath] = pf.ComputeSliceHash(s, opts.BuildConfigSalt)
	}
	return pf
}

// Analyze runs the Stage 3 pure-metadata whole-program fixed-point over frozen
// L2 RawSummary slices (zero IR mutation), solving reachability, closed-world
// RTA and factory-return devirtualization, transitive MaySuspend/MaySafepoint
// and IsPureLeaf closures, closed-world interface-slot EscapeSummary lattice
// meets (publishing Stage 2 local summaries for reachable functions), inline
// candidate publication, initializer pruning, runtime capability aggregation,
// and per-package SliceHash assumption digests.
// Functions with HasIndirectCall == true (unknown function-value targets) conservatively
// propagate MaySafepoint = true and MaySuspend = true.
func Analyze(summaries []*goir.RawSummary, opts PlanOptions) *ProgramFacts {
	return runAnalyze(summaries, opts)
}
