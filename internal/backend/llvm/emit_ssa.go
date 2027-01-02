package llvm

import (
	"fmt"
	"math"
	"strconv"
	"strings"

	"github.com/xgo-dev/llgo/internal/backend/llvm/cabi"
	"github.com/xgo-dev/llgo/internal/lir"
)

// valKind bit-packed classification stored in funcState.valKind []uint8
// (1 byte per LIR value, 0 pointers, Go GC noscan).
const (
	vkSSA              uint8 = iota // Regular SSA definition (%v<id> or unnamed %<slot>)
	vkInlineZero                    // formatZeroVal(kind)
	vkInlinePoison                  // "poison"
	vkInlineUndef                   // "undef"
	vkInlineConstInt                // OpConstInt formatted directly via WriteInt
	vkInlineConstFloat              // OpConstFloat formatted directly via stack hex buffer
	vkInlineParam                   // %p<idx> (Go ABI) or %p<LLVMStart> (CABI PassDirect/ByValPtr)
	vkInlineSymAddr                 // @sym or getelementptr (i8, ptr @sym, addrTy off)
	vkCABIExpr                      // Rare CABI expression stored in fs.cabiValExpr[id]
	vkMask             uint8 = 0x0F

	vfHoistedAlloca uint8 = 1 << 4 // Hoisted static entry alloca
	vfInvokeCtrl    uint8 = 1 << 5 // OpCall/OpCallIndirect emitted as BlockInvoke terminator
	vfNoDefSlot     uint8 = 1 << 6 // Non-void value that emits no LHS def (CABI RetVoid call)
	vfSkipEmit      uint8 = 1 << 7 // Inline constant/param/symaddr/0-arg phi not emitted in body
)

type funcState struct {
	fn                *lir.Func
	cabiPlan          *cabi.Plan
	cabiCallPlans     map[int]*cabi.Plan
	cabiAllocas       []cabiAlloca
	cabiArrayElems    map[int][]string
	cabiValExpr       map[int]string
	invokeSplitLabel  map[int]string
	invokeSplitNorm   map[int]int
	curBlockIdx       int
	valExpr           []string // Allocated only when fs.dbg != nil && len(fs.dbg.paramHomes) > 0
	valKind           []uint8  // 1 B per value, pointer-free (noscan)
	valSlot           []int32  // Unnamed SSA slot per value (unnamed mode only, noscan)
	blkSlot           []int32  // Unnamed BB slot per block (unnamed mode only, noscan)
	lpadRawName       map[int]string
	hoistedAllocas    []lir.ValueID
	hasEH             bool
	hardNoOutline     bool
	outlineLocAnchors bool
	personality       string
	unnamed           bool
	totalSlots        int32
	emittedSlot       int32
	tmpCounter        int
	dbg               *funcDebugState
	splitFMulAdd      map[lir.ValueID]bool
	noContractVals    map[lir.ValueID]bool
	expF32Arg         map[lir.ValueID]lir.ValueID
	noUnrollLatch     map[lir.BlockID]bool
}

func (fs *funcState) isSkipEmitVal(id lir.ValueID) bool {
	return fs.valKind[int(id)]&vfSkipEmit != 0
}

func (fs *funcState) isHoistedAllocaVal(id lir.ValueID) bool {
	return fs.valKind[int(id)]&vfHoistedAlloca != 0
}

func (fs *funcState) isInvokeCtrlVal(id lir.ValueID) bool {
	return fs.valKind[int(id)]&vfInvokeCtrl != 0
}

func (fs *funcState) hasLaterEmittedVal(bid lir.BlockID, afterVI int) bool {
	fn := fs.fn
	nBVals := fn.BlockNumValues(bid)
	for j := afterVI + 1; j < nBVals; j++ {
		vid := fn.BlockValueID(bid, j)
		if fn.ValOp(vid) == lir.OpPhi || fs.isSkipEmitVal(vid) || fs.isHoistedAllocaVal(vid) || fs.isInvokeCtrlVal(vid) {
			continue
		}
		return true
	}
	return false
}

