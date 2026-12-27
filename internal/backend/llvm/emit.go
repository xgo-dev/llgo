package llvm

import (
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"

	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/backend/llvm/cabi"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/llvmfmv"
)

// EmitIR validates cgu via cgu.VerifyForRead() and mechanically emits
// deterministic LLVM 22 textual IR (including DWARF debug metadata when
// opts.DebugInfo && cgu.Debug != nil) with zero external toolchain
// dependencies.
func EmitIR(cgu *lir.CGU, opts backend.Options) (string, error) {
	return EmitIRWithCABIRegistry(cgu, opts, nil)
}

// EmitIRWithCABIRegistry validates cgu via VerifyForRead (taking the O(1)
// frozen fast path when already frozen) and emits LLVM IR using reg (or
// cabi.DefaultRegistry() when reg is nil) for C ABI classification and LLVM
// calling-convention keyword resolution.
func EmitIRWithCABIRegistry(cgu *lir.CGU, opts backend.Options, reg *cabi.Registry) (string, error) {
	if cgu == nil {
		return "", fmt.Errorf("llvm: nil CGU")
	}
	if _, err := cgu.VerifyForRead(); err != nil {
		return "", fmt.Errorf("llvm: CGU verification failed: %w", err)
	}
	rt, err := resolveTarget(opts.Target, cgu.AddrSize)
	if err != nil {
		return "", err
	}
	cgu, err = llvmfmv.Run(cgu, opts.Target)
	if err != nil {
		return "", err
	}
	return emitModuleIR(cgu, rt, opts, false, reg)
}

type autoFuncDecl struct {
	retTy      string
	callConv   lir.CallConv
	paramTys   []string
	paramSpecs []lir.ParamSpec
	immArgs    []bool
	variadic   bool
	cabiPlan   *cabi.Plan
}

type ctorEntry struct {
	priority uint16
	sym      string
}

type emitter struct {
	cgu             *lir.CGU
	rt              resolvedTarget
	cabiTarget      cabi.Target
	cabiReg         *cabi.Registry
	opts            backend.Options
	legacyNoCapture bool

	typeCache []string

	definedGlobals map[string]bool
	definedFuncs   map[string]*lir.Func
	funcCABIPlans  map[string]*cabi.Plan
	autoFuncs      map[string]*autoFuncDecl
	refExtGlobals  map[string]bool

	attrGroups  []string
	attrGroupID map[string]int

	ctors []ctorEntry

	dbg                *debugState
	dbgBuf             strings.Builder
	lineTableOnly      bool
	profLikelyMD       int
	profUnlikelyMD     int
	extraMD            []string
	pclnNeedELFStart   bool
	pclnNeedELFEnd     bool
	pclnNeedCOFFA      bool
	pclnNeedCOFFZ      bool
	pclnNeedAnchorDecl bool

	out strings.Builder
}

func emitModuleIR(cgu *lir.CGU, rt resolvedTarget, opts backend.Options, legacyNoCapture bool, cabiReg *cabi.Registry) (string, error) {
	return emitModuleIRMode(cgu, rt, opts, legacyNoCapture, false, cabiReg)
}

func emitModuleIRLineTables(cgu *lir.CGU, rt resolvedTarget, opts backend.Options, legacyNoCapture bool) (string, error) {
	return emitModuleIRMode(cgu, rt, opts, legacyNoCapture, true, nil)
}

