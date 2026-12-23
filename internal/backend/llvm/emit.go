package llvm

import (
	"encoding/binary"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"

	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/lir"
)

// EmitIR validates cgu via cgu.Verify() and mechanically emits deterministic
// LLVM 22 textual IR with zero external toolchain dependencies.
// Note: opts.DebugInfo is currently a no-op for textual IR emission until
// dwarfgen metadata is wired into the emitter.
func EmitIR(cgu *lir.CGU, opts backend.Options) (string, error) {
	if cgu == nil {
		return "", fmt.Errorf("llvm: nil CGU")
	}
	if err := cgu.Verify(); err != nil {
		return "", fmt.Errorf("llvm: CGU verification failed: %w", err)
	}
	rt, err := resolveTarget(opts.Target, cgu.AddrSize)
	if err != nil {
		return "", err
	}
	return emitModuleIR(cgu, rt, opts, false)
}

type autoFuncDecl struct {
	retTy    string
	paramTys []string
	immArgs  []bool
	variadic bool
}

type ctorEntry struct {
	priority uint16
	sym      string
}

type emitter struct {
	cgu             *lir.CGU
	rt              resolvedTarget
	opts            backend.Options
	legacyNoCapture bool

	typeCache []string

	definedGlobals map[string]bool
	definedFuncs   map[string]*lir.Func
	autoFuncs      map[string]*autoFuncDecl
	refExtGlobals  map[string]bool

	attrGroups  []string
	attrGroupID map[string]int

	ctors []ctorEntry

	out strings.Builder
}

func emitModuleIR(cgu *lir.CGU, rt resolvedTarget, opts backend.Options, legacyNoCapture bool) (string, error) {
	e := &emitter{
		cgu:             cgu,
		rt:              rt,
		opts:            opts,
		legacyNoCapture: legacyNoCapture,
		typeCache:       make([]string, cgu.NumTypes()),
		definedGlobals:  make(map[string]bool, len(cgu.Globals)),
		definedFuncs:    make(map[string]*lir.Func, len(cgu.Funcs)),
		autoFuncs:       make(map[string]*autoFuncDecl),
		refExtGlobals:   make(map[string]bool),
		attrGroupID:     make(map[string]int),
	}

	if err := e.prescanModule(); err != nil {
		return "", err
	}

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
	extGlobals := e.collectExternalGlobals()
	if len(extGlobals) > 0 {
		e.out.WriteByte('\n')
		for _, sym := range extGlobals {
			e.out.WriteString(quoteSym(sym))
			e.out.WriteString(" = external global i8\n")
		}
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
			e.emitAutoFuncDecl(sym, decl)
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

	return e.out.String(), nil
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
	// undeclared calls are known before emitting any function body.
	for i := 0; i < e.cgu.NumTypes(); i++ {
		if _, err := e.llvmType(lir.TypeID(i)); err != nil {
			return err
		}
	}
	for _, fn := range e.cgu.Funcs {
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
						retTy, err := e.llvmType(v.TypeID)
						if err != nil {
							return err
						}
						argTys := make([]string, v.NumArgs())
						for ai := 0; ai < v.NumArgs(); ai++ {
							at, err := e.llvmType(v.Arg(ai).TypeID)
							if err != nil {
								return err
							}
							argTys[ai] = at
						}
						if err := e.registerAutoCall(v.AuxSym, retTy, argTys); err != nil {
							return err
						}
					}
				}
			}
			bid++
		}
	}
	return nil
}

