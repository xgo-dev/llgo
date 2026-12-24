package plan9asm

import (
	"slices"
	"strings"

	"github.com/xgo-dev/llgo/internal/lir"
)

// --- Pure-LIR Direct Lowering Fast Path ---

type pureStep struct {
	op     lir.Op
	typeID lir.TypeID
	auxInt int64
	auxSym string
	args   []int
}

type pureProgram struct {
	steps   []pureStep
	retRefs []int
}

type pureBinSpec struct {
	op   lir.Op
	is32 bool
}

var pureAMD64BinOps = map[string]pureBinSpec{
	"ADDQ": {lir.OpIAdd, false}, "ADDL": {lir.OpIAdd, true},
	"SUBQ": {lir.OpISub, false}, "SUBL": {lir.OpISub, true},
	"XORQ": {lir.OpXor, false}, "XORL": {lir.OpXor, true},
	"ANDQ": {lir.OpAnd, false}, "ANDL": {lir.OpAnd, true},
	"ORQ": {lir.OpOr, false}, "ORL": {lir.OpOr, true},
	"SHLQ": {lir.OpShl, false}, "SHLL": {lir.OpShl, true},
	"SHRQ": {lir.OpLShr, false}, "SHRL": {lir.OpLShr, true},
	"SARQ": {lir.OpAShr, false}, "SARL": {lir.OpAShr, true},
	"IMULQ": {lir.OpIMul, false},
}

var pureARM64BinOps = map[string]pureBinSpec{
	"ADD": {lir.OpIAdd, false}, "ADDW": {lir.OpIAdd, true},
	"SUB": {lir.OpISub, false}, "SUBW": {lir.OpISub, true},
	"EOR": {lir.OpXor, false}, "EORW": {lir.OpXor, true},
	"AND": {lir.OpAnd, false}, "ANDW": {lir.OpAnd, true},
	"ORR": {lir.OpOr, false}, "ORRW": {lir.OpOr, true},
	"LSL": {lir.OpShl, false}, "LSLW": {lir.OpShl, true},
	"LSR": {lir.OpLShr, false}, "LSRW": {lir.OpLShr, true},
	"ASR": {lir.OpAShr, false}, "ASRW": {lir.OpAShr, true},
	"MUL": {lir.OpIMul, false}, "MULW": {lir.OpIMul, true},
}

type pureHWSpec struct {
	name string
	is32 bool
}

var pureAMD64HWOps = map[string]pureHWSpec{
	"BSWAPQ": {"bswap", false}, "BSWAPL": {"bswap", true},
	"POPCNTQ": {"ctpop", false}, "POPCNTL": {"ctpop", true},
	"TZCNTQ": {"cttz", false}, "LZCNTQ": {"ctlz", false},
}

var pureARM64HWOps = map[string]pureHWSpec{
	"REV": {"bswap", false}, "REVW": {"bswap", true},
	"CLZ": {"ctlz", false}, "CLZW": {"ctlz", true},
}