func emitModuleIRMode(cgu *lir.CGU, rt resolvedTarget, opts backend.Options, legacyNoCapture, lineTableOnly bool, cabiReg *cabi.Registry) (string, error) {
	if cabiReg == nil {
		cabiReg = cabi.DefaultRegistry()
	}
	e := &emitter{
		cgu:             cgu,
		rt:              rt,
		cabiTarget:      resolveCABITarget(opts.Target, rt),
		cabiReg:         cabiReg,
		opts:            opts,
		legacyNoCapture: legacyNoCapture,
		lineTableOnly:   lineTableOnly,
		typeCache:       make([]string, cgu.NumTypes()),
		definedGlobals:  make(map[string]bool, len(cgu.Globals)),
		definedFuncs:    make(map[string]*lir.Func, len(cgu.Funcs)),
		funcCABIPlans:   make(map[string]*cabi.Plan),
		autoFuncs:       make(map[string]*autoFuncDecl),
		refExtGlobals:   make(map[string]bool),
		attrGroupID:     make(map[string]int),
		profLikelyMD:    -1,
		profUnlikelyMD:  -1,
	}

	if err := e.prescanModule(); err != nil {
		return "", err
	}
	e.initDebugState()

	// Module header.
	modID := cgu.ID
	if modID == "" {
		modID = "llgo.cgu"
	}
	e.out.WriteString("; ModuleID = '")
	e.out.WriteString(escapeLLVMString(modID))
	e.out.WriteString("'\n")
	e.out.WriteString("source_filename = \"")
	e.out.WriteString(escapeLLVMString(modID))
	e.out.WriteString("\"\n")
	e.out.WriteString("target datalayout = \"")
	e.out.WriteString(rt.dataLayout)
	e.out.WriteString("\"\n")
	e.out.WriteString("target triple = \"")
	e.out.WriteString(escapeLLVMString(rt.triple))
	e.out.WriteString("\"\n")

	// Windows COFF requires explicit COMDAT groups (`$sym = comdat any`) on
	// linkonce_odr / weak_odr globals and functions so lld-link / link.exe
	// deduplicates ODR symbols (RTTI descriptors, Eq/Hash helpers, thunks,
	// generic instantiations) across object files.
	if e.rt.isCOFF {
		e.emitCOFFComdats()
	}

	// Globals.
	if len(cgu.Globals) > 0 {
		e.out.WriteByte('\n')
		for i := range cgu.Globals {
			if err := e.emitGlobal(&cgu.Globals[i]); err != nil {
				return "", err
			}
		}
	}

	// Global constructors (@llvm.global_ctors).
	if len(e.ctors) > 0 {
		e.out.WriteByte('\n')
		e.emitGlobalCtors()
	}

	// Explicit function declarations and definitions from cgu.Funcs.
	for _, fn := range cgu.Funcs {
		e.out.WriteByte('\n')
		if err := e.emitFunc(fn); err != nil {
			return "", err
		}
	}

	// Auto-declared external globals (deterministic sorted order).
	// Emit unsized `[0 x i8]` rather than 1-byte `i8` so LLVM AA / InstCombine
	// never treats GEP inbounds offsets >= 1 on cross-module globals as poison.
	extGlobals := e.collectExternalGlobals()
	if len(extGlobals) > 0 || e.pclnNeedELFStart || e.pclnNeedELFEnd || e.pclnNeedCOFFA || e.pclnNeedCOFFZ || e.pclnNeedAnchorDecl {
		e.out.WriteByte('\n')
		for _, sym := range extGlobals {
			e.out.WriteString(quoteSym(sym))
			e.out.WriteString(" = external global [0 x i8]\n")
		}
		e.emitPCLNSectionDecls()
	}

	// Auto-declared external functions & LLVM intrinsics (deterministic sorted order).
	if len(e.autoFuncs) > 0 {
		e.out.WriteByte('\n')
		syms := make([]string, 0, len(e.autoFuncs))
		for sym := range e.autoFuncs {
			syms = append(syms, sym)
		}
		slices.Sort(syms)
		for _, sym := range syms {
			decl := e.autoFuncs[sym]
			if err := e.emitAutoFuncDecl(sym, decl); err != nil {
				return "", err
			}
		}
	}

	// Attribute groups.
	if len(e.attrGroups) > 0 {
		e.out.WriteByte('\n')
		for i, attrs := range e.attrGroups {
			e.out.WriteString("attributes #")
			e.out.WriteString(strconv.Itoa(i))
			e.out.WriteString(" = { ")
			e.out.WriteString(attrs)
			e.out.WriteString(" }\n")
		}
	}

	// DWARF debug metadata trailer (!llvm.dbg.cu, !llvm.module.flags, !DI*).
	e.emitDebugTrailer()
	if e.dbg == nil && len(e.extraMD) > 0 {
		e.out.WriteByte('\n')
		for i, body := range e.extraMD {
			e.out.WriteByte('!')
			e.out.WriteString(strconv.Itoa(i))
			e.out.WriteString(" = ")
			e.out.WriteString(body)
			e.out.WriteByte('\n')
		}
	}

	return e.out.String(), nil
}

