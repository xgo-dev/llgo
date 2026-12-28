package lower

import (
	"strings"

	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/rtcontract"
	"github.com/xgo-dev/llgo/internal/ssa"
)

// maxSlotDeriveDepth bounds the OpFieldPtr/OpGEP/OpBitCast pointer-provenance
// chain walked when checking whether a memory op targets a defer-live slot.
const maxSlotDeriveDepth = 8

// isCoroResumeFunc reports whether fn is a Stage 5 compiler-synthesized
// $resume / $sb$resume companion (positive compiler provenance, never matching
// user functions that happen to be //go:linkname'd with a "$resume" suffix).
func isCoroResumeFunc(_ *goir.Package, fn goir.Func) bool {
	return fn.IsCoroResume()
}

// isCoroResumeUnwindFunc reports whether fn is a Stage 5 compiler-synthesized
// $resumeUnwind companion (positive compiler provenance).
func isCoroResumeUnwindFunc(_ *goir.Package, fn goir.Func) bool {
	return fn.IsCoroResumeUnwind()
}

// applyResumeFuncAttrs configures linkage, visibility, and cold/size
// optimization attributes for init functions, synthesized coroutine helpers
// ($resume, $deferUnwind, $resumeUnwind), and cold normal functions.
func applyResumeFuncAttrs(pkg *goir.Package, fn goir.Func, spec *lir.FuncSpec) {
	sym := fn.Sym()
	if fn.IsDefined() && rtcontract.HasAttr(sym, rtcontract.AttrStackRealign) {
		spec.Attr |= lir.AttrStackRealign
	}
	if isLowerInitSym(pkg.PkgPath(), sym) {
		if !pkg.Policy().IsRuntimePkg() {
			spec.Attr |= lir.AttrCold | lir.AttrOptSize | lir.AttrMinSize | lir.AttrNoInline
		}
		return
	}
	if (strings.HasSuffix(sym, "$deferUnwind") && fn.IsWrapper()) || (strings.HasSuffix(sym, "$resumeUnwind") && isCoroResumeUnwindFunc(pkg, fn)) {
		baseSym := strings.TrimSuffix(strings.TrimSuffix(sym, "$resumeUnwind"), "$deferUnwind")
		if isParentLinkOnce(pkg, fn, baseSym) {
			spec.Linkage = lir.LinkWeakODR
		} else {
			spec.Linkage = lir.LinkInternal
		}
		spec.Vis = lir.VisHidden
		spec.Attr |= lir.AttrCold | lir.AttrOptSize | lir.AttrMinSize | lir.AttrNoInline
		return
	}
	if !strings.HasSuffix(sym, "$resume") || !isCoroResumeFunc(pkg, fn) {
		spec.Attr |= classifyNormalFuncSizeAttr(pkg, fn)
		return
	}
	baseSym, meta, hasMeta := resolveCoroOwnerMeta(pkg, sym)
	parentSym := strings.TrimSuffix(baseSym, "$deferUnwind")
	if isParentLinkOnce(pkg, fn, parentSym) {
		spec.Linkage = lir.LinkWeakODR
	} else {
		spec.Linkage = lir.LinkInternal
	}
	spec.Vis = lir.VisHidden
	if strings.HasSuffix(baseSym, "$deferUnwind") {
		spec.Attr |= lir.AttrCold | lir.AttrOptSize | lir.AttrMinSize | lir.AttrNoInline
		return
	}
	if hasMeta {
		if meta.IsSingleBody {
			spec.Attr |= lir.AttrWrapper
		}
		if !meta.HasLoopSuspend || meta.NumSites >= 3 || fn.IsNoInline() ||
			(pkg.PkgPath() != "main" && !pkg.Policy().IsRuntimePkg() && fn.NumBlocks() >= 10) {
			spec.Attr |= lir.AttrCold | lir.AttrOptSize | lir.AttrNoInline
		}
	} else if fn.IsNoInline() {
		spec.Attr |= lir.AttrCold | lir.AttrOptSize | lir.AttrNoInline
	}
}

