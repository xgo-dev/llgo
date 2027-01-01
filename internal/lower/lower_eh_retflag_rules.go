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
	if spec == nil {
		return true
	}
	if spec.UsesReturnFlagEH() {
		return false
	}
	if spec.UsesDwarfEH() {
		return true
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
			switch v.Op {
			case lir.OpLandingPad, lir.OpResume, lir.OpInlineAsm, lir.OpCallIndirect:
				return true
			case lir.OpCall:
				if !isReturnFlagNonUnwindingCall(v, facts, cguNoUnwind) {
					return true
				}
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
	ptrAlign := cgu.AddrSize
	i32Align := int64(4)
	if cgu.AddrSize == 2 {
		ptrAlign = 1
		i32Align = 1
	}
	var t retFlagEHTypes
	t.ptrAlign = ptrAlign
	t.i32Align = i32Align
	for i := 0; i < cgu.NumTypes(); i++ {
		tid := lir.TypeID(i)
		pt := cgu.Type(tid)
		switch pt.Kind() {
		case lir.PhysVoid:
			if t.voidT == 0 {
				t.voidT = tid
			}
		case lir.PhysI1:
			if t.i1T == 0 {
				t.i1T = tid
			}
		case lir.PhysI8:
			if t.i8T == 0 {
				t.i8T = tid
			}
		case lir.PhysI32:
			if t.i32T == 0 && pt.Align() == i32Align {
				t.i32T = tid
			}
		case lir.PhysPtr:
			if t.ptrT == 0 && pt.Align() == ptrAlign {
				t.ptrT = tid
			}
		}
	}
	if t.voidT == 0 {
		t.voidT = cgu.AddType(lir.PhysVoid, 0, 1)
	}
	if t.i1T == 0 {
		t.i1T = cgu.AddType(lir.PhysI1, 1, 1)
	}
	if t.i8T == 0 {
		t.i8T = cgu.AddType(lir.PhysI8, 1, 1)
	}
	if t.i32T == 0 {
		t.i32T = cgu.AddType(lir.PhysI32, 4, i32Align)
	}
	if t.ptrT == 0 {
		t.ptrT = cgu.AddType(lir.PhysPtr, cgu.AddrSize, ptrAlign)
	}
	return t
}

func ensureRetFlagExternGlobal(cgu *lir.CGU, sym string, tid lir.TypeID, align int64, tls lir.TLSModel) {
	for i := range cgu.Globals {
		if cgu.Globals[i].Sym == sym {
			return
		}
	}
	cgu.Globals = append(cgu.Globals, lir.Global{
		Sym:        sym,
		TypeID:     tid,
		Linkage:    lir.LinkExternal,
		TLSModel:   tls,
		ExternDecl: true,
		Align:      int32(align),
	})
}

func isTier3BridgeSym(sym string) bool {
	switch sym {
	case "runtime.ehBridgeRaiseNative",
		"runtime.ehBridgeResumeFault",
		"runtime.ehResumeFaultOrSetUnwind",
		"runtime.ehRaiseFaultVal",
		"runtime.ehFaultAnchor",
		"runtime.ehWinUnwind",
		"runtime.ehUnwindResume",
		"_Unwind_Resume",
		"runtime.rtPanicFault":
		return true
	}
	return false
}

func isReturnFlagEHInternalSym(sym string) bool {
	switch sym {
	case "runtime.ehRaisePanicVal",
		"runtime.gopanic",
		"runtime.ehRaiseGoexit",
		"runtime.ehRethrow",
		"runtime.ehCheckUncaught",
		"runtime.ehTakeUnwind",
		"runtime.ehSetUnwind",
		"runtime.ehBridgeCatchNative",
		"runtime.ehBridgePrepareNative",
		"runtime.ehPrintUncaughtAndExit",
		"runtime.ehPrintPanicVal",
		"runtime.ehWriteStr",
		"runtime.ehWriteBytes",
		"runtime.ehWriteUint",
		"runtime.ehWriteInt",
		"runtime.ehWriteHex",
		"runtime.ehWriteFloat32",
		"runtime.ehWriteFloat64",
		"runtime.ehWriteComplex64",
		"runtime.ehWriteComplex128",
		"runtime.ehWriteIndented",
		"runtime.ehWriteIndentedStr",
		"runtime.ehEnterLpad", "__llgo_eh_enter_lpad",
		"runtime.ehEndCatch", "__llgo_eh_end_catch",
		"runtime.ehPersonality", "__llgo_eh_personality",
		"runtime.gorecover",
		"runtime.gorecoverDefer",
		"runtime.ehRecoverDirect",
		"runtime.ehAllocException",
		"runtime.ehFreeException",
		"runtime.ehReleaseEx",
		"runtime.ehCatchGoexit",
		"runtime.ehCatchStepResume",
		"runtime.ehFinishOrCrashUnwind",
		"runtime.ehUnlinkAndCrashUncaught",
		"runtime.ehSaveAndClear",
		"runtime.ehRestore",
		"runtime.ehResetRoot",
		"runtime.ehSaveRelease",
		"runtime.ehScanM",
		"runtime.ehScanRoots",
		"runtime.ehScanFallbackRoots",
		"runtime.ehScanPanicPtr",
		"runtime.ehScanSlotChain",
		"runtime.ehActivePanicPtr",
		"runtime.ehInUnwind",
		"runtime.ehIsGoException",
		"runtime.ehIsFaultException",
		"runtime.ehGetUnwind",
		"runtime.ehSetUnwindRaw",
		"runtime.ehGetSlot",
		"runtime.ehSetSlot",
		"runtime.ehGetPanic",
		"runtime.ehSetPanic",
		"runtime.ehGetDepth",
		"runtime.ehSetDepth",
		"runtime.ehPopFreeEx",
		"runtime.ehPushFreeEx",
		"runtime.ehTryPauseStepResume",
		"runtime.ehHasWorkAndSchedule",
		"runtime.ehCaptureInlineTrace",
		"runtime.ehWalkFPBacktrace",
		"runtime.ehInitPanicChainAndTrace",
		"runtime.ehPruneWrapOnEnterLpad",
		"runtime.ehEnterWrap",
		"runtime.ehEnterWrapWithCaller",
		"runtime.ehLeaveWrap",
		"runtime.ehBacktrace",
		"runtime.ehBacktraceWithFP",
		"runtime.ehBacktraceUnwindWithFP",
		"runtime.ehBacktraceCallback",
		"runtime.ehResolveFaultLP",
		"runtime.ehStopFn",
		"runtime.ehWinCallerEstablisher",
		"runtime.ehWinCallerEstablishers2":
		return true
	}
	return false
}

func isReturnFlagNonUnwindingCall(v *lir.Value, facts *ipa.ProgramFacts, cguNoUnwind map[string]bool) bool {
	if v.HasFlag(lir.FlagNoUnwind) || v.HasFlag(lir.FlagNativeEH) {
		return true
	}
	if v.Op != lir.OpCall {
		return false
	}
	sym := v.AuxSym
	if sym == "" {
		return false
	}
	if isFatalAbortSym(sym) {
		return true
	}
	if strings.HasPrefix(sym, "llvm.") ||
		strings.HasPrefix(sym, "wasi_snapshot_preview1.") ||
		strings.HasPrefix(sym, gojsRawImportPrefix) ||
		strings.HasPrefix(sym, "gojs.") ||
		strings.HasPrefix(sym, "__llgo_eh_") ||
		strings.HasPrefix(sym, "__llgo.ctrap.") ||
		sym == "runtime.ehCheckUncaught" ||
		sym == "runtime.ehCatchGoexit" ||
		sym == "runtime.ehCatchStepResume" ||
		sym == "runtime.ehEnterWrap" ||
		sym == "runtime.ehEnterWrapWithCaller" ||
		sym == "runtime.ehLeaveWrap" ||
		sym == "runtime.ehEnterLpad" ||
		sym == "runtime.ehEndCatch" ||
		sym == "runtime.ehFinishOrCrashUnwind" ||
		sym == "runtime.ehUnlinkAndCrashUncaught" ||
		sym == "runtime.ehPruneWrapOnEnterLpad" {
		return true
	}
	if isNoUnwindRuntimeCall(sym) {
		return true
	}
	if facts != nil && facts.Func(sym).Reachable() && !facts.Func(sym).MayPanic() {
		return true
	}
	if cguNoUnwind[sym] {
		return true
	}
	return false
}

func isCoroUnwindRetFunc(pkg *goir.Package, goFn goir.Func, fn *lir.Func) bool {
	if fn == nil || len(fn.Spec.Sig.Results) != 1 {
		return false
	}
	sym := fn.Spec.Sym
	if goFn.Valid() && isCoroResumeFunc(pkg, goFn) {
		return true
	}
	if strings.HasSuffix(sym, "$resume") {
		return true
	}
	switch sym {
	case "runtime.panicDeferResume",
		"runtime.goexitDeferResume",
		"runtime.rtRethrowChildResume",
		"runtime.rtRecoverWrapResume",
		"runtime.rtForwardWrapResume",
		"runtime.rtCallResume":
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
	if pkg == nil || fn.Spec.Sig.CallConv != lir.CCGo {
		return false
	}
	pkgPath := pkg.PkgPath()
	sym := fn.Spec.Sym
	if pkgPath == "runtime" || strings.HasPrefix(sym, "rtti.") || strings.HasPrefix(sym, "__llgo") {
		return false
	}
	if fn.Spec.HasAttr(lir.AttrWrapper) {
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
	if symMayRecoverForPkg(pkg, facts, mayRecover, lookupSym) {
		return true
	}
	if ownerSym != sym && symMayRecoverForPkg(pkg, facts, mayRecover, ownerSym) {
		return true
	}
	return funcCallsDeferUnwindOrChain(fn)
}

type retFlagEHNeeds struct {
	hasTier2EH      bool
	hasTier2LPad    bool
	hasUnwindCall   bool
	hasNativeTier3  bool
	firstTier2LPad  ssa.BlockID
	entryWrapTokVal ssa.ValueID
}

func scanRetFlagEHNeeds(fn *lir.Func, facts *ipa.ProgramFacts, cguNoUnwind map[string]bool) retFlagEHNeeds {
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
				if v.ID != invokeCtrl && !isReturnFlagNonUnwindingCall(v, facts, cguNoUnwind) {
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
	base = strings.TrimSuffix(base, "$resumeUnwind")
	base = strings.TrimSuffix(base, "$deferUnwind")
	base = strings.TrimSuffix(base, ".$deferChain")
	base = strings.TrimSuffix(base, "$go")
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
	if pkg != nil && pkg.Func(sym).IsDefined() {
		return funcMayNilFaultLocal(preFn, pkg, implicitNilFuncs)
	}
	return false
}

// funcMayNilFaultLocal is the conservative standalone fallback when facts == nil:
// returns true iff preFn invokes an implicit-nil callee in the current CGU, an
// indirect call, or an unresolved external non-runtime function.
func funcMayNilFaultLocal(preFn *lir.Func, pkg *goir.Package, implicitNilFuncs map[string]bool) bool {
	if preFn == nil {
		return false
	}
	for bi := range preFn.NumBlocks() {
		b := preFn.BlockAt(bi)
		for vi := range b.NumValues() {
			v := b.Value(vi)
			if v.Op == lir.OpCall && pkg != nil && pkg.Func(v.AuxSym).IsDefined() && !implicitNilFuncs[v.AuxSym] {
				continue
			}
			if externalCallMayNilFault(v, nil, implicitNilFuncs) {
				return true
			}
		}
	}
	return false
}

func externalCallMayNilFault(v *lir.Value, facts *ipa.ProgramFacts, implicitNilFuncs map[string]bool) bool {
	switch v.Op {
	case lir.OpCallIndirect:
		return !v.HasFlag(lir.FlagNoUnwind)
	case lir.OpCall:
		csym := v.AuxSym
		if csym == "" {
			return false
		}
		if implicitNilFuncs[csym] {
			return true
		}
		if v.HasFlag(lir.FlagNoUnwind) {
			return false
		}
		if strings.HasPrefix(csym, "runtime.") || strings.HasPrefix(csym, "__llgo") || strings.HasPrefix(csym, "llvm.") {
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
	return false
}

func callValMayNilFault(v *lir.Value, cguDef, cguMayNilFault map[string]bool, facts *ipa.ProgramFacts, implicitNilFuncs map[string]bool) bool {
	if v.Op == lir.OpCall && cguDef[v.AuxSym] {
		return cguMayNilFault[v.AuxSym]
	}
	return externalCallMayNilFault(v, facts, implicitNilFuncs)
}

// hasNilFaultingTier2Invoke reports whether preFn has at least one Tier-2
// BlockInvoke whose callee may trigger a hardware nil-pointer fault. Used when
// !HasPanicOnFault to avoid emitting ehFaultAnchor + native LSDA on defer
// frames whose protected region only invokes non-faulting calls.
func hasNilFaultingTier2Invoke(preFn *lir.Func, cguDef, cguMayNilFault map[string]bool, facts *ipa.ProgramFacts, implicitNilFuncs map[string]bool) bool {
	if preFn == nil {
		return false
	}
	for bi := range preFn.NumBlocks() {
		b := preFn.BlockAt(bi)
		if b.Kind() != lir.BlockInvoke || b.NumControls() == 0 {
			continue
		}
		cv := preFn.Value(b.Control(0))
		if cv.HasFlag(lir.FlagNativeEH) {
			continue
		}
		if callValMayNilFault(cv, cguDef, cguMayNilFault, facts, implicitNilFuncs) {
			return true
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
			cv := preFn.Value(b.Control(0))
			if cv.HasFlag(lir.FlagNativeEH) {
				continue
			}
			if !targetHasPhi && cv.HasFlag(lir.FlagNoUnwind) {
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
	dst := &lir.FuncDebugMeta{
		Name:         src.Name,
		Loc:          src.Loc,
		IsGlue:       src.IsGlue,
		RetDebugType: src.RetDebugType,
	}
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
			switch vm.LocKind {
			case lir.DebugLocValue:
				cp.ValueID = lookup(vm.ValueID)
				if cp.ValueID == ssa.NoValue && cp.ArgIdx == 0 {
					continue
				}
			case lir.DebugLocAddr:
				cp.ValueID = lookup(vm.ValueID)
				if cp.ValueID == ssa.NoValue {
					continue
				}
			}
			dst.Vars = append(dst.Vars, cp)
		}
	}
	if len(src.InlSites) > 0 {
		dst.InlSites = make([]lir.DebugInlSite, len(src.InlSites))
		for i, inl := range src.InlSites {
			cp := inl
			if cp.CallVal != ssa.NoValue {
				cp.CallVal = lookup(cp.CallVal)
			}
			dst.InlSites[i] = cp
		}
	}
	return dst
}
