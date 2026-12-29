package ipa

import (
	"slices"
	"strconv"
	"strings"

	"github.com/xgo-dev/llgo/internal/goir"
)

// isPureStdIntrinsic reports whether sym is lowered to a pure, non-allocating,
// non-trapping, non-suspending hardware LLVM intrinsic or straight-line pure
// IEEE-754/Plan9-asm leaf function across all targets (matching
// internal/rtcontract/intrinsics.go and internal/lower/target/intrinsics.go).
func isPureStdIntrinsic(sym string) bool {
	switch sym {
	case "internal/abi.NoEscape", "runtime.gcTrailingZeros64",
		"math.Sqrt", "math.Abs",
		"math.Floor", "math.Ceil", "math.Trunc",
		"math.Round", "math.RoundToEven", "math.FMA",
		"math.archSqrt", "math.archFloor", "math.archCeil", "math.archTrunc",
		"math.archMax", "math.archMin", "math.archExp", "math.archExp2",
		"math.archHypot", "math.archLog",
		"math.Float64bits", "math.Float64frombits",
		"math.Float32bits", "math.Float32frombits",
		"math/bits.TrailingZeros", "math/bits.TrailingZeros64", "math/bits.TrailingZeros32",
		"math/bits.TrailingZeros16", "math/bits.TrailingZeros8",
		"internal/runtime/sys.TrailingZeros64", "internal/runtime/sys.TrailingZeros32",
		"internal/runtime/sys.TrailingZeros8",
		"math/bits.LeadingZeros", "math/bits.LeadingZeros64", "math/bits.LeadingZeros32",
		"math/bits.LeadingZeros16", "math/bits.LeadingZeros8",
		"math/bits.Len", "math/bits.Len64", "math/bits.Len32",
		"math/bits.Len16", "math/bits.Len8",
		"internal/runtime/sys.LeadingZeros64", "internal/runtime/sys.LeadingZeros32",
		"internal/runtime/sys.LeadingZeros8",
		"math/bits.OnesCount", "math/bits.OnesCount64", "math/bits.OnesCount32",
		"math/bits.OnesCount16", "math/bits.OnesCount8",
		"internal/runtime/sys.OnesCount64", "internal/runtime/sys.OnesCount32",
		"internal/runtime/sys.OnesCount16", "internal/runtime/sys.OnesCount8",
		"math/bits.ReverseBytes", "math/bits.ReverseBytes64",
		"math/bits.ReverseBytes32", "math/bits.ReverseBytes16",
		"internal/runtime/sys.Bswap64", "internal/runtime/sys.Bswap32",
		"math/bits.Reverse", "math/bits.Reverse64", "math/bits.Reverse32",
		"math/bits.Reverse16", "math/bits.Reverse8",
		"math/bits.RotateLeft", "math/bits.RotateLeft64", "math/bits.RotateLeft32",
		"math/bits.RotateLeft16", "math/bits.RotateLeft8",
		"math/bits.Mul", "math/bits.Mul64", "math/bits.Mul32",
		"math/bits.Add", "math/bits.Add64", "math/bits.Add32",
		"math/bits.Sub", "math/bits.Sub64", "math/bits.Sub32":
		return true
	}
	return false
}

// isArchSIMDIntrinsic reports whether sym names a hardware vector operation in
// simd/archsimd (excluding runtime CPU feature probe methods on X86Features /
// ARM64Features). Bodyless declarations in simd/archsimd are lowered directly
// to vector instructions and never suspend or allocate.
func isArchSIMDIntrinsic(sym string) bool {
	if rest, ok := strings.CutPrefix(sym, "(simd/archsimd."); ok {
		if strings.HasPrefix(rest, "X86Features).") || strings.HasPrefix(rest, "ARM64Features).") {
			return false
		}
		return strings.Contains(rest, ").")
	}
	if rest, ok := strings.CutPrefix(sym, "simd/archsimd."); ok && rest != "" {
		return true
	}
	return false
}

