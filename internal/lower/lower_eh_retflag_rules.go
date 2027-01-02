package lower

import (
	"strings"

	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/ssa"
	"github.com/xgo-dev/llgo/target"
)

// targetUsesNativeEH reports whether spec supports a Tier-3 native unwind
// bridge (Itanium DWARF on Darwin/Linux or Win64 SEH on Windows amd64).
func targetUsesNativeEH(spec *target.Spec) bool {
	if spec == nil || spec.UsesDwarfEH() {
		return spec == nil || !spec.UsesReturnFlagEH()
	}
	if spec.UsesReturnFlagEH() {
		return false
	}
	isWin := spec.IsWindows() || strings.EqualFold(strings.TrimSpace(spec.GOOS), "windows")
	return isWin && strings.EqualFold(strings.TrimSpace(spec.GOARCH), "amd64")
}

// computeCGUNoUnwind computes the intra-CGU fixed-point set of defined
// functions proven never to unwind via Return-Flag EH, so standalone/no-IPA
// builds (facts == nil) still elide ehPending checks and runtime.gTLS reloads
// on pure intra-CGU leaf calls.
func computeCGUNoUnwind(cgu *lir.CGU, facts *ipa.ProgramFacts, implicitNilFuncs map[string]bool) map[string]bool {
	res := make(map[string]bool, len(cgu.Funcs))
	for _, fn := range cgu.Funcs {
		if fn != nil && fn.NumBlocks() > 0 && fn.Spec.HasAttr(lir.AttrNoUnwind) && !implicitNilFuncs[fn.Spec.Sym] {
			res[fn.Spec.Sym] = true
		}
	}
	changed := true
	for changed {
		changed = false
		for _, fn := range cgu.Funcs {
			if fn == nil || fn.NumBlocks() == 0 || fn.Spec.Linkage == lir.LinkAvailableExternally {
				continue
			}
			sym := fn.Spec.Sym
			if res[sym] || implicitNilFuncs[sym] || isTier3BridgeSym(sym) || isReturnFlagEHInternalSym(sym) {
				continue
			}
			if canFuncUnwindLocal(fn, facts, res) {
				continue
			}
			res[sym] = true
			changed = true
		}
	}
	return res
}

func canFuncUnwindLocal(fn *lir.Func, facts *ipa.ProgramFacts, cguNoUnwind map[string]bool) bool {
	for bi := range fn.NumBlocks() {
		b := fn.BlockAt(bi)
		if b.Kind() == lir.BlockInvoke {
			return true
		}
		for vi := range b.NumValues() {
			v := b.Value(vi)
			if v.Op == lir.OpLandingPad || v.Op == lir.OpResume || v.Op == lir.OpInlineAsm || v.Op == lir.OpCallIndirect ||
				(v.Op == lir.OpCall && !isReturnFlagNonUnwindingCall(v, facts, cguNoUnwind)) {
				return true
			}
		}
	}
	return false
}

func ehSlotSizeForTarget(spec *target.Spec, wordSize, addrSize int64) int64 {
	if spec != nil && spec.UsesReturnFlagEH() && wordSize <= 4 {
		if addrSize == 2 {
			return 16
		}
		return 32
	}
	return 64
}

// isFatalAbortSym reports whether sym is a fatal runtime abort (osExit(2))
// that never returns normally and never unwinds via Return-Flag EH.
// Note: sync.fatal/sync.throw and internal/sync.fatal/internal/sync.throw call
// gopanic and return via Return-Flag EH, so they MUST NOT carry AttrNoReturn.
func isFatalAbortSym(sym string) bool {
	return sym == "internal/runtime/maps.fatal"
}

type retFlagEHTypes struct {
	voidT    lir.TypeID
	i1T      lir.TypeID
	i8T      lir.TypeID
	i32T     lir.TypeID
	ptrT     lir.TypeID
	ptrAlign int64
	i32Align int64
}

