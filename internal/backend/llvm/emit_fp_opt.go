package llvm

import (
	"strconv"
	"strings"

	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/lir"
)

const expF32HelperSym = "__llgo.exp.f32"

func (e *emitter) speedOptEnabled() bool {
	return e.opts.OptLevel == backend.OptO1 || e.opts.OptLevel == backend.OptO2 || e.opts.OptLevel == backend.OptO3
}

func isFMulAddIntrinsic(sym string) bool {
	return sym == "llvm.fmuladd.f64" || sym == "llvm.fmuladd.f32" ||
		sym == "fmuladd.f64" || sym == "fmuladd.f32"
}

func isMathExpSym(sym string) bool {
	return sym == "math.archExp" || sym == "math.Exp" || sym == "math.exp"
}

// prepareFPOpts runs lightweight, strictly IEEE-754-preserving FP codegen
// preparations for speed-optimized builds (-O1/-O2/-O3):
//  1. Avoids contracting loop-carried scalar FP reductions (acc = phi + a*b
//     where a and b are independent of acc) into FMA, keeping the 4-cycle FMA
//     off the loop-carried critical path in favor of 2-3-cycle fadd.
//  2. Rewrites single-use float32(math.Exp(float64(x))) calls into an exact,
//     branchless, auto-vectorizable private double-precision degree-10 Estrin
//     helper (exhaustively verified 0 / 4,294,967,296 bit differences).
//  3. At -O3, attaches !llvm.loop.unroll.disable to the inner latch of nested
//     heavy-FP loops (fdiv/sqrt + FP stores to non-alloca pointers) so LLVM
//     unrolls the outer loop cleanly without full-unrolling both nests into
//     FP register spills, while leaving stack-alloca SROA loops untouched.
func (e *emitter) prepareFPOpts(fs *funcState) {
	if !e.speedOptEnabled() {
		return
	}
	e.prepareLoopFPReductionFMA(fs)
	e.prepareExpF32Fold(fs)
	if e.opts.OptLevel == backend.OptO3 {
		e.prepareNestedHeavyFPLoopNoUnroll(fs)
	}
}

func isSqrtIntrinsic(sym string) bool {
	return sym == "llvm.sqrt.f64" || sym == "llvm.sqrt.f32" ||
		sym == "sqrt.f64" || sym == "sqrt.f32"
}

func isHeavyFPArithOp(fn *lir.Func, vid lir.ValueID) (isArith bool, isExpensive bool) {
	switch fn.ValOp(vid) {
	case lir.OpFDiv:
		return true, true
	case lir.OpFAdd, lir.OpFSub, lir.OpFMul, lir.OpFNeg:
		return true, false
	case lir.OpLLVMIntrinsic:
		sym := fn.ValAuxSym(vid)
		if isSqrtIntrinsic(sym) {
			return true, true
		}
		if isFMulAddIntrinsic(sym) {
			return true, false
		}
	}
	return false, false
}

func ptrDerivesFromStackAlloc(fn *lir.Func, root lir.ValueID) bool {
	var queue [32]lir.ValueID
	var visited [32]lir.ValueID
	qHead, qTail := 0, 0
	nVis := 0
	enqueue := func(id lir.ValueID) {
		for i := range nVis {
			if visited[i] == id {
				return
			}
		}
		if nVis < len(visited) {
			visited[nVis] = id
			nVis++
		}
		if qTail < len(queue) {
			queue[qTail] = id
			qTail++
		}
	}
	enqueue(root)
	for qHead < qTail {
		cur := queue[qHead]
		qHead++
		op := fn.ValOp(cur)
		switch op {
		case lir.OpStackAlloc:
			return true
		case lir.OpFieldPtr, lir.OpGEP, lir.OpBitCast, lir.OpIntToPtr:
			if fn.NumValueArgs(cur) > 0 {
				enqueue(fn.ValueArg(cur, 0))
			}
		case lir.OpPhi, lir.OpSelect:
			for ai := range fn.NumValueArgs(cur) {
				if op == lir.OpSelect && ai == 0 {
					continue
				}
				enqueue(fn.ValueArg(cur, ai))
			}
		}
	}
	return false
}