func (e *emitter) internBranchWeightsMD(likely bool) int {
	if likely {
		if e.profLikelyMD >= 0 {
			return e.profLikelyMD
		}
		e.profLikelyMD = e.addExtraMD(`!{!"branch_weights", i32 2000, i32 1}`)
		return e.profLikelyMD
	}
	if e.profUnlikelyMD >= 0 {
		return e.profUnlikelyMD
	}
	e.profUnlikelyMD = e.addExtraMD(`!{!"branch_weights", i32 1, i32 2000}`)
	return e.profUnlikelyMD
}

func (e *emitter) addExtraMD(body string) int {
	if e.dbg != nil {
		return e.dbg.addMD(body)
	}
	id := len(e.extraMD)
	e.extraMD = append(e.extraMD, body)
	return id
}

func (e *emitter) prescanModule() error {
	for i := range e.cgu.Globals {
		e.definedGlobals[e.cgu.Globals[i].Sym] = true
	}
	for _, fn := range e.cgu.Funcs {
		e.definedFuncs[fn.Spec.Sym] = fn
		if fn.Spec.Section.Kind == 2 && fn.NumBlocks() > 0 {
			e.ctors = append(e.ctors, ctorEntry{
				priority: fn.Spec.Section.Priority,
				sym:      fn.Spec.Sym,
			})
		}
	}
	// Pre-populate type strings and detect auto-declared direct calls so variadic
	// undeclared calls are known before emitting any function body. Also estimate
	// textual IR size and pre-size e.out to minimize strings.Builder reallocations.
	for i := 0; i < e.cgu.NumTypes(); i++ {
		if _, err := e.llvmType(lir.TypeID(i)); err != nil {
			return err
		}
	}
	const maxPreallocBytes int64 = 64 << 20 // Cap builder pre-growth so 32-bit int never overflows.
	addEst := func(cur, delta int64) int64 {
		if delta <= 0 || cur >= maxPreallocBytes {
			return cur
		}
		if delta > maxPreallocBytes-cur {
			return maxPreallocBytes
		}
		return cur + delta
	}
	estBytes := addEst(1024, int64(len(e.cgu.Globals))*128)
	for i := range e.cgu.Globals {
		g := &e.cgu.Globals[i]
		// All-zero Data emits `zeroinitializer` rather than escaped bytes.
		if len(g.Data) > 0 && !isAllZero(g.Data) {
			if dLen := int64(len(g.Data)); dLen > maxPreallocBytes/2 {
				estBytes = maxPreallocBytes
			} else {
				estBytes = addEst(estBytes, dLen*2)
			}
		}
		if len(g.Relocs) > 0 {
			estBytes = addEst(estBytes, int64(len(g.Relocs))*48)
		}
	}
	for _, fn := range e.cgu.Funcs {
		estBytes = addEst(estBytes, 128+int64(fn.NumValues())*64+int64(fn.NumBlocks())*24)
		if fn.NumBlocks() == 0 {
			continue
		}
		bid := fn.EntryBlock()
		for bi := 0; bi < fn.NumBlocks(); bi++ {
			b := fn.Block(bid)
			for vi := 0; vi < b.NumValues(); vi++ {
				v := fn.Value(b.ValueID(vi))
				if v.Op == lir.OpCall && v.AuxSym != "" {
					if _, exists := e.definedFuncs[v.AuxSym]; !exists {
						if err := e.registerAutoCallVal(fn, v); err != nil {
							return err
						}
					}
				}
			}
			bid++
		}
	}
	if estBytes > 0 {
		e.out.Grow(int(estBytes))
	}
	return nil
}