func ensureRetFlagEHTypes(cgu *lir.CGU) retFlagEHTypes {
	ptrAlign, i32Align := cgu.AddrSize, int64(4)
	if cgu.AddrSize == 2 {
		ptrAlign, i32Align = 1, 1
	}
	t := retFlagEHTypes{ptrAlign: ptrAlign, i32Align: i32Align}
	for i := 0; i < cgu.NumTypes(); i++ {
		tid := lir.TypeID(i)
		pt := cgu.Type(tid)
		switch {
		case pt.Kind() == lir.PhysVoid && t.voidT == 0:
			t.voidT = tid
		case pt.Kind() == lir.PhysI1 && t.i1T == 0:
			t.i1T = tid
		case pt.Kind() == lir.PhysI8 && t.i8T == 0:
			t.i8T = tid
		case pt.Kind() == lir.PhysI32 && t.i32T == 0 && pt.Align() == i32Align:
			t.i32T = tid
		case pt.Kind() == lir.PhysPtr && t.ptrT == 0 && pt.Align() == ptrAlign:
			t.ptrT = tid
		}
	}
	ensure := func(cur lir.TypeID, k lir.PhysKind, sz, al int64) lir.TypeID {
		if cur != 0 {
			return cur
		}
		return cgu.AddType(k, sz, al)
	}
	t.voidT = ensure(t.voidT, lir.PhysVoid, 0, 1)
	t.i1T = ensure(t.i1T, lir.PhysI1, 1, 1)
	t.i8T = ensure(t.i8T, lir.PhysI8, 1, 1)
	t.i32T = ensure(t.i32T, lir.PhysI32, 4, i32Align)
	t.ptrT = ensure(t.ptrT, lir.PhysPtr, cgu.AddrSize, ptrAlign)
	return t
}

func ensureRetFlagExternGlobal(cgu *lir.CGU, sym string, tid lir.TypeID, align int64, tls lir.TLSModel) {
	for i := range cgu.Globals {
		if cgu.Globals[i].Sym == sym {
			return
		}
	}
	cgu.Globals = append(cgu.Globals, lir.Global{
		Sym: sym, TypeID: tid, Linkage: lir.LinkExternal, TLSModel: tls, ExternDecl: true, Align: int32(align),
	})
}

func isTier3BridgeSym(sym string) bool {
	switch sym {
	case "runtime.ehBridgeRaiseNative", "runtime.ehBridgeResumeFault",
		"runtime.ehResumeFaultOrSetUnwind", "runtime.ehRaiseFaultVal",
		"runtime.ehFaultAnchor", "runtime.ehWinUnwind", "runtime.ehUnwindResume",
		"_Unwind_Resume", "runtime.rtPanicFault":
		return true
	}
	return false
}

func isReturnFlagEHInternalSym(sym string) bool {
	switch sym {
	case "runtime.ehRaisePanicVal", "runtime.gopanic", "runtime.ehRaiseGoexit", "runtime.ehRethrow",
		"runtime.ehCheckUncaught", "runtime.ehTakeUnwind", "runtime.ehSetUnwind", "runtime.ehBridgeCatchNative",
		"runtime.ehBridgePrepareNative", "runtime.ehPrintUncaughtAndExit", "runtime.ehPrintPanicVal",
		"runtime.ehWriteStr", "runtime.ehWriteBytes", "runtime.ehWriteUint", "runtime.ehWriteInt",
		"runtime.ehWriteHex", "runtime.ehWriteFloat32", "runtime.ehWriteFloat64", "runtime.ehWriteComplex64",
		"runtime.ehWriteComplex128", "runtime.ehWriteIndented", "runtime.ehWriteIndentedStr",
		"runtime.ehEnterLpad", "__llgo_eh_enter_lpad", "runtime.ehEndCatch", "__llgo_eh_end_catch",
		"runtime.ehPersonality", "__llgo_eh_personality", "runtime.gorecover", "runtime.gorecoverDefer",
		"runtime.ehRecoverDirect", "runtime.ehAllocException", "runtime.ehFreeException", "runtime.ehReleaseEx",
		"runtime.ehCatchGoexit", "runtime.ehCatchStepResume", "runtime.ehFinishOrCrashUnwind",
		"runtime.ehUnlinkAndCrashUncaught", "runtime.ehSaveAndClear", "runtime.ehRestore", "runtime.ehResetRoot",
		"runtime.ehSaveRelease", "runtime.ehScanM", "runtime.ehScanRoots", "runtime.ehScanFallbackRoots",
		"runtime.ehScanPanicPtr", "runtime.ehScanSlotChain", "runtime.ehActivePanicPtr", "runtime.ehInUnwind",
		"runtime.ehIsGoException", "runtime.ehIsFaultException", "runtime.ehGetUnwind", "runtime.ehSetUnwindRaw",
		"runtime.ehGetSlot", "runtime.ehSetSlot", "runtime.ehGetPanic", "runtime.ehSetPanic", "runtime.ehGetDepth",
		"runtime.ehSetDepth", "runtime.ehPopFreeEx", "runtime.ehPushFreeEx", "runtime.ehTryPauseStepResume",
		"runtime.ehHasWorkAndSchedule", "runtime.ehCaptureInlineTrace", "runtime.ehWalkFPBacktrace",
		"runtime.ehInitPanicChainAndTrace", "runtime.ehPruneWrapOnEnterLpad", "runtime.ehEnterWrap",
		"runtime.ehEnterWrapWithCaller", "runtime.ehLeaveWrap", "runtime.ehBacktrace", "runtime.ehBacktraceWithFP",
		"runtime.ehBacktraceUnwindWithFP", "runtime.ehBacktraceCallback", "runtime.ehResolveFaultLP",
		"runtime.ehStopFn", "runtime.ehWinCallerEstablisher", "runtime.ehWinCallerEstablishers2":
		return true
	}
	return false
}