func (fs *funcState) setCABIValExpr(id lir.ValueID, expr string) {
	if fs.cabiValExpr == nil {
		fs.cabiValExpr = make(map[int]string, 4)
	}
	fs.cabiValExpr[int(id)] = expr
	fs.valKind[int(id)] = (fs.valKind[int(id)] &^ vkMask) | vkCABIExpr
}

// assignUnnamedSlots pre-computes the exact sequential LLVM unnamed value/label
// slot numbers (0, 1, 2, ...) for every basic block and every unnamed SSA
// definition in exact emission order. Named values (%pN, %cabi.*, %dbg.*,
// nextTmp, %vN.lp, invokeSplitLabel) consume 0 unnamed slots in LLVM LLParser.
func (e *emitter) assignUnnamedSlots(fs *funcState) {
	fn := fs.fn
	nBlocks := fn.NumBlocks()
	nVals := fn.NumValues()
	fs.blkSlot = make([]int32, nBlocks)
	fs.valSlot = make([]int32, nVals)
	for i := range fs.valSlot {
		fs.valSlot[i] = -1
	}

	var next int32
	allocVal := func(id lir.ValueID) {
		fs.valSlot[int(id)] = next
		next++
	}
	producesSlot := func(id lir.ValueID) bool {
		if fs.valKind[int(id)]&vfNoDefSlot != 0 {
			return false
		}
		return fn.ValType(id).Kind() != lir.PhysVoid
	}
	voidOpConsumesImplicitSlot := func(id lir.ValueID) bool {
		op := fn.ValOp(id)
		switch op {
		case lir.OpAtomicCmpXchg:
			return true
		case lir.OpCall, lir.OpCallIndirect:
			if plan := fs.cabiCallPlans[int(id)]; plan != nil {
				return plan.Ret.Kind != cabi.RetVoid && !plan.Ret.HiddenSRet
			}
			if op == lir.OpCall {
				sym := fn.ValAuxSym(id)
				if callee := e.definedFuncs[sym]; callee != nil {
					calleeRetTy, err := e.funcReturnType(callee.Spec.Sig)
					return err == nil && calleeRetTy != "void"
				}
				if decl := e.autoFuncs[sym]; decl != nil {
					return decl.retTy != "" && decl.retTy != "void"
				}
			}
		}
		return false
	}

	for bi := range nBlocks {
		bid := lir.BlockID(bi)
		fs.blkSlot[bi] = next
		next++

		nBVals := fn.BlockNumValues(bid)
		// 1. Non-inline OpPhi instructions at block start.
		for vi := range nBVals {
			vid := fn.BlockValueID(bid, vi)
			if fn.ValOp(vid) == lir.OpPhi && !fs.isSkipEmitVal(vid) {
				allocVal(vid)
			}
		}
		// 2. Hoisted static entry allocas (bi == 0).
		if bi == 0 {
			for _, aid := range fs.hoistedAllocas {
				allocVal(aid)
			}
		}
		// 3. Remaining non-phi, non-skipped, non-hoisted, non-invokeCtrl instructions.
		terminated := false
		for vi := range nBVals {
			vid := fn.BlockValueID(bid, vi)
			op := fn.ValOp(vid)
			if op == lir.OpPhi || fs.isSkipEmitVal(vid) || fs.isHoistedAllocaVal(vid) || fs.isInvokeCtrlVal(vid) {
				continue
			}
			if op == lir.OpResume {
				terminated = true
				break
			}
			if producesSlot(vid) {
				allocVal(vid)
			} else if fn.ValType(vid).Kind() == lir.PhysVoid && voidOpConsumesImplicitSlot(vid) {
				next++
			}
		}
		// 4. BlockInvoke terminator definition (if not preceded by OpResume).
		if !terminated && fn.BlockKind(bid) == lir.BlockInvoke && fn.BlockNumControls(bid) > 0 {
			ctrlID := fn.BlockControl(bid, 0)
			if producesSlot(ctrlID) {
				allocVal(ctrlID)
			} else if fn.ValType(ctrlID).Kind() == lir.PhysVoid && voidOpConsumesImplicitSlot(ctrlID) {
				next++
			}
		}
	}
	fs.totalSlots = next
}