func isParentLinkOnce(pkg *goir.Package, fn goir.Func, baseSym string) bool {
	if fn.IsLinkOnce() || isGenericInstSym(baseSym) {
		return true
	}
	parentFn := pkg.Func(baseSym)
	return parentFn.Valid() && parentFn.IsDefined() && !parentFn.IsExported() && parentFn.IsLinkOnce()
}

// classifyNormalFuncSizeAttr marks only genuinely cold functions (such as
// Error() formatters) with AttrCold | AttrOptSize | AttrMinSize, keeping normal
// runtime and stdlib functions at full -O2 speed (avoiding AttrMinSize's
// MachineOutliner and AttrOptSize's reduced inline threshold). Whole-program
// -Os/-Oz builds apply optsize/minsize uniformly in the LLVM backend.
func classifyNormalFuncSizeAttr(pkg *goir.Package, fn goir.Func) lir.FuncAttr {
	if !fn.IsDefined() || fn.NumBlocks() == 0 {
		return 0
	}
	pkgPath := pkg.PkgPath()
	if pkgPath == "main" || pkg.Policy().IsRuntimePkg() ||
		pkgPath == "internal/bytealg" || pkgPath == "internal/stringslite" {
		return 0
	}
	sym := fn.Sym()
	if strings.HasSuffix(sym, ").Error") {
		return lir.AttrCold | lir.AttrOptSize | lir.AttrMinSize
	}
	if !goFuncHasAnyReturn(fn) && !goFuncHasLoop(fn) {
		return lir.AttrCold | lir.AttrOptSize | lir.AttrMinSize
	}
	return 0
}

func goFuncHasAnyReturn(fn goir.Func) bool {
	for bi := range fn.NumBlocks() {
		if fn.BlockAt(bi).Kind() == goir.BlockRet {
			return true
		}
	}
	return false
}

// goFuncHasLoop reports whether fn contains a CFG back-edge (natural loop).
func goFuncHasLoop(fn goir.Func) bool {
	if !fn.IsDefined() || fn.NumBlocks() <= 1 {
		return false
	}
	dt := fn.DomTree()
	for _, b := range dt.RPO() {
		gb := fn.Block(b)
		for si := range gb.NumSuccs() {
			if dt.Dominates(gb.Succ(si), b) {
				return true
			}
		}
	}
	return false
}

// markNoUnwindCalls tags non-invoke calls to verified non-panicking runtime
// helpers and proven !MayPanic Go functions with lir.FlagNoUnwind before
// shadow-stack lowering so gc_shadow.go avoids emitting spurious
// cleanup landingpads and LSDAs around non-unwinding calls.
func markNoUnwindCalls(fn *lir.Func, facts *ipa.ProgramFacts) {
	if fn == nil || fn.NumBlocks() == 0 {
		return
	}
	for bi := range fn.NumBlocks() {
		b := fn.Block(ssa.BlockID(bi))
		invokeCtrl := ssa.NoValue
		if b.Kind() == lir.BlockInvoke && b.NumControls() > 0 {
			invokeCtrl = b.Control(0)
		}
		for vi := range b.NumValues() {
			v := fn.Value(b.ValueID(vi))
			if v.Op != lir.OpCall || v.ID == invokeCtrl || v.HasFlag(lir.FlagNoUnwind) {
				continue
			}
			if isNoUnwindRuntimeCall(v.AuxSym) ||
				(facts != nil && facts.Func(v.AuxSym).Reachable() && !facts.Func(v.AuxSym).MayPanic()) {
				v.AddFlags(lir.FlagNoUnwind)
			}
		}
	}
}

func isDeferThunkSym(sym string) bool {
	i := len(sym) - 1
	if i < 6 || sym[i] < '0' || sym[i] > '9' {
		return false
	}
	for i >= 0 && sym[i] >= '0' && sym[i] <= '9' {
		i--
	}
	return strings.HasSuffix(sym[:i+1], "$defer")
}