func isReturnFlagNonUnwindingCall(v *lir.Value, facts *ipa.ProgramFacts, cguNoUnwind map[string]bool) bool {
	if v.HasFlag(lir.FlagNoUnwind) || v.HasFlag(lir.FlagNativeEH) {
		return true
	}
	if v.Op != lir.OpCall || v.AuxSym == "" {
		return false
	}
	sym := v.AuxSym
	if isFatalAbortSym(sym) || strings.HasPrefix(sym, "llvm.") ||
		strings.HasPrefix(sym, "wasi_snapshot_preview1.") || strings.HasPrefix(sym, gojsRawImportPrefix) ||
		strings.HasPrefix(sym, "gojs.") || strings.HasPrefix(sym, "__llgo_eh_") || strings.HasPrefix(sym, "__llgo.ctrap.") ||
		isNoUnwindRuntimeCall(sym) || cguNoUnwind[sym] {
		return true
	}
	switch sym {
	case "runtime.ehCheckUncaught", "runtime.ehCatchGoexit", "runtime.ehCatchStepResume",
		"runtime.ehEnterWrap", "runtime.ehEnterWrapWithCaller", "runtime.ehLeaveWrap",
		"runtime.ehEnterLpad", "runtime.ehEndCatch", "runtime.ehFinishOrCrashUnwind",
		"runtime.ehUnlinkAndCrashUncaught", "runtime.ehPruneWrapOnEnterLpad":
		return true
	}
	return facts != nil && facts.Func(sym).Reachable() && !facts.Func(sym).MayPanic()
}

func isCoroUnwindRetFunc(pkg *goir.Package, goFn goir.Func, fn *lir.Func) bool {
	if fn == nil || len(fn.Spec.Sig.Results) != 1 {
		return false
	}
	sym := fn.Spec.Sym
	if (goFn.Valid() && isCoroResumeFunc(pkg, goFn)) || strings.HasSuffix(sym, "$resume") {
		return true
	}
	switch sym {
	case "runtime.panicDeferResume", "runtime.goexitDeferResume",
		"runtime.rtRethrowChildResume", "runtime.rtRecoverWrapResume",
		"runtime.rtForwardWrapResume", "runtime.rtCallResume",
		"runtime.rtReflectMakeFuncResume", "runtime.rtWasmMakeFuncResume", "runtime.rtWasmReflectCallResume":
		return true
	}
	return false
}

func funcCallsDeferUnwindOrChain(fn *lir.Func) bool {
	for bi := range fn.NumBlocks() {
		b := fn.BlockAt(bi)
		for vi := range b.NumValues() {
			v := b.Value(vi)
			if v.Op == lir.OpCall &&
				(strings.HasSuffix(v.AuxSym, "$deferUnwind") || strings.HasSuffix(v.AuxSym, ".$deferChain")) {
				return true
			}
		}
	}
	return false
}