func (e *emitter) writeBlockDef(fs *funcState, bi int) {
	if fs.unnamed {
		slot := fs.blkSlot[bi]
		if slot != fs.emittedSlot {
			panic(fmt.Sprintf("llvm: %s block b%d unnamed slot %d != expected %d", fs.fn.Spec.Sym, bi, slot, fs.emittedSlot))
		}
		fs.emittedSlot++
		e.out.WriteInt(int64(slot))
		e.out.WriteString(":\n")
		return
	}
	if bi == 0 {
		e.out.WriteString("entry:\n")
		return
	}
	e.out.WriteByte('b')
	e.out.WriteInt(int64(bi))
	e.out.WriteString(":\n")
}

func (e *emitter) writeBlockRef(fs *funcState, bi int) {
	if fs.unnamed {
		e.out.WriteByte('%')
		e.out.WriteInt(int64(fs.blkSlot[bi]))
		return
	}
	if bi == 0 {
		e.out.WriteString("%entry")
		return
	}
	e.out.WriteString("%b")
	e.out.WriteInt(int64(bi))
}

func (e *emitter) writeValDef(fs *funcState, id lir.ValueID) {
	if fs.unnamed {
		slot := fs.valSlot[int(id)]
		if slot != fs.emittedSlot {
			panic(fmt.Sprintf("llvm: %s v%d unnamed slot %d != expected %d", fs.fn.Spec.Sym, id, slot, fs.emittedSlot))
		}
		fs.emittedSlot++
		e.out.WriteByte('%')
		e.out.WriteInt(int64(slot))
		return
	}
	e.out.WriteString("%v")
	e.out.WriteInt(int64(id))
}

func (e *emitter) valDefString(fs *funcState, id lir.ValueID) string {
	if fs.unnamed {
		slot := fs.valSlot[int(id)]
		if slot != fs.emittedSlot {
			panic(fmt.Sprintf("llvm: %s v%d unnamed slot %d != expected %d", fs.fn.Spec.Sym, id, slot, fs.emittedSlot))
		}
		fs.emittedSlot++
		return "%" + strconv.FormatInt(int64(slot), 10)
	}
	return "%v" + strconv.FormatInt(int64(id), 10)
}

func (e *emitter) writeConstIntVal(kind lir.PhysKind, val int64) {
	switch kind {
	case lir.PhysI1:
		if val != 0 {
			e.out.WriteString("true")
		} else {
			e.out.WriteString("false")
		}
	case lir.PhysI8:
		e.out.WriteInt(int64(int8(val)))
	case lir.PhysI16:
		e.out.WriteInt(int64(int16(val)))
	case lir.PhysI32:
		e.out.WriteInt(int64(int32(val)))
	default:
		e.out.WriteInt(val)
	}
}

func writeHexU64(out *irWriter, u uint64) {
	const hex = "0123456789ABCDEF"
	var buf [18]byte
	buf[0] = '0'
	buf[1] = 'x'
	for i := 17; i >= 2; i-- {
		buf[i] = hex[u&0xF]
		u >>= 4
	}
	_, _ = out.Write(buf[:])
}

func (e *emitter) writeConstFloatVal(kind lir.PhysKind, bits int64) {
	if kind == lir.PhysF32 {
		f64 := float64(math.Float32frombits(uint32(bits)))
		f64Bits := math.Float64bits(f64)
		f64Bits &^= (uint64(1) << 29) - 1
		writeHexU64(&e.out, f64Bits)
		return
	}
	writeHexU64(&e.out, uint64(bits))
}

func (e *emitter) writeQuoteSym(sym string) {
	if isSimpleIdent(sym) {
		e.out.WriteByte('@')
		e.out.WriteString(sym)
		return
	}
	e.out.WriteString(`@"`)
	e.writeEscapedLLVMString(sym)
	e.out.WriteByte('"')
}

func (e *emitter) writeSymDataPtrExpr(sym string) {
	if e.rt.progAddrSpace != 0 && e.isFuncSym(sym) {
		e.out.WriteString("addrspacecast (")
		e.out.WriteString(e.funcPtrType())
		e.out.WriteByte(' ')
		e.writeQuoteSym(sym)
		e.out.WriteString(" to ptr)")
		return
	}
	e.writeQuoteSym(sym)
}