// isArchSIMDMayPanic reports whether a simd/archsimd hardware intrinsic can
// raise a Go runtime panic (nil pointer dereference or out-of-range lane/byte
// immediate) and therefore must retain MayPanic=true so callers wire unwind
// landing pads for defer/recover while still staying non-suspending.
func isArchSIMDMayPanic(sym string) bool {
	if rest, ok := strings.CutPrefix(sym, "(simd/archsimd."); ok {
		if _, method, found := strings.Cut(rest, ")."); found {
			switch method {
			case "GetElem", "SetElem", "StoreArray", "StoreArrayMasked",
				"ConcatShiftBytesRight", "ConcatShiftBytesRightGrouped",
				"ConcatPermute128Scalars":
				return true
			}
		}
		return false
	}
	if rest, ok := strings.CutPrefix(sym, "simd/archsimd."); ok {
		if _, method, found := strings.Cut(rest, "."); found {
			switch method {
			case "GetElem", "SetElem", "StoreArray", "StoreArrayMasked",
				"ConcatShiftBytesRight", "ConcatShiftBytesRightGrouped",
				"ConcatPermute128Scalars":
				return true
			}
			return false
		}
		return strings.HasPrefix(rest, "Load") && strings.HasSuffix(rest, "Array")
	}
	return false
}

// isPureStdIntrinsicHelper reports whether sym is a bounded pure-arithmetic
// stdlib fallback helper backing a target-baseline hardware intrinsic whose
// loops terminate in <= 64 bit steps (e.g. math.sqrt's 54-iteration shift loop).
func isPureStdIntrinsicHelper(sym string) bool {
	return sym == "math.sqrt"
}

// isStdlibHousekeepingFinalizerOnly reports whether sym is an internal stdlib
// resource-cleanup helper whose sole UsesGoSpawn trigger is internal fd-close
// finalization (os.newFile / (*os.file).close / os.newRoot / (*os.root).Close /
// os.openRootInRoot via runtime.SetFinalizer) or internal weak-table eviction
// ((*unique.canonMap[...]).LoadOrStore via runtime.AddCleanup / gcAddCleanup).
// Neither can invoke user callbacks, mutate user state, or wake user spin loops,
// yet os.init() and net/netip.init() invoke them even in single-goroutine
// programs importing fmt, os, or text/template (via net/url -> net/netip).
func isStdlibHousekeepingFinalizerOnly(sym string, fs *goir.FuncSummary) bool {
	isOS := false
	isUnique := false
	switch sym {
	case "os.newFile", "(*os.file).close", "os.newRoot", "(*os.root).Close", "os.openRootInRoot":
		isOS = true
	default:
		if strings.HasPrefix(sym, "(*unique.canonMap[") && strings.HasSuffix(sym, "]).LoadOrStore") {
			isUnique = true
		} else {
			return false
		}
	}
	hasAllowed := false
	for _, c := range fs.DirectCalls {
		switch {
		case c == "runtime.SetFinalizer":
			if !isOS {
				return false
			}
			hasAllowed = true
		case c == "runtime.gcAddCleanup" || strings.HasPrefix(c, "runtime.AddCleanup["):
			if !isUnique {
				return false
			}
			hasAllowed = true
		case c == "runtime.newproc", c == "runtime.newprocFunc", c == "time.AfterFunc":
			return false
		}
	}
	return hasAllowed
}

// isNonSuspendingRuntimeSig reports whether an indirect call with canonical
// signature sigKey inside sym / pkgPath exclusively invokes compiler/runtime
// abi.Type hash/equal hooks (such as generic internal/sync.HashTrieMap[K,V]
// and internal/sync.entry[K,V] instantiations calling ht.keyHash / ht.valEqual
// loaded from abi.MapType.Hasher / abi.Type.Equal). Compiler-generated hash
// and equal routines never suspend a goroutine (matching rtcontract's
// AttrNonSuspendingIndirect invariant for runtime map/interface helpers).
func isNonSuspendingRuntimeSig(sym, pkgPath, sigKey string) bool {
	if sigKey != "func(unsafe.Pointer,uintptr)->(uintptr)" &&
		sigKey != "func(unsafe.Pointer,unsafe.Pointer)->(bool)" {
		return false
	}
	if pkgPath == "internal/sync" || pkgPath == "internal/runtime/maps" {
		return true
	}
	return strings.HasPrefix(sym, "(*internal/sync.HashTrieMap[") ||
		strings.HasPrefix(sym, "(*internal/sync.entry[")
}

// methodRecvNamedKey extracts the canonical named-type base key ("N(\"pkg.T\")")
// for a method symbol "(pkg.T).M" or "(*pkg.T).M". Returns ("", false) for
// anonymous struct/interface receivers or non-method symbols.
func methodRecvNamedKey(sym string) (string, bool) {
	recv, _, ok := parseMethodReceiver(sym)
	if !ok || recv == "" {
		return "", false
	}
	base := strings.TrimPrefix(recv, "*")
	if base == "" || strings.HasPrefix(base, "struct{") || strings.HasPrefix(base, "interface{") {
		return "", false
	}
	return "N(" + strconv.Quote(base) + ")", true
}