func shouldTrackReturnFlagDepth(
	pkg *goir.Package,
	fn *lir.Func,
	goFn goir.Func,
	facts *ipa.ProgramFacts,
	mayRecover map[string]bool,
) bool {
	if pkg == nil || fn.Spec.Sig.CallConv != lir.CCGo || fn.Spec.HasAttr(lir.AttrWrapper) {
		return false
	}
	pkgPath, sym := pkg.PkgPath(), fn.Spec.Sym
	if pkgPath == "runtime" || strings.HasPrefix(sym, "rtti.") || strings.HasPrefix(sym, "__llgo") {
		return false
	}
	ownerSym := sym
	if goFn.Valid() {
		if goFn.IsWrapper() || isCoroDeferUnwindFunc(pkg, goFn) || goFn.IsCoroResumeUnwind() {
			return false
		}
		if goFn.IsCoroResume() {
			origSym, meta, hasMeta := resolveCoroOwnerMeta(pkg, sym)
			if hasMeta && meta.IsSingleBody {
				return false
			}
			ownerSym = origSym
			if ownerFn := pkg.Func(ownerSym); ownerFn.Valid() &&
				(ownerFn.IsWrapper() || isCoroDeferUnwindFunc(pkg, ownerFn)) {
				return false
			}
		}
	}
	if isReflectTransparentBridgeSym(pkgPath, ownerSym) {
		return false
	}
	lookupSym := sym
	if !goFn.Valid() && strings.HasSuffix(sym, "$go") {
		if base := strings.TrimSuffix(sym, "$go"); pkg.Func(base).IsDefined() {
			lookupSym = base
		}
	}
	if facts != nil && facts.IsSharedStdPkg(pkgPath) {
		return symMayRecoverForPkg(pkg, facts, mayRecover, lookupSym) ||
			(ownerSym != sym && symMayRecoverForPkg(pkg, facts, mayRecover, ownerSym)) ||
			funcCallsDeferUnwindOrChain(fn)
	}
	if facts != nil {
		targetSym := lookupSym
		if ownerSym != sym && !facts.Func(lookupSym).Reachable() && facts.Func(ownerSym).Reachable() {
			targetSym = ownerSym
		}
		if ff := facts.Func(targetSym); ff.Reachable() {
			return ff.NeedsEHCallDepth()
		}
		if ownerSym != sym && ownerSym != targetSym {
			if ff := facts.Func(ownerSym); ff.Reachable() {
				return ff.NeedsEHCallDepth()
			}
		}
		return funcLIRNeedsEHCallDepth(fn, facts)
	}
	if funcCallsDeferUnwindOrChain(fn) {
		return true
	}
	return symMayRecoverForPkg(pkg, nil, mayRecover, lookupSym) ||
		(ownerSym != sym && symMayRecoverForPkg(pkg, nil, mayRecover, ownerSym))
}

func isNoBareRecoverSynthesizedCall(sym string, facts *ipa.ProgramFacts) bool {
	if strings.HasPrefix(sym, "llvm.") || isFatalAbortSym(sym) ||
		strings.HasPrefix(sym, "wasi_snapshot_preview1.") || strings.HasPrefix(sym, gojsRawImportPrefix) ||
		strings.HasPrefix(sym, "gojs.") || strings.HasPrefix(sym, "__llgo.ctrap.") {
		return true
	}
	if strings.HasPrefix(sym, "runtime.eh") || strings.HasPrefix(sym, "runtime.gorecover") ||
		strings.HasPrefix(sym, "runtime.rtDefer") || strings.HasPrefix(sym, "__llgo_eh_") ||
		strings.HasSuffix(sym, "$deferUnwind") || strings.HasSuffix(sym, ".$deferChain") {
		return false
	}
	if sym == "runtime.rtRegisterTypelinks" || sym == "runtime.gcRegisterRootTable" || isNoUnwindRuntimeCall(sym) {
		return true
	}
	return facts != nil && facts.Func(sym).Reachable() && !facts.Func(sym).MayBareRecover()
}

func funcLIRNeedsEHCallDepth(fn *lir.Func, facts *ipa.ProgramFacts) bool {
	for bi := range fn.NumBlocks() {
		b := fn.BlockAt(bi)
		if b.Kind() == lir.BlockInvoke {
			return true
		}
		for vi := range b.NumValues() {
			v := b.Value(vi)
			if v.Op == lir.OpCallIndirect || v.Op == lir.OpLandingPad || v.Op == lir.OpInlineAsm {
				return true
			}
			if v.Op == lir.OpCall && (v.AuxSym == "" || !isNoBareRecoverSynthesizedCall(v.AuxSym, facts)) {
				return true
			}
		}
	}
	return false
}