func (e *emitter) registerAutoCall(sym, retTy string, argTys []string) error {
	existing, ok := e.autoFuncs[sym]
	if !ok {
		e.autoFuncs[sym] = &autoFuncDecl{
			retTy:    retTy,
			paramTys: slices.Clone(argTys),
		}
		return nil
	}
	if !slices.Equal(existing.paramTys, argTys) {
		existing.variadic = true
		existing.paramTys = nil
	}
	if existing.retTy == "void" && retTy != "void" {
		existing.retTy = retTy
	} else if existing.retTy != "void" && retTy != "void" && existing.retTy != retTy {
		return fmt.Errorf("llvm: conflicting auto-declared return types for %q: %s vs %s", sym, existing.retTy, retTy)
	}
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

func (e *emitter) emitAutoFuncDecl(sym string, decl *autoFuncDecl) {
	e.out.WriteString("declare ")
	e.out.WriteString(decl.retTy)
	e.out.WriteByte(' ')
	e.out.WriteString(quoteSym(sym))
	e.out.WriteByte('(')
	for i, pt := range decl.paramTys {
		if i > 0 {
			e.out.WriteString(", ")
		}
		e.out.WriteString(pt)
		if i < len(decl.immArgs) && decl.immArgs[i] {
			e.out.WriteString(" immarg")
		}
	}
	if decl.variadic {
		if len(decl.paramTys) > 0 {
			e.out.WriteString(", ")
		}
		e.out.WriteString("...")
	}
	e.out.WriteString(")\n")
}

func (e *emitter) llvmType(id lir.TypeID) (string, error) {
	if int(id) < len(e.typeCache) && e.typeCache[id] != "" {
		return e.typeCache[id], nil
	}
	pt := e.cgu.Type(id)
	var s string
	switch pt.Kind() {
	case lir.PhysVoid:
		s = "void"
	case lir.PhysI1:
		s = "i1"
	case lir.PhysI8:
		s = "i8"
	case lir.PhysI16:
		s = "i16"
	case lir.PhysI32:
		s = "i32"
	case lir.PhysI64:
		s = "i64"
	case lir.PhysF32:
		s = "float"
	case lir.PhysF64:
		s = "double"
	case lir.PhysPtr:
		s = "ptr"
	case lir.PhysVec:
		if pt.ArrayLen() <= 0 {
			return "", fmt.Errorf("llvm: PhysVec type[%d] must have positive length, got %d", id, pt.ArrayLen())
		}
		elem := pt.Elem()
		if !elem.IsScalar() {
			return "", fmt.Errorf("llvm: PhysVec type[%d] element must be scalar, got %s", id, elem.Kind())
		}
		elemStr, err := e.llvmType(elem.ID())
		if err != nil {
			return "", err
		}
		s = fmt.Sprintf("<%d x %s>", pt.ArrayLen(), elemStr)
	case lir.PhysArray:
		elemStr, err := e.llvmType(pt.Elem().ID())
		if err != nil {
			return "", err
		}
		s = fmt.Sprintf("[%d x %s]", pt.ArrayLen(), elemStr)
	case lir.PhysStruct:
		n := pt.NumFields()
		if n == 0 {
			if pt.IsPacked() {
				s = "<{}>"
			} else {
				s = "{}"
			}
		} else {
			var sb strings.Builder
			if pt.IsPacked() {
				sb.WriteString("<{ ")
			} else {
				sb.WriteString("{ ")
			}
			for i := 0; i < n; i++ {
				if i > 0 {
					sb.WriteString(", ")
				}
				ft, err := e.llvmType(pt.FieldID(i))
				if err != nil {
					return "", err
				}
				sb.WriteString(ft)
			}
			if pt.IsPacked() {
				sb.WriteString(" }>")
			} else {
				sb.WriteString(" }")
			}
			s = sb.String()
		}
	default:
		return "", fmt.Errorf("llvm: unsupported PhysKind %v", pt.Kind())
	}
	e.typeCache[id] = s
	return s, nil
}

func (e *emitter) intrinsicTypeSuffix(id lir.TypeID) (string, error) {
	pt := e.cgu.Type(id)
	switch pt.Kind() {
	case lir.PhysI1:
		return "i1", nil
	case lir.PhysI8:
		return "i8", nil
	case lir.PhysI16:
		return "i16", nil
	case lir.PhysI32:
		return "i32", nil
	case lir.PhysI64:
		return "i64", nil
	case lir.PhysF32:
		return "f32", nil
	case lir.PhysF64:
		return "f64", nil
	case lir.PhysPtr:
		return "p0", nil
	case lir.PhysVec:
		elemSuf, err := e.intrinsicTypeSuffix(pt.Elem().ID())
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("v%d%s", pt.ArrayLen(), elemSuf), nil
	default:
		return "", fmt.Errorf("llvm: cannot derive intrinsic type suffix for %s", pt.Kind())
	}
}

func (e *emitter) emitGlobalCtors() {
	e.out.WriteString("@llvm.global_ctors = appending global [")
	e.out.WriteString(strconv.Itoa(len(e.ctors)))
	e.out.WriteString(" x { i32, ptr, ptr }] [")
	for i, c := range e.ctors {
		if i > 0 {
			e.out.WriteString(", ")
		}
		e.out.WriteString("{ i32, ptr, ptr } { i32 ")
		e.out.WriteString(strconv.Itoa(int(c.priority)))
		e.out.WriteString(", ptr ")
		e.out.WriteString(quoteSym(c.sym))
		e.out.WriteString(", ptr null }")
	}
	e.out.WriteString("]\n")
}

func (e *emitter) emitGlobal(g *lir.Global) error {
	e.out.WriteString(quoteSym(g.Sym))
	e.out.WriteString(" = ")

	link, err := llvmDefLinkage(g.Linkage)
	if err != nil {
		return fmt.Errorf("llvm: global %q: %w", g.Sym, err)
	}
	if link != "" {
		e.out.WriteString(link)
		e.out.WriteByte(' ')
	}
	vis, err := llvmVisibility(g.Vis)
	if err != nil {
		return fmt.Errorf("llvm: global %q: %w", g.Sym, err)
	}
	if vis != "" && !isLocalLinkage(g.Linkage) {
		e.out.WriteString(vis)
		e.out.WriteByte(' ')
	}
	if tls := llvmTLSModel(g.TLSModel); tls != "" {
		e.out.WriteString(tls)
		e.out.WriteByte(' ')
	}
	if g.Const {
		e.out.WriteString("constant ")
	} else {
		e.out.WriteString("global ")
	}

	initStr, err := e.formatGlobalInit(g)
	if err != nil {
		return err
	}
	e.out.WriteString(initStr)

	if g.Section != "" {
		e.out.WriteString(", section \"")
		e.out.WriteString(escapeLLVMString(g.Section))
		e.out.WriteByte('"')
	}

	align := int64(g.Align)
	if align == 0 {
		align = e.cgu.Type(g.TypeID).Align()
	}
	if align > 0 {
		e.out.WriteString(", align ")
		e.out.WriteString(strconv.FormatInt(align, 10))
	}
	e.out.WriteByte('\n')
	return nil
}

func (e *emitter) formatGlobalInit(g *lir.Global) (string, error) {
	pt := e.cgu.Type(g.TypeID)
	tyStr, err := e.llvmType(g.TypeID)
	if err != nil {
		return "", err
	}
	objSize := pt.Size()

	if len(g.Data) == 0 && len(g.Relocs) == 0 {
		return tyStr + " zeroinitializer", nil
	}

	if len(g.Relocs) == 0 {
		if objSize == 0 || isAllZero(g.Data) {
			return tyStr + " zeroinitializer", nil
		}
		buf := g.Data
		if int64(len(buf)) != objSize {
			buf = make([]byte, objSize)
			copy(buf, g.Data)
		}
		if scalar, ok := e.formatScalarBytes(pt.Kind(), buf); ok {
			return tyStr + " " + scalar, nil
		}
		return fmt.Sprintf("[%d x i8] c\"%s\"", objSize, escapeLLVMBytes(buf)), nil
	}

	// Global with static relocations: emit a byte-exact packed struct covering [0, objSize).
	relocs := slices.Clone(g.Relocs)
	slices.SortFunc(relocs, func(a, b lir.Reloc) int {
		if a.Offset != b.Offset {
			if a.Offset < b.Offset {
				return -1
			}
			return 1
		}
		if a.Sym != b.Sym {
			return strings.Compare(a.Sym, b.Sym)
		}
		if a.Kind != b.Kind {
			if a.Kind < b.Kind {
				return -1
			}
			return 1
		}
		if a.Addend < b.Addend {
			return -1
		}
		if a.Addend > b.Addend {
			return 1
		}
		return 0
	})

	raw := make([]byte, objSize)
	copy(raw, g.Data)

	type part struct {
		ty  string
		val string
	}
	var parts []part
	appendBytes := func(start, end int64) {
		if end <= start {
			return
		}
		seg := raw[start:end]
		ty := fmt.Sprintf("[%d x i8]", end-start)
		if isAllZero(seg) {
			parts = append(parts, part{ty: ty, val: ty + " zeroinitializer"})
		} else {
			parts = append(parts, part{ty: ty, val: fmt.Sprintf("%s c\"%s\"", ty, escapeLLVMBytes(seg))})
		}
	}

	var pos int64
	for ri, rel := range relocs {
		var relWidth int64
		switch rel.Kind {
		case RelocAbsPtr:
			relWidth = e.rt.addrSize
		case RelocRel32:
			relWidth = 4
		default:
			return "", fmt.Errorf("llvm: global %q reloc[%d] has unsupported kind %d", g.Sym, ri, rel.Kind)
		}
		if rel.Offset < pos {
			return "", fmt.Errorf("llvm: global %q has overlapping relocations at offset %d (previous ended at %d)", g.Sym, rel.Offset, pos)
		}
		appendBytes(pos, rel.Offset)

		e.refExtGlobals[rel.Sym] = true
		targetExpr := quoteSym(rel.Sym)
		if rel.Addend != 0 {
			targetExpr = fmt.Sprintf("getelementptr (i8, ptr %s, %s %d)", targetExpr, e.rt.addrIntType, rel.Addend)
		}

		switch rel.Kind {
		case RelocAbsPtr:
			parts = append(parts, part{
				ty:  "ptr",
				val: "ptr " + targetExpr,
			})
		case RelocRel32:
			selfExpr := quoteSym(g.Sym)
			if rel.Offset != 0 {
				selfExpr = fmt.Sprintf("getelementptr (i8, ptr %s, %s %d)", selfExpr, e.rt.addrIntType, rel.Offset)
			}
			ai := e.rt.addrIntType
			subExpr := fmt.Sprintf("sub (%s ptrtoint (ptr %s to %s), %s ptrtoint (ptr %s to %s))",
				ai, targetExpr, ai, ai, selfExpr, ai)
			var val string
			if e.rt.addrSize == 8 {
				val = fmt.Sprintf("i32 trunc (i64 %s to i32)", subExpr)
			} else {
				val = "i32 " + subExpr
			}
			parts = append(parts, part{
				ty:  "i32",
				val: val,
			})
		}
		pos = rel.Offset + relWidth
	}
	appendBytes(pos, objSize)

	if len(parts) == 1 {
		return parts[0].val, nil
	}

	var tyBuf, valBuf strings.Builder
	tyBuf.WriteString("<{ ")
	valBuf.WriteString("<{ ")
	for i, p := range parts {
		if i > 0 {
			tyBuf.WriteString(", ")
			valBuf.WriteString(", ")
		}
		tyBuf.WriteString(p.ty)
		valBuf.WriteString(p.val)
	}
	tyBuf.WriteString(" }>")
	valBuf.WriteString(" }>")
	return tyBuf.String() + " " + valBuf.String(), nil
}

func (e *emitter) formatScalarBytes(kind lir.PhysKind, buf []byte) (string, bool) {
	be := e.rt.isBigEndian
	switch kind {
	case lir.PhysI1:
		if len(buf) != 1 {
			return "", false
		}
		if buf[0] != 0 {
			return "true", true
		}
		return "false", true
	case lir.PhysI8:
		if len(buf) != 1 {
			return "", false
		}
		return strconv.FormatInt(int64(int8(buf[0])), 10), true
	case lir.PhysI16:
		if len(buf) != 2 {
			return "", false
		}
		var u uint16
		if be {
			u = binary.BigEndian.Uint16(buf)
		} else {
			u = binary.LittleEndian.Uint16(buf)
		}
		return strconv.FormatInt(int64(int16(u)), 10), true
	case lir.PhysI32:
		if len(buf) != 4 {
			return "", false
		}
		var u uint32
		if be {
			u = binary.BigEndian.Uint32(buf)
		} else {
			u = binary.LittleEndian.Uint32(buf)
		}
		return strconv.FormatInt(int64(int32(u)), 10), true
	case lir.PhysI64:
		if len(buf) != 8 {
			return "", false
		}
		var u uint64
		if be {
			u = binary.BigEndian.Uint64(buf)
		} else {
			u = binary.LittleEndian.Uint64(buf)
		}
		return strconv.FormatInt(int64(u), 10), true
	case lir.PhysF32:
		if len(buf) != 4 {
			return "", false
		}
		var u uint32
		if be {
			u = binary.BigEndian.Uint32(buf)
		} else {
			u = binary.LittleEndian.Uint32(buf)
		}
		return formatLLVMFloat32(u), true
	case lir.PhysF64:
		if len(buf) != 8 {
			return "", false
		}
		var u uint64
		if be {
			u = binary.BigEndian.Uint64(buf)
		} else {
			u = binary.LittleEndian.Uint64(buf)
		}
		return fmt.Sprintf("0x%016X", u), true
	default:
		return "", false
	}
}

func (e *emitter) funcReturnType(sig lir.FuncSig) (string, error) {
	switch len(sig.Results) {
	case 0:
		return "void", nil
	case 1:
		return e.llvmType(sig.Results[0])
	default:
		var sb strings.Builder
		sb.WriteString("{ ")
		for i, rt := range sig.Results {
			if i > 0 {
				sb.WriteString(", ")
			}
			ts, err := e.llvmType(rt)
			if err != nil {
				return "", err
			}
			sb.WriteString(ts)
		}
		sb.WriteString(" }")
		return sb.String(), nil
	}
}

func (e *emitter) formatParamAttrs(p lir.ParamSpec) string {
	var parts []string
	if p.IsSRet() {
		if p.ByValSize > 0 {
			parts = append(parts, fmt.Sprintf("sret([%d x i8])", p.ByValSize))
		} else {
			parts = append(parts, "sret(i8)")
		}
	}
	if p.IsByVal() {
		parts = append(parts, fmt.Sprintf("byval([%d x i8])", p.ByValSize))
	}
	if p.IsNoCapture() {
		if e.legacyNoCapture {
			parts = append(parts, "nocapture")
		} else {
			parts = append(parts, "captures(none)")
		}
	}
	if p.IsReadOnly() {
		parts = append(parts, "readonly")
	}
	if p.IsSwiftSelf() {
		parts = append(parts, "swiftself")
	}
	return strings.Join(parts, " ")
}

func (e *emitter) internFuncAttrGroup(spec *lir.FuncSpec, isDef bool) int {
	var attrs []string
	if spec.HasAttr(lir.AttrNoInline) {
		attrs = append(attrs, "noinline")
	}
	if spec.HasAttr(lir.AttrAlwaysInline) {
		attrs = append(attrs, "alwaysinline")
	}
	if spec.HasAttr(lir.AttrInlineHint) {
		attrs = append(attrs, "inlinehint")
	}
	if spec.HasAttr(lir.AttrCold) {
		attrs = append(attrs, "cold")
	}
	if spec.HasAttr(lir.AttrOptSize) || (isDef && (e.opts.OptLevel == backend.OptOs || e.opts.OptLevel == backend.OptOz)) {
		attrs = append(attrs, "optsize")
	}
	if isDef && e.opts.OptLevel == backend.OptOz {
		attrs = append(attrs, "minsize")
	}
	if spec.HasAttr(lir.AttrNoUnwind) {
		attrs = append(attrs, "nounwind")
	}
	if spec.HasAttr(lir.AttrNoReturn) {
		attrs = append(attrs, "noreturn")
	}
	if isDef && e.opts.Race {
		attrs = append(attrs, "sanitize_thread")
	}
	if isDef && e.opts.ASan {
		attrs = append(attrs, "sanitize_address")
	}
	if spec.HasAttr(lir.AttrPreserveFP) {
		attrs = append(attrs, `"frame-pointer"="all"`)
	}
	if isDef && e.rt.cpu != "" && e.rt.cpu != "generic" {
		attrs = append(attrs, fmt.Sprintf(`"target-cpu"="%s"`, escapeLLVMString(e.rt.cpu)))
	}
	features := mergeTargetFeatures(e.rt.features, spec.Platform.TargetFeatures)
	if isDef && features != "" {
		attrs = append(attrs, fmt.Sprintf(`"target-features"="%s"`, escapeLLVMString(features)))
	}
	if spec.Platform.WasmImportMod != "" {
		attrs = append(attrs, fmt.Sprintf(`"wasm-import-module"="%s"`, escapeLLVMString(spec.Platform.WasmImportMod)))
	}
	if spec.Platform.WasmImportName != "" {
		attrs = append(attrs, fmt.Sprintf(`"wasm-import-name"="%s"`, escapeLLVMString(spec.Platform.WasmImportName)))
	}
	if spec.Platform.WasmExportName != "" {
		attrs = append(attrs, fmt.Sprintf(`"wasm-export-name"="%s"`, escapeLLVMString(spec.Platform.WasmExportName)))
	}

	if len(attrs) == 0 {
		return -1
	}
	key := strings.Join(attrs, " ")
	if id, ok := e.attrGroupID[key]; ok {
		return id
	}
	id := len(e.attrGroups)
	e.attrGroups = append(e.attrGroups, key)
	e.attrGroupID[key] = id
	return id
}

func mergeTargetFeatures(base, extra string) string {
	base = strings.TrimSpace(base)
	extra = strings.TrimSpace(extra)
	switch {
	case base == "":
		return extra
	case extra == "":
		return base
	default:
		return base + "," + extra
	}
}

type funcState struct {
	fn              *lir.Func
	valExpr         []string
	isInlineVal     []bool
	isHoistedAlloca []bool
	isInvokeCtrl    []bool
	lpadRawName     []string
	hoistedAllocas  []*lir.Value
	hasEH           bool
	personality     string
	tmpCounter      int
}

func (fs *funcState) nextTmp(prefix string) string {
	fs.tmpCounter++
	return fmt.Sprintf("%%%s.%d", prefix, fs.tmpCounter)
}

func (e *emitter) emitFunc(fn *lir.Func) error {
	retTy, err := e.funcReturnType(fn.Spec.Sig)
	if err != nil {
		return err
	}

	isDef := fn.NumBlocks() > 0
	attrID := e.internFuncAttrGroup(&fn.Spec, isDef)

	vis, err := llvmVisibility(fn.Spec.Vis)
	if err != nil {
		return fmt.Errorf("llvm: func %q: %w", fn.Spec.Sym, err)
	}
	cc, err := llvmCallConv(fn.Spec.Sig.CallConv)
	if err != nil {
		return fmt.Errorf("llvm: func %q: %w", fn.Spec.Sym, err)
	}

	if !isDef {
		e.out.WriteString("declare ")
		if fn.Spec.Linkage == lir.LinkWeak {
			e.out.WriteString("extern_weak ")
		} else if _, err := llvmDefLinkage(fn.Spec.Linkage); err != nil {
			return fmt.Errorf("llvm: func %q: %w", fn.Spec.Sym, err)
		}
		if vis != "" {
			e.out.WriteString(vis)
			e.out.WriteByte(' ')
		}
		if cc != "" {
			e.out.WriteString(cc)
			e.out.WriteByte(' ')
		}
		e.out.WriteString(retTy)
		e.out.WriteByte(' ')
		e.out.WriteString(quoteSym(fn.Spec.Sym))
		e.out.WriteByte('(')
		if err := e.emitFuncParamList(fn.Spec.Sig, false); err != nil {
			return err
		}
		e.out.WriteByte(')')
		if attrID >= 0 {
			e.out.WriteString(" #")
			e.out.WriteString(strconv.Itoa(attrID))
		}
		e.out.WriteByte('\n')
		return nil
	}

	fs, err := e.prepareFuncState(fn)
	if err != nil {
		return err
	}

	// Definition header.
	e.out.WriteString("define ")
	link, err := llvmDefLinkage(fn.Spec.Linkage)
	if err != nil {
		return fmt.Errorf("llvm: func %q: %w", fn.Spec.Sym, err)
	}
	if link != "" {
		e.out.WriteString(link)
		e.out.WriteByte(' ')
	}
	if vis != "" && !isLocalLinkage(fn.Spec.Linkage) {
		e.out.WriteString(vis)
		e.out.WriteByte(' ')
	}
	if cc != "" {
		e.out.WriteString(cc)
		e.out.WriteByte(' ')
	}
	e.out.WriteString(retTy)
	e.out.WriteByte(' ')
	e.out.WriteString(quoteSym(fn.Spec.Sym))
	e.out.WriteByte('(')
	if err := e.emitFuncParamList(fn.Spec.Sig, true); err != nil {
		return err
	}
	e.out.WriteByte(')')

	if sec := e.funcSection(fn.Spec.Section); sec != "" {
		e.out.WriteString(" section \"")
		e.out.WriteString(escapeLLVMString(sec))
		e.out.WriteByte('"')
	}
	if attrID >= 0 {
		e.out.WriteString(" #")
		e.out.WriteString(strconv.Itoa(attrID))
	}
	if fs.hasEH {
		e.registerPersonality(fs.personality)
		e.out.WriteString(" personality ptr ")
		e.out.WriteString(quoteSym(fs.personality))
	}
	e.out.WriteString(" {\n")

	// Emit basic blocks.
	bid := fn.EntryBlock()
	for bi := 0; bi < fn.NumBlocks(); bi++ {
		b := fn.Block(bid)
		if err := e.emitBlock(fs, bi, b); err != nil {
			return err
		}
		bid++
	}

	e.out.WriteString("}\n")
	return nil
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

func (e *emitter) emitFuncParamList(sig lir.FuncSig, withNames bool) error {
	for i, p := range sig.Params {
		if i > 0 {
			e.out.WriteString(", ")
		}
		tyStr, err := e.llvmType(p.TypeID)
		if err != nil {
			return err
		}
		e.out.WriteString(tyStr)
		if pa := e.formatParamAttrs(p); pa != "" {
			e.out.WriteByte(' ')
			e.out.WriteString(pa)
		}
		if withNames {
			e.out.WriteString(" %p")
			e.out.WriteString(strconv.Itoa(i))
		}
	}
	if sig.Variadic {
		if len(sig.Params) > 0 {
			e.out.WriteString(", ")
		}
		e.out.WriteString("...")
	}
	return nil
}

func (e *emitter) prepareFuncState(fn *lir.Func) (*funcState, error) {
	nVals := fn.NumValues()
	fs := &funcState{
		fn:              fn,
		valExpr:         make([]string, nVals),
		isInlineVal:     make([]bool, nVals),
		isHoistedAlloca: make([]bool, nVals),
		isInvokeCtrl:    make([]bool, nVals),
		lpadRawName:     make([]string, nVals),
	}

	bid := fn.EntryBlock()
	for bi := 0; bi < fn.NumBlocks(); bi++ {
		b := fn.Block(bid)
		if b.Kind() == lir.BlockInvoke {
			fs.hasEH = true
			if b.NumControls() > 0 {
				ctrl := fn.Value(b.Control(0))
				fs.isInvokeCtrl[int(ctrl.ID)] = true
			}
		}
		for vi := 0; vi < b.NumValues(); vi++ {
			v := fn.Value(b.ValueID(vi))
			idx := int(v.ID)
			switch v.Op {
			case lir.OpPhi:
				if v.NumArgs() == 0 {
					fs.valExpr[idx] = "poison"
					fs.isInlineVal[idx] = true
				} else {
					fs.valExpr[idx] = fmt.Sprintf("%%v%d", idx)
				}
			case lir.OpParam:
				fs.valExpr[idx] = "%p" + strconv.FormatInt(v.AuxInt, 10)
				fs.isInlineVal[idx] = true
			case lir.OpConstInt:
				lit, err := formatConstInt(v.Type().Kind(), v.AuxInt)
				if err != nil {
					return nil, fmt.Errorf("llvm: %s %s: %w", fn.Spec.Sym, v, err)
				}
				fs.valExpr[idx] = lit
				fs.isInlineVal[idx] = true
			case lir.OpConstFloat:
				lit, err := formatConstFloat(v.Type().Kind(), v.AuxInt)
				if err != nil {
					return nil, fmt.Errorf("llvm: %s %s: %w", fn.Spec.Sym, v, err)
				}
				fs.valExpr[idx] = lit
				fs.isInlineVal[idx] = true
			case lir.OpConstNull:
				fs.valExpr[idx] = formatZeroVal(v.Type().Kind())
				fs.isInlineVal[idx] = true
			case lir.OpConstZero:
				fs.valExpr[idx] = formatZeroVal(v.Type().Kind())
				fs.isInlineVal[idx] = true
			case lir.OpUndef:
				fs.valExpr[idx] = "undef"
				fs.isInlineVal[idx] = true
			case lir.OpSymAddr:
				if v.AuxSym == "" {
					return nil, fmt.Errorf("llvm: %s %s OpSymAddr has empty symbol", fn.Spec.Sym, v)
				}
				e.refExtGlobals[v.AuxSym] = true
				expr := quoteSym(v.AuxSym)
				if v.AuxInt != 0 {
					expr = fmt.Sprintf("getelementptr (i8, ptr %s, %s %d)", expr, e.rt.addrIntType, v.AuxInt)
				}
				fs.valExpr[idx] = expr
				fs.isInlineVal[idx] = true
			case lir.OpStackAlloc:
				fs.valExpr[idx] = fmt.Sprintf("%%v%d", idx)
				if v.NumArgs() == 0 {
					fs.isHoistedAlloca[idx] = true
					fs.hoistedAllocas = append(fs.hoistedAllocas, v)
				}
			case lir.OpLandingPad:
				fs.hasEH = true
				if v.AuxSym != "" && fs.personality == "" {
					fs.personality = v.AuxSym
				}
				fs.valExpr[idx] = fmt.Sprintf("%%v%d", idx)
				if v.Type().Kind() == lir.PhysPtr {
					fs.lpadRawName[idx] = fmt.Sprintf("%%v%d.lp", idx)
				}
			case lir.OpResume:
				fs.hasEH = true
			default:
				if v.Type().Kind() != lir.PhysVoid {
					fs.valExpr[idx] = fmt.Sprintf("%%v%d", idx)
				}
			}
		}
		bid++
	}

	if fs.hasEH && fs.personality == "" {
		fs.personality = e.rt.defaultPersonality
	}
	return fs, nil
}

func (e *emitter) emitBlock(fs *funcState, bi int, b *lir.Block) error {
	e.out.WriteString(blockLabel(bi))
	e.out.WriteString(":\n")

	// 1. Emit all OpPhi instructions strictly at block start.
	for vi := 0; vi < b.NumValues(); vi++ {
		v := fs.fn.Value(b.ValueID(vi))
		if v.Op != lir.OpPhi || fs.isInlineVal[int(v.ID)] {
			continue
		}
		if err := e.emitPhi(fs, b, v); err != nil {
			return err
		}
	}

	// 2. Emit hoisted static stack allocations at top of entry block.
	if bi == 0 {
		for _, alloc := range fs.hoistedAllocas {
			e.emitStackAlloc(fs, alloc)
		}
	}

	// 3. Emit remaining instructions in block order.
	terminated := false
	for vi := 0; vi < b.NumValues(); vi++ {
		v := fs.fn.Value(b.ValueID(vi))
		idx := int(v.ID)
		if v.Op == lir.OpPhi || fs.isInlineVal[idx] || fs.isHoistedAlloca[idx] || fs.isInvokeCtrl[idx] {
			continue
		}
		term, err := e.emitInst(fs, v)
		if err != nil {
			return err
		}
		if term {
			terminated = true
			break
		}
	}

	// 4. Emit block terminator unless already terminated (e.g. OpResume).
	if !terminated {
		if err := e.emitTerminator(fs, b); err != nil {
			return err
		}
	}
	return nil
}

func (e *emitter) emitPhi(fs *funcState, b *lir.Block, v *lir.Value) error {
	tyStr, err := e.llvmType(v.TypeID)
	if err != nil {
		return err
	}
	e.out.WriteString("  ")
	e.out.WriteString(fs.valExpr[int(v.ID)])
	e.out.WriteString(" = phi ")
	e.out.WriteString(tyStr)
	e.out.WriteByte(' ')
	for k := 0; k < v.NumArgs(); k++ {
		if k > 0 {
			e.out.WriteString(", ")
		}
		arg := v.Arg(k)
		e.out.WriteString("[ ")
		e.out.WriteString(fs.valExpr[int(arg.ID)])
		e.out.WriteString(", %")
		e.out.WriteString(blockLabel(int(b.Pred(k))))
		e.out.WriteString(" ]")
	}
	e.out.WriteByte('\n')
	return nil
}

func (e *emitter) emitStackAlloc(fs *funcState, v *lir.Value) {
	align := DecodeAlignFlag(v.Flags)
	if align == 0 {
		size := v.AuxInt
		switch {
		case size >= e.rt.addrSize || size <= 0:
			align = e.rt.addrSize
		case size >= 4:
			align = 4
		case size >= 2:
			align = 2
		default:
			align = 1
		}
	}
	e.out.WriteString("  ")
	e.out.WriteString(fs.valExpr[int(v.ID)])
	e.out.WriteString(" = alloca ")
	if v.NumArgs() == 1 {
		arg := v.Arg(0)
		argTy, _ := e.llvmType(arg.TypeID)
		e.out.WriteString("i8, ")
		e.out.WriteString(argTy)
		e.out.WriteByte(' ')
		e.out.WriteString(fs.valExpr[int(arg.ID)])
	} else if v.AuxInt > 0 {
		e.out.WriteByte('[')
		e.out.WriteString(strconv.FormatInt(v.AuxInt, 10))
		e.out.WriteString(" x i8]")
	} else {
		e.out.WriteString("i8")
	}
	e.out.WriteString(", align ")
	e.out.WriteString(strconv.FormatInt(align, 10))
	e.out.WriteByte('\n')
}

// emitInst emits one physical SSA instruction and returns terminated=true if
// the emitted LLVM instruction itself terminates the basic block (OpResume).
func (e *emitter) emitInst(fs *funcState, v *lir.Value) (bool, error) {
	switch v.Op {
	case lir.OpStackAlloc:
		e.emitStackAlloc(fs, v)
		return false, nil

	case lir.OpLoad:
		return false, e.emitLoad(fs, v)
	case lir.OpStore:
		return false, e.emitStore(fs, v)
	case lir.OpGEP:
		return false, e.emitGEP(fs, v)
	case lir.OpFieldPtr:
		return false, e.emitFieldPtr(fs, v)
	case lir.OpMemcpy:
		return false, e.emitMemTransfer(fs, v, "memcpy")
	case lir.OpMemmove:
		return false, e.emitMemTransfer(fs, v, "memmove")
	case lir.OpMemset:
		return false, e.emitMemset(fs, v)

	case lir.OpIAdd:
		return false, e.emitBinOp(fs, v, "add")
	case lir.OpISub:
		return false, e.emitBinOp(fs, v, "sub")
	case lir.OpIMul:
		return false, e.emitBinOp(fs, v, "mul")
	case lir.OpSDiv:
		return false, e.emitBinOp(fs, v, "sdiv")
	case lir.OpUDiv:
		return false, e.emitBinOp(fs, v, "udiv")
	case lir.OpSRem:
		return false, e.emitBinOp(fs, v, "srem")
	case lir.OpURem:
		return false, e.emitBinOp(fs, v, "urem")
	case lir.OpFAdd:
		return false, e.emitBinOp(fs, v, "fadd")
	case lir.OpFSub:
		return false, e.emitBinOp(fs, v, "fsub")
	case lir.OpFMul:
		return false, e.emitBinOp(fs, v, "fmul")
	case lir.OpFDiv:
		return false, e.emitBinOp(fs, v, "fdiv")
	case lir.OpFNeg:
		return false, e.emitFNeg(fs, v)
	case lir.OpAnd:
		return false, e.emitBinOp(fs, v, "and")
	case lir.OpOr:
		return false, e.emitBinOp(fs, v, "or")
	case lir.OpXor:
		return false, e.emitBinOp(fs, v, "xor")
	case lir.OpShl:
		return false, e.emitBinOp(fs, v, "shl")
	case lir.OpLShr:
		return false, e.emitBinOp(fs, v, "lshr")
	case lir.OpAShr:
		return false, e.emitBinOp(fs, v, "ashr")

	case lir.OpICmp:
		return false, e.emitICmp(fs, v)
	case lir.OpFCmp:
		return false, e.emitFCmp(fs, v)

	case lir.OpZExt:
		return false, e.emitCast(fs, v, "zext")
	case lir.OpSExt:
		return false, e.emitCast(fs, v, "sext")
	case lir.OpTrunc:
		return false, e.emitCast(fs, v, "trunc")
	case lir.OpFPToSI:
		return false, e.emitCast(fs, v, "fptosi")
	case lir.OpFPToUI:
		if e.opts.FloatToUint32Sat {
			return false, e.emitSatFPToUI(fs, v)
		}
		return false, e.emitCast(fs, v, "fptoui")
	case lir.OpSIToFP:
		return false, e.emitCast(fs, v, "sitofp")
	case lir.OpUIToFP:
		return false, e.emitCast(fs, v, "uitofp")
	case lir.OpFPExt:
		return false, e.emitCast(fs, v, "fpext")
	case lir.OpFPTrunc:
		return false, e.emitCast(fs, v, "fptrunc")
	case lir.OpPtrToInt:
		return false, e.emitCast(fs, v, "ptrtoint")
	case lir.OpIntToPtr:
		return false, e.emitCast(fs, v, "inttoptr")
	case lir.OpBitCast:
		return false, e.emitCast(fs, v, "bitcast")

	case lir.OpSelect:
		return false, e.emitSelect(fs, v)
	case lir.OpSelectN:
		return false, e.emitSelectN(fs, v)
	case lir.OpInsertValue:
		return false, e.emitInsertValue(fs, v)

	case lir.OpAtomicLoad:
		return false, e.emitAtomicLoad(fs, v)
	case lir.OpAtomicStore:
		return false, e.emitAtomicStore(fs, v)
	case lir.OpAtomicRMW:
		return false, e.emitAtomicRMW(fs, v)
	case lir.OpAtomicCmpXchg:
		return false, e.emitAtomicCmpXchg(fs, v)
	case lir.OpFence:
		return false, e.emitFence(v)

	case lir.OpSIMD:
		return false, e.emitSIMD(fs, v)
	case lir.OpHWIntrinsic:
		return false, e.emitHWIntrinsic(fs, v)
	case lir.OpLLVMIntrinsic:
		return false, e.emitLLVMIntrinsic(fs, v)

	case lir.OpCall:
		return false, e.emitCall(fs, v, false, 0, 0)
	case lir.OpCallIndirect:
		return false, e.emitCallIndirect(fs, v, false, 0, 0)
	case lir.OpInlineAsm:
		return false, e.emitInlineAsm(fs, v)
	case lir.OpLandingPad:
		return false, e.emitLandingPad(fs, v)
	case lir.OpResume:
		return true, e.emitResume(fs, v)

	default:
		return false, fmt.Errorf("llvm: %s %s unsupported lir.Op %d", fs.fn.Spec.Sym, v, v.Op)
	}
}

func (e *emitter) emitLoad(fs *funcState, v *lir.Value) error {
	if v.NumArgs() != 1 {
		return fmt.Errorf("llvm: %s %s OpLoad requires 1 arg, got %d", fs.fn.Spec.Sym, v, v.NumArgs())
	}
	tyStr, err := e.llvmType(v.TypeID)
	if err != nil {
		return err
	}
	align := validAlign(v.AuxInt, DecodeAlignFlag(v.Flags), v.Type().Align())
	e.out.WriteString("  ")
	e.out.WriteString(fs.valExpr[int(v.ID)])
	e.out.WriteString(" = load ")
	if v.Flags&FlagVolatile != 0 {
		e.out.WriteString("volatile ")
	}
	e.out.WriteString(tyStr)
	e.out.WriteString(", ptr ")
	e.out.WriteString(fs.valExpr[int(v.Arg(0).ID)])
	e.out.WriteString(", align ")
	e.out.WriteString(strconv.FormatInt(align, 10))
	e.out.WriteByte('\n')
	return nil
}

func (e *emitter) emitStore(fs *funcState, v *lir.Value) error {
	if v.NumArgs() != 2 {
		return fmt.Errorf("llvm: %s %s OpStore requires 2 args (dst, val), got %d", fs.fn.Spec.Sym, v, v.NumArgs())
	}
	dst := v.Arg(0)
	val := v.Arg(1)
	valTy, err := e.llvmType(val.TypeID)
	if err != nil {
		return err
	}
	align := validAlign(v.AuxInt, DecodeAlignFlag(v.Flags), val.Type().Align())
	e.out.WriteString("  store ")
	if v.Flags&FlagVolatile != 0 {
		e.out.WriteString("volatile ")
	}
	e.out.WriteString(valTy)
	e.out.WriteByte(' ')
	e.out.WriteString(fs.valExpr[int(val.ID)])
	e.out.WriteString(", ptr ")
	e.out.WriteString(fs.valExpr[int(dst.ID)])
	e.out.WriteString(", align ")
	e.out.WriteString(strconv.FormatInt(align, 10))
	e.out.WriteByte('\n')
	return nil
}

func (e *emitter) emitGEP(fs *funcState, v *lir.Value) error {
	if v.NumArgs() < 1 {
		return fmt.Errorf("llvm: %s %s OpGEP requires at least 1 arg, got 0", fs.fn.Spec.Sym, v)
	}
	e.out.WriteString("  ")
	e.out.WriteString(fs.valExpr[int(v.ID)])
	e.out.WriteString(" = getelementptr ")
	if v.Flags&FlagInBounds != 0 {
		e.out.WriteString("inbounds ")
	}

	base := v.Arg(0)
	if v.Flags&FlagTypedGEP != 0 {
		tid := lir.TypeID(v.AuxInt)
		if !e.cgu.ValidTypeID(tid) {
			return fmt.Errorf("llvm: %s %s FlagTypedGEP invalid TypeID %d", fs.fn.Spec.Sym, v, v.AuxInt)
		}
		baseTy, err := e.llvmType(tid)
		if err != nil {
			return err
		}
		e.out.WriteString(baseTy)
		e.out.WriteString(", ptr ")
		e.out.WriteString(fs.valExpr[int(base.ID)])
		for i := 1; i < v.NumArgs(); i++ {
			idx := v.Arg(i)
			idxTy, err := e.llvmType(idx.TypeID)
			if err != nil {
				return err
			}
			e.out.WriteString(", ")
			e.out.WriteString(idxTy)
			e.out.WriteByte(' ')
			e.out.WriteString(fs.valExpr[int(idx.ID)])
		}
		e.out.WriteByte('\n')
		return nil
	}

	if v.NumArgs() == 1 {
		// Constant byte offset in AuxInt.
		e.out.WriteString("i8, ptr ")
		e.out.WriteString(fs.valExpr[int(base.ID)])
		e.out.WriteString(", ")
		e.out.WriteString(e.rt.addrIntType)
		e.out.WriteByte(' ')
		e.out.WriteString(strconv.FormatInt(v.AuxInt, 10))
		e.out.WriteByte('\n')
		return nil
	}

	// Indexed GEP with byte stride in AuxInt (default stride 1).
	stride := v.AuxInt
	if stride <= 0 {
		stride = 1
	}
	e.out.WriteString(strideType(stride))
	e.out.WriteString(", ptr ")
	e.out.WriteString(fs.valExpr[int(base.ID)])
	for i := 1; i < v.NumArgs(); i++ {
		idx := v.Arg(i)
		idxTy, err := e.llvmType(idx.TypeID)
		if err != nil {
			return err
		}
		e.out.WriteString(", ")
		e.out.WriteString(idxTy)
		e.out.WriteByte(' ')
		e.out.WriteString(fs.valExpr[int(idx.ID)])
	}
	e.out.WriteByte('\n')
	return nil
}

func strideType(stride int64) string {
	switch stride {
	case 1:
		return "i8"
	case 2:
		return "i16"
	case 4:
		return "i32"
	case 8:
		return "i64"
	default:
		return fmt.Sprintf("[%d x i8]", stride)
	}
}

func (e *emitter) emitFieldPtr(fs *funcState, v *lir.Value) error {
	if v.NumArgs() != 1 {
		return fmt.Errorf("llvm: %s %s OpFieldPtr requires 1 arg, got %d", fs.fn.Spec.Sym, v, v.NumArgs())
	}
	e.out.WriteString("  ")
	e.out.WriteString(fs.valExpr[int(v.ID)])
	e.out.WriteString(" = getelementptr ")
	if v.Flags&FlagInBounds != 0 {
		e.out.WriteString("inbounds ")
	}
	e.out.WriteString("i8, ptr ")
	e.out.WriteString(fs.valExpr[int(v.Arg(0).ID)])
	e.out.WriteString(", ")
	e.out.WriteString(e.rt.addrIntType)
	e.out.WriteByte(' ')
	e.out.WriteString(strconv.FormatInt(v.AuxInt, 10))
	e.out.WriteByte('\n')
	return nil
}

func (e *emitter) emitMemTransfer(fs *funcState, v *lir.Value, name string) error {
	if v.NumArgs() < 3 || v.NumArgs() > 4 {
		return fmt.Errorf("llvm: %s %s %s requires 3 or 4 args, got %d", fs.fn.Spec.Sym, v, name, v.NumArgs())
	}
	dst := v.Arg(0)
	src := v.Arg(1)
	n := v.Arg(2)
	lenTy, err := e.llvmType(n.TypeID)
	if err != nil {
		return err
	}
	lenSuf, err := e.intrinsicTypeSuffix(n.TypeID)
	if err != nil {
		return err
	}
	sym := fmt.Sprintf("llvm.%s.p0.p0.%s", name, lenSuf)
	e.registerIntrinsic(sym, "void", []string{"ptr", "ptr", lenTy, "i1"}, []bool{false, false, false, true})

	volStr := "false"
	if v.NumArgs() == 4 {
		volStr = fs.valExpr[int(v.Arg(3).ID)]
	} else if v.Flags&FlagVolatile != 0 {
		volStr = "true"
	}

	align := validOptionalAlign(v.AuxInt, DecodeAlignFlag(v.Flags))
	e.out.WriteString("  call void ")
	e.out.WriteString(quoteSym(sym))
	e.out.WriteString("(ptr ")
	if align > 0 {
		e.out.WriteString("align ")
		e.out.WriteString(strconv.FormatInt(align, 10))
		e.out.WriteByte(' ')
	}
	e.out.WriteString(fs.valExpr[int(dst.ID)])
	e.out.WriteString(", ptr ")
	if align > 0 {
		e.out.WriteString("align ")
		e.out.WriteString(strconv.FormatInt(align, 10))
		e.out.WriteByte(' ')
	}
	e.out.WriteString(fs.valExpr[int(src.ID)])
	e.out.WriteString(", ")
	e.out.WriteString(lenTy)
	e.out.WriteByte(' ')
	e.out.WriteString(fs.valExpr[int(n.ID)])
	e.out.WriteString(", i1 ")
	e.out.WriteString(volStr)
	e.out.WriteString(")\n")
	return nil
}

func (e *emitter) emitMemset(fs *funcState, v *lir.Value) error {
	if v.NumArgs() < 3 || v.NumArgs() > 4 {
		return fmt.Errorf("llvm: %s %s OpMemset requires 3 or 4 args, got %d", fs.fn.Spec.Sym, v, v.NumArgs())
	}
	dst := v.Arg(0)
	val := v.Arg(1)
	n := v.Arg(2)
	valTy, err := e.llvmType(val.TypeID)
	if err != nil {
		return err
	}
	lenTy, err := e.llvmType(n.TypeID)
	if err != nil {
		return err
	}
	lenSuf, err := e.intrinsicTypeSuffix(n.TypeID)
	if err != nil {
		return err
	}
	sym := fmt.Sprintf("llvm.memset.p0.%s", lenSuf)
	e.registerIntrinsic(sym, "void", []string{"ptr", valTy, lenTy, "i1"}, []bool{false, false, false, true})

	volStr := "false"
	if v.NumArgs() == 4 {
		volStr = fs.valExpr[int(v.Arg(3).ID)]
	} else if v.Flags&FlagVolatile != 0 {
		volStr = "true"
	}

	align := validOptionalAlign(v.AuxInt, DecodeAlignFlag(v.Flags))
	e.out.WriteString("  call void ")
	e.out.WriteString(quoteSym(sym))
	e.out.WriteString("(ptr ")
	if align > 0 {
		e.out.WriteString("align ")
		e.out.WriteString(strconv.FormatInt(align, 10))
		e.out.WriteByte(' ')
	}
	e.out.WriteString(fs.valExpr[int(dst.ID)])
	e.out.WriteString(", ")
	e.out.WriteString(valTy)
	e.out.WriteByte(' ')
	e.out.WriteString(fs.valExpr[int(val.ID)])
	e.out.WriteString(", ")
	e.out.WriteString(lenTy)
	e.out.WriteByte(' ')
	e.out.WriteString(fs.valExpr[int(n.ID)])
	e.out.WriteString(", i1 ")
	e.out.WriteString(volStr)
	e.out.WriteString(")\n")
	return nil
}

func (e *emitter) emitBinOp(fs *funcState, v *lir.Value, mnem string) error {
	if v.NumArgs() != 2 {
		return fmt.Errorf("llvm: %s %s %s requires 2 args, got %d", fs.fn.Spec.Sym, v, mnem, v.NumArgs())
	}
	tyStr, err := e.llvmType(v.TypeID)
	if err != nil {
		return err
	}
	e.out.WriteString("  ")
	e.out.WriteString(fs.valExpr[int(v.ID)])
	e.out.WriteString(" = ")
	e.out.WriteString(mnem)
	e.out.WriteByte(' ')
	e.out.WriteString(tyStr)
	e.out.WriteByte(' ')
	e.out.WriteString(fs.valExpr[int(v.Arg(0).ID)])
	e.out.WriteString(", ")
	e.out.WriteString(fs.valExpr[int(v.Arg(1).ID)])
	e.out.WriteByte('\n')
	return nil
}

func (e *emitter) emitFNeg(fs *funcState, v *lir.Value) error {
	if v.NumArgs() != 1 {
		return fmt.Errorf("llvm: %s %s OpFNeg requires 1 arg, got %d", fs.fn.Spec.Sym, v, v.NumArgs())
	}
	tyStr, err := e.llvmType(v.TypeID)
	if err != nil {
		return err
	}
	e.out.WriteString("  ")
	e.out.WriteString(fs.valExpr[int(v.ID)])
	e.out.WriteString(" = fneg ")
	e.out.WriteString(tyStr)
	e.out.WriteByte(' ')
	e.out.WriteString(fs.valExpr[int(v.Arg(0).ID)])
	e.out.WriteByte('\n')
	return nil
}

func (e *emitter) emitICmp(fs *funcState, v *lir.Value) error {
	if v.NumArgs() != 2 {
		return fmt.Errorf("llvm: %s %s OpICmp requires 2 args, got %d", fs.fn.Spec.Sym, v, v.NumArgs())
	}
	var pred string
	if v.AuxSym != "" {
		p, ok := parseICmpSym(v.AuxSym)
		if !ok {
			return fmt.Errorf("llvm: %s %s unrecognized ICmp predicate %q", fs.fn.Spec.Sym, v, v.AuxSym)
		}
		pred = p
	} else {
		var err error
		pred, err = ICmpPred(v.AuxInt).llvmName()
		if err != nil {
			return fmt.Errorf("llvm: %s %s: %w", fs.fn.Spec.Sym, v, err)
		}
	}
	opTy, err := e.llvmType(v.Arg(0).TypeID)
	if err != nil {
		return err
	}
	e.out.WriteString("  ")
	e.out.WriteString(fs.valExpr[int(v.ID)])
	e.out.WriteString(" = icmp ")
	e.out.WriteString(pred)
	e.out.WriteByte(' ')
	e.out.WriteString(opTy)
	e.out.WriteByte(' ')
	e.out.WriteString(fs.valExpr[int(v.Arg(0).ID)])
	e.out.WriteString(", ")
	e.out.WriteString(fs.valExpr[int(v.Arg(1).ID)])
	e.out.WriteByte('\n')
	return nil
}

func (e *emitter) emitFCmp(fs *funcState, v *lir.Value) error {
	if v.NumArgs() != 2 {
		return fmt.Errorf("llvm: %s %s OpFCmp requires 2 args, got %d", fs.fn.Spec.Sym, v, v.NumArgs())
	}
	var pred string
	if v.AuxSym != "" {
		p, ok := parseFCmpSym(v.AuxSym)
		if !ok {
			return fmt.Errorf("llvm: %s %s unrecognized FCmp predicate %q", fs.fn.Spec.Sym, v, v.AuxSym)
		}
		pred = p
	} else {
		var err error
		pred, err = FCmpPred(v.AuxInt).llvmName()
		if err != nil {
			return fmt.Errorf("llvm: %s %s: %w", fs.fn.Spec.Sym, v, err)
		}
	}
	opTy, err := e.llvmType(v.Arg(0).TypeID)
	if err != nil {
		return err
	}
	e.out.WriteString("  ")
	e.out.WriteString(fs.valExpr[int(v.ID)])
	e.out.WriteString(" = fcmp ")
	e.out.WriteString(pred)
	e.out.WriteByte(' ')
	e.out.WriteString(opTy)
	e.out.WriteByte(' ')
	e.out.WriteString(fs.valExpr[int(v.Arg(0).ID)])
	e.out.WriteString(", ")
	e.out.WriteString(fs.valExpr[int(v.Arg(1).ID)])
	e.out.WriteByte('\n')
	return nil
}

func (e *emitter) emitCast(fs *funcState, v *lir.Value, mnem string) error {
	if v.NumArgs() != 1 {
		return fmt.Errorf("llvm: %s %s %s requires 1 arg, got %d", fs.fn.Spec.Sym, v, mnem, v.NumArgs())
	}
	arg := v.Arg(0)
	srcTy, err := e.llvmType(arg.TypeID)
	if err != nil {
		return err
	}
	dstTy, err := e.llvmType(v.TypeID)
	if err != nil {
		return err
	}
	e.out.WriteString("  ")
	e.out.WriteString(fs.valExpr[int(v.ID)])
	e.out.WriteString(" = ")
	e.out.WriteString(mnem)
	e.out.WriteByte(' ')
	e.out.WriteString(srcTy)
	e.out.WriteByte(' ')
	e.out.WriteString(fs.valExpr[int(arg.ID)])
	e.out.WriteString(" to ")
	e.out.WriteString(dstTy)
	e.out.WriteByte('\n')
	return nil
}

func (e *emitter) emitSatFPToUI(fs *funcState, v *lir.Value) error {
	if v.NumArgs() != 1 {
		return fmt.Errorf("llvm: %s %s OpFPToUI requires 1 arg, got %d", fs.fn.Spec.Sym, v, v.NumArgs())
	}
	arg := v.Arg(0)
	srcTy, err := e.llvmType(arg.TypeID)
	if err != nil {
		return err
	}
	dstTy, err := e.llvmType(v.TypeID)
	if err != nil {
		return err
	}
	srcSuf, err := e.intrinsicTypeSuffix(arg.TypeID)
	if err != nil {
		return err
	}
	dstSuf, err := e.intrinsicTypeSuffix(v.TypeID)
	if err != nil {
		return err
	}
	sym := fmt.Sprintf("llvm.fptoui.sat.%s.%s", dstSuf, srcSuf)
	e.registerIntrinsic(sym, dstTy, []string{srcTy}, nil)
	e.out.WriteString("  ")
	e.out.WriteString(fs.valExpr[int(v.ID)])
	e.out.WriteString(" = call ")
	e.out.WriteString(dstTy)
	e.out.WriteByte(' ')
	e.out.WriteString(quoteSym(sym))
	e.out.WriteByte('(')
	e.out.WriteString(srcTy)
	e.out.WriteByte(' ')
	e.out.WriteString(fs.valExpr[int(arg.ID)])
	e.out.WriteString(")\n")
	return nil
}

func (e *emitter) emitSelect(fs *funcState, v *lir.Value) error {
	if v.NumArgs() != 3 {
		return fmt.Errorf("llvm: %s %s OpSelect requires 3 args, got %d", fs.fn.Spec.Sym, v, v.NumArgs())
	}
	cond := v.Arg(0)
	tVal := v.Arg(1)
	fVal := v.Arg(2)
	condTy, err := e.llvmType(cond.TypeID)
	if err != nil {
		return err
	}
	dstTy, err := e.llvmType(v.TypeID)
	if err != nil {
		return err
	}
	e.out.WriteString("  ")
	e.out.WriteString(fs.valExpr[int(v.ID)])
	e.out.WriteString(" = select ")
	e.out.WriteString(condTy)
	e.out.WriteByte(' ')
	e.out.WriteString(fs.valExpr[int(cond.ID)])
	e.out.WriteString(", ")
	e.out.WriteString(dstTy)
	e.out.WriteByte(' ')
	e.out.WriteString(fs.valExpr[int(tVal.ID)])
	e.out.WriteString(", ")
	e.out.WriteString(dstTy)
	e.out.WriteByte(' ')
	e.out.WriteString(fs.valExpr[int(fVal.ID)])
	e.out.WriteByte('\n')
	return nil
}

func (e *emitter) emitSelectN(fs *funcState, v *lir.Value) error {
	if v.NumArgs() != 1 {
		return fmt.Errorf("llvm: %s %s OpSelectN requires 1 arg, got %d", fs.fn.Spec.Sym, v, v.NumArgs())
	}
	agg := v.Arg(0)
	aggTy, err := e.llvmType(agg.TypeID)
	if err != nil {
		return err
	}
	e.out.WriteString("  ")
	e.out.WriteString(fs.valExpr[int(v.ID)])
	if agg.Type().Kind() == lir.PhysVec {
		e.out.WriteString(" = extractelement ")
		e.out.WriteString(aggTy)
		e.out.WriteByte(' ')
		e.out.WriteString(fs.valExpr[int(agg.ID)])
		e.out.WriteString(", i32 ")
		e.out.WriteString(strconv.FormatInt(v.AuxInt, 10))
		e.out.WriteByte('\n')
		return nil
	}
	e.out.WriteString(" = extractvalue ")
	e.out.WriteString(aggTy)
	e.out.WriteByte(' ')
	e.out.WriteString(fs.valExpr[int(agg.ID)])
	e.out.WriteString(", ")
	e.out.WriteString(strconv.FormatInt(v.AuxInt, 10))
	e.out.WriteByte('\n')
	return nil
}

func (e *emitter) emitInsertValue(fs *funcState, v *lir.Value) error {
	if v.NumArgs() != 2 {
		return fmt.Errorf("llvm: %s %s OpInsertValue requires 2 args, got %d", fs.fn.Spec.Sym, v, v.NumArgs())
	}
	agg := v.Arg(0)
	elem := v.Arg(1)
	aggTy, err := e.llvmType(agg.TypeID)
	if err != nil {
		return err
	}
	elemTy, err := e.llvmType(elem.TypeID)
	if err != nil {
		return err
	}
	e.out.WriteString("  ")
	e.out.WriteString(fs.valExpr[int(v.ID)])
	if agg.Type().Kind() == lir.PhysVec {
		e.out.WriteString(" = insertelement ")
		e.out.WriteString(aggTy)
		e.out.WriteByte(' ')
		e.out.WriteString(fs.valExpr[int(agg.ID)])
		e.out.WriteString(", ")
		e.out.WriteString(elemTy)
		e.out.WriteByte(' ')
		e.out.WriteString(fs.valExpr[int(elem.ID)])
		e.out.WriteString(", i32 ")
		e.out.WriteString(strconv.FormatInt(v.AuxInt, 10))
		e.out.WriteByte('\n')
		return nil
	}
	e.out.WriteString(" = insertvalue ")
	e.out.WriteString(aggTy)
	e.out.WriteByte(' ')
	e.out.WriteString(fs.valExpr[int(agg.ID)])
	e.out.WriteString(", ")
	e.out.WriteString(elemTy)
	e.out.WriteByte(' ')
	e.out.WriteString(fs.valExpr[int(elem.ID)])
	e.out.WriteString(", ")
	e.out.WriteString(strconv.FormatInt(v.AuxInt, 10))
	e.out.WriteByte('\n')
	return nil
}

func (e *emitter) emitAtomicLoad(fs *funcState, v *lir.Value) error {
	if v.NumArgs() != 1 {
		return fmt.Errorf("llvm: %s %s OpAtomicLoad requires 1 arg, got %d", fs.fn.Spec.Sym, v, v.NumArgs())
	}
	tyStr, err := e.llvmType(v.TypeID)
	if err != nil {
		return err
	}
	ord, err := AtomicOrdering(v.AuxInt & 0xFF).llvmName()
	if err != nil {
		return fmt.Errorf("llvm: %s %s: %w", fs.fn.Spec.Sym, v, err)
	}
	align := validAlign(0, DecodeAlignFlag(v.Flags), v.Type().Align())
	e.out.WriteString("  ")
	e.out.WriteString(fs.valExpr[int(v.ID)])
	e.out.WriteString(" = load atomic ")
	if v.Flags&FlagVolatile != 0 {
		e.out.WriteString("volatile ")
	}
	e.out.WriteString(tyStr)
	e.out.WriteString(", ptr ")
	e.out.WriteString(fs.valExpr[int(v.Arg(0).ID)])
	e.out.WriteByte(' ')
	e.out.WriteString(ord)
	e.out.WriteString(", align ")
	e.out.WriteString(strconv.FormatInt(align, 10))
	e.out.WriteByte('\n')
	return nil
}

func (e *emitter) emitAtomicStore(fs *funcState, v *lir.Value) error {
	if v.NumArgs() != 2 {
		return fmt.Errorf("llvm: %s %s OpAtomicStore requires 2 args, got %d", fs.fn.Spec.Sym, v, v.NumArgs())
	}
	dst := v.Arg(0)
	val := v.Arg(1)
	valTy, err := e.llvmType(val.TypeID)
	if err != nil {
		return err
	}
	ord, err := AtomicOrdering(v.AuxInt & 0xFF).llvmName()
	if err != nil {
		return fmt.Errorf("llvm: %s %s: %w", fs.fn.Spec.Sym, v, err)
	}
	align := validAlign(0, DecodeAlignFlag(v.Flags), val.Type().Align())
	e.out.WriteString("  store atomic ")
	if v.Flags&FlagVolatile != 0 {
		e.out.WriteString("volatile ")
	}
	e.out.WriteString(valTy)
	e.out.WriteByte(' ')
	e.out.WriteString(fs.valExpr[int(val.ID)])
	e.out.WriteString(", ptr ")
	e.out.WriteString(fs.valExpr[int(dst.ID)])
	e.out.WriteByte(' ')
	e.out.WriteString(ord)
	e.out.WriteString(", align ")
	e.out.WriteString(strconv.FormatInt(align, 10))
	e.out.WriteByte('\n')
	return nil
}

func (e *emitter) emitAtomicRMW(fs *funcState, v *lir.Value) error {
	if v.NumArgs() != 2 {
		return fmt.Errorf("llvm: %s %s OpAtomicRMW requires 2 args, got %d", fs.fn.Spec.Sym, v, v.NumArgs())
	}
	dst := v.Arg(0)
	val := v.Arg(1)
	valTy, err := e.llvmType(val.TypeID)
	if err != nil {
		return err
	}

	var rmwName string
	var ordEnum AtomicOrdering
	if v.AuxSym != "" {
		if n, ok := parseAtomicRMWSym(v.AuxSym); ok {
			rmwName = n
			ordEnum = AtomicOrdering(v.AuxInt & 0xFF)
		}
	}
	if rmwName == "" {
		var opEnum AtomicRMWOp
		opEnum, ordEnum = UnpackAtomicRMW(v.AuxInt)
		rmwName, err = opEnum.llvmName()
		if err != nil {
			return fmt.Errorf("llvm: %s %s: %w", fs.fn.Spec.Sym, v, err)
		}
	}
	ordName, err := ordEnum.llvmName()
	if err != nil {
		return fmt.Errorf("llvm: %s %s: %w", fs.fn.Spec.Sym, v, err)
	}
	align := validAlign(0, DecodeAlignFlag(v.Flags), val.Type().Align())

	e.out.WriteString("  ")
	e.out.WriteString(fs.valExpr[int(v.ID)])
	e.out.WriteString(" = atomicrmw ")
	if v.Flags&FlagVolatile != 0 {
		e.out.WriteString("volatile ")
	}
	e.out.WriteString(rmwName)
	e.out.WriteString(" ptr ")
	e.out.WriteString(fs.valExpr[int(dst.ID)])
	e.out.WriteString(", ")
	e.out.WriteString(valTy)
	e.out.WriteByte(' ')
	e.out.WriteString(fs.valExpr[int(val.ID)])
	e.out.WriteByte(' ')
	e.out.WriteString(ordName)
	e.out.WriteString(", align ")
	e.out.WriteString(strconv.FormatInt(align, 10))
	e.out.WriteByte('\n')
	return nil
}

func (e *emitter) emitAtomicCmpXchg(fs *funcState, v *lir.Value) error {
	if v.NumArgs() != 3 {
		return fmt.Errorf("llvm: %s %s OpAtomicCmpXchg requires 3 args (ptr, cmp, new), got %d", fs.fn.Spec.Sym, v, v.NumArgs())
	}
	dst := v.Arg(0)
	cmpVal := v.Arg(1)
	newVal := v.Arg(2)
	valTy, err := e.llvmType(cmpVal.TypeID)
	if err != nil {
		return err
	}
	succOrd, failOrd := UnpackCmpXchgOrder(v.AuxInt)
	if err := ValidateCmpXchgOrder(succOrd, failOrd); err != nil {
		return fmt.Errorf("llvm: %s %s: %w", fs.fn.Spec.Sym, v, err)
	}
	succName, err := succOrd.llvmName()
	if err != nil {
		return fmt.Errorf("llvm: %s %s: %w", fs.fn.Spec.Sym, v, err)
	}
	failName, err := failOrd.llvmName()
	if err != nil {
		return fmt.Errorf("llvm: %s %s: %w", fs.fn.Spec.Sym, v, err)
	}
	align := validAlign(0, DecodeAlignFlag(v.Flags), cmpVal.Type().Align())

	// LLVM cmpxchg always returns { T, i1 }. Support LIR result types:
	// - PhysVoid: discard result (emit only the cmpxchg instruction)
	// - PhysStruct ({ T, i1 }): emit directly into %vN
	// - PhysI1 (bool succeeded): extract field 1
	// - Scalar matching T (old value): extract field 0
	resKind := v.Type().Kind()
	extractIdx := -1
	rawName := fs.valExpr[int(v.ID)]
	switch resKind {
	case lir.PhysVoid:
		rawName = ""
	case lir.PhysStruct:
		// emit directly into %vN
	case lir.PhysI1:
		extractIdx = 1
		rawName = fs.nextTmp("cx")
	default:
		extractIdx = 0
		rawName = fs.nextTmp("cx")
	}

	e.out.WriteString("  ")
	if rawName != "" {
		e.out.WriteString(rawName)
		e.out.WriteString(" = ")
	}
	e.out.WriteString("cmpxchg ")
	if v.Flags&FlagWeakCmpXchg != 0 {
		e.out.WriteString("weak ")
	}
	if v.Flags&FlagVolatile != 0 {
		e.out.WriteString("volatile ")
	}
	e.out.WriteString("ptr ")
	e.out.WriteString(fs.valExpr[int(dst.ID)])
	e.out.WriteString(", ")
	e.out.WriteString(valTy)
	e.out.WriteByte(' ')
	e.out.WriteString(fs.valExpr[int(cmpVal.ID)])
	e.out.WriteString(", ")
	e.out.WriteString(valTy)
	e.out.WriteByte(' ')
	e.out.WriteString(fs.valExpr[int(newVal.ID)])
	e.out.WriteByte(' ')
	e.out.WriteString(succName)
	e.out.WriteByte(' ')
	e.out.WriteString(failName)
	e.out.WriteString(", align ")
	e.out.WriteString(strconv.FormatInt(align, 10))
	e.out.WriteByte('\n')

	if extractIdx >= 0 {
		e.out.WriteString("  ")
		e.out.WriteString(fs.valExpr[int(v.ID)])
		e.out.WriteString(" = extractvalue { ")
		e.out.WriteString(valTy)
		e.out.WriteString(", i1 } ")
		e.out.WriteString(rawName)
		e.out.WriteString(", ")
		e.out.WriteString(strconv.Itoa(extractIdx))
		e.out.WriteByte('\n')
	}
	return nil
}

func (e *emitter) emitFence(v *lir.Value) error {
	ord, err := AtomicOrdering(v.AuxInt & 0xFF).llvmName()
	if err != nil {
		return fmt.Errorf("llvm: OpFence %s: %w", v, err)
	}
	e.out.WriteString("  fence ")
	e.out.WriteString(ord)
	e.out.WriteByte('\n')
	return nil
}

func (e *emitter) emitSIMD(fs *funcState, v *lir.Value) error {
	if v.AuxSym != "" {
		return e.emitLLVMIntrinsic(fs, v)
	}
	switch SIMDOp(v.AuxInt) {
	case SIMDAdd:
		return e.emitBinOp(fs, v, "add")
	case SIMDSub:
		return e.emitBinOp(fs, v, "sub")
	case SIMDMul:
		return e.emitBinOp(fs, v, "mul")
	case SIMDFAdd:
		return e.emitBinOp(fs, v, "fadd")
	case SIMDFSub:
		return e.emitBinOp(fs, v, "fsub")
	case SIMDFMul:
		return e.emitBinOp(fs, v, "fmul")
	case SIMDFDiv:
		return e.emitBinOp(fs, v, "fdiv")
	case SIMDAnd:
		return e.emitBinOp(fs, v, "and")
	case SIMDOr:
		return e.emitBinOp(fs, v, "or")
	case SIMDXor:
		return e.emitBinOp(fs, v, "xor")
	case SIMDShl:
		return e.emitBinOp(fs, v, "shl")
	case SIMDLShr:
		return e.emitBinOp(fs, v, "lshr")
	case SIMDAShr:
		return e.emitBinOp(fs, v, "ashr")
	case SIMDExtract:
		if v.NumArgs() != 2 {
			return fmt.Errorf("llvm: %s %s SIMDExtract requires 2 args", fs.fn.Spec.Sym, v)
		}
		vec := v.Arg(0)
		idx := v.Arg(1)
		vecTy, err := e.llvmType(vec.TypeID)
		if err != nil {
			return err
		}
		idxTy, err := e.llvmType(idx.TypeID)
		if err != nil {
			return err
		}
		e.out.WriteString("  ")
		e.out.WriteString(fs.valExpr[int(v.ID)])
		e.out.WriteString(" = extractelement ")
		e.out.WriteString(vecTy)
		e.out.WriteByte(' ')
		e.out.WriteString(fs.valExpr[int(vec.ID)])
		e.out.WriteString(", ")
		e.out.WriteString(idxTy)
		e.out.WriteByte(' ')
		e.out.WriteString(fs.valExpr[int(idx.ID)])
		e.out.WriteByte('\n')
		return nil
	case SIMDInsert:
		if v.NumArgs() != 3 {
			return fmt.Errorf("llvm: %s %s SIMDInsert requires 3 args", fs.fn.Spec.Sym, v)
		}
		vec := v.Arg(0)
		elem := v.Arg(1)
		idx := v.Arg(2)
		vecTy, err := e.llvmType(vec.TypeID)
		if err != nil {
			return err
		}
		elemTy, err := e.llvmType(elem.TypeID)
		if err != nil {
			return err
		}
		idxTy, err := e.llvmType(idx.TypeID)
		if err != nil {
			return err
		}
		e.out.WriteString("  ")
		e.out.WriteString(fs.valExpr[int(v.ID)])
		e.out.WriteString(" = insertelement ")
		e.out.WriteString(vecTy)
		e.out.WriteByte(' ')
		e.out.WriteString(fs.valExpr[int(vec.ID)])
		e.out.WriteString(", ")
		e.out.WriteString(elemTy)
		e.out.WriteByte(' ')
		e.out.WriteString(fs.valExpr[int(elem.ID)])
		e.out.WriteString(", ")
		e.out.WriteString(idxTy)
		e.out.WriteByte(' ')
		e.out.WriteString(fs.valExpr[int(idx.ID)])
		e.out.WriteByte('\n')
		return nil
	case SIMDSplat:
		if v.NumArgs() != 1 || v.Type().Kind() != lir.PhysVec {
			return fmt.Errorf("llvm: %s %s SIMDSplat requires 1 scalar arg and PhysVec result", fs.fn.Spec.Sym, v)
		}
		elem := v.Arg(0)
		vecTy, err := e.llvmType(v.TypeID)
		if err != nil {
			return err
		}
		elemTy, err := e.llvmType(elem.TypeID)
		if err != nil {
			return err
		}
		nLanes := v.Type().ArrayLen()
		insTmp := fs.nextTmp("splat")
		e.out.WriteString("  ")
		e.out.WriteString(insTmp)
		e.out.WriteString(" = insertelement ")
		e.out.WriteString(vecTy)
		e.out.WriteString(" poison, ")
		e.out.WriteString(elemTy)
		e.out.WriteByte(' ')
		e.out.WriteString(fs.valExpr[int(elem.ID)])
		e.out.WriteString(", i32 0\n")
		e.out.WriteString("  ")
		e.out.WriteString(fs.valExpr[int(v.ID)])
		e.out.WriteString(" = shufflevector ")
		e.out.WriteString(vecTy)
		e.out.WriteByte(' ')
		e.out.WriteString(insTmp)
		e.out.WriteString(", ")
		e.out.WriteString(vecTy)
		e.out.WriteString(fmt.Sprintf(" poison, <%d x i32> zeroinitializer\n", nLanes))
		return nil
	default:
		return fmt.Errorf("llvm: %s %s unknown SIMDOp %d", fs.fn.Spec.Sym, v, v.AuxInt)
	}
}

func (e *emitter) emitHWIntrinsic(fs *funcState, v *lir.Value) error {
	base := strings.TrimPrefix(v.AuxSym, "llvm.")
	if base == "" {
		var err error
		base, err = HWIntrinsic(v.AuxInt).baseName()
		if err != nil {
			return fmt.Errorf("llvm: %s %s: %w", fs.fn.Spec.Sym, v, err)
		}
	}

	retTy, err := e.llvmType(v.TypeID)
	if err != nil {
		return err
	}

	var sym string
	var paramTys []string
	var argStrs []string
	var immArgs []bool

	appendArgs := func() error {
		for i := 0; i < v.NumArgs(); i++ {
			a := v.Arg(i)
			at, err := e.llvmType(a.TypeID)
			if err != nil {
				return err
			}
			paramTys = append(paramTys, at)
			argStrs = append(argStrs, at+" "+fs.valExpr[int(a.ID)])
			immArgs = append(immArgs, false)
		}
		return nil
	}

	switch base {
	case "trap", "debugtrap":
		sym = "llvm." + base
		if err := appendArgs(); err != nil {
			return err
		}
	case "ctlz", "cttz", "abs":
		suf, err := e.intrinsicTypeSuffix(v.TypeID)
		if err != nil {
			return err
		}
		sym = "llvm." + base + "." + suf
		if err := appendArgs(); err != nil {
			return err
		}
		if v.NumArgs() == 1 {
			paramTys = append(paramTys, "i1")
			argStrs = append(argStrs, "i1 false")
			immArgs = append(immArgs, true)
		} else if len(immArgs) >= 2 {
			immArgs[1] = true
		}
	case "fptoui.sat", "fptosi.sat":
		if v.NumArgs() != 1 {
			return fmt.Errorf("llvm: %s %s %s requires 1 arg", fs.fn.Spec.Sym, v, base)
		}
		dstSuf, err := e.intrinsicTypeSuffix(v.TypeID)
		if err != nil {
			return err
		}
		srcSuf, err := e.intrinsicTypeSuffix(v.Arg(0).TypeID)
		if err != nil {
			return err
		}
		sym = fmt.Sprintf("llvm.%s.%s.%s", base, dstSuf, srcSuf)
		if err := appendArgs(); err != nil {
			return err
		}
	case "sadd.with.overflow", "uadd.with.overflow",
		"ssub.with.overflow", "usub.with.overflow",
		"smul.with.overflow", "umul.with.overflow":
		if v.NumArgs() != 2 {
			return fmt.Errorf("llvm: %s %s %s requires 2 args", fs.fn.Spec.Sym, v, base)
		}
		argSuf, err := e.intrinsicTypeSuffix(v.Arg(0).TypeID)
		if err != nil {
			return err
		}
		sym = "llvm." + base + "." + argSuf
		if err := appendArgs(); err != nil {
			return err
		}
	default:
		suf, err := e.intrinsicTypeSuffix(v.TypeID)
		if err != nil {
			return err
		}
		sym = "llvm." + base + "." + suf
		if err := appendArgs(); err != nil {
			return err
		}
	}

	e.registerIntrinsic(sym, retTy, paramTys, immArgs)

	e.out.WriteString("  ")
	if v.Type().Kind() != lir.PhysVoid {
		e.out.WriteString(fs.valExpr[int(v.ID)])
		e.out.WriteString(" = ")
	}
	e.out.WriteString("call ")
	e.out.WriteString(retTy)
	e.out.WriteByte(' ')
	e.out.WriteString(quoteSym(sym))
	e.out.WriteByte('(')
	e.out.WriteString(strings.Join(argStrs, ", "))
	e.out.WriteString(")\n")
	return nil
}

func (e *emitter) emitLLVMIntrinsic(fs *funcState, v *lir.Value) error {
	sym := strings.TrimSpace(v.AuxSym)
	if sym == "" {
		return fmt.Errorf("llvm: %s %s OpLLVMIntrinsic requires non-empty AuxSym", fs.fn.Spec.Sym, v)
	}
	if !strings.HasPrefix(sym, "llvm.") {
		sym = "llvm." + sym
	}
	retTy, err := e.llvmType(v.TypeID)
	if err != nil {
		return err
	}
	paramTys := make([]string, v.NumArgs())
	argStrs := make([]string, v.NumArgs())
	for i := 0; i < v.NumArgs(); i++ {
		a := v.Arg(i)
		at, err := e.llvmType(a.TypeID)
		if err != nil {
			return err
		}
		paramTys[i] = at
		argStrs[i] = at + " " + fs.valExpr[int(a.ID)]
	}
	e.registerIntrinsic(sym, retTy, paramTys, nil)

	e.out.WriteString("  ")
	if v.Type().Kind() != lir.PhysVoid {
		e.out.WriteString(fs.valExpr[int(v.ID)])
		e.out.WriteString(" = ")
	}
	e.out.WriteString("call ")
	e.out.WriteString(retTy)
	e.out.WriteByte(' ')
	e.out.WriteString(quoteSym(sym))
	e.out.WriteByte('(')
	e.out.WriteString(strings.Join(argStrs, ", "))
	e.out.WriteString(")\n")
	return nil
}

func (e *emitter) emitCall(fs *funcState, v *lir.Value, isInvoke bool, normBlk, unwBlk int) error {
	if v.AuxSym == "" {
		return fmt.Errorf("llvm: %s %s OpCall requires non-empty AuxSym", fs.fn.Spec.Sym, v)
	}
	callee := e.definedFuncs[v.AuxSym]
	retTy, err := e.llvmType(v.TypeID)
	if err != nil {
		return err
	}

	var cc string
	var explicitFnTy string
	if callee != nil {
		calleeRetTy, err := e.funcReturnType(callee.Spec.Sig)
		if err != nil {
			return err
		}
		if v.Type().Kind() == lir.PhysVoid {
			retTy = calleeRetTy
		}
		cc, err = llvmCallConv(callee.Spec.Sig.CallConv)
		if err != nil {
			return fmt.Errorf("llvm: %s %s: %w", fs.fn.Spec.Sym, v, err)
		}
		if callee.Spec.Sig.Variadic {
			var sb strings.Builder
			sb.WriteByte('(')
			for i, p := range callee.Spec.Sig.Params {
				if i > 0 {
					sb.WriteString(", ")
				}
				pt, err := e.llvmType(p.TypeID)
				if err != nil {
					return err
				}
				sb.WriteString(pt)
			}
			if len(callee.Spec.Sig.Params) > 0 {
				sb.WriteString(", ")
			}
			sb.WriteString("...)")
			explicitFnTy = sb.String()
		}
	} else if decl, ok := e.autoFuncs[v.AuxSym]; ok {
		if v.Type().Kind() == lir.PhysVoid && decl.retTy != "" {
			retTy = decl.retTy
		}
		if decl.variadic {
			explicitFnTy = "(...)"
		}
	}

	e.out.WriteString("  ")
	if v.Type().Kind() != lir.PhysVoid {
		e.out.WriteString(fs.valExpr[int(v.ID)])
		e.out.WriteString(" = ")
	}
	if isInvoke {
		e.out.WriteString("invoke ")
	} else {
		switch {
		case v.Flags&FlagMustTail != 0:
			e.out.WriteString("musttail call ")
		case v.Flags&FlagTail != 0:
			e.out.WriteString("tail call ")
		default:
			e.out.WriteString("call ")
		}
	}
	if cc != "" {
		e.out.WriteString(cc)
		e.out.WriteByte(' ')
	}
	e.out.WriteString(retTy)
	e.out.WriteByte(' ')
	if explicitFnTy != "" {
		e.out.WriteString(explicitFnTy)
		e.out.WriteByte(' ')
	}
	e.out.WriteString(quoteSym(v.AuxSym))
	e.out.WriteByte('(')
	for i := 0; i < v.NumArgs(); i++ {
		if i > 0 {
			e.out.WriteString(", ")
		}
		a := v.Arg(i)
		at, err := e.llvmType(a.TypeID)
		if err != nil {
			return err
		}
		e.out.WriteString(at)
		if callee != nil && i < len(callee.Spec.Sig.Params) {
			if pa := e.formatParamAttrs(callee.Spec.Sig.Params[i]); pa != "" {
				e.out.WriteByte(' ')
				e.out.WriteString(pa)
			}
		}
		e.out.WriteByte(' ')
		e.out.WriteString(fs.valExpr[int(a.ID)])
	}
	e.out.WriteByte(')')
	if v.Flags&FlagNoUnwind != 0 {
		e.out.WriteString(" nounwind")
	}
	if isInvoke {
		e.out.WriteString("\n          to label %")
		e.out.WriteString(blockLabel(normBlk))
		e.out.WriteString(" unwind label %")
		e.out.WriteString(blockLabel(unwBlk))
	}
	e.out.WriteByte('\n')
	return nil
}

func (e *emitter) emitCallIndirect(fs *funcState, v *lir.Value, isInvoke bool, normBlk, unwBlk int) error {
	if v.NumArgs() < 1 {
		return fmt.Errorf("llvm: %s %s OpCallIndirect requires callee pointer arg", fs.fn.Spec.Sym, v)
	}
	fnPtr := v.Arg(0)
	retTy, err := e.llvmType(v.TypeID)
	if err != nil {
		return err
	}
	cc, err := llvmCallConv(lir.CallConv(v.AuxInt))
	if err != nil {
		return fmt.Errorf("llvm: %s %s: %w", fs.fn.Spec.Sym, v, err)
	}

	argTys := make([]string, v.NumArgs()-1)
	for i := 1; i < v.NumArgs(); i++ {
		at, err := e.llvmType(v.Arg(i).TypeID)
		if err != nil {
			return err
		}
		argTys[i-1] = at
	}

	e.out.WriteString("  ")
	if v.Type().Kind() != lir.PhysVoid {
		e.out.WriteString(fs.valExpr[int(v.ID)])
		e.out.WriteString(" = ")
	}
	if isInvoke {
		e.out.WriteString("invoke ")
	} else {
		switch {
		case v.Flags&FlagMustTail != 0:
			e.out.WriteString("musttail call ")
		case v.Flags&FlagTail != 0:
			e.out.WriteString("tail call ")
		default:
			e.out.WriteString("call ")
		}
	}
	if cc != "" {
		e.out.WriteString(cc)
		e.out.WriteByte(' ')
	}
	e.out.WriteString(retTy)
	e.out.WriteString(" (")
	e.out.WriteString(strings.Join(argTys, ", "))
	e.out.WriteString(") ")
	e.out.WriteString(fs.valExpr[int(fnPtr.ID)])
	e.out.WriteByte('(')
	for i := 1; i < v.NumArgs(); i++ {
		if i > 1 {
			e.out.WriteString(", ")
		}
		e.out.WriteString(argTys[i-1])
		e.out.WriteByte(' ')
		e.out.WriteString(fs.valExpr[int(v.Arg(i).ID)])
	}
	e.out.WriteByte(')')
	if v.Flags&FlagNoUnwind != 0 {
		e.out.WriteString(" nounwind")
	}
	if isInvoke {
		e.out.WriteString("\n          to label %")
		e.out.WriteString(blockLabel(normBlk))
		e.out.WriteString(" unwind label %")
		e.out.WriteString(blockLabel(unwBlk))
	}
	e.out.WriteByte('\n')
	return nil
}

func (e *emitter) emitInlineAsm(fs *funcState, v *lir.Value) error {
	retTy, err := e.llvmType(v.TypeID)
	if err != nil {
		return err
	}
	tmpl, constraints, hasConstraints := decodeInlineAsm(v.AuxSym)
	if !hasConstraints {
		var cs []string
		if v.Type().Kind() != lir.PhysVoid {
			cs = append(cs, "=r")
		}
		for i := 0; i < v.NumArgs(); i++ {
			cs = append(cs, "r")
		}
		constraints = strings.Join(cs, ",")
	}

	e.out.WriteString("  ")
	if v.Type().Kind() != lir.PhysVoid {
		e.out.WriteString(fs.valExpr[int(v.ID)])
		e.out.WriteString(" = ")
	}
	e.out.WriteString("call ")
	e.out.WriteString(retTy)
	e.out.WriteString(" asm ")
	if v.Flags&FlagSideEffect != 0 || v.AuxInt&(1<<0) != 0 || v.Type().Kind() == lir.PhysVoid || v.NumArgs() == 0 {
		e.out.WriteString("sideeffect ")
	}
	if v.Flags&FlagAlignStack != 0 || v.AuxInt&(1<<1) != 0 {
		e.out.WriteString("alignstack ")
	}
	if v.Flags&FlagIntelDialect != 0 || v.AuxInt&(1<<2) != 0 {
		e.out.WriteString("inteldialect ")
	}
	e.out.WriteByte('"')
	e.out.WriteString(escapeLLVMString(tmpl))
	e.out.WriteString("\", \"")
	e.out.WriteString(escapeLLVMString(constraints))
	e.out.WriteString("\"(")
	for i := 0; i < v.NumArgs(); i++ {
		if i > 0 {
			e.out.WriteString(", ")
		}
		a := v.Arg(i)
		at, err := e.llvmType(a.TypeID)
		if err != nil {
			return err
		}
		e.out.WriteString(at)
		e.out.WriteByte(' ')
		e.out.WriteString(fs.valExpr[int(a.ID)])
	}
	e.out.WriteString(")\n")
	return nil
}

func (e *emitter) emitLandingPad(fs *funcState, v *lir.Value) error {
	clause := "catch ptr null"
	if v.Flags&FlagCleanup != 0 {
		clause = "cleanup"
	}

	idx := int(v.ID)
	if raw := fs.lpadRawName[idx]; raw != "" {
		// LIR models OpLandingPad as returning the exception pointer (PhysPtr).
		// LLVM DWARF EH requires landingpad to return { ptr, i32 }, so we extract
		// field 0 for general uses while preserving raw { ptr, i32 } for OpResume.
		e.out.WriteString("  ")
		e.out.WriteString(raw)
		e.out.WriteString(" = landingpad { ptr, i32 }\n          ")
		e.out.WriteString(clause)
		e.out.WriteByte('\n')
		e.out.WriteString("  ")
		e.out.WriteString(fs.valExpr[idx])
		e.out.WriteString(" = extractvalue { ptr, i32 } ")
		e.out.WriteString(raw)
		e.out.WriteString(", 0\n")
		return nil
	}

	tyStr, err := e.llvmType(v.TypeID)
	if err != nil {
		return err
	}
	e.out.WriteString("  ")
	e.out.WriteString(fs.valExpr[idx])
	e.out.WriteString(" = landingpad ")
	e.out.WriteString(tyStr)
	e.out.WriteString("\n          ")
	e.out.WriteString(clause)
	e.out.WriteByte('\n')
	return nil
}

func (e *emitter) emitResume(fs *funcState, v *lir.Value) error {
	arg := v.Arg(0)
	argIdx := int(arg.ID)
	if raw := fs.lpadRawName[argIdx]; raw != "" {
		e.out.WriteString("  resume { ptr, i32 } ")
		e.out.WriteString(raw)
		e.out.WriteByte('\n')
		return nil
	}
	if arg.Type().Kind() == lir.PhysPtr {
		t0 := fs.nextTmp("res")
		t1 := fs.nextTmp("res")
		e.out.WriteString("  ")
		e.out.WriteString(t0)
		e.out.WriteString(" = insertvalue { ptr, i32 } poison, ptr ")
		e.out.WriteString(fs.valExpr[argIdx])
		e.out.WriteString(", 0\n")
		e.out.WriteString("  ")
		e.out.WriteString(t1)
		e.out.WriteString(" = insertvalue { ptr, i32 } ")
		e.out.WriteString(t0)
		e.out.WriteString(", i32 0, 1\n")
		e.out.WriteString("  resume { ptr, i32 } ")
		e.out.WriteString(t1)
		e.out.WriteByte('\n')
		return nil
	}
	argTy, err := e.llvmType(arg.TypeID)
	if err != nil {
		return err
	}
	e.out.WriteString("  resume ")
	e.out.WriteString(argTy)
	e.out.WriteByte(' ')
	e.out.WriteString(fs.valExpr[argIdx])
	e.out.WriteByte('\n')
	return nil
}

func (e *emitter) emitTerminator(fs *funcState, b *lir.Block) error {
	switch b.Kind() {
	case lir.BlockPlain:
		e.out.WriteString("  br label %")
		e.out.WriteString(blockLabel(int(b.Succ(0))))
		e.out.WriteByte('\n')
		return nil

	case lir.BlockIf:
		cond := fs.fn.Value(b.Control(0))
		e.out.WriteString("  br i1 ")
		e.out.WriteString(fs.valExpr[int(cond.ID)])
		e.out.WriteString(", label %")
		e.out.WriteString(blockLabel(int(b.Succ(0))))
		e.out.WriteString(", label %")
		e.out.WriteString(blockLabel(int(b.Succ(1))))
		e.out.WriteByte('\n')
		return nil

	case lir.BlockSwitch:
		tag := fs.fn.Value(b.Control(0))
		tagTy, err := e.llvmType(tag.TypeID)
		if err != nil {
			return err
		}
		e.out.WriteString("  switch ")
		e.out.WriteString(tagTy)
		e.out.WriteByte(' ')
		e.out.WriteString(fs.valExpr[int(tag.ID)])
		e.out.WriteString(", label %")
		e.out.WriteString(blockLabel(int(b.Succ(0))))
		e.out.WriteString(" [\n")
		for i := 0; i < b.NumSwitchCases(); i++ {
			lit, err := formatConstInt(tag.Type().Kind(), b.SwitchCase(i))
			if err != nil {
				return err
			}
			e.out.WriteString("    ")
			e.out.WriteString(tagTy)
			e.out.WriteByte(' ')
			e.out.WriteString(lit)
			e.out.WriteString(", label %")
			e.out.WriteString(blockLabel(int(b.Succ(1 + i))))
			e.out.WriteByte('\n')
		}
		e.out.WriteString("  ]\n")
		return nil

	case lir.BlockInvoke:
		callVal := fs.fn.Value(b.Control(0))
		normBlk := int(b.Succ(0))
		unwBlk := int(b.Succ(1))
		switch callVal.Op {
		case lir.OpCall:
			return e.emitCall(fs, callVal, true, normBlk, unwBlk)
		case lir.OpCallIndirect:
			return e.emitCallIndirect(fs, callVal, true, normBlk, unwBlk)
		default:
			return fmt.Errorf("llvm: %s BlockInvoke unexpected control op %d", fs.fn.Spec.Sym, callVal.Op)
		}

	case lir.BlockRet:
		n := b.NumControls()
		switch n {
		case 0:
			e.out.WriteString("  ret void\n")
			return nil
		case 1:
			rv := fs.fn.Value(b.Control(0))
			rTy, err := e.llvmType(rv.TypeID)
			if err != nil {
				return err
			}
			e.out.WriteString("  ret ")
			e.out.WriteString(rTy)
			e.out.WriteByte(' ')
			e.out.WriteString(fs.valExpr[int(rv.ID)])
			e.out.WriteByte('\n')
			return nil
		default:
			retTy, err := e.funcReturnType(fs.fn.Spec.Sig)
			if err != nil {
				return err
			}
			agg := "poison"
			for i := 0; i < n; i++ {
				rv := fs.fn.Value(b.Control(i))
				rTy, err := e.llvmType(rv.TypeID)
				if err != nil {
					return err
				}
				next := fs.nextTmp("ret")
				e.out.WriteString("  ")
				e.out.WriteString(next)
				e.out.WriteString(" = insertvalue ")
				e.out.WriteString(retTy)
				e.out.WriteByte(' ')
				e.out.WriteString(agg)
				e.out.WriteString(", ")
				e.out.WriteString(rTy)
				e.out.WriteByte(' ')
				e.out.WriteString(fs.valExpr[int(rv.ID)])
				e.out.WriteString(", ")
				e.out.WriteString(strconv.Itoa(i))
				e.out.WriteByte('\n')
				agg = next
			}
			e.out.WriteString("  ret ")
			e.out.WriteString(retTy)
			e.out.WriteByte(' ')
			e.out.WriteString(agg)
			e.out.WriteByte('\n')
			return nil
		}

	case lir.BlockUnreachable:
		e.out.WriteString("  unreachable\n")
		return nil

	default:
		return fmt.Errorf("llvm: %s unsupported BlockKind %s", fs.fn.Spec.Sym, b.Kind())
	}
}

func blockLabel(bi int) string {
	if bi == 0 {
		return "entry"
	}
	return "b" + strconv.Itoa(bi)
}

func llvmDefLinkage(l lir.Linkage) (string, error) {
	switch l {
	case lir.LinkExternal:
		return "", nil
	case lir.LinkInternal:
		return "internal", nil
	case lir.LinkPrivate:
		return "private", nil
	case lir.LinkOnceODR:
		return "linkonce_odr", nil
	case lir.LinkWeak:
		return "weak", nil
	case lir.LinkAvailableExternally:
		return "available_externally", nil
	default:
		return "", fmt.Errorf("unknown lir.Linkage %d", l)
	}
}

func llvmVisibility(v lir.Visibility) (string, error) {
	switch v {
	case lir.VisDefault:
		return "", nil
	case lir.VisHidden:
		return "hidden", nil
	default:
		return "", fmt.Errorf("unknown lir.Visibility %d", v)
	}
}

func isLocalLinkage(l lir.Linkage) bool {
	return l == lir.LinkInternal || l == lir.LinkPrivate
}

func llvmTLSModel(m lir.TLSModel) string {
	switch m {
	case lir.TLSGeneralDynamic:
		return "thread_local"
	case lir.TLSLocalExec:
		return "thread_local(localexec)"
	case lir.TLSInitialExec:
		return "thread_local(initialexec)"
	default:
		return ""
	}
}

func llvmCallConv(cc lir.CallConv) (string, error) {
	switch cc {
	case lir.CCGo, lir.CCC, lir.CCWasm:
		return "", nil
	case lir.CCStdcall:
		return "x86_stdcallcc", nil
	case lir.CCPreserveMost:
		return "preserve_mostcc", nil
	default:
		return "", fmt.Errorf("unknown lir.CallConv %d", cc)
	}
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