// writeVal streams the LLVM IR operand expression for id directly into e.out
// with zero Go heap allocations on all hot paths.
func (e *emitter) writeVal(fs *funcState, id lir.ValueID) {
	idx := int(id)
	if len(fs.valExpr) > 0 {
		if s := fs.valExpr[idx]; s != "" {
			e.out.WriteString(s)
			return
		}
	}
	fn := fs.fn
	switch fs.valKind[idx] & vkMask {
	case vkSSA:
		if fs.unnamed {
			e.out.WriteByte('%')
			e.out.WriteInt(int64(fs.valSlot[idx]))
		} else {
			e.out.WriteString("%v")
			e.out.WriteInt(int64(id))
		}
	case vkInlineZero:
		e.out.WriteString(formatZeroVal(fn.ValType(id).Kind()))
	case vkInlinePoison:
		e.out.WriteString("poison")
	case vkInlineUndef:
		e.out.WriteString("undef")
	case vkInlineConstInt:
		e.writeConstIntVal(fn.ValType(id).Kind(), fn.ValAuxInt(id))
	case vkInlineConstFloat:
		e.writeConstFloatVal(fn.ValType(id).Kind(), fn.ValAuxInt(id))
	case vkInlineParam:
		e.out.WriteString("%p")
		if fs.cabiPlan != nil {
			pp, _ := fs.cabiPlan.ParamForLIRIndex(int(fn.ValAuxInt(id)))
			e.out.WriteInt(int64(pp.LLVMStart))
		} else {
			e.out.WriteInt(fn.ValAuxInt(id))
		}
	case vkInlineSymAddr:
		sym := fn.ValAuxSym(id)
		off := fn.ValAuxInt(id)
		if off != 0 {
			e.out.WriteString("getelementptr (i8, ptr ")
			e.writeSymDataPtrExpr(sym)
			e.out.WriteString(", ")
			e.out.WriteString(e.rt.addrIntType)
			e.out.WriteByte(' ')
			e.out.WriteInt(off)
			e.out.WriteByte(')')
		} else {
			e.writeSymDataPtrExpr(sym)
		}
	case vkCABIExpr:
		e.out.WriteString(fs.cabiValExpr[idx])
	}
}

// valExprString returns the LLVM IR operand expression for id as a string
// (used only by cold CABI/SIMD/debug helpers that need a string value).
func (e *emitter) valExprString(fs *funcState, id lir.ValueID) string {
	idx := int(id)
	if len(fs.valExpr) > 0 {
		if s := fs.valExpr[idx]; s != "" {
			return s
		}
	}
	fn := fs.fn
	switch fs.valKind[idx] & vkMask {
	case vkSSA:
		if fs.unnamed {
			return "%" + strconv.FormatInt(int64(fs.valSlot[idx]), 10)
		}
		return "%v" + strconv.FormatInt(int64(id), 10)
	case vkInlineZero:
		return formatZeroVal(fn.ValType(id).Kind())
	case vkInlinePoison:
		return "poison"
	case vkInlineUndef:
		return "undef"
	case vkInlineConstInt:
		s, _ := formatConstInt(fn.ValType(id).Kind(), fn.ValAuxInt(id))
		return s
	case vkInlineConstFloat:
		s, _ := formatConstFloat(fn.ValType(id).Kind(), fn.ValAuxInt(id))
		return s
	case vkInlineParam:
		if fs.cabiPlan != nil {
			pp, _ := fs.cabiPlan.ParamForLIRIndex(int(fn.ValAuxInt(id)))
			return "%p" + strconv.Itoa(pp.LLVMStart)
		}
		return "%p" + strconv.FormatInt(fn.ValAuxInt(id), 10)
	case vkInlineSymAddr:
		sym := fn.ValAuxSym(id)
		expr := e.symDataPtrExpr(sym)
		if off := fn.ValAuxInt(id); off != 0 {
			return fmt.Sprintf("getelementptr (i8, ptr %s, %s %d)", expr, e.rt.addrIntType, off)
		}
		return expr
	case vkCABIExpr:
		return fs.cabiValExpr[idx]
	default:
		var sb strings.Builder
		saved := e.out
		e.out = irWriter{}
		e.writeVal(fs, id)
		sb.WriteString(e.out.String())
		e.out = saved
		return sb.String()
	}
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