func isCallSiteSafeNoPanicSliceOrStrOp(fn *lir.Func, v *lir.Value, wordSize int64, rttiSizes map[string]uint64) bool {
	if v == nil || v.Op != lir.OpCall {
		return false
	}
	var maxAlloc uint64
	if wordSize == 8 {
		maxAlloc = uint64(1) << 48
	} else if wordSize == 4 {
		maxAlloc = (uint64(1) << 31) - 1
	} else {
		return false
	}
	switch v.AuxSym {
	case "runtime.makeslice":
		if v.NumArgs() < 3 {
			return false
		}
		lv, cv := fn.Value(v.ArgID(1)), fn.Value(v.ArgID(2))
		if lv.Op != lir.OpConstInt || cv.Op != lir.OpConstInt || lv.AuxInt < 0 || cv.AuxInt < lv.AuxInt || cv.AuxInt > 65536 {
			return false
		}
		if cv.AuxInt == 0 {
			return true
		}
		esz, ok := resolveRTTIElemSize(fn, v.ArgID(0), rttiSizes)
		return ok && (esz == 0 || uint64(cv.AuxInt) <= maxAlloc/esz)
	case "runtime.makesliceNoScanUninit", "runtime.makesliceNoScan":
		minArgs := 2
		if v.AuxSym == "runtime.makesliceNoScan" {
			minArgs = 3
		}
		if v.NumArgs() < minArgs {
			return false
		}
		esv, lv := fn.Value(v.ArgID(0)), fn.Value(v.ArgID(1))
		cv := lv
		if minArgs == 3 {
			cv = fn.Value(v.ArgID(2))
		}
		if esv.Op != lir.OpConstInt || lv.Op != lir.OpConstInt || cv.Op != lir.OpConstInt ||
			esv.AuxInt < 0 || lv.AuxInt < 0 || cv.AuxInt < lv.AuxInt || cv.AuxInt > 65536 {
			return false
		}
		return esv.AuxInt == 0 || cv.AuxInt == 0 || uint64(cv.AuxInt) <= maxAlloc/uint64(esv.AuxInt)
	case "runtime.concatstrings":
		if v.NumArgs() < 4 {
			return false
		}
		aMax, okA := boundedStrVal(fn, v.ArgID(1), maxAlloc, 0, false)
		bMax, okB := boundedStrVal(fn, v.ArgID(3), maxAlloc, 0, false)
		return okA && okB && aMax <= maxAlloc && bMax <= maxAlloc-aMax
	}
	return false
}

func boundedStrVal(fn *lir.Func, id ssa.ValueID, maxAlloc uint64, depth int, isHdr bool) (uint64, bool) {
	if id == ssa.NoValue || depth > 6 {
		return 0, false
	}
	v := fn.Value(id)
	switch v.Op {
	case lir.OpSelect:
		if v.NumArgs() == 3 {
			a, okA := boundedStrVal(fn, v.ArgID(1), maxAlloc, depth+1, isHdr)
			b, okB := boundedStrVal(fn, v.ArgID(2), maxAlloc, depth+1, isHdr)
			return max(a, b), okA && okB
		}
		return 0, false
	case lir.OpPhi:
		if v.NumArgs() == 0 || v.NumArgs() > 8 {
			return 0, false
		}
		var hi uint64
		for i := range v.NumArgs() {
			b, ok := boundedStrVal(fn, v.ArgID(i), maxAlloc, depth+1, isHdr)
			if !ok {
				return 0, false
			}
			hi = max(hi, b)
		}
		return hi, true
	}
	if isHdr {
		if v.Op == lir.OpConstZero {
			return 0, true
		}
		if v.Op == lir.OpInsertValue && v.NumArgs() == 2 {
			if v.AuxInt == 1 {
				return boundedStrVal(fn, v.ArgID(1), maxAlloc, depth+1, false)
			}
			return boundedStrVal(fn, v.ArgID(0), maxAlloc, depth+1, true)
		}
		return 0, false
	}
	switch v.Op {
	case lir.OpConstInt:
		return uint64(max(v.AuxInt, 0)), true
	case lir.OpSelectN:
		if v.NumArgs() == 1 && v.AuxInt == 1 {
			return boundedStrVal(fn, v.ArgID(0), maxAlloc, depth+1, true)
		}
	case lir.OpIAdd:
		if v.NumArgs() == 2 {
			a, okA := boundedStrVal(fn, v.ArgID(0), maxAlloc, depth+1, false)
			b, okB := boundedStrVal(fn, v.ArgID(1), maxAlloc, depth+1, false)
			return a + b, okA && okB && a <= maxAlloc && b <= maxAlloc-a
		}
	case lir.OpLoad:
		if v.NumArgs() == 1 && isIntStringLenLoad(fn, id, v.ArgID(0)) {
			return 4, true
		}
	}
	return 0, false
}