// computeLoopPreemptActive determines whether cooperative loop-backedge
// preemption must be enabled, using coupled active-function and active-visible-
// type least-fixed-point reachability so speculative allMTActivated methods
// (such as uncalled (*sync.WaitGroup).Add -> abi.Escape[*sync.WaitGroup] ->
// (*sync.WaitGroup).Go) and stdlib housekeeping finalizers (os.newFile /
// unique.canonMap) do not falsely poison single-goroutine programs, while
// staying 100% sound for reflection-invoked Go-spawning methods on genuinely
// boxed/visible types.
func (a *analyzeState) computeLoopPreemptActive() (activePreempt, activeGoSpawn bool) {
	if a.pf.hasCCallback || a.opts.PluginHostOpenWorld || a.anyMissingReach {
		return a.opts.EnableLoopPreempt, a.pf.caps.RuntimeInitFlags&goir.UsesGoSpawn != 0
	}
	activeGoSpawn = a.hasActiveGoSpawn()
	return a.opts.EnableLoopPreempt && activeGoSpawn, activeGoSpawn
}

func (a *analyzeState) hasActiveGoSpawn() bool {
	if a.pf.caps.RuntimeInitFlags&goir.UsesGoSpawn == 0 {
		return false
	}

	// Package-level or live init-statement UsesGoSpawn flags always activate.
	for _, pkgPath := range a.sortedPkgPaths {
		if !a.pkgReachable[pkgPath] {
			continue
		}
		s := a.pkgByPath[pkgPath]
		if s == nil || s.Reach == nil {
			return true
		}
		if s.Reach.ReachUses.RuntimeInit&goir.UsesGoSpawn != 0 {
			return true
		}
		live := a.initStmtLive[pkgPath]
		for idx, stmt := range s.Reach.InitStmts {
			if idx < len(live) && live[idx] && stmt.ReachUses.RuntimeInit&goir.UsesGoSpawn != 0 {
				return true
			}
		}
	}

	// Coupled least fixed point over (activeFunc, activeSym, activeVisibleTypes):
	// under allMTActivated in a closed type domain, a named receiver's methods
	// only become reflect-callable once an already-active function boxes that
	// type (or a parent/child/method-type closure of an actively boxed type),
	// preventing dead speculative methods (e.g. (*sync.WaitGroup).Add calling
	// abi.Escape[*sync.WaitGroup]) from self-seeding their own receiver.
	activeFunc := make(map[string]bool, len(a.funcReachable))
	activeSym := make(map[string]bool)
	activeSlot := make(map[string]bool)
	var funcQ []string
	var symQ []string

	markFunc := func(sym string) {
		if sym == "" || activeFunc[sym] || !a.funcReachable[sym] {
			return
		}
		activeFunc[sym] = true
		funcQ = append(funcQ, sym)
	}
	markSym := func(sym string) {
		if sym == "" || activeSym[sym] {
			return
		}
		activeSym[sym] = true
		symQ = append(symQ, sym)
	}

	// Build receiver -> reachable methods index and type-domain graph when
	// allMTActivated is active inside a closed type domain.
	closedReflectMT := a.allMTActivated && a.pf.closedTypeDomain && !a.pf.caps.UsesDirectTypeLinks
	var methodsByNamedRecv map[string][]string
	var typeChildren map[string][]string
	var methodEdgesByRecv map[string][]goir.MethodTypeEdge
	var activeVis map[string]bool
	var visQ []string
	allMethodMeta := a.pf.caps.MethodMetadataObservable()
	canSynthesizePtr := a.pf.caps.UsesReflectTypeSynth || a.pf.caps.NeedsTypeLinks

	markVisType := func(tk string) {
		if !closedReflectMT || tk == "" || tk == "invalid" || activeVis[tk] {
			return
		}
		activeVis[tk] = true
		visQ = append(visQ, tk)
	}

	if closedReflectMT {
		methodsByNamedRecv = make(map[string][]string)
		typeChildren = make(map[string][]string)
		methodEdgesByRecv = make(map[string][]goir.MethodTypeEdge)
		activeVis = make(map[string]bool)
		for _, pkgPath := range a.sortedPkgPaths {
			s := a.pkgByPath[pkgPath]
			if s == nil {
				continue
			}
			for parent, children := range s.TypeChildren {
				if len(children) > 0 {
					typeChildren[parent] = append(typeChildren[parent], children...)
				}
			}
			for _, edge := range s.MethodTypeChildren {
				if edge.Receiver != "" && len(edge.Types) > 0 {
					methodEdgesByRecv[edge.Receiver] = append(methodEdgesByRecv[edge.Receiver], edge)
				}
			}
			if !a.pkgReachable[pkgPath] {
				continue
			}
			for i := range s.Funcs {
				fs := &s.Funcs[i]
				if fs.IsDecl || fs.NoInterface || !isMethodFuncSym(fs.Sym) {
					continue
				}
				if nk, ok := methodRecvNamedKey(fs.Sym); ok {
					methodsByNamedRecv[nk] = append(methodsByNamedRecv[nk], fs.Sym)
				} else if a.pf.caps.UsesReflectTypeSynth {
					// Anonymous struct/interface method when StructOf/type-synth is reachable.
					markFunc(fs.Sym)
				}
			}
		}
	}

	// 1. Seed entry roots (matching seedRoots).
	entryPath := a.opts.EntryID
	if entryPath == "" {
		if _, ok := a.pkgByPath["main"]; ok {
			entryPath = "main"
		}
	}
	seedEntry := func(entry *goir.RawSummary) {
		explicit := 0
		for i := range entry.Funcs {
			fs := &entry.Funcs[i]
			if fs.Sym != "" && isEntryRootFunc(entry.PkgPath, fs) {
				markFunc(fs.Sym)
				explicit++
			}
		}
		if explicit == 0 {
			for i := range entry.Funcs {
				fs := &entry.Funcs[i]
				if fs.Sym != "" && !isInitFuncSym(entry.PkgPath, fs.Sym) {
					markFunc(fs.Sym)
				}
			}
		}
	}
	if entryPath != "" {
		if entry := a.pkgByPath[entryPath]; entry != nil {
			seedEntry(entry)
		}
	} else {
		anyRoot := false
		for _, pkgPath := range a.sortedPkgPaths {
			s := a.pkgByPath[pkgPath]
			for i := range s.Funcs {
				if s.Funcs[i].IsRoot && s.Funcs[i].Sym != "" {
					markFunc(s.Funcs[i].Sym)
					anyRoot = true
				}
			}
		}
		if !anyRoot {
			for _, pkgPath := range a.sortedPkgPaths {
				seedEntry(a.pkgByPath[pkgPath])
			}
		}
	}

	// 2. Seed reachable package initializers, live init refs, asm refs, and
	//    explicit IsRoot (//export / //go:wasmexport / weak) entrypoints.
	for _, pkgPath := range a.sortedPkgPaths {
		if !a.pkgReachable[pkgPath] {
			continue
		}
		s := a.pkgByPath[pkgPath]
		if s == nil {
			continue
		}
		if a.pkgInitReachable[pkgPath] {
			for i := range s.Funcs {
				if fs := &s.Funcs[i]; fs.Sym != "" && isInitFuncSym(pkgPath, fs.Sym) {
					markFunc(fs.Sym)
				}
			}
		}
		for i := range s.Funcs {
			if fs := &s.Funcs[i]; fs.Sym != "" && fs.IsRoot {
				markFunc(fs.Sym)
			}
		}
		if s.Reach != nil {
			for _, asmSym := range s.Reach.AsmRefs {
				markSym(asmSym)
			}
			live := a.initStmtLive[pkgPath]
			for idx, stmt := range s.Reach.InitStmts {
				if idx < len(live) && live[idx] {
					for _, ref := range stmt.Refs {
						markSym(ref)
					}
				}
			}
		}
	}

	// 3. When allMTActivated runs in an open type domain (UsesDirectTypeLinks),
	//    conservatively seed all retained methods. When only named interface
	//    method keys are live (no allMTActivated), seed matching method keys.
	if a.allMTActivated && !closedReflectMT {
		for _, pkgPath := range a.sortedPkgPaths {
			if !a.pkgReachable[pkgPath] {
				continue
			}
			s := a.pkgByPath[pkgPath]
			if s == nil {
				continue
			}
			for i := range s.Funcs {
				fs := &s.Funcs[i]
				if !fs.IsDecl && !fs.NoInterface && isMethodFuncSym(fs.Sym) {
					markFunc(fs.Sym)
				}
			}
		}
		for _, methods := range a.liveBoxedBySlot {
			for m := range methods {
				markSym(m)
			}
		}
	} else if !a.allMTActivated && len(a.liveMethodNames) > 0 {
		for mk := range a.liveMethodNames {
			for sym := range a.liveBoxedByMethodKey[mk] {
				markSym(sym)
			}
			for _, pkgPath := range a.sortedPkgPaths {
				if !a.pkgReachable[pkgPath] {
					continue
				}
				for _, sym := range a.pkgMethodsByKey[pkgPath][mk] {
					markFunc(sym)
				}
			}
		}
	}

	// 4. Drain coupled fixed point over active syms, funcs, and reflect-visible types.
	for funcHead, symHead, visHead := 0, 0, 0; funcHead < len(funcQ) || symHead < len(symQ) || visHead < len(visQ); {
		for symHead < len(symQ) {
			sym := symQ[symHead]
			symHead++
			markFunc(sym)
			for _, ownerPkg := range a.symRefsPkg[sym] {
				if !a.pkgReachable[ownerPkg] {
					continue
				}
				if s := a.pkgByPath[ownerPkg]; s != nil && s.Reach != nil {
					for _, ref := range s.Reach.SymbolRefs[sym] {
						markSym(ref)
					}
				}
			}
		}
		for funcHead < len(funcQ) {
			sym := funcQ[funcHead]
			funcHead++
			rec, ok := a.funcBySym[sym]
			if !ok {
				continue
			}
			fs := rec.fs
			housekeeping := isStdlibHousekeepingFinalizerOnly(sym, fs)
			if fs.ReachUses.RuntimeInit&goir.UsesGoSpawn != 0 && !housekeeping {
				return true
			}
			if closedReflectMT {
				for _, tk := range fs.BoxedTypes {
					markVisType(tk)
				}
			}
			for _, callee := range fs.DirectCalls {
				if housekeeping && (callee == "runtime.SetFinalizer" ||
					callee == "runtime.gcAddCleanup" ||
					strings.HasPrefix(callee, "runtime.AddCleanup[")) {
					continue
				}
				markSym(callee)
			}
			for _, ref := range fs.DataRefs {
				markSym(ref)
			}
			activateSlot := func(sl string) {
				if sl == "" || activeSlot[sl] {
					return
				}
				slotStack := []string{sl}
				for len(slotStack) > 0 {
					cur := slotStack[len(slotStack)-1]
					slotStack = slotStack[:len(slotStack)-1]
					if activeSlot[cur] {
						continue
					}
					activeSlot[cur] = true
					for m := range a.liveBoxedBySlot[cur] {
						markSym(m)
					}
					for emb := range a.slotDelegations[cur] {
						if !activeSlot[emb] {
							slotStack = append(slotStack, emb)
						}
					}
				}
			}
			for _, sl := range fs.IfaceCallSlots {
				activateSlot(sl)
			}
			for _, pic := range fs.ParamIfaceCalls {
				activateSlot(pic.SlotKey)
			}
		}
		for visHead < len(visQ) {
			tk := visQ[visHead]
			visHead++
			baseKey := strings.TrimPrefix(tk, "*")
			for _, m := range methodsByNamedRecv[baseKey] {
				markFunc(m)
			}
			for _, ch := range typeChildren[tk] {
				markVisType(ch)
			}
			for _, edge := range methodEdgesByRecv[tk] {
				if allMethodMeta || a.liveMethodNames[edge.MethodKey] {
					for _, mt := range edge.Types {
						markVisType(mt)
					}
				}
			}
			if canSynthesizePtr && !strings.HasPrefix(tk, "*") {
				ptrKey := "*" + tk
				for _, edge := range methodEdgesByRecv[ptrKey] {
					if allMethodMeta || a.liveMethodNames[edge.MethodKey] {
						markVisType(ptrKey)
						break
					}
				}
			}
		}
	}
	return false
}