func tryAnalyzePureLIR(tf *TextFunc, sig resolvedSig, tc *typeCache, arch string) (pureProgram, bool) {
	if tf.FrameSize != 0 {
		return pureProgram{}, false
	}
	for _, st := range tf.Stmts {
		if st.Kind == StmtLabel {
			return pureProgram{}, false
		}
	}

	nParams := len(sig.params)
	valTypes := make([]lir.TypeID, nParams)
	for i, p := range sig.params {
		valTypes[i] = p.typeID
	}
	var steps []pureStep
	addStep := func(op lir.Op, tid lir.TypeID, auxInt int64, auxSym string, args ...int) int {
		id := nParams + len(steps)
		steps = append(steps, pureStep{op: op, typeID: tid, auxInt: auxInt, auxSym: auxSym, args: slices.Clone(args)})
		valTypes = append(valTypes, tid)
		return id
	}
	castTo := func(ref int, dstTID lir.TypeID) (int, bool) {
		srcTID := valTypes[ref]
		if srcTID == dstTID {
			return ref, true
		}
		srcT, dstT := tc.cgu.Type(srcTID), tc.cgu.Type(dstTID)
		if srcT.Kind() == lir.PhysPtr && dstT.Kind() == lir.PhysI64 {
			return addStep(lir.OpPtrToInt, dstTID, 0, "", ref), true
		}
		if srcT.Kind() == lir.PhysI64 && dstT.Kind() == lir.PhysPtr {
			return addStep(lir.OpIntToPtr, dstTID, 0, "", ref), true
		}
		if isIntPhys(srcT.Kind()) && isIntPhys(dstT.Kind()) {
			if dstT.Size() < srcT.Size() {
				return addStep(lir.OpTrunc, dstTID, 0, "", ref), true
			}
			if dstT.Size() > srcT.Size() {
				return addStep(lir.OpZExt, dstTID, 0, "", ref), true
			}
		}
		return 0, false
	}

	regs := make(map[string]int)
	outs := make(map[int]int)
	if sig.abi == ABIInternal {
		intRegs := abiInternalIntRegs(arch)
		for i, p := range sig.params {
			if p.kind == SlotF32 || p.kind == SlotF64 || i >= len(intRegs) {
				return pureProgram{}, false
			}
			regs[intRegs[i]] = i
		}
	}

	memAddr := func(op Operand) (int, bool) {
		if op.IndexReg != "" {
			return 0, false
		}
		cr, ok := canonicalGPReg(op.BaseReg, arch)
		if !ok {
			return 0, false
		}
		baseRef, exists := regs[cr]
		if !exists {
			return 0, false
		}
		ptrRef, ok := castTo(baseRef, tc.ptrT)
		if !ok {
			return 0, false
		}
		if op.Offset != 0 {
			offRef := addStep(lir.OpConstInt, tc.i64T, op.Offset, "")
			ptrRef = addStep(lir.OpGEP, tc.ptrT, 0, "", ptrRef, offRef)
		}
		return ptrRef, true
	}

	readVal := func(op Operand, wantTID lir.TypeID) (int, bool) {
		switch op.Kind {
		case OpImm:
			return addStep(lir.OpConstInt, wantTID, op.Imm, ""), true
		case OpReg:
			if arch == "arm64" && op.Reg == "ZR" {
				return addStep(lir.OpConstInt, wantTID, 0, ""), true
			}
			cr, ok := canonicalGPReg(op.Reg, arch)
			if !ok {
				return 0, false
			}
			ref, exists := regs[cr]
			if !exists {
				return 0, false
			}
			return castTo(ref, wantTID)
		case OpMem:
			if op.MemBase == MemFP {
				slot, ok := sig.byOffset[op.Offset]
				if !ok || slot.isOut {
					return 0, false
				}
				return castTo(slot.index, wantTID)
			}
			if op.MemBase == MemReg {
				ptrRef, ok := memAddr(op)
				if !ok {
					return 0, false
				}
				return addStep(lir.OpLoad, wantTID, tc.cgu.Type(wantTID).Align(), "", ptrRef), true
			}
		}
		return 0, false
	}

	writeVal := func(dst Operand, ref int, storeTID lir.TypeID) bool {
		switch dst.Kind {
		case OpReg:
			cr, ok := canonicalGPReg(dst.Reg, arch)
			if !ok {
				return false
			}
			regs[cr] = ref
			return true
		case OpMem:
			if dst.MemBase == MemFP {
				slot, ok := sig.byOffset[dst.Offset]
				if !ok || !slot.isOut {
					return false
				}
				casted, ok := castTo(ref, slot.typeID)
				if !ok {
					return false
				}
				outs[slot.index] = casted
				return true
			}
			if dst.MemBase == MemReg {
				ptrRef, ok := memAddr(dst)
				if !ok {
					return false
				}
				casted, ok := castTo(ref, storeTID)
				if !ok {
					return false
				}
				addStep(lir.OpStore, tc.voidT, tc.cgu.Type(storeTID).Align(), "", ptrRef, casted)
				return true
			}
		}
		return false
	}

	sawRet, pendingRep := false, false
	for _, st := range tf.Stmts {
		if sawRet {
			return pureProgram{}, false
		}
		ins := st.Instr
		op := ins.Op
		if isIgnoredMetadataOp(op) || op == "NOP" {
			continue
		}
		if arch == "amd64" && op == "REP" && len(ins.Operands) == 0 {
			pendingRep = true
			continue
		}
		if pendingRep {
			pendingRep = false
			if arch == "amd64" && op == "MOVSB" && len(ins.Operands) == 0 {
				dstRef, ok1 := regs["DI"]
				srcRef, ok2 := regs["SI"]
				cntRef, ok3 := regs["CX"]
				if !ok1 || !ok2 || !ok3 {
					return pureProgram{}, false
				}
				dstP, ok1 := castTo(dstRef, tc.ptrT)
				srcP, ok2 := castTo(srcRef, tc.ptrT)
				cnt, ok3 := castTo(cntRef, tc.i64T)
				if !ok1 || !ok2 || !ok3 {
					return pureProgram{}, false
				}
				addStep(lir.OpMemcpy, tc.voidT, 1, "", dstP, srcP, cnt)
				continue
			}
			return pureProgram{}, false
		}
		if op == "RET" && len(ins.Operands) == 0 {
			sawRet = true
			continue
		}

		if movTID, signExt, isMov := pureMovSpec(op, tc, arch); isMov && len(ins.Operands) == 2 {
			wantTID := movTID
			if movTID == tc.i64T {
				if ins.Operands[0].Kind == OpMem && ins.Operands[0].MemBase == MemFP {
					if slot, ok := sig.byOffset[ins.Operands[0].Offset]; ok && slot.kind == SlotPtr {
						wantTID = tc.ptrT
					}
				} else if ins.Operands[0].Kind == OpReg {
					if cr, ok := canonicalGPReg(ins.Operands[0].Reg, arch); ok {
						if r, exists := regs[cr]; exists && valTypes[r] == tc.ptrT {
							wantTID = tc.ptrT
						}
					}
				}
			}
			ref, ok := readVal(ins.Operands[0], wantTID)
			if !ok {
				return pureProgram{}, false
			}
			// On arm64, narrow loads/moves into architectural 64-bit registers widen to i64
			// via sign-extension (MOVW/MOVH/MOVB) or zero-extension (MOVWU/MOVHU/MOVBU).
			if arch == "arm64" && ins.Operands[1].Kind == OpReg && movTID != tc.i64T && isIntPhys(tc.cgu.Type(valTypes[ref]).Kind()) && tc.cgu.Type(valTypes[ref]).Size() < 8 {
				if signExt {
					ref = addStep(lir.OpSExt, tc.i64T, 0, "", ref)
				} else {
					ref = addStep(lir.OpZExt, tc.i64T, 0, "", ref)
				}
			}
			if !writeVal(ins.Operands[1], ref, movTID) {
				return pureProgram{}, false
			}
			continue
		}

		if lirOp, opTID, isBin := pureBinOp(op, tc, arch); isBin {
			if lirOp == lir.OpXor && len(ins.Operands) == 2 &&
				ins.Operands[0].Kind == OpReg && ins.Operands[1].Kind == OpReg {
				c0, ok0 := canonicalGPReg(ins.Operands[0].Reg, arch)
				c1, ok1 := canonicalGPReg(ins.Operands[1].Reg, arch)
				if ok0 && ok1 && c0 == c1 {
					if !writeVal(ins.Operands[1], addStep(lir.OpConstInt, opTID, 0, ""), opTID) {
						return pureProgram{}, false
					}
					continue
				}
			}
			var lhsOp, rhsOp, dstOp Operand
			switch len(ins.Operands) {
			case 2:
				rhsOp, lhsOp, dstOp = ins.Operands[0], ins.Operands[1], ins.Operands[1]
			case 3:
				if arch != "arm64" {
					return pureProgram{}, false
				}
				rhsOp, lhsOp, dstOp = ins.Operands[0], ins.Operands[1], ins.Operands[2]
			default:
				return pureProgram{}, false
			}
			lhsRef, ok1 := readVal(lhsOp, opTID)
			rhsRef, ok2 := readVal(rhsOp, opTID)
			if !ok1 || !ok2 || !writeVal(dstOp, addStep(lirOp, opTID, 0, "", lhsRef, rhsRef), opTID) {
				return pureProgram{}, false
			}
			continue
		}

		if intrin, opTID, ok := pureHWIntrinsic(op, tc, arch); ok && (len(ins.Operands) == 1 || len(ins.Operands) == 2) {
			srcOp := ins.Operands[0]
			dstOp := ins.Operands[len(ins.Operands)-1]
			srcRef, ok := readVal(srcOp, opTID)
			if !ok || !writeVal(dstOp, addStep(lir.OpHWIntrinsic, opTID, 0, intrin, srcRef), opTID) {
				return pureProgram{}, false
			}
			continue
		}
		return pureProgram{}, false
	}
	if !sawRet || pendingRep {
		return pureProgram{}, false
	}

	retRefs := make([]int, len(sig.results))
	if sig.abi == ABIInternal && len(outs) == 0 && len(sig.results) > 0 {
		intRegs := abiInternalIntRegs(arch)
		for i, r := range sig.results {
			if i >= len(intRegs) {
				return pureProgram{}, false
			}
			ref, ok := regs[intRegs[i]]
			if !ok {
				return pureProgram{}, false
			}
			casted, ok := castTo(ref, r.typeID)
			if !ok {
				return pureProgram{}, false
			}
			retRefs[i] = casted
		}
	} else {
		for i := range sig.results {
			ref, ok := outs[i]
			if !ok {
				return pureProgram{}, false
			}
			retRefs[i] = ref
		}
	}
	return pureProgram{steps: steps, retRefs: retRefs}, true
}