func (e *emitter) registerAutoCallVal(fn *lir.Func, v *lir.Value) error {
	callSig, hasCallSig := fn.CallSig(v.ID)
	cc := e.resolveCallConv(v, callSig, hasCallSig, false)
	if _, err := e.llvmCallConv(cc); err != nil {
		return fmt.Errorf("llvm: %s %s: %w", fn.Spec.Sym, v, err)
	}

	if e.cabiReg.NeedsCABI(cc) {
		sig := e.buildCallCABISig(v, cc, callSig, hasCallSig, false)
		plan, err := cabi.ComputePlanWithRegistry(e.cabiReg, e.cabiTarget, e.cgu, sig, e.legacyNoCapture)
		if err != nil {
			return fmt.Errorf("llvm: %s %s: %w", fn.Spec.Sym, v, err)
		}
		retHeader := plan.Ret.LLVMRetHeader()
		if existing, ok := e.autoFuncs[v.AuxSym]; ok {
			if existing.cabiPlan == nil {
				if !existing.variadic {
					existing.cabiPlan = plan
					existing.callConv = cc
					existing.variadic = plan.Variadic
					existing.retTy = retHeader
				}
			} else if existing.cabiPlan.Variadic {
				// Keep the declared fixed-prefix variadic plan.
			} else if hasCallSig && plan.Variadic {
				existing.cabiPlan = plan
				existing.variadic = true
				if existing.retTy == "void" && retHeader != "void" {
					existing.retTy = retHeader
				}
			} else if !sameCABIPlanParams(existing.cabiPlan, plan) {
				existing.cabiPlan = nil
				existing.variadic = true
				existing.paramTys = nil
				existing.paramSpecs = nil
			}
			if existing.retTy == "void" && retHeader != "void" {
				existing.retTy = retHeader
				if existing.cabiPlan != nil && existing.cabiPlan.Ret.Kind == cabi.RetVoid && plan.Ret.Kind != cabi.RetVoid {
					existing.cabiPlan.Ret = plan.Ret
				}
			} else if existing.retTy != "void" && retHeader != "void" && existing.retTy != retHeader {
				return fmt.Errorf("llvm: conflicting auto-declared return types for %q: %s vs %s", v.AuxSym, existing.retTy, retHeader)
			}
			return nil
		}
		e.autoFuncs[v.AuxSym] = &autoFuncDecl{
			retTy:    retHeader,
			callConv: cc,
			variadic: plan.Variadic,
			cabiPlan: plan,
		}
		return nil
	}

	retTy, err := e.llvmType(v.TypeID)
	if err != nil {
		return err
	}

	if existing, ok := e.autoFuncs[v.AuxSym]; ok {
		// Fast path: symbol already registered; validate arg/ret types in place
		// without allocating an argTys slice.
		if !existing.variadic {
			match := len(existing.paramTys) == v.NumArgs()
			if match {
				for ai := 0; ai < v.NumArgs(); ai++ {
					at, err := e.llvmType(v.Arg(ai).TypeID)
					if err != nil {
						return err
					}
					if existing.paramTys[ai] != at {
						match = false
						break
					}
				}
			}
			if !match {
				existing.variadic = true
				existing.paramTys = nil
				existing.paramSpecs = nil
			}
		}
		if existing.callConv == lir.CCGo && cc != lir.CCGo {
			existing.callConv = cc
		}
		if existing.paramSpecs == nil && hasCallSig && !existing.variadic && len(callSig.Params) == len(existing.paramTys) {
			existing.paramSpecs = slices.Clone(callSig.Params)
		}
		if existing.retTy == "void" && retTy != "void" {
			existing.retTy = retTy
		} else if existing.retTy != "void" && retTy != "void" && existing.retTy != retTy {
			return fmt.Errorf("llvm: conflicting auto-declared return types for %q: %s vs %s", v.AuxSym, existing.retTy, retTy)
		}
		return nil
	}

	if hasCallSig && callSig.Variadic {
		fixedTys := make([]string, len(callSig.Params))
		for ai, p := range callSig.Params {
			at, err := e.llvmType(p.TypeID)
			if err != nil {
				return err
			}
			fixedTys[ai] = at
		}
		e.autoFuncs[v.AuxSym] = &autoFuncDecl{
			retTy:      retTy,
			callConv:   cc,
			paramTys:   fixedTys,
			paramSpecs: slices.Clone(callSig.Params),
			variadic:   true,
		}
		return nil
	}

	argTys := make([]string, v.NumArgs())
	for ai := 0; ai < v.NumArgs(); ai++ {
		at, err := e.llvmType(v.Arg(ai).TypeID)
		if err != nil {
			return err
		}
		argTys[ai] = at
	}
	decl := &autoFuncDecl{
		retTy:    retTy,
		callConv: cc,
		paramTys: argTys,
	}
	if hasCallSig && len(callSig.Params) == len(argTys) {
		decl.paramSpecs = slices.Clone(callSig.Params)
	}
	e.autoFuncs[v.AuxSym] = decl
	return nil
}