func isDeferChainWrapSym(sym string) bool {
	i := len(sym) - 1
	if i < 6 || sym[i] < '0' || sym[i] > '9' {
		return false
	}
	for i >= 0 && sym[i] >= '0' && sym[i] <= '9' {
		i--
	}
	return strings.HasSuffix(sym[:i+1], "$dwrap")
}

func trimResumeSuffix(sym string) string {
	if strings.HasSuffix(sym, "$sb$resume") {
		return strings.TrimSuffix(sym, "$sb$resume")
	}
	return strings.TrimSuffix(sym, "$resume")
}

func isAnyDeferChainWrapSym(sym string) bool {
	sym = trimResumeSuffix(sym)
	if strings.HasSuffix(sym, "$dwrap") {
		return true
	}
	i := len(sym) - 1
	for i >= 0 && ((sym[i] >= '0' && sym[i] <= '9') || sym[i] == '_') {
		i--
	}
	return i < len(sym)-1 && strings.HasSuffix(sym[:i+1], "$dwrap")
}

func resolveCoroOwnerMeta(pkg *goir.Package, resumeSym string) (string, goir.CoroFrameMeta, bool) {
	if pkg != nil {
		if meta, ok := pkg.CoroFrameMetaByResume(resumeSym); ok {
			return meta.OrigSym, meta, true
		}
		// Fallback for synthetic tests attaching CoroFrameMeta without ResumeSym.
		if base := strings.TrimSuffix(resumeSym, "$resume"); base != resumeSym {
			if meta, ok := pkg.CoroFrameMeta(base); ok {
				return base, meta, true
			}
		}
		if base := trimResumeSuffix(resumeSym); base != resumeSym {
			if meta, ok := pkg.CoroFrameMeta(base); ok {
				return base, meta, true
			}
		}
	}
	return trimResumeSuffix(resumeSym), goir.CoroFrameMeta{}, false
}

func isCoroDeferUnwindFunc(fn goir.Func) bool {
	if !fn.IsWrapper() {
		return false
	}
	sym := fn.Sym()
	return strings.HasSuffix(sym, "$deferUnwind") ||
		(strings.HasSuffix(sym, "$resumeUnwind") && fn.IsCoroResumeUnwind()) ||
		(strings.HasSuffix(sym, "$deferUnwind$resume") && fn.IsCoroResume()) ||
		strings.HasSuffix(sym, ".$deferChain") ||
		(strings.HasSuffix(sym, ".$deferChain$resume") && fn.IsCoroResume())
}

func isRecoverOnlyDeferThunk(fn goir.Func) bool {
	if !fn.Valid() || !fn.IsDefined() || fn.NumBlocks() != 1 {
		return false
	}
	b := fn.BlockAt(0)
	sawRecover := false
	for vi := range b.NumValues() {
		switch b.Value(vi).Op() {
		case goir.OpRecover:
			sawRecover = true
		case goir.OpCall, goir.OpCallIndirect, goir.OpIfaceCall, goir.OpDeferPush, goir.OpPanic:
			return false
		}
	}
	return sawRecover
}

func symMayRecoverForPkg(pkg *goir.Package, facts *ipa.ProgramFacts, mayRecover map[string]bool, sym string) bool {
	if sym == "" {
		return true
	}
	if facts != nil {
		if f := facts.Func(sym); f.Reachable() {
			return f.MayRecover()
		}
	}
	if pkg != nil && pkg.Func(sym).IsDefined() {
		return mayRecover == nil || mayRecover[sym]
	}
	return !isKnownNoRecoverCall(sym)
}

const (
	ehWrapKindDeferUnwind = 1
	ehWrapKindSingleBody  = 3
	ehWrapKindTransparent = 4
)

func isReflectTransparentBridgeSym(sym string) bool {
	switch trimResumeSuffix(sym) {
	case "reflect.callReflect", "reflect.callMethod",
		"reflect.Value.call", "(reflect.Value).call",
		"runtime.reflectcall", "runtime.rtReflectCallDispatch":
		return true
	}
	return false
}