func isIntPhys(k lir.PhysKind) bool {
	return k == lir.PhysI8 || k == lir.PhysI16 || k == lir.PhysI32 || k == lir.PhysI64
}

func pureMovSpec(op string, tc *typeCache, arch string) (tid lir.TypeID, signExtend bool, ok bool) {
	if arch == "amd64" {
		switch op {
		case "MOVQ":
			return tc.i64T, false, true
		case "MOVL":
			return tc.i32T, false, true
		case "MOVW":
			return tc.i16T, false, true
		case "MOVB":
			return tc.i8T, false, true
		}
		return 0, false, false
	}
	switch op {
	case "MOVD":
		return tc.i64T, false, true
	case "MOVW":
		return tc.i32T, true, true
	case "MOVWU":
		return tc.i32T, false, true
	case "MOVH":
		return tc.i16T, true, true
	case "MOVHU":
		return tc.i16T, false, true
	case "MOVB":
		return tc.i8T, true, true
	case "MOVBU":
		return tc.i8T, false, true
	}
	return 0, false, false
}

func pureBinOp(op string, tc *typeCache, arch string) (lir.Op, lir.TypeID, bool) {
	tbl := pureARM64BinOps
	if arch == "amd64" {
		tbl = pureAMD64BinOps
	}
	spec, ok := tbl[op]
	if !ok {
		return 0, 0, false
	}
	if spec.is32 {
		return spec.op, tc.i32T, true
	}
	return spec.op, tc.i64T, true
}