func isIntStringLenLoad(fn *lir.Func, loadID, addrID ssa.ValueID) bool {
	blk := fn.Block(fn.ValueBlock(loadID))
	for vi := 1; vi < blk.NumValues(); vi++ {
		if blk.ValueID(vi) == loadID {
			prev := fn.Value(blk.ValueID(vi - 1))
			return prev.Op == lir.OpCall && prev.AuxSym == "runtime.intstring" && prev.NumArgs() >= 2 && prev.ArgID(1) == addrID
		}
	}
	return false
}

type retFlagEHNeeds struct {
	hasTier2EH      bool
	hasTier2LPad    bool
	hasUnwindCall   bool
	hasNativeTier3  bool
	firstTier2LPad  ssa.BlockID
	entryWrapTokVal ssa.ValueID
}

func scanRetFlagEHNeeds(fn *lir.Func, facts *ipa.ProgramFacts, cguNoUnwind map[string]bool, wordSize int64, rttiSizes map[string]uint64) retFlagEHNeeds {
	var n retFlagEHNeeds
	n.firstTier2LPad = ssa.NoBlock
	n.entryWrapTokVal = ssa.NoValue
	for bi := range fn.NumBlocks() {
		bid := ssa.BlockID(bi)
		b := fn.Block(bid)
		invokeCtrl := ssa.NoValue
		if b.Kind() == lir.BlockInvoke {
			if b.NumControls() > 0 {
				invokeCtrl = b.Control(0)
			}
			if invokeCtrl != ssa.NoValue && fn.Value(invokeCtrl).HasFlag(lir.FlagNativeEH) {
				n.hasNativeTier3 = true
			} else {
				n.hasTier2EH = true
			}
		}
		for vi := range b.NumValues() {
			v := fn.Value(b.ValueID(vi))
			if bid == 0 && n.entryWrapTokVal == ssa.NoValue && v.Op == lir.OpCall &&
				(v.AuxSym == "runtime.ehEnterWrap" || v.AuxSym == "runtime.ehEnterWrapWithCaller") {
				n.entryWrapTokVal = v.ID
			}
			switch v.Op {
			case lir.OpLandingPad:
				if v.HasFlag(lir.FlagNativeEH) {
					n.hasNativeTier3 = true
				} else {
					n.hasTier2EH = true
					n.hasTier2LPad = true
					if n.firstTier2LPad == ssa.NoBlock {
						n.firstTier2LPad = bid
					}
				}
			case lir.OpResume:
				n.hasTier2EH = true
			case lir.OpCall, lir.OpCallIndirect:
				if v.ID != invokeCtrl && !isReturnFlagNonUnwindingCall(v, facts, cguNoUnwind) &&
					!isCallSiteSafeNoPanicSliceOrStrOp(fn, v, wordSize, rttiSizes) {
					n.hasUnwindCall = true
				}
			}
		}
	}
	return n
}

type shadowPair struct {
	tls   ssa.ValueID
	frame ssa.ValueID
}

func isRetFlagGCPush(v *lir.Value) bool {
	return v.Op == lir.OpCall && v.NumArgs() >= 2 && strings.HasPrefix(v.AuxSym, "runtime.gcPush")
}

func isRetFlagGCPop(v *lir.Value) bool {
	return v.Op == lir.OpCall && v.NumArgs() >= 2 && v.AuxSym == "runtime.gcPop"
}