// ehWrapKind returns the runtime.ehEnterWrap kind for compiler-synthesized
// transparent EH wrappers (carried via goir.PolicyWrapper -> lir.AttrWrapper),
// reflection dispatch bridges (initial and resumed), and single-body $sb$resume
// trampolines so direct-defer recover(), ehDirectHostMatchesOwnerFP, and active
// physical Callers work identically under -pclntab=none and stripped (-s -w)
// builds without symbols or PCLN.
func (fl *funcLowerer) ehWrapKind() int64 {
	if fl.pl.opts.Target != nil && (fl.pl.opts.Target.IsWasm() || fl.pl.opts.Target.IsBareMetal()) {
		return 0
	}
	sym := fl.goFn.Sym()
	ownerSym := sym
	if fl.isResumeFn {
		origSym, meta, hasMeta := resolveCoroOwnerMeta(fl.pl.pkg, sym)
		ownerSym = origSym
		if hasMeta && meta.IsSingleBody && fl.pl.pkg.PkgPath() != "runtime" {
			return ehWrapKindSingleBody
		}
	}
	if isReflectTransparentBridgeSym(ownerSym) {
		return ehWrapKindTransparent
	}
	if fl.pl.pkg.PkgPath() == "runtime" {
		return 0
	}
	if isCoroDeferUnwindFunc(fl.goFn) {
		return ehWrapKindDeferUnwind
	}
	// Require positive compiler provenance (goir.PolicyWrapper or lir.AttrWrapper)
	// so unmarked //go:linkname user functions (e.g. main.Fake$expr) stay opaque.
	if !fl.goFn.IsWrapper() && !fl.lirFn.Spec.HasAttr(lir.AttrWrapper) {
		return 0
	}
	if isRecoverOnlyDeferThunk(fl.goFn) {
		return 0
	}
	if symMayRecoverForPkg(fl.pl.pkg, fl.pl.facts, fl.pl.mayRecover, sym) {
		return ehWrapKindTransparent
	}
	return 0
}

func (fl *funcLowerer) emitEHWrapEnter(b0 ssa.BlockID) {
	kind := fl.ehWrapKind()
	if kind == 0 {
		return
	}
	// Prevent LLVM from inlining an ehEnterWrap-instrumented wrapper into a
	// user caller (which would mark the caller's FP transparent) or tail-calling
	// past ehLeaveWrap.
	fl.lirFn.Spec.Attr |= lir.AttrNoInline | lir.AttrNoTailCalls
	if fl.meta != nil {
		fl.meta.hasEHWrap = true
	}
	kVal := fl.lirFn.AddValue(b0, lir.OpConstInt, fl.tl.i32T, kind, "")
	tok := fl.lirFn.AddValue(b0, lir.OpCall, fl.tl.i32T, 0, "runtime.ehEnterWrap", kVal)
	fl.lirFn.Value(tok).AddFlags(lir.FlagNoUnwind)
	fl.ehWrapTok = tok
}

func (fl *funcLowerer) emitEHWrapLeaves() {
	if fl.ehWrapTok == ssa.NoValue {
		return
	}
	for bi := range fl.lirFn.NumBlocks() {
		bid := ssa.BlockID(bi)
		if fl.lirFn.Block(bid).Kind() == lir.BlockRet {
			leave := fl.lirFn.AddValue(bid, lir.OpCall, fl.tl.voidT, 0, "runtime.ehLeaveWrap", fl.ehWrapTok)
			fl.lirFn.Value(leave).AddFlags(lir.FlagNoUnwind)
		}
	}
}

func isRuntimeRecoverFrameSym(sym string) bool {
	switch sym {
	case "runtime.gorecover", "runtime.gorecoverDefer", "runtime.ehRecoverDirect", "runtime.ehWinRecoverDirect",
		"runtime.reflectcall", "runtime.reflectcall$resume",
		"runtime.rtReflectCallDispatch", "runtime.rtReflectCallDispatch$resume",
		"runtime.rtReflectMakeFuncCall", "runtime.rtReflectMakeFuncResume",
		"runtime.rtCallRawFn4":
		return true
	}
	return false
}