func pureHWIntrinsic(op string, tc *typeCache, arch string) (string, lir.TypeID, bool) {
	tbl := pureARM64HWOps
	if arch == "amd64" {
		tbl = pureAMD64HWOps
	}
	spec, ok := tbl[op]
	if !ok {
		return "", 0, false
	}
	if spec.is32 {
		return spec.name, tc.i32T, true
	}
	return spec.name, tc.i64T, true
}

var amd64CanonGP = map[string]string{
	"AX": "AX", "AL": "AX", "EAX": "AX", "RAX": "AX",
	"BX": "BX", "BL": "BX", "EBX": "BX", "RBX": "BX",
	"CX": "CX", "CL": "CX", "ECX": "CX", "RCX": "CX",
	"DX": "DX", "DL": "DX", "EDX": "DX", "RDX": "DX",
	"SI": "SI", "SIL": "SI", "ESI": "SI", "RSI": "SI",
	"DI": "DI", "DIL": "DI", "EDI": "DI", "RDI": "DI",
}

func canonicalGPReg(reg, arch string) (string, bool) {
	if arch == "amd64" {
		if c, ok := amd64CanonGP[reg]; ok {
			return c, true
		}
		if len(reg) >= 2 && reg[0] == 'R' {
			base := strings.TrimRight(reg, "BWDL")
			if len(base) >= 2 && isAllDigits(base[1:]) {
				return base, true
			}
		}
		return "", false
	}
	if len(reg) >= 2 && reg[0] == 'R' && isAllDigits(reg[1:]) {
		return reg, true
	}
	return "", false
}

func abiInternalIntRegs(arch string) []string {
	if arch == "amd64" {
		return []string{"AX", "BX", "CX", "DI", "SI", "R8", "R9", "R10", "R11"}
	}
	return []string{"R0", "R1", "R2", "R3", "R4", "R5", "R6", "R7", "R8", "R9", "R10", "R11", "R12", "R13", "R14", "R15"}
}

func emitPureLIRFunc[B, V any](
	fn *lir.Func,
	sig resolvedSig,
	prog pureProgram,
	addBlock func() B,
	addVal func(B, lir.Op, lir.TypeID, int64, string, ...V) V,
	setBlock func(B, lir.BlockKind, []V, []B, ...int64),
) {
	b0 := addBlock()
	vals := make([]V, len(sig.params)+len(prog.steps))
	for i, p := range fn.Spec.Sig.Params {
		vals[i] = addVal(b0, lir.OpParam, p.TypeID, int64(i), sig.params[i].name)
	}
	for i, st := range prog.steps {
		var args []V
		if len(st.args) > 0 {
			args = make([]V, len(st.args))
			for ai, ref := range st.args {
				args[ai] = vals[ref]
			}
		}
		vals[len(sig.params)+i] = addVal(b0, st.op, st.typeID, st.auxInt, st.auxSym, args...)
	}
	var retControls []V
	if len(prog.retRefs) > 0 {
		retControls = make([]V, len(prog.retRefs))
		for i, ref := range prog.retRefs {
			retControls[i] = vals[ref]
		}
	}
	setBlock(b0, lir.BlockRet, retControls, nil)
}
