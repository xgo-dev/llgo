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
		for bi := range fn.NumBlocks() {
			bid := lir.BlockID(bi)
			for vi := range fn.BlockNumValues(bid) {
				vid := fn.BlockValueID(bid, vi)
				if fn.ValOp(vid) == lir.OpSymAddr && fn.ValHasFlag(vid, lir.FlagFuncSym) {
					register(fn.ValAuxSym(vid))
				}
			}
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
	section := g.Section
	constant := g.Const
	if e.espDromGlobal(g) {
		section = espDromDataSection
		constant = true
	}
	if constant {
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

	if err := e.emitGlobalInit(g); err != nil {
		return err
	}

	align := int64(g.Align)
	if align == 0 {
		align = e.cgu.Type(g.TypeID).Align()
	}
	sec := section
	if sec == "" && e.shouldUseMachORO1Section(g, align) {
		sec = machoAlign1ROSection
	}
	if sec != "" {
		e.out.WriteString(", section \"")
		e.out.WriteString(escapeLLVMString(sec))
		e.out.WriteByte('"')
	}
	if e.rt.isCOFF && needsCOFFComdat(g.Linkage) {
		e.out.WriteString(", comdat")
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
		strings.HasPrefix(sym, "rtti.mname.") ||
		strings.HasPrefix(sym, "rtti.gcdata.") ||
		isContentDedupConstSym(sym)
}

func (e *emitter) writeEscapedLLVMBytes(data []byte) {
	const hexDigits = "0123456789ABCDEF"
	var buf [512]byte
	n := 0
	for _, b := range data {
		if n+3 > len(buf) {
			_, _ = e.out.Write(buf[:n])
			n = 0
		}
		if b >= 0x20 && b <= 0x7E && b != '"' && b != '\\' {
			buf[n] = b
			n++
		} else {
			buf[n] = '\\'
			buf[n+1] = hexDigits[b>>4]
			buf[n+2] = hexDigits[b&0x0F]
			n += 3
		}
	}
	if n > 0 {
		_, _ = e.out.Write(buf[:n])
	}
}

func (e *emitter) writeEscapedLLVMString(s string) {
	const hexDigits = "0123456789ABCDEF"
	var buf [512]byte
	n := 0
	for i := 0; i < len(s); i++ {
		if n+3 > len(buf) {
			_, _ = e.out.Write(buf[:n])
			n = 0
		}
		b := s[i]
		if b >= 0x20 && b <= 0x7E && b != '"' && b != '\\' {
			buf[n] = b
			n++
		} else {
			buf[n] = '\\'
			buf[n+1] = hexDigits[b>>4]
			buf[n+2] = hexDigits[b&0x0F]
			n += 3
		}
	}
	if n > 0 {
		_, _ = e.out.Write(buf[:n])
	}
}

func (e *emitter) writeEscapedZeros(count int64) {
	const zeros = `\00\00\00\00\00\00\00\00\00\00\00\00\00\00\00\00` // 16 zero bytes
	for count >= 16 {
		e.out.WriteString(zeros)
		count -= 16
	}
	if count > 0 {
		e.out.WriteString(zeros[:count*3])
	}
}

func sliceRangeAllZero(data []byte, start, end int64) bool {
	if start >= int64(len(data)) {
		return true
	}
	hi := end
	if hi > int64(len(data)) {
		hi = int64(len(data))
	}
	return isAllZero(data[start:hi])
}

func (e *emitter) writeEscapedGlobalRange(data []byte, start, end int64) {
	if start < int64(len(data)) {
		hi := end
		if hi > int64(len(data)) {
			hi = int64(len(data))
		}
		e.writeEscapedLLVMBytes(data[start:hi])
		if end > hi {
			e.writeEscapedZeros(end - hi)
		}
		return
	}
	e.writeEscapedZeros(end - start)
}

func cmpReloc(a, b lir.Reloc) int {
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
}

// emitGlobalInit streams a global's typed LLVM constant initializer directly
// into e.out without allocating multi-MB escaped byte strings or full payload copies.
func (e *emitter) emitGlobalInit(g *lir.Global) error {
	pt := e.cgu.Type(g.TypeID)
	tyStr, err := e.llvmType(g.TypeID)
	if err != nil {
		return err
	}
	objSize := pt.Size()

	if len(g.Data) == 0 && len(g.Relocs) == 0 {
		e.out.WriteString(tyStr)
		e.out.WriteString(" zeroinitializer")
		return nil
	}

	if len(g.Relocs) == 0 {
		if objSize == 0 || isAllZero(g.Data) {
			e.out.WriteString(tyStr)
			e.out.WriteString(" zeroinitializer")
			return nil
		}
		if objSize <= 8 {
			var scalarBuf [8]byte
			copy(scalarBuf[:objSize], g.Data)
			if scalar, ok := e.formatScalarBytes(pt.Kind(), scalarBuf[:objSize]); ok {
				e.out.WriteString(tyStr)
				e.out.WriteByte(' ')
				e.out.WriteString(scalar)
				return nil
			}
		}
		e.out.WriteByte('[')
		e.out.WriteInt(objSize)
		e.out.WriteString(` x i8] c"`)
		e.writeEscapedGlobalRange(g.Data, 0, objSize)
		e.out.WriteByte('"')
		return nil
	}

	// Global with static relocations: stream a byte-exact packed struct covering [0, objSize).
	relocs := g.Relocs
	if !slices.IsSortedFunc(relocs, cmpReloc) {
		relocs = slices.Clone(relocs)
		slices.SortFunc(relocs, cmpReloc)
	}

	const (
		partBytes uint8 = iota
		partPtr
		partRel32
	)
	type initPart struct {
		kind   uint8
		start  int64
		end    int64
		relIdx int
	}
	parts := make([]initPart, 0, len(relocs)*2+1)
	var pos int64
	for ri, rel := range relocs {
		var relWidth int64
		var pk uint8
		switch rel.Kind {
		case RelocAbsPtr, RelocAbsFuncPtr:
			relWidth = e.rt.addrSize
			pk = partPtr
		case RelocRel32, RelocBaseRel32, RelocBaseRel32Func:
			relWidth = 4
			pk = partRel32
		default:
			return fmt.Errorf("llvm: global %q reloc[%d] has unsupported kind %d", g.Sym, ri, rel.Kind)
		}
		if rel.Offset < pos {
			return fmt.Errorf("llvm: global %q has overlapping relocations at offset %d (previous ended at %d)", g.Sym, rel.Offset, pos)
		}
		if rel.Offset > pos {
			parts = append(parts, initPart{kind: partBytes, start: pos, end: rel.Offset})
		}
		e.refExtGlobals[rel.Sym] = true
		parts = append(parts, initPart{kind: pk, relIdx: ri})
		pos = rel.Offset + relWidth
	}
	if objSize > pos {
		parts = append(parts, initPart{kind: partBytes, start: pos, end: objSize})
	}

	writePartType := func(p initPart) {
		switch p.kind {
		case partBytes:
			e.out.WriteByte('[')
			e.out.WriteInt(p.end - p.start)
			e.out.WriteString(" x i8]")
		case partPtr:
			e.out.WriteString("ptr")
		case partRel32:
			e.out.WriteString("i32")
		}
	}
	writePartVal := func(p initPart) {
		switch p.kind {
		case partBytes:
			writePartType(p)
			if sliceRangeAllZero(g.Data, p.start, p.end) {
				e.out.WriteString(" zeroinitializer")
			} else {
				e.out.WriteString(` c"`)
				e.writeEscapedGlobalRange(g.Data, p.start, p.end)
				e.out.WriteByte('"')
			}
		case partPtr:
			rel := relocs[p.relIdx]
			e.out.WriteString("ptr ")
			if rel.Addend != 0 {
				e.out.WriteString("getelementptr (i8, ptr ")
				e.writeSymDataPtrExpr(rel.Sym)
				e.out.WriteString(", ")
				e.out.WriteString(e.rt.addrIntType)
				e.out.WriteByte(' ')
				e.out.WriteInt(rel.Addend)
				e.out.WriteByte(')')
			} else {
				e.writeSymDataPtrExpr(rel.Sym)
			}
		case partRel32:
			rel := relocs[p.relIdx]
			ai := e.rt.addrIntType
			if e.rt.addrSize < 4 {
				ai = "i32"
			}
			e.out.WriteString("i32 ")
			if e.rt.addrSize == 8 {
				e.out.WriteString("trunc (i64 ")
			}
			e.out.WriteString("sub (")
			e.out.WriteString(ai)
			e.out.WriteString(" ptrtoint (")
			if e.rt.progAddrSpace != 0 && e.isFuncSym(rel.Sym) && rel.Addend == 0 {
				e.out.WriteString(e.funcPtrType())
				e.out.WriteByte(' ')
				e.writeQuoteSym(rel.Sym)
			} else {
				e.out.WriteString("ptr ")
				if rel.Addend != 0 {
					e.out.WriteString("getelementptr (i8, ptr ")
					e.writeSymDataPtrExpr(rel.Sym)
					e.out.WriteString(", ")
					e.out.WriteString(e.rt.addrIntType)
					e.out.WriteByte(' ')
					e.out.WriteInt(rel.Addend)
					e.out.WriteByte(')')
				} else {
					e.writeSymDataPtrExpr(rel.Sym)
				}
			}
			e.out.WriteString(" to ")
			e.out.WriteString(ai)
			e.out.WriteString("), ")
			e.out.WriteString(ai)
			e.out.WriteString(" ptrtoint (ptr ")
			if rel.Kind == RelocRel32 && rel.Offset != 0 {
				e.out.WriteString("getelementptr (i8, ptr ")
				e.writeQuoteSym(g.Sym)
				e.out.WriteString(", ")
				e.out.WriteString(e.rt.addrIntType)
				e.out.WriteByte(' ')
				e.out.WriteInt(rel.Offset)
				e.out.WriteByte(')')
			} else {
				e.writeQuoteSym(g.Sym)
			}
			e.out.WriteString(" to ")
			e.out.WriteString(ai)
			e.out.WriteString("))")
			if e.rt.addrSize == 8 {
				e.out.WriteString(" to i32)")
			}
		}
	}

	if len(parts) == 1 {
		writePartVal(parts[0])
		return nil
	}

	e.out.WriteString("<{ ")
	for i, p := range parts {
		if i > 0 {
			e.out.WriteString(", ")
		}
		writePartType(p)
	}
	e.out.WriteString(" }> <{ ")
	for i, p := range parts {
		if i > 0 {
			e.out.WriteString(", ")
		}
		writePartVal(p)
	}
	e.out.WriteString(" }>")
	return nil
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