// isKnownNoRecoverCall reports whether sym is a runtime/stdlib primitive that
// can never call recover() (directly or transitively), so callers invoking only
// such helpers do not require disable-tail-calls or noinline frame guards.
func isKnownNoRecoverCall(sym string) bool {
	if sym == "" || strings.HasPrefix(sym, "__llgo_") || strings.HasPrefix(sym, "C.") {
		return true
	}
	if rtcontract.Lookup(sym).HasAny(rtcontract.AttrNoPanic | rtcontract.AttrNoReturn | rtcontract.AttrCold | rtcontract.AttrReadOnly) {
		return true
	}
	if strings.HasPrefix(sym, "runtime.") {
		return !isRuntimeRecoverFrameSym(sym)
	}
	if strings.HasPrefix(sym, "sync.") || strings.HasPrefix(sym, "(*sync.") {
		return strings.HasSuffix(sym, ").Lock") || strings.HasSuffix(sym, ").Unlock") ||
			strings.HasSuffix(sym, ").RLock") || strings.HasSuffix(sym, ").RUnlock")
	}
	return false
}

// computePkgMayRecover computes the set of defined functions in pkg that may
// execute recover() directly or invoke a callee that may reach recover().
// Pure computational and self-tail-recursive functions (and sibling calls among
// non-recover package functions) are excluded so LLVM -O2 retains O(1)-stack
// tail-recursion and sibling-call optimization.
func computePkgMayRecover(pkg *goir.Package) map[string]bool {
	if pkg == nil {
		return nil
	}
	defined := make(map[string]bool, pkg.NumFuncs())
	for fi := range pkg.NumFuncs() {
		fn := pkg.FuncAt(fi)
		if fn.IsDefined() {
			defined[fn.Sym()] = true
		}
	}
	isRuntimePkg := pkg.PkgPath() == "runtime"
	may := make(map[string]bool)
	callers := make(map[string][]string)
	var queue []string
	mark := func(sym string) {
		if !may[sym] {
			may[sym] = true
			queue = append(queue, sym)
		}
	}
	for fi := range pkg.NumFuncs() {
		fn := pkg.FuncAt(fi)
		if !fn.IsDefined() {
			continue
		}
		sym := fn.Sym()
		if (fn.IsWrapper() && (strings.HasSuffix(sym, "$deferUnwind") ||
			(strings.HasSuffix(sym, "$resumeUnwind") && fn.IsCoroResumeUnwind()) ||
			(strings.HasSuffix(sym, "$deferUnwind$resume") && fn.IsCoroResume()) ||
			strings.HasSuffix(sym, ".$deferChain") ||
			(strings.HasSuffix(sym, ".$deferChain$resume") && fn.IsCoroResume()) ||
			isDeferThunkSym(sym) || isAnyDeferChainWrapSym(sym))) || (isRuntimePkg && isRuntimeRecoverFrameSym(sym)) {
			mark(sym)
		}
		for bi := range fn.NumBlocks() {
			gb := fn.Block(ssa.BlockID(bi))
			for vi := range gb.NumValues() {
				v := gb.Value(vi)
				switch v.Op() {
				case goir.OpRecover:
					mark(sym)
				case goir.OpDeferPush:
					if isRuntimePkg {
						mark(sym)
						continue
					}
					callee := v.SymName()
					if callee == "" {
						mark(sym)
					} else if defined[callee] {
						if callee != sym {
							callers[callee] = append(callers[callee], sym)
						}
					} else if !isKnownNoRecoverCall(callee) {
						mark(sym)
					}
				case goir.OpCallIndirect, goir.OpIfaceCall:
					if !isRuntimePkg {
						mark(sym)
					}
				case goir.OpCall:
					if isRuntimePkg {
						continue
					}
					callee := v.SymName()
					if callee == "" || callee == sym {
						continue
					}
					if defined[callee] {
						callers[callee] = append(callers[callee], sym)
					} else if !isKnownNoRecoverCall(callee) {
						mark(sym)
					}
				}
			}
		}
	}
	for head := 0; head < len(queue); head++ {
		cur := queue[head]
		for _, caller := range callers[cur] {
			mark(caller)
		}
	}
	return may
}