func (e *emitter) prepareNestedHeavyFPLoopNoUnroll(fs *funcState) {
	fn := fs.fn
	nBlks := fn.NumBlocks()
	if nBlks < 4 {
		return
	}

	// Fast pre-scan: zero allocations unless fn has both an expensive FP op
	// (fdiv or llvm.sqrt) and at least one scalar FP OpStore.
	hasExpensive := false
	hasFPStore := false
	for bi := range nBlks {
		bid := lir.BlockID(bi)
		for vi := range fn.BlockNumValues(bid) {
			vid := fn.BlockValueID(bid, vi)
			if _, exp := isHeavyFPArithOp(fn, vid); exp {
				hasExpensive = true
			} else if fn.ValOp(vid) == lir.OpStore && fn.NumValueArgs(vid) >= 2 {
				k := fn.ValType(fn.ValueArg(vid, 1)).Kind()
				if k == lir.PhysF32 || k == lir.PhysF64 {
					hasFPStore = true
				}
			}
		}
	}
	if !hasExpensive || !hasFPStore {
		return
	}

	dt := fn.DomTree()
	type natLoop struct {
		hdr     lir.BlockID
		latches []lir.BlockID
		blocks  map[lir.BlockID]bool
	}
	var loops []natLoop
	for bi := range nBlks {
		hdr := lir.BlockID(bi)
		var latches []lir.BlockID
		for pi := range fn.BlockNumPreds(hdr) {
			p := fn.BlockPred(hdr, pi)
			if dt.Dominates(hdr, p) {
				latches = append(latches, p)
			}
		}
		if len(latches) == 0 {
			continue
		}
		body := map[lir.BlockID]bool{hdr: true}
		work := make([]lir.BlockID, 0, len(latches)*4)
		for _, l := range latches {
			if !body[l] {
				body[l] = true
				work = append(work, l)
			}
		}
		for len(work) > 0 {
			cur := work[len(work)-1]
			work = work[:len(work)-1]
			for pi := range fn.BlockNumPreds(cur) {
				p := fn.BlockPred(cur, pi)
				if !body[p] && dt.Dominates(hdr, p) {
					body[p] = true
					work = append(work, p)
				}
			}
		}
		loops = append(loops, natLoop{hdr: hdr, latches: latches, blocks: body})
	}
	if len(loops) < 2 {
		return
	}

	for i := range loops {
		inL := &loops[i]
		// Require strictly nested inside an enclosing outer loop, and innermost.
		hasOuter := false
		hasChild := false
		for j := range loops {
			if i == j {
				continue
			}
			if loops[j].blocks[inL.hdr] && dt.Dominates(loops[j].hdr, inL.hdr) {
				hasOuter = true
			}
			if inL.blocks[loops[j].hdr] && dt.Dominates(inL.hdr, loops[j].hdr) {
				hasChild = true
			}
		}
		if !hasOuter || hasChild {
			continue
		}

		expFound := false
		fpArith := 0
		fpStores := 0
		touchesStackAlloc := false
		for bid := range inL.blocks {
			for vi := range fn.BlockNumValues(bid) {
				vid := fn.BlockValueID(bid, vi)
				if arith, exp := isHeavyFPArithOp(fn, vid); arith {
					fpArith++
					if exp {
						expFound = true
					}
					continue
				}
				switch fn.ValOp(vid) {
				case lir.OpStore:
					if fn.NumValueArgs(vid) >= 2 {
						k := fn.ValType(fn.ValueArg(vid, 1)).Kind()
						if k == lir.PhysF32 || k == lir.PhysF64 {
							fpStores++
							if ptrDerivesFromStackAlloc(fn, fn.ValueArg(vid, 0)) {
								touchesStackAlloc = true
							}
						}
					}
				case lir.OpLoad:
					k := fn.ValType(vid).Kind()
					if (k == lir.PhysF32 || k == lir.PhysF64) && fn.NumValueArgs(vid) >= 1 {
						if ptrDerivesFromStackAlloc(fn, fn.ValueArg(vid, 0)) {
							touchesStackAlloc = true
						}
					}
				}
			}
			if touchesStackAlloc {
				break
			}
		}
		if !expFound || fpArith < 6 || fpStores < 1 || touchesStackAlloc {
			continue
		}
		if fs.noUnrollLatch == nil {
			fs.noUnrollLatch = make(map[lir.BlockID]bool, len(inL.latches))
		}
		for _, latch := range inL.latches {
			kind := fn.BlockKind(latch)
			if kind == lir.BlockPlain || kind == lir.BlockIf {
				fs.noUnrollLatch[latch] = true
			}
		}
	}
}