func funcHasDeferFaultPath(pkg *goir.Package, facts *ipa.ProgramFacts, opts Options, fn *lir.Func, implicitNilFuncs map[string]bool, sym string) bool {
	if facts == nil || facts.HasPanicOnFault() {
		return true
	}
	if !targetUsesNativeEH(opts.Target) || !supportsImplicitNilCheck(opts) {
		return false
	}
	return (pkg != nil && pkg.PkgPath() == "runtime") || funcMayNilFaultForSym(pkg, facts, fn, implicitNilFuncs, sym)
}

func factsMayNilFaultForSym(pkg *goir.Package, facts *ipa.ProgramFacts, sym string) (mayNil, known bool) {
	if facts == nil {
		return false, false
	}
	if ff := facts.Func(sym); ff.Reachable() {
		return ff.MayNilFault(), true
	}
	base := sym
	if strings.HasSuffix(base, "$resume") {
		if ownerSym, _, ok := resolveCoroOwnerMeta(pkg, base); ok && ownerSym != "" {
			base = ownerSym
		} else {
			base = trimResumeSuffix(base)
		}
	}
	for _, sfx := range []string{"$resumeUnwind", "$deferUnwind", ".$deferChain", "$go"} {
		base = strings.TrimSuffix(base, sfx)
	}
	if base != "" && base != sym {
		if ff := facts.Func(base); ff.Reachable() {
			return ff.MayNilFault(), true
		}
	}
	return false, false
}

func funcMayNilFaultForSym(pkg *goir.Package, facts *ipa.ProgramFacts, preFn *lir.Func, implicitNilFuncs map[string]bool, sym string) bool {
	if implicitNilFuncs[sym] {
		return true
	}
	if facts == nil {
		return funcMayNilFaultLocal(preFn, pkg, implicitNilFuncs)
	}
	if mayNil, known := factsMayNilFaultForSym(pkg, facts, sym); known {
		return mayNil
	}
	return pkg != nil && pkg.Func(sym).IsDefined() && funcMayNilFaultLocal(preFn, pkg, implicitNilFuncs)
}

// funcMayNilFaultLocal is the conservative standalone fallback when facts == nil.
func funcMayNilFaultLocal(preFn *lir.Func, pkg *goir.Package, implicitNilFuncs map[string]bool) bool {
	if preFn == nil {
		return false
	}
	for bi := range preFn.NumBlocks() {
		b := preFn.BlockAt(bi)
		for vi := range b.NumValues() {
			v := b.Value(vi)
			if !(v.Op == lir.OpCall && pkg != nil && pkg.Func(v.AuxSym).IsDefined() && !implicitNilFuncs[v.AuxSym]) &&
				externalCallMayNilFault(v, nil, implicitNilFuncs) {
				return true
			}
		}
	}
	return false
}

func externalCallMayNilFault(v *lir.Value, facts *ipa.ProgramFacts, implicitNilFuncs map[string]bool) bool {
	if v.Op == lir.OpCallIndirect {
		return !v.HasFlag(lir.FlagNoUnwind)
	}
	if v.Op != lir.OpCall || v.AuxSym == "" {
		return false
	}
	csym := v.AuxSym
	if implicitNilFuncs[csym] {
		return true
	}
	if v.HasFlag(lir.FlagNoUnwind) || strings.HasPrefix(csym, "runtime.") || strings.HasPrefix(csym, "__llgo") || strings.HasPrefix(csym, "llvm.") {
		return false
	}
	if facts != nil {
		if ff := facts.Func(csym); ff.Reachable() {
			return ff.MayNilFault()
		}
		base := strings.TrimSuffix(strings.TrimSuffix(strings.TrimSuffix(csym, "$go"), "$deferUnwind"), ".$deferChain")
		if base != "" && base != csym {
			if ff := facts.Func(base); ff.Reachable() {
				return ff.MayNilFault()
			}
		}
	}
	return true
}

func callValMayNilFault(v *lir.Value, cguDef, cguMayNilFault map[string]bool, facts *ipa.ProgramFacts, implicitNilFuncs map[string]bool) bool {
	if v.Op == lir.OpCall && cguDef[v.AuxSym] {
		return cguMayNilFault[v.AuxSym]
	}
	return externalCallMayNilFault(v, facts, implicitNilFuncs)
}