// applyRecoverDeferFuncAttrs applies function-level frame-preservation
// attributes for Go's direct-defer recover() frame-depth check at -O2:
//   - Functions containing OpRecover always receive AttrNoInline | AttrNoTailCalls.
//   - Functions containing OpDeferPush/OpDeferRun that can reach recover()
//     (mayRecover[sym]) receive AttrNoInline | AttrNoTailCalls (avoiding
//     blocking inlining on plain non-recovering `defer mu.Unlock()` helpers).
//   - Other functions in mayRecover that preserve frame pointers receive
//     AttrNoTailCalls so LLVM cannot drop an intermediate caller frame via
//     sibling tail-call optimization before a recover() helper, while leaving
//     tail-recursion and sibling-call optimization enabled on non-recover code.
func applyRecoverDeferFuncAttrs(fn goir.Func, spec *lir.FuncSpec, mayRecover map[string]bool) {
	if !fn.IsDefined() {
		return
	}
	var hasRecover, hasDefer bool
	for bi := range fn.NumBlocks() {
		gb := fn.Block(ssa.BlockID(bi))
		for vi := range gb.NumValues() {
			switch gb.Value(vi).Op() {
			case goir.OpRecover:
				hasRecover = true
			case goir.OpDeferPush, goir.OpDeferRun:
				hasDefer = true
			}
		}
	}
	if hasRecover {
		spec.Attr |= lir.AttrNoInline | lir.AttrNoTailCalls
		return
	}
	if mayRecover[fn.Sym()] {
		if hasDefer {
			spec.Attr |= lir.AttrNoInline | lir.AttrNoTailCalls
		} else if spec.HasAttr(lir.AttrPreserveFP) {
			spec.Attr |= lir.AttrNoTailCalls
		}
	}
}

func isInternalDeferRuntimeHelper(sym string) bool {
	if strings.HasPrefix(sym, "__llgo_") {
		return true
	}
	switch sym {
	case "runtime.setClosureCtx", "runtime.getClosureCtx", "runtime.checkNil":
		return true
	}
	return strings.HasPrefix(sym, "runtime.gc") ||
		strings.HasPrefix(sym, "runtime.coro") ||
		strings.HasPrefix(sym, "runtime.tls") ||
		strings.HasPrefix(sym, "runtime.eh")
}

func isDerivedFromSlot(fn *lir.Func, id ssa.ValueID, slots map[ssa.ValueID]bool) bool {
	for depth := 0; depth < maxSlotDeriveDepth && id != ssa.NoValue; depth++ {
		if slots[id] {
			return true
		}
		v := fn.Value(id)
		switch v.Op {
		case lir.OpFieldPtr, lir.OpGEP, lir.OpBitCast:
			if v.NumArgs() == 0 {
				return false
			}
			id = v.Arg(0).ID
		default:
			return false
		}
	}
	return false
}