func (e *emitter) registerIntrinsic(sym, retTy string, paramTys []string, immArgs []bool) {
	if _, defined := e.definedFuncs[sym]; defined {
		return
	}
	if _, exists := e.autoFuncs[sym]; exists {
		return
	}
	e.autoFuncs[sym] = &autoFuncDecl{
		retTy:    retTy,
		paramTys: slices.Clone(paramTys),
		immArgs:  slices.Clone(immArgs),
	}
}

func (e *emitter) registerPersonality(sym string) {
	if _, defined := e.definedFuncs[sym]; defined {
		return
	}
	if _, exists := e.autoFuncs[sym]; exists {
		return
	}
	e.autoFuncs[sym] = &autoFuncDecl{
		retTy:    "i32",
		variadic: true,
	}
}

func (e *emitter) collectExternalGlobals() []string {
	var syms []string
	for sym := range e.refExtGlobals {
		if e.definedGlobals[sym] {
			continue
		}
		if _, ok := e.definedFuncs[sym]; ok {
			continue
		}
		if _, ok := e.autoFuncs[sym]; ok {
			continue
		}
		syms = append(syms, sym)
	}
	slices.Sort(syms)
	return syms
}

func (e *emitter) emitAutoFuncDecl(sym string, decl *autoFuncDecl) error {
	if decl.cabiPlan != nil {
		e.emitCABIAutoFuncDecl(sym, decl.cabiPlan)
		return nil
	}
	cc, err := e.llvmCallConv(decl.callConv)
	if err != nil {
		return fmt.Errorf("llvm: auto-declared func %q: %w", sym, err)
	}
	e.out.WriteString("declare ")
	if cc != "" {
		e.out.WriteString(cc)
		e.out.WriteByte(' ')
	}
	e.out.WriteString(decl.retTy)
	e.out.WriteByte(' ')
	e.out.WriteString(quoteSym(sym))
	e.out.WriteByte('(')
	emitted := 0
	for i, pt := range decl.paramTys {
		if i < len(decl.paramSpecs) && e.omitZeroSizedGoParam(decl.callConv, decl.paramSpecs, i, decl.paramSpecs[i].TypeID) {
			continue
		}
		if emitted > 0 {
			e.out.WriteString(", ")
		}
		e.out.WriteString(pt)
		if i < len(decl.paramSpecs) {
			if pa := e.formatParamAttrs(decl.paramSpecs[i]); pa != "" {
				e.out.WriteByte(' ')
				e.out.WriteString(pa)
			}
		}
		if i < len(decl.immArgs) && decl.immArgs[i] {
			e.out.WriteString(" immarg")
		}
		emitted++
	}
	if decl.variadic {
		if emitted > 0 {
			e.out.WriteString(", ")
		}
		e.out.WriteString("...")
	}
	e.out.WriteString(")\n")
	return nil
}
func validAlign(auxAlign, flagAlign, typeAlign int64) int64 {
	for _, a := range []int64{flagAlign, auxAlign, typeAlign} {
		if a > 0 && a&(a-1) == 0 {
			return a
		}
	}
	return 1
}

func validOptionalAlign(auxAlign, flagAlign int64) int64 {
	for _, a := range []int64{flagAlign, auxAlign} {
		if a > 0 && a&(a-1) == 0 {
			return a
		}
	}
	return 0
}

func formatConstInt(kind lir.PhysKind, val int64) (string, error) {
	switch kind {
	case lir.PhysI1:
		if val != 0 {
			return "true", nil
		}
		return "false", nil
	case lir.PhysI8:
		return strconv.FormatInt(int64(int8(val)), 10), nil
	case lir.PhysI16:
		return strconv.FormatInt(int64(int16(val)), 10), nil
	case lir.PhysI32:
		return strconv.FormatInt(int64(int32(val)), 10), nil
	case lir.PhysI64:
		return strconv.FormatInt(val, 10), nil
	default:
		return "", fmt.Errorf("OpConstInt invalid non-integer type %s", kind)
	}
}