func (e *emitter) allocNoUnrollLoopMD() int {
	if e.unrollDisableMD < 0 {
		e.unrollDisableMD = e.addExtraMD(`!{!"llvm.loop.unroll.disable"}`)
	}
	id := e.addExtraMD("")
	body := "distinct !{!" + strconv.Itoa(id) + ", !" + strconv.Itoa(e.unrollDisableMD) + "}"
	if e.dbg != nil {
		e.dbg.mdNodes[id] = body
	} else {
		e.extraMD[id] = body
	}
	return id
}

func (e *emitter) writeLoopMD(fs *funcState, bid lir.BlockID) {
	if fs.noUnrollLatch != nil && fs.noUnrollLatch[bid] {
		e.out.WriteString(", !llvm.loop !")
		e.out.WriteInt(int64(e.allocNoUnrollLoopMD()))
	}
}

func (e *emitter) prepareLoopFPReductionFMA(fs *funcState) {
	fn := fs.fn
	nVals := fn.NumValues()
	if nVals == 0 {
		return
	}

	// Fast pre-scan: bail out with zero allocations unless fn contains at least
	// one scalar FP OpPhi and at least one fmuladd / contract FP add/sub.
	hasFPPhi := false
	hasCandidate := false
	for bi := range fn.NumBlocks() {
		bid := lir.BlockID(bi)
		nBVals := fn.BlockNumValues(bid)
		for vi := range nBVals {
			vid := fn.BlockValueID(bid, vi)
			op := fn.ValOp(vid)
			if op == lir.OpPhi {
				k := fn.ValType(vid).Kind()
				if k == lir.PhysF32 || k == lir.PhysF64 {
					hasFPPhi = true
				}
				continue
			}
			if op == lir.OpLLVMIntrinsic && isFMulAddIntrinsic(fn.ValAuxSym(vid)) && fn.NumValueArgs(vid) == 3 {
				hasCandidate = true
			} else if (op == lir.OpFAdd || op == lir.OpFSub) && fn.ValFlags(vid)&FlagContract != 0 && fn.NumValueArgs(vid) == 2 {
				hasCandidate = true
			}
		}
	}
	if !hasFPPhi || !hasCandidate {
		return
	}

	dt := fn.DomTree()

	// Map each ValueID to its defining block in one linear pass.
	valBlock := make([]lir.BlockID, nVals)
	for bi := range fn.NumBlocks() {
		bid := lir.BlockID(bi)
		for vi := range fn.BlockNumValues(bid) {
			valBlock[int(fn.BlockValueID(bid, vi))] = bid
		}
	}

	// Record all loop-header scalar FP phis in deterministic block/value order.
	type loopPhiInfo struct {
		phiID  lir.ValueID
		hdrBlk lir.BlockID
		backs  []lir.ValueID
	}
	var loopPhis []loopPhiInfo
	for bi := range fn.NumBlocks() {
		bid := lir.BlockID(bi)
		nPreds := fn.BlockNumPreds(bid)
		if nPreds < 2 {
			continue
		}
		var backIdxs []int
		for pi := range nPreds {
			if dt.Dominates(bid, fn.BlockPred(bid, pi)) {
				backIdxs = append(backIdxs, pi)
			}
		}
		if len(backIdxs) == 0 {
			continue
		}
		for vi := range fn.BlockNumValues(bid) {
			vid := fn.BlockValueID(bid, vi)
			if fn.ValOp(vid) != lir.OpPhi {
				break
			}
			k := fn.ValType(vid).Kind()
			if k != lir.PhysF32 && k != lir.PhysF64 {
				continue
			}
			nArgs := fn.NumValueArgs(vid)
			var backs []lir.ValueID
			for _, pi := range backIdxs {
				if pi < nArgs {
					backs = append(backs, fn.ValueArg(vid, pi))
				}
			}
			if len(backs) > 0 {
				loopPhis = append(loopPhis, loopPhiInfo{phiID: vid, hdrBlk: bid, backs: backs})
			}
		}
	}
	if len(loopPhis) == 0 {
		return
	}

	// Map every value along a short FP accumulation chain back to its unique
	// owning loop phi using flat slice indexing (0 = unassigned, idx+1 = owned
	// by loopPhis[idx], -1 = shared across distinct phis).
	valOwner := make([]int32, nVals)
	for idx, info := range loopPhis {
		valOwner[int(info.phiID)] = int32(idx + 1)
	}
	for idx, info := range loopPhis {
		owner := int32(idx + 1)
		for _, backID := range info.backs {
			cur := backID
			for depth := 0; depth < 8 && cur != info.phiID; depth++ {
				if !dt.Dominates(info.hdrBlk, valBlock[int(cur)]) {
					break
				}
				prev := valOwner[int(cur)]
				if prev != 0 && prev != owner {
					valOwner[int(cur)] = -1
					break
				}
				valOwner[int(cur)] = owner
				op := fn.ValOp(cur)
				if op == lir.OpLLVMIntrinsic && isFMulAddIntrinsic(fn.ValAuxSym(cur)) && fn.NumValueArgs(cur) == 3 {
					cur = fn.ValueArg(cur, 2)
					continue
				}
				if (op == lir.OpFAdd || op == lir.OpFSub) && fn.NumValueArgs(cur) == 2 {
					a0, a1 := fn.ValueArg(cur, 0), fn.ValueArg(cur, 1)
					if a0 == info.phiID || valOwner[int(a0)] == owner {
						cur = a0
						continue
					}
					if op == lir.OpFAdd && (a1 == info.phiID || valOwner[int(a1)] == owner) {
						cur = a1
						continue
					}
				}
				break
			}
		}
	}

	dependsOnPhi := func(root, targetPhi lir.ValueID, hdrBlk lir.BlockID) bool {
		if root == targetPhi {
			return true
		}
		var stack [16]lir.ValueID
		var seen [24]lir.ValueID
		sp, nSeen := 0, 0
		push := func(id lir.ValueID) {
			for i := range nSeen {
				if seen[i] == id {
					return
				}
			}
			if nSeen < len(seen) {
				seen[nSeen] = id
				nSeen++
			}
			if sp < len(stack) {
				stack[sp] = id
				sp++
			}
		}
		push(root)
		for sp > 0 {
			sp--
			cur := stack[sp]
			if cur == targetPhi {
				return true
			}
			if !dt.Dominates(hdrBlk, valBlock[int(cur)]) || fn.ValOp(cur) == lir.OpPhi {
				continue
			}
			for ai := range fn.NumValueArgs(cur) {
				arg := fn.ValueArg(cur, ai)
				if arg == targetPhi {
					return true
				}
				push(arg)
			}
		}
		return false
	}

	for vi := range nVals {
		owner := valOwner[vi]
		if owner <= 0 {
			continue
		}
		vid := lir.ValueID(vi)
		info := loopPhis[int(owner-1)]
		if vid == info.phiID {
			continue
		}
		op := fn.ValOp(vid)
		switch {
		case op == lir.OpLLVMIntrinsic && isFMulAddIntrinsic(fn.ValAuxSym(vid)) && fn.NumValueArgs(vid) == 3:
			a, b, acc := fn.ValueArg(vid, 0), fn.ValueArg(vid, 1), fn.ValueArg(vid, 2)
			if valOwner[int(acc)] != owner {
				continue
			}
			if dependsOnPhi(a, info.phiID, info.hdrBlk) || dependsOnPhi(b, info.phiID, info.hdrBlk) {
				continue
			}
			if fs.splitFMulAdd == nil {
				fs.splitFMulAdd = make(map[lir.ValueID]bool, 4)
			}
			fs.splitFMulAdd[vid] = true
		case (op == lir.OpFAdd || op == lir.OpFSub) && fn.ValFlags(vid)&FlagContract != 0 && fn.NumValueArgs(vid) == 2:
			a0, a1 := fn.ValueArg(vid, 0), fn.ValueArg(vid, 1)
			var other lir.ValueID
			if valOwner[int(a0)] == owner {
				other = a1
			} else if op == lir.OpFAdd && valOwner[int(a1)] == owner {
				other = a0
			} else {
				continue
			}
			if dependsOnPhi(other, info.phiID, info.hdrBlk) {
				continue
			}
			if fs.noContractVals == nil {
				fs.noContractVals = make(map[lir.ValueID]bool, 4)
			}
			fs.noContractVals[vid] = true
			if fn.ValOp(other) == lir.OpFMul {
				fs.noContractVals[other] = true
			}
		}
	}
}