func hasNilFaultingTier2Invoke(preFn *lir.Func, cguDef, cguMayNilFault map[string]bool, facts *ipa.ProgramFacts, implicitNilFuncs map[string]bool) bool {
	if preFn == nil {
		return false
	}
	for bi := range preFn.NumBlocks() {
		b := preFn.BlockAt(bi)
		if b.Kind() == lir.BlockInvoke && b.NumControls() > 0 {
			if cv := preFn.Value(b.Control(0)); !cv.HasFlag(lir.FlagNativeEH) && callValMayNilFault(cv, cguDef, cguMayNilFault, facts, implicitNilFuncs) {
				return true
			}
		}
	}
	return false
}

func blockStartsWithPhi(b *lir.Block) bool {
	return b != nil && b.NumValues() > 0 && b.Value(0).Op == lir.OpPhi
}

func preFnHasTier2PredTo(preFn *lir.Func, rpo []ssa.BlockID, target ssa.BlockID) bool {
	targetHasPhi := blockStartsWithPhi(preFn.Block(target))
	for _, bid := range rpo {
		b := preFn.Block(bid)
		if b.Kind() != lir.BlockInvoke || b.NumSuccs() < 2 || b.Succ(1) != target {
			continue
		}
		if b.NumControls() > 0 {
			if cv := preFn.Value(b.Control(0)); cv.HasFlag(lir.FlagNativeEH) || (!targetHasPhi && cv.HasFlag(lir.FlagNoUnwind)) {
				continue
			}
		}
		return true
	}
	return false
}

func findB1AnchorBlock(preFn *lir.Func, dt *ssa.DomTree, targetLPad ssa.BlockID) ssa.BlockID {
	anchor := ssa.BlockID(0)
	tb := preFn.Block(targetLPad)
	for vi := range tb.NumValues() {
		v := tb.Value(vi)
		for ai := range v.NumArgs() {
			defBlk := preFn.ValueBlock(v.ArgID(ai))
			if defBlk != targetLPad && dt.Dominates(anchor, defBlk) && dt.Dominates(defBlk, targetLPad) {
				anchor = defBlk
			}
		}
	}
	return anchor
}

func copyRetFlagValDebug(dst, src *lir.Value) {
	if src.Loc.FileIdx != 0 || src.Loc.Line != 0 || src.Loc.Col != 0 {
		dst.SetLoc(src.Loc)
	}
	if src.InlSite != 0 {
		dst.SetInlSite(src.InlSite)
	}
}

func copyRetFlagBlockDebug(dst, src *lir.Block) {
	if tl := src.TermLoc(); tl.FileIdx != 0 || tl.Line != 0 || tl.Col != 0 {
		dst.SetTermLoc(tl)
	}
	if ti := src.TermInlSite(); ti != 0 {
		dst.SetTermInlSite(ti)
	}
}

func remapRetFlagDebugMeta(src *lir.FuncDebugMeta, valMap []ssa.ValueID) *lir.FuncDebugMeta {
	if src == nil {
		return nil
	}
	dst := &lir.FuncDebugMeta{Name: src.Name, Loc: src.Loc, IsGlue: src.IsGlue, RetDebugType: src.RetDebugType}
	lookup := func(id ssa.ValueID) ssa.ValueID {
		if id == ssa.NoValue || int(id) >= len(valMap) {
			return ssa.NoValue
		}
		return valMap[id]
	}
	if len(src.Vars) > 0 {
		dst.Vars = make([]lir.FuncVarMeta, 0, len(src.Vars))
		for _, vm := range src.Vars {
			cp := vm
			if vm.LocKind == lir.DebugLocValue || vm.LocKind == lir.DebugLocAddr {
				cp.ValueID = lookup(vm.ValueID)
				if cp.ValueID == ssa.NoValue && (vm.LocKind == lir.DebugLocAddr || cp.ArgIdx == 0) {
					continue
				}
			}
			dst.Vars = append(dst.Vars, cp)
		}
	}
	if len(src.InlSites) > 0 {
		dst.InlSites = make([]lir.DebugInlSite, len(src.InlSites))
		for i, inl := range src.InlSites {
			if inl.CallVal != ssa.NoValue {
				inl.CallVal = lookup(inl.CallVal)
			}
			dst.InlSites[i] = inl
		}
	}
	return dst
}