// applyDeferRecoverCallAttrs enforces call-site frame and fault-recovery
// preservation at -O2 (called explicitly from shadowJobs in lower.go):
//   - Deferred invokes inside defer-bearing functions, non-runtime calls in
//     $deferUnwind/$resumeUnwind helpers, and recover-reaching target calls in
//     $expr method-expression wrappers receive lir.FlagNoInline so LLVM cannot
//     collapse a deferred callee into its panicking caller or inline a
//     recover-capable target method into a transparent wrapper.
//   - Loads and stores touching defer_mask always receive lir.FlagVolatile;
//     named-return and defer-arg stack slots receive lir.FlagVolatile only when
//     fault recovery (runtime/debug.SetPanicOnFault) is reachable in facts so
//     normal hot loops keep full register promotion, forwarding, and LICM.
func applyDeferRecoverCallAttrs(pkg *goir.Package, fn *lir.Func, goFn goir.Func, meta *funcLowerMeta, facts *ipa.ProgramFacts, mayRecover map[string]bool) {
	if fn == nil || fn.NumBlocks() == 0 {
		return
	}
	if meta != nil && meta.hasDefer {
		var deferSyms map[string]bool
		for bi := range goFn.NumBlocks() {
			gb := goFn.Block(ssa.BlockID(bi))
			for vi := range gb.NumValues() {
				v := gb.Value(vi)
				if v.Op() == goir.OpDeferPush {
					if sym := v.SymName(); sym != "" {
						if deferSyms == nil {
							deferSyms = make(map[string]bool)
						}
						deferSyms[sym] = true
					}
				}
			}
		}
		var liveSlots map[ssa.ValueID]bool
		addSlot := func(slot ssa.ValueID) {
			if slot == ssa.NoValue {
				return
			}
			if liveSlots == nil {
				liveSlots = make(map[ssa.ValueID]bool, 1+len(meta.deferLiveSlots))
			}
			liveSlots[slot] = true
		}
		addSlot(meta.deferMaskSlot)
		if facts == nil || facts.HasPanicOnFault() {
			for _, slot := range meta.deferLiveSlots {
				addSlot(slot)
			}
		}
		for bi := range fn.NumBlocks() {
			b := fn.Block(ssa.BlockID(bi))
			if b.Kind() == lir.BlockInvoke && b.NumControls() > 0 {
				cv := fn.Value(b.Control(0))
				if cv.Op == lir.OpCallIndirect || (cv.Op == lir.OpCall && deferSyms[cv.AuxSym]) {
					cv.AddFlags(lir.FlagNoInline)
				}
			}
			if len(liveSlots) == 0 {
				continue
			}
			for vi := range b.NumValues() {
				v := fn.Value(b.ValueID(vi))
				switch v.Op {
				case lir.OpLoad, lir.OpStore:
					if v.NumArgs() > 0 && isDerivedFromSlot(fn, v.Arg(0).ID, liveSlots) {
						v.AddFlags(lir.FlagVolatile)
					}
				case lir.OpMemmove, lir.OpMemcpy:
					if v.NumArgs() == 3 && (isDerivedFromSlot(fn, v.Arg(0).ID, liveSlots) || isDerivedFromSlot(fn, v.Arg(1).ID, liveSlots)) {
						v.AddFlags(lir.FlagVolatile)
					}
				case lir.OpMemset:
					if v.NumArgs() == 3 && isDerivedFromSlot(fn, v.Arg(0).ID, liveSlots) {
						v.AddFlags(lir.FlagVolatile)
					}
				}
			}
		}
	}
	sym := goFn.Sym()
	isUnwindHelper := goFn.IsWrapper() && (strings.HasSuffix(sym, "$deferUnwind") ||
		(strings.HasSuffix(sym, "$resumeUnwind") && goFn.IsCoroResumeUnwind()) ||
		(strings.HasSuffix(sym, "$deferUnwind$resume") && goFn.IsCoroResume()) ||
		strings.HasSuffix(sym, ".$deferChain") ||
		(strings.HasSuffix(sym, ".$deferChain$resume") && goFn.IsCoroResume()))
	isExprWrapper := goFn.IsWrapper() && strings.HasSuffix(sym, "$expr")
	hasEHWrap := meta != nil && meta.hasEHWrap
	if isUnwindHelper || isExprWrapper || hasEHWrap {
		for bi := range fn.NumBlocks() {
			b := fn.Block(ssa.BlockID(bi))
			for vi := range b.NumValues() {
				v := fn.Value(b.ValueID(vi))
				if v.Op == lir.OpCallIndirect {
					v.AddFlags(lir.FlagNoInline)
					continue
				}
				if v.Op != lir.OpCall || isInternalDeferRuntimeHelper(v.AuxSym) {
					continue
				}
				if isUnwindHelper || hasEHWrap {
					// Never inline a user callee into an ehEnterWrap-instrumented
					// transparent wrapper (would erase the user callee's frame
					// boundary and allow indirect recover() to swallow panics).
					v.AddFlags(lir.FlagNoInline)
					continue
				}
				// In $expr method-expression wrappers, only block inlining when
				// the target method can reach recover() (in pkg or externally).
				if mayRecover[v.AuxSym] ||
					(pkg != nil && !pkg.Func(v.AuxSym).IsDefined() && !isKnownNoRecoverCall(v.AuxSym)) {
					v.AddFlags(lir.FlagNoInline)
				}
			}
		}
	}
}