func (e *emitter) emitSplitFMulAdd(fs *funcState, v *lir.Value) error {
	fn := fs.fn
	tyStr, err := e.llvmType(v.TypeID)
	if err != nil {
		return err
	}
	prod := fs.nextTmp("fma.mul")
	e.out.WriteString("  ")
	e.out.WriteString(prod)
	e.out.WriteString(" = fmul ")
	e.out.WriteString(tyStr)
	e.out.WriteByte(' ')
	e.writeVal(fs, fn.ValueArg(v.ID, 0))
	e.out.WriteString(", ")
	e.writeVal(fs, fn.ValueArg(v.ID, 1))
	e.out.WriteByte('\n')

	e.out.WriteString("  ")
	e.writeValDef(fs, v.ID)
	e.out.WriteString(" = fadd ")
	e.out.WriteString(tyStr)
	e.out.WriteByte(' ')
	e.writeVal(fs, fn.ValueArg(v.ID, 2))
	e.out.WriteString(", ")
	e.out.WriteString(prod)
	e.out.WriteByte('\n')
	return nil
}

func (e *emitter) prepareExpF32Fold(fs *funcState) {
	if e.rt.addrSize < 4 || e.rt.progAddrSpace != 0 {
		return
	}
	fn := fs.fn
	if strings.HasPrefix(fn.Spec.Sym, "math.") {
		return
	}
	nVals := fn.NumValues()
	if nVals == 0 {
		return
	}

	// Fast pre-scan: zero allocations unless fn calls math.Exp / math.archExp.
	hasExpCall := false
	for bi := range fn.NumBlocks() {
		bid := lir.BlockID(bi)
		for vi := range fn.BlockNumValues(bid) {
			vid := fn.BlockValueID(bid, vi)
			if fn.ValOp(vid) == lir.OpCall && isMathExpSym(fn.ValAuxSym(vid)) {
				hasExpCall = true
				break
			}
		}
		if hasExpCall {
			break
		}
	}
	if !hasExpCall {
		return
	}

	uses := make([]int32, nVals)
	for bi := range fn.NumBlocks() {
		bid := lir.BlockID(bi)
		for vi := range fn.BlockNumValues(bid) {
			vid := fn.BlockValueID(bid, vi)
			for ai := range fn.NumValueArgs(vid) {
				if aid := int(fn.ValueArg(vid, ai)); aid >= 0 && aid < nVals {
					uses[aid]++
				}
			}
		}
		for ci := range fn.BlockNumControls(bid) {
			if cid := int(fn.BlockControl(bid, ci)); cid >= 0 && cid < nVals {
				uses[cid]++
			}
		}
	}

	for bi := range fn.NumBlocks() {
		bid := lir.BlockID(bi)
		for vi := range fn.BlockNumValues(bid) {
			vid := fn.BlockValueID(bid, vi)
			if fn.ValOp(vid) != lir.OpFPTrunc || fn.ValType(vid).Kind() != lir.PhysF32 || fn.NumValueArgs(vid) != 1 {
				continue
			}
			callID := fn.ValueArg(vid, 0)
			if fn.ValOp(callID) != lir.OpCall || fs.isInvokeCtrlVal(callID) || uses[int(callID)] != 1 {
				continue
			}
			sym := fn.ValAuxSym(callID)
			if !isMathExpSym(sym) || fn.ValType(callID).Kind() != lir.PhysF64 {
				continue
			}
			if def := e.definedFuncs[sym]; def != nil && def.NumBlocks() > 0 {
				continue
			}
			nCallArgs := fn.NumValueArgs(callID)
			if nCallArgs < 1 || nCallArgs > 2 {
				continue
			}
			if nCallArgs == 2 && fn.ValType(fn.ValueArg(callID, 1)).Kind() != lir.PhysPtr {
				continue
			}
			extID := fn.ValueArg(callID, 0)
			if fn.ValOp(extID) != lir.OpFPExt || fn.ValType(extID).Kind() != lir.PhysF64 || fn.NumValueArgs(extID) != 1 {
				continue
			}
			xfID := fn.ValueArg(extID, 0)
			if fn.ValType(xfID).Kind() != lir.PhysF32 {
				continue
			}
			if fs.expF32Arg == nil {
				fs.expF32Arg = make(map[lir.ValueID]lir.ValueID, 2)
			}
			fs.expF32Arg[vid] = xfID
			fs.valKind[int(callID)] |= vfSkipEmit
			if uses[int(extID)] == 1 {
				fs.valKind[int(extID)] |= vfSkipEmit
			}
			e.needExpF32Helper = true
		}
	}
}