// collectClosedFuncSigs indexes reachable typed OpCallIndirect signatures and
// matching address-taken/closure FuncValSigs targets when closed-world indirect
// signature partitioning is sound (closed world and complete Reach metadata).
// When reflect.MakeFunc is reachable, only signatures soundly producible by
// MakeFunc are marked unknown while unrelated signatures and static
// ParamCallMask call sites stay closed. Package runtime is excluded because
// its non-whitelisted trampolines (rtReflectCallDispatch, gcInvokeFinalizer)
// cast raw unsafe.Pointer code pointers to synthetic ABI signatures;
// compiler-owned internal/sync HashTrieMap hash/equal hooks stay handled
// independently by isNonSuspendingRuntimeSig.
func (a *analyzeState) collectClosedFuncSigs(reachFuncs []funcRecord, funcID map[string]int, nodeBase int, noEsc []uint64) closedFuncSigIndex {
	if a.opts.PluginHostOpenWorld || a.anyMissingReach {
		return closedFuncSigIndex{}
	}
	sigSet := make(map[string]struct{})
	for _, rec := range reachFuncs {
		if a.effectiveSharedStd[rec.pkgPath] || rec.pkgPath == "runtime" {
			continue
		}
		for _, sk := range rec.fs.IndirectCallSigs {
			if sk != "" {
				sigSet[sk] = struct{}{}
			}
		}
		for _, ps := range rec.fs.ParamCallSigs {
			if ps.SigKey != "" {
				sigSet[ps.SigKey] = struct{}{}
			}
		}
		for _, fc := range rec.fs.FactoryClosureCalls {
			if fc.CallArgs.Callee != "" {
				sigSet[fc.CallArgs.Callee] = struct{}{}
			}
		}
		for _, gc := range rec.fs.GlobalFuncCalls {
			if gc.SigKey != "" {
				sigSet[gc.SigKey] = struct{}{}
			}
		}
	}
	idx := closedFuncSigIndex{enabled: true}
	if len(sigSet) == 0 {
		return idx
	}
	idx.sigs = make([]string, 0, len(sigSet))
	for sk := range sigSet {
		idx.sigs = append(idx.sigs, sk)
	}
	slices.Sort(idx.sigs)
	idx.nodeID = make(map[string]int, len(idx.sigs))
	idx.targets = make(map[string][]int, len(idx.sigs))
	idx.unknown = make(map[string]bool)
	for i, sk := range idx.sigs {
		idx.nodeID[sk] = nodeBase + i
	}
	seenEdge := make(map[uint64]struct{})
	addTarget := func(sk, targetSym string) {
		sid, needed := idx.nodeID[sk]
		if !needed {
			return
		}
		if tid, ok := funcID[targetSym]; ok {
			ek := (uint64(sid) << 32) | uint64(uint32(tid))
			if _, dup := seenEdge[ek]; !dup {
				seenEdge[ek] = struct{}{}
				idx.targets[sk] = append(idx.targets[sk], tid)
			}
		} else {
			idx.unknown[sk] = true
		}
	}
	for _, rec := range reachFuncs {
		for _, fvt := range rec.fs.FuncValSigs {
			addTarget(fvt.SigKey, fvt.TargetSym)
		}
		for _, sv := range rec.fs.ScopedFuncValSigs {
			// Callee == "" marks a non-escaping direct OpCallIndirect/OpDeferPush
			// target kept only so published funcSigNoSuspend/funcSigNoPanic facts
			// stay sound for un-devirtualized indirect calls/defers.
			if sv.Callee == "" {
				continue
			}
			// Promote a single-callee func arg into the global signature bucket
			// ONLY if the callee (or factory-returned closure when ViaFactoryRet)
			// may escape ParamIdx outside a tracked closure factory.
			if sv.ViaFactoryRet {
				if fid, ok := funcID[sv.Callee]; ok && sv.ParamIdx < 64 {
					if c1 := reachFuncs[fid].fs.FactoryClosureSym; c1 != "" {
						if c1ID, okC := funcID[c1]; okC && c1ID < len(noEsc) && noEsc[c1ID]&(1<<sv.ParamIdx) != 0 {
							continue
						}
					}
				}
				addTarget(sv.SigKey, sv.TargetSym)
				continue
			}
			if cid, ok := funcID[sv.Callee]; ok {
				if sv.ParamIdx < 64 {
					if cid < len(noEsc) && noEsc[cid]&(1<<sv.ParamIdx) != 0 {
						continue
					}
					cfs := reachFuncs[cid].fs
					if cfs.FactoryClosureSym != "" && cfs.FactoryClosureParamMask&(1<<sv.ParamIdx) != 0 {
						continue
					}
				}
			}
			addTarget(sv.SigKey, sv.TargetSym)
		}
	}
	a.collectReachableGlobalFuncValSigs(&idx, funcID, seenEdge)
	if a.funcReachable["reflect.MakeFunc"] {
		a.markMakeFuncUnknownSigs(&idx, reachFuncs)
	}
	a.markReflectMethodFuncUnknownSigs(&idx)
	return idx
}