func formatConstFloat(kind lir.PhysKind, bits int64) (string, error) {
	switch kind {
	case lir.PhysF32:
		return formatLLVMFloat32(uint32(bits)), nil
	case lir.PhysF64:
		return fmt.Sprintf("0x%016X", uint64(bits)), nil
	default:
		return "", fmt.Errorf("OpConstFloat invalid non-float type %s", kind)
	}
}

// formatLLVMFloat32 formats an IEEE-754 binary32 bit pattern into the 64-bit
// double hexadecimal constant syntax required by LLVM IR for `float` literals.
func formatLLVMFloat32(bits uint32) string {
	f64 := float64(math.Float32frombits(bits))
	f64Bits := math.Float64bits(f64)
	// LLVM requires the low 29 mantissa bits of a float hex literal to be zero.
	f64Bits &^= (uint64(1) << 29) - 1
	return fmt.Sprintf("0x%016X", f64Bits)
}

func formatZeroVal(kind lir.PhysKind) string {
	switch kind {
	case lir.PhysI1:
		return "false"
	case lir.PhysI8, lir.PhysI16, lir.PhysI32, lir.PhysI64:
		return "0"
	case lir.PhysF32, lir.PhysF64:
		return "0.0"
	case lir.PhysPtr:
		return "null"
	default:
		return "zeroinitializer"
	}
}

func needsCOFFComdat(l lir.Linkage) bool {
	return l == lir.LinkOnceODR || l == lir.LinkWeakODR
}

func quoteComdat(sym string) string {
	if isSimpleIdent(sym) {
		return "$" + sym
	}
	return `$"` + escapeLLVMString(sym) + `"`
}

func (e *emitter) emitCOFFComdats() {
	seen := make(map[string]bool)
	var syms []string
	for i := range e.cgu.Globals {
		g := &e.cgu.Globals[i]
		if !g.ExternDecl && needsCOFFComdat(g.Linkage) && !seen[g.Sym] {
			seen[g.Sym] = true
			syms = append(syms, g.Sym)
		}
	}
	for _, fn := range e.cgu.Funcs {
		if fn.NumBlocks() > 0 && needsCOFFComdat(fn.Spec.Linkage) && !seen[fn.Spec.Sym] {
			seen[fn.Spec.Sym] = true
			syms = append(syms, fn.Spec.Sym)
		}
	}
	if len(syms) == 0 {
		return
	}
	slices.Sort(syms)
	e.out.WriteByte('\n')
	for _, sym := range syms {
		e.out.WriteString(quoteComdat(sym))
		e.out.WriteString(" = comdat any\n")
	}
}

func (e *emitter) funcSection(sec lir.SectionAttr) string {
	switch sec.Kind {
	case 1: // Startup
		switch {
		case e.rt.isMachO:
			return "__TEXT,__text"
		case e.rt.isCOFF:
			return ".text$startup"
		case e.rt.isELF:
			return ".text.startup"
		default:
			return ""
		}
	case 3: // Named
		return sec.Name
	default:
		return ""
	}
}

func quoteSym(sym string) string {
	if isSimpleIdent(sym) {
		return "@" + sym
	}
	return `@"` + escapeLLVMString(sym) + `"`
}

func isSimpleIdent(s string) bool {
	if len(s) == 0 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		isAlpha := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_'
		isDigit := c >= '0' && c <= '9'
		if i == 0 {
			if !isAlpha {
				return false
			}
		} else if !isAlpha && !isDigit {
			return false
		}
	}
	return true
}

func escapeLLVMString(s string) string {
	return escapeLLVMBytes([]byte(s))
}

func escapeLLVMBytes(data []byte) string {
	const hexDigits = "0123456789ABCDEF"
	var sb strings.Builder
	sb.Grow(len(data))
	for _, b := range data {
		if b >= 0x20 && b <= 0x7E && b != '"' && b != '\\' {
			sb.WriteByte(b)
		} else {
			sb.WriteByte('\\')
			sb.WriteByte(hexDigits[b>>4])
			sb.WriteByte(hexDigits[b&0x0F])
		}
	}
	return sb.String()
}

func isAllZero(data []byte) bool {
	for _, b := range data {
		if b != 0 {
			return false
		}
	}
	return true
}