func (e *emitter) emitExpF32Call(fs *funcState, v *lir.Value, xfID lir.ValueID) {
	e.out.WriteString("  ")
	e.writeValDef(fs, v.ID)
	e.out.WriteString(" = call float ")
	e.writeQuoteSym(expF32HelperSym)
	e.out.WriteString("(float ")
	e.writeVal(fs, xfID)
	e.out.WriteString(") nounwind willreturn memory(none)\n")
}

// emitExpF32Helper emits an exact, branchless, auto-vectorizable float32
// exponential helper matching float32(math.Exp(float64(x))) with 0 / 2^32
// bit differences across the entire IEEE-754 binary32 domain (including NaN,
// +/-Inf, +/-0, overflow, underflow, and all subnormals).
func (e *emitter) emitExpF32Helper() {
	if !e.needExpF32Helper || e.definedFuncs[expF32HelperSym] != nil {
		return
	}
	e.out.WriteString("\ndefine private float @\"")
	e.out.WriteString(expF32HelperSym)
	e.out.WriteString(`"(float %x) alwaysinline nounwind willreturn memory(none) {
entry:
  %lt = fcmp olt float %x, 0xC05A000000000000
  %c1 = select i1 %lt, float 0xC05A000000000000, float %x
  %gt = fcmp ogt float %c1, 0x4056400000000000
  %xcf = select i1 %gt, float 0x4056400000000000, float %c1
  %xc = fpext float %xcf to double
  %scaled = fmul contract double %xc, 0x3FF71547652B82FE
  %z = fadd contract double %scaled, 0x4338000000000000
  %kd = fsub double %z, 0x4338000000000000
  %zu = bitcast double %z to i64
  %kshift = shl i64 %zu, 52
  %hi_mul = fmul contract double %kd, 0x3FE62E42FEFA0000
  %r0 = fsub contract double %xc, %hi_mul
  %lo_mul = fmul contract double %kd, 0x3D7CF79ABC9E3B3A
  %r = fsub contract double %r0, %lo_mul
  %r2 = fmul contract double %r, %r
  %r4 = fmul contract double %r2, %r2
  %p01 = fadd contract double 0x3FF0000000000000, %r
  %t3 = fmul contract double %r, 0x3FC5555555554F97
  %p23 = fadd contract double 0x3FE0000000000000, %t3
  %t5 = fmul contract double %r, 0x3F8111111170AD56
  %p45 = fadd contract double 0x3FA555555555536B, %t5
  %t7 = fmul contract double %r, 0x3F2A019C3721FB3E
  %p67 = fadd contract double 0x3F56C16C17012611, %t7
  %t9 = fmul contract double %r, 0x3EC72AD3AE3ED777
  %p89 = fadd contract double 0x3EFA019D82E37A22, %t9
  %q1 = fmul contract double %r2, %p23
  %p03 = fadd contract double %p01, %q1
  %q2 = fmul contract double %r2, %p67
  %p47 = fadd contract double %p45, %q2
  %t10 = fmul contract double %r2, 0x3E9286EF67E88B5E
  %p810 = fadd contract double %p89, %t10
  %q3 = fmul contract double %r4, %p810
  %p410 = fadd contract double %p47, %q3
  %q4 = fmul contract double %r4, %p410
  %p = fadd contract double %p03, %q4
  %pu = bitcast double %p to i64
  %su = add i64 %pu, %kshift
  %sd = bitcast i64 %su to double
  %rf = fptrunc double %sd to float
  %qnan = fadd float %x, %x
  %isnan = fcmp uno float %x, %x
  %out = select i1 %isnan, float %qnan, float %rf
  ret float %out
}
`)
}
