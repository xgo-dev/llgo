package llvm

import (
	"encoding/binary"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/xgo-dev/llgo/internal/lir"
)

func (e *emitter) isFuncSym(sym string) bool {
	if _, ok := e.definedFuncs[sym]; ok {
		return true
	}
	_, ok := e.autoFuncs[sym]
	return ok
}

// prescanGlobalFuncRelocs declares external function symbols referenced solely
// by global RelocAbsFuncPtr entries (such as cross-package $fval globals or
// itab method slots) or code-address OpSymAddr instructions carrying
// lir.FlagFuncSym (such as cross-package inlined closures) so WebAssembly
// (typed function vs data symbols) and Harvard architectures (AVR,
// addrspace(1)) emit function declarations instead of data external globals.
func (e *emitter) prescanGlobalFuncRelocs() {
	register := func(sym string) {
		if sym == "" || e.definedGlobals[sym] {
			return
		}
		if _, ok := e.definedFuncs[sym]; ok {
			return
		}
		if _, ok := e.autoFuncs[sym]; ok {
			return
		}
		e.autoFuncs[sym] = &autoFuncDecl{
			retTy:    "void",
			callConv: lir.CCGo,
			variadic: true,
		}
	}
	for i := range e.cgu.Globals {
		g := &e.cgu.Globals[i]
		markHidden := !e.rt.isCOFF && !e.rt.isWasm && g.Vis == lir.VisHidden
		for _, rel := range g.Relocs {
			switch rel.Kind {
			case RelocAbsFuncPtr:
				register(rel.Sym)
			case RelocBaseRel32Func:
				register(rel.Sym)
				if markHidden {
					e.hiddenExtFuncs[rel.Sym] = true
				}
			case RelocBaseRel32:
				if markHidden {
					e.hiddenExtGlobals[rel.Sym] = true
				}
			}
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
				if v.Op == lir.OpSymAddr && v.HasFlag(lir.FlagFuncSym) {
					register(v.AuxSym)
				}
			}
			bid++
		}
	}
}

func (e *emitter) isHiddenExtFunc(sym string) bool {
	return e.hiddenExtFuncs[sym] && !strings.HasPrefix(sym, "llvm.")
}

func (e *emitter) emitExternalGlobals() {
	extGlobals := e.collectExternalGlobals()
	if len(extGlobals) == 0 && !e.pclnNeedELFStart && !e.pclnNeedELFEnd && !e.pclnNeedCOFFA && !e.pclnNeedCOFFZ && !e.pclnNeedAnchorDecl {
		return
	}
	e.out.WriteByte('\n')
	for _, sym := range extGlobals {
		e.out.WriteString(quoteSym(sym))
		if e.hiddenExtGlobals[sym] {
			e.out.WriteString(" = external hidden global [0 x i8]\n")
		} else {
			e.out.WriteString(" = external global [0 x i8]\n")
		}
	}
	e.emitPCLNSectionDecls()
}

func (e *emitter) funcPtrType() string {
	if e.rt.progAddrSpace != 0 {
		return fmt.Sprintf("ptr addrspace(%d)", e.rt.progAddrSpace)
	}
	return "ptr"
}

func (e *emitter) symDataPtrExpr(sym string) string {
	q := quoteSym(sym)
	if e.rt.progAddrSpace != 0 && e.isFuncSym(sym) {
		return fmt.Sprintf("addrspacecast (%s %s to ptr)", e.funcPtrType(), q)
	}
	return q
}

func (e *emitter) emitGlobalCtors() {
	fnPtrTy := e.funcPtrType()
	entryTy := fmt.Sprintf("{ i32, %s, %s }", fnPtrTy, fnPtrTy)
	e.out.WriteString("@llvm.global_ctors = appending global [")
	e.out.WriteString(strconv.Itoa(len(e.ctors)))
	e.out.WriteString(" x ")
	e.out.WriteString(entryTy)
	e.out.WriteString("] [")
	for i, c := range e.ctors {
		if i > 0 {
			e.out.WriteString(", ")
		}
		e.out.WriteString(entryTy)
		e.out.WriteString(" { i32 ")
		e.out.WriteString(strconv.Itoa(int(c.priority)))
		e.out.WriteString(", ")
		e.out.WriteString(fnPtrTy)
		e.out.WriteByte(' ')
		e.out.WriteString(quoteSym(c.sym))
		e.out.WriteString(", ")
		e.out.WriteString(fnPtrTy)
		e.out.WriteString(" null }")
	}
	e.out.WriteString("]\n")
}