// applyFuncNoUnwindAttr marks fn with lir.AttrNoUnwind when it has no defers
// and every call in its finalized LIR is proven non-unwinding (zero
// BlockInvoke, zero OpLandingPad/OpResume, zero non-FlagNoUnwind calls),
// letting LLVM omit uwtable(sync) and .eh_frame unwind metadata soundly.
// When runtime/debug.SetPanicOnFault is reachable (facts.HasPanicOnFault()),
// non-runtime user functions retain uwtable(sync) / .eh_frame FDEs so
// _Unwind_FindEnclosingFunction and _Unwind_ForcedUnwind can unwind any
// faulting instruction on Linux without PCLN.
func applyFuncNoUnwindAttr(pkg *goir.Package, fn *lir.Func, goFn goir.Func, meta *funcLowerMeta, facts *ipa.ProgramFacts) {
	if fn == nil || fn.NumBlocks() == 0 {
		return
	}
	if facts != nil && facts.HasPanicOnFault() && (pkg == nil || !pkg.Policy().IsRuntimePkg()) {
		fn.Spec.Attr |= lir.AttrUWTableAsync
		return
	}
	if meta == nil || meta.hasDefer {
		return
	}
	if rtcontract.Lookup(goFn.Sym()).HasAny(rtcontract.AttrDirectPanic | rtcontract.AttrNeedsUnwindTable) {
		return
	}
	for bi := range fn.NumBlocks() {
		b := fn.Block(ssa.BlockID(bi))
		if b.Kind() == lir.BlockInvoke {
			return
		}
		for vi := range b.NumValues() {
			v := fn.Value(b.ValueID(vi))
			switch v.Op {
			case lir.OpLandingPad, lir.OpResume, lir.OpInlineAsm:
				return
			case lir.OpCall, lir.OpCallIndirect:
				if !v.HasFlag(lir.FlagNoUnwind) || rtcontract.IsDirectPanicSym(v.AuxSym) {
					return
				}
			}
		}
	}
	fn.Spec.Attr |= lir.AttrNoUnwind
}

// applyDisableOptAndInlineAttrs propagates per-package `-gcflags=-N` and
// `-gcflags=-l` through LLVM optimization and LTO:
//   - disableOpt stamps AttrOptNone | AttrNoInline (clearing optsize/minsize/
//     alwaysinline/inlinehint) so functions remain unoptimized even under LTO.
//   - disableInline stamps AttrNoInline on package definitions AND FlagNoInline
//     on call sites inside those definitions so LLVM/LTO cannot inline callees
//     from other packages into a `-l` caller.
func applyDisableOptAndInlineAttrs(cgu *lir.CGU, disableOpt, disableInline bool) {
	if cgu == nil || (!disableOpt && !disableInline) {
		return
	}
	for _, fn := range cgu.Funcs {
		if fn == nil || fn.NumBlocks() == 0 || fn.Spec.Linkage == lir.LinkAvailableExternally {
			continue
		}
		if disableOpt {
			fn.Spec.Attr = (fn.Spec.Attr &^ (lir.AttrAlwaysInline | lir.AttrInlineHint | lir.AttrOptSize | lir.AttrMinSize)) |
				lir.AttrOptNone | lir.AttrNoInline
		}
		if disableInline {
			fn.Spec.Attr = (fn.Spec.Attr &^ (lir.AttrAlwaysInline | lir.AttrInlineHint)) | lir.AttrNoInline
			for bi := range fn.NumBlocks() {
				b := fn.Block(ssa.BlockID(bi))
				for vi := range b.NumValues() {
					v := fn.Value(b.ValueID(vi))
					if (v.Op == lir.OpCall || v.Op == lir.OpCallIndirect) &&
						!strings.HasPrefix(v.AuxSym, "llvm.") {
						v.AddFlags(lir.FlagNoInline)
					}
				}
			}
		}
	}
}