func (e *emitter) emitGlobal(g *lir.Global) error {
	if g.Linkage == lir.LinkExternWeak {
		tyStr, err := e.llvmType(g.TypeID)
		if err != nil {
			return fmt.Errorf("llvm: global %q: %w", g.Sym, err)
		}
		e.out.WriteString(quoteSym(g.Sym))
		e.out.WriteString(" = extern_weak ")
		if tls := llvmTLSModel(g.TLSModel); tls != "" {
			e.out.WriteString(tls)
			e.out.WriteByte(' ')
		}
		if g.Const {
			e.out.WriteString("constant ")
		} else {
			e.out.WriteString("global ")
		}
		e.out.WriteString(tyStr)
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

	e.out.WriteString(quoteSym(g.Sym))
	e.out.WriteString(" = ")

	if g.ExternDecl {
		e.out.WriteString("external ")
		vis, err := llvmVisibility(g.Vis)
		if err != nil {
			return fmt.Errorf("llvm: global %q: %w", g.Sym, err)
		}
		if vis != "" {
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
		tyStr, err := e.llvmType(g.TypeID)
		if err != nil {
			return err
		}
		e.out.WriteString(tyStr)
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
		if g.UnnamedAddr || isUnnamedAddrConstGlobal(g.Sym) {
			e.out.WriteString("unnamed_addr constant ")
		} else {
			e.out.WriteString("constant ")
		}
	} else {
		if g.UnnamedAddr {
			e.out.WriteString("unnamed_addr global ")
		} else {
			e.out.WriteString("global ")
		}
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
	if e.rt.isCOFF && needsCOFFComdat(g.Linkage) {
		e.out.WriteString(", comdat")
	}

	align := int64(g.Align)
	if align == 0 {
		align = e.cgu.Type(g.TypeID).Align()
	}
	if align > 0 {
		e.out.WriteString(", align ")
		e.out.WriteString(strconv.FormatInt(align, 10))
	}
	if dbgID := e.emitGlobalDebugMD(g); dbgID > 0 {
		e.out.WriteString(", !dbg !")
		e.out.WriteString(strconv.Itoa(dbgID))
	}
	e.out.WriteByte('\n')
	return nil
}

func isUnnamedAddrConstGlobal(sym string) bool {
	return strings.HasPrefix(sym, "rtti.name.") ||
		strings.HasSuffix(sym, "$gcdata") ||
		strings.HasSuffix(sym, "$strdata") ||
		strings.Contains(sym, ".$str.")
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
		case RelocAbsPtr, RelocAbsFuncPtr:
			relWidth = e.rt.addrSize
		case RelocRel32, RelocBaseRel32, RelocBaseRel32Func:
			relWidth = 4
		default:
			return "", fmt.Errorf("llvm: global %q reloc[%d] has unsupported kind %d", g.Sym, ri, rel.Kind)
		}
		if rel.Offset < pos {
			return "", fmt.Errorf("llvm: global %q has overlapping relocations at offset %d (previous ended at %d)", g.Sym, rel.Offset, pos)
		}
		appendBytes(pos, rel.Offset)

		e.refExtGlobals[rel.Sym] = true
		targetExpr := e.symDataPtrExpr(rel.Sym)
		if rel.Addend != 0 {
			targetExpr = fmt.Sprintf("getelementptr (i8, ptr %s, %s %d)", targetExpr, e.rt.addrIntType, rel.Addend)
		}

		switch rel.Kind {
		case RelocAbsPtr, RelocAbsFuncPtr:
			parts = append(parts, part{
				ty:  "ptr",
				val: "ptr " + targetExpr,
			})
		case RelocRel32, RelocBaseRel32, RelocBaseRel32Func:
			selfExpr := quoteSym(g.Sym)
			if rel.Kind == RelocRel32 && rel.Offset != 0 {
				selfExpr = fmt.Sprintf("getelementptr (i8, ptr %s, %s %d)", selfExpr, e.rt.addrIntType, rel.Offset)
			}
			ai := e.rt.addrIntType
			if e.rt.addrSize < 4 {
				ai = "i32"
			}
			relTargetPtrTy := "ptr"
			relTargetExpr := targetExpr
			if e.rt.progAddrSpace != 0 && e.isFuncSym(rel.Sym) && rel.Addend == 0 {
				relTargetPtrTy = fmt.Sprintf("ptr addrspace(%d)", e.rt.progAddrSpace)
				relTargetExpr = quoteSym(rel.Sym)
			}
			subExpr := fmt.Sprintf("sub (%s ptrtoint (%s %s to %s), %s ptrtoint (ptr %s to %s))",
				ai, relTargetPtrTy, relTargetExpr, ai, ai, selfExpr, ai)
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

func isAllZero(data []byte) bool {
	for _, b := range data {
		if b != 0 {
			return false
		}
	}
	return true
}
