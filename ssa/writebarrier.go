/*
 * Copyright (c) 2026 The XGo Authors (xgo.dev). All rights reserved.
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

package ssa

import (
	"encoding/hex"
	"strings"

	"github.com/xgo-dev/llvm"
)

const (
	hgcWBEnabledGlobal        = "hgc_wb_enabled"
	hgcTLSStateGlobal         = "hgc_tls_state"
	hgcWBPtrFunc              = "llgo_hgc_wb_ptr"
	hgcWBPtrCheckedFunc       = "llgo_hgc_wb_ptr_checked"
	hgcWBClearPtrFunc         = "llgo_hgc_wb_clear_ptr"
	hgcWBClearPtrCheckedFunc  = "llgo_hgc_wb_clear_ptr_checked"
	hgcWBShadePtrFunc         = "llgo_hgc_wb_shade_ptr"
	hgcWBStructFunc           = "llgo_hgc_wb_struct"
	hgcWBStructBitmapFunc     = "llgo_hgc_wb_struct_bitmap"
	hgcWBClearFunc            = "llgo_hgc_wb_clear"
	hgcWBParkFunc             = "llgo_hgc_wb_park"
	hgcWBCritEnterFunc        = "llgo_hgc_wb_crit_enter"
	hgcWBCritExitFunc         = "llgo_hgc_wb_crit_exit"
	hgcMaxScalarWBFields      = 8
	hgcMaxInlineGCBitmapBytes = 65536
)

// EnableWriteBarrier controls compiler-inserted hybrid write barriers for
// concurrent garbage collection (-tags hybridgc).
func (p Program) EnableWriteBarrier(enable bool) {
	p.enableWriteBarrier = enable
}

// WriteBarrierEnabled reports whether concurrent GC write barriers are enabled.
func (p Program) WriteBarrierEnabled() bool {
	return p.enableWriteBarrier
}

func (p Package) wbEnabledGlobal() llvm.Value {
	g := p.mod.NamedGlobal(hgcWBEnabledGlobal)
	if g.IsNil() {
		g = llvm.AddGlobal(p.mod, p.Prog.tyInt32(), hgcWBEnabledGlobal)
		g.SetLinkage(llvm.ExternalLinkage)
		g.SetAlignment(4)
	}
	return g
}

func (p Package) wbTLSStateGlobal() (llvm.Value, llvm.Type) {
	i32 := p.Prog.tyInt32()
	ty := p.Prog.ctx.StructType([]llvm.Type{i32, i32}, false)
	g := p.mod.NamedGlobal(hgcTLSStateGlobal)
	if g.IsNil() {
		g = llvm.AddGlobal(p.mod, ty, hgcTLSStateGlobal)
		g.SetLinkage(llvm.ExternalLinkage)
		g.SetThreadLocal(true)
		g.SetAlignment(4)
	}
	return g, ty
}

func (p Package) wbVoidFunc(name string) (llvm.Value, llvm.Type) {
	fnTy := llvm.FunctionType(p.Prog.Void().ll, nil, false)
	fn := p.mod.NamedFunction(name)
	if fn.IsNil() {
		fn = llvm.AddFunction(p.mod, name, fnTy)
		fn.SetLinkage(llvm.ExternalLinkage)
	}
	return fn, fnTy
}

func (p Package) wbOnePtrFunc(name string) (llvm.Value, llvm.Type) {
	ptrTy := p.Prog.tyVoidPtr()
	fnTy := llvm.FunctionType(p.Prog.Void().ll, []llvm.Type{ptrTy}, false)
	fn := p.mod.NamedFunction(name)
	if fn.IsNil() {
		fn = llvm.AddFunction(p.mod, name, fnTy)
		fn.SetLinkage(llvm.ExternalLinkage)
	}
	return fn, fnTy
}

func (p Package) wbParkFunc() (llvm.Value, llvm.Type) {
	return p.wbVoidFunc(hgcWBParkFunc)
}

func (p Package) wbCritEnterFunc() (llvm.Value, llvm.Type) {
	return p.wbVoidFunc(hgcWBCritEnterFunc)
}

func (p Package) wbCritExitFunc() (llvm.Value, llvm.Type) {
	return p.wbVoidFunc(hgcWBCritExitFunc)
}

func (p Package) wbPtrFunc() (llvm.Value, llvm.Type) {
	ptrTy := p.Prog.tyVoidPtr()
	fnTy := llvm.FunctionType(p.Prog.Void().ll, []llvm.Type{ptrTy, ptrTy}, false)
	fn := p.mod.NamedFunction(hgcWBPtrFunc)
	if fn.IsNil() {
		fn = llvm.AddFunction(p.mod, hgcWBPtrFunc, fnTy)
		fn.SetLinkage(llvm.ExternalLinkage)
	}
	return fn, fnTy
}

func (p Package) wbPtrCheckedFunc() (llvm.Value, llvm.Type) {
	ptrTy := p.Prog.tyVoidPtr()
	fnTy := llvm.FunctionType(p.Prog.Void().ll, []llvm.Type{ptrTy, ptrTy}, false)
	fn := p.mod.NamedFunction(hgcWBPtrCheckedFunc)
	if fn.IsNil() {
		fn = llvm.AddFunction(p.mod, hgcWBPtrCheckedFunc, fnTy)
		fn.SetLinkage(llvm.ExternalLinkage)
	}
	return fn, fnTy
}

func (p Package) wbClearPtrFunc() (llvm.Value, llvm.Type) {
	return p.wbOnePtrFunc(hgcWBClearPtrFunc)
}

func (p Package) wbClearPtrCheckedFunc() (llvm.Value, llvm.Type) {
	return p.wbOnePtrFunc(hgcWBClearPtrCheckedFunc)
}

func (p Package) wbShadePtrFunc() (llvm.Value, llvm.Type) {
	return p.wbOnePtrFunc(hgcWBShadePtrFunc)
}

func (p Package) wbStructFunc() (llvm.Value, llvm.Type) {
	ptrTy := p.Prog.tyVoidPtr()
	sizeTy := p.Prog.Uintptr().ll
	fnTy := llvm.FunctionType(p.Prog.Void().ll, []llvm.Type{ptrTy, ptrTy, sizeTy}, false)
	fn := p.mod.NamedFunction(hgcWBStructFunc)
	if fn.IsNil() {
		fn = llvm.AddFunction(p.mod, hgcWBStructFunc, fnTy)
		fn.SetLinkage(llvm.ExternalLinkage)
	}
	return fn, fnTy
}

func (p Package) wbStructBitmapFunc() (llvm.Value, llvm.Type) {
	ptrTy := p.Prog.tyVoidPtr()
	sizeTy := p.Prog.Uintptr().ll
	fnTy := llvm.FunctionType(p.Prog.Void().ll, []llvm.Type{ptrTy, ptrTy, ptrTy, sizeTy}, false)
	fn := p.mod.NamedFunction(hgcWBStructBitmapFunc)
	if fn.IsNil() {
		fn = llvm.AddFunction(p.mod, hgcWBStructBitmapFunc, fnTy)
		fn.SetLinkage(llvm.ExternalLinkage)
	}
	return fn, fnTy
}

// gcBitmapGlobal returns a deduplicated module-private constant byte-array
// global holding a 1-bit-per-word pointer bitmap.
func (p Package) gcBitmapGlobal(mask []byte) llvm.Value {
	name := "__llgo_gcdata_" + hex.EncodeToString(mask)
	if g := p.mod.NamedGlobal(name); !g.IsNil() {
		return g
	}
	i8 := p.Prog.tyInt8()
	vals := make([]llvm.Value, len(mask))
	for i, b := range mask {
		vals[i] = llvm.ConstInt(i8, uint64(b), false)
	}
	arr := llvm.ConstArray(i8, vals)
	g := llvm.AddGlobal(p.mod, arr.Type(), name)
	g.SetInitializer(arr)
	g.SetGlobalConstant(true)
	g.SetUnnamedAddr(true)
	g.SetLinkage(llvm.PrivateLinkage)
	g.SetAlignment(1)
	return g
}

func stripPtrCastsAndGEPs(v llvm.Value) llvm.Value {
	for !v.IsNil() && !v.IsAInstruction().IsNil() {
		switch v.InstructionOpcode() {
		case llvm.GetElementPtr, llvm.BitCast:
			v = v.Operand(0)
		default:
			return v
		}
	}
	return v
}

func isLocalAllocaAddr(v llvm.Value) bool {
	base := stripPtrCastsAndGEPs(v)
	return !base.IsNil() && !base.IsAInstruction().IsNil() && base.InstructionOpcode() == llvm.Alloca
}

func isZeroedHybridAllocCall(v llvm.Value) bool {
	if v.IsNil() {
		return false
	}
	call := v.IsACallInst()
	if call.IsNil() {
		return false
	}
	fn := call.CalledValue().IsAFunction()
	if fn.IsNil() {
		return false
	}
	switch fn.Name() {
	case "github.com/xgo-dev/llgo/runtime/internal/runtime.AllocZ",
		"github.com/xgo-dev/llgo/runtime/internal/runtime.AllocU",
		"github.com/xgo-dev/llgo/runtime/internal/runtime.AllocTypedZ",
		"github.com/xgo-dev/llgo/runtime/internal/runtime.AllocBitmapZ",
		"github.com/xgo-dev/llgo/runtime/internal/runtime.AllocZAligned",
		"github.com/xgo-dev/llgo/runtime/internal/runtime.AllocUAligned":
		if call.ArgOperandsCount() < 1 {
			return false
		}
		sz := call.Operand(0).IsAConstantInt()
		return !sz.IsNil() && sz.ZExtValue() > 0
	default:
		return false
	}
}

// isNonHeapConst reports whether v is a compile-time constant that cannot
// contain any GC-managed heap pointer (nil, undef, scalar constants, static
// globals/functions/string literals, or constant aggregates thereof).
func isNonHeapConst(v llvm.Value) bool {
	return isNonHeapConstDepth(v, 0)
}

func isNonHeapConstDepth(v llvm.Value, depth int) bool {
	if v.IsNil() || depth > 8 || v.IsAConstant().IsNil() {
		return false
	}
	if v.IsUndef() ||
		!v.IsAConstantPointerNull().IsNil() ||
		!v.IsAConstantAggregateZero().IsNil() ||
		!v.IsAConstantInt().IsNil() ||
		!v.IsAConstantFP().IsNil() ||
		!v.IsAGlobalValue().IsNil() {
		return true
	}
	if !v.IsAConstantExpr().IsNil() {
		switch v.Opcode() {
		case llvm.GetElementPtr, llvm.BitCast:
			return isNonHeapConstDepth(v.Operand(0), depth+1)
		default:
			return false
		}
	}
	if !v.IsAConstantStruct().IsNil() || !v.IsAConstantArray().IsNil() {
		n := v.OperandsCount()
		if n > 64 {
			return false
		}
		for i := 0; i < n; i++ {
			if !isNonHeapConstDepth(v.Operand(i), depth+1) {
				return false
			}
		}
		return true
	}
	// ConstantDataArray / ConstantDataVector (e.g. byte arrays of string data)
	// have no pointer elements.
	if !llvmTypeHasPointers(v.Type()) {
		return true
	}
	return false
}

func isBenignFreshAllocCall(call llvm.Value, base llvm.Value) bool {
	fn := call.CalledValue().IsAFunction()
	if fn.IsNil() {
		return false
	}
	name := fn.Name()
	if strings.HasPrefix(name, "llvm.dbg.") ||
		strings.HasPrefix(name, "llvm.lifetime.") ||
		strings.HasPrefix(name, "llvm.assume") ||
		strings.HasPrefix(name, "llvm.expect") ||
		strings.HasPrefix(name, "llvm.threadlocal.address") {
		return true
	}
	// A zero-byte llvm.memset on base keeps every byte of base zeroed.
	if strings.HasPrefix(name, "llvm.memset.") && call.ArgOperandsCount() >= 2 {
		if stripPtrCastsAndGEPs(call.Operand(0)) == base {
			fill := call.Operand(1).IsAConstantInt()
			if !fill.IsNil() && fill.ZExtValue() == 0 {
				return true
			}
		}
	}
	return false
}

// isFreshZeroedAlloc proves that dst points into a freshly zero-allocated heap
// object created in curBlock that has neither escaped nor had any heap pointer
// stored into it prior to the current insertion point. Under this invariant,
// every pointer slot inside dst is guaranteed to hold nil (so Yuasa deletion
// barriers are mathematically a no-op).
func isFreshZeroedAlloc(dst llvm.Value, curBlock llvm.BasicBlock) bool {
	if dst.IsNil() || curBlock.IsNil() {
		return false
	}
	base := stripPtrCastsAndGEPs(dst)
	if !isZeroedHybridAllocCall(base) {
		return false
	}
	if base.InstructionParent() != curBlock {
		return false
	}
	for inst := llvm.NextInstruction(base); !inst.IsNil(); inst = llvm.NextInstruction(inst) {
		switch inst.InstructionOpcode() {
		case llvm.Store:
			// Every intervening store must target base itself (so base cannot
			// escape to memory) and must not write any heap pointer.
			if stripPtrCastsAndGEPs(inst.Operand(1)) != base {
				return false
			}
			val := inst.Operand(0)
			if llvmTypeHasPointers(val.Type()) && !isNonHeapConst(val) {
				return false
			}
		case llvm.Call:
			if !isBenignFreshAllocCall(inst, base) {
				return false
			}
		case llvm.Alloca, llvm.Load, llvm.GetElementPtr, llvm.BitCast,
			llvm.Trunc, llvm.ZExt, llvm.SExt, llvm.FPToUI, llvm.FPToSI,
			llvm.UIToFP, llvm.SIToFP, llvm.FPTrunc, llvm.FPExt,
			llvm.Add, llvm.FAdd, llvm.Sub, llvm.FSub, llvm.Mul, llvm.FMul,
			llvm.UDiv, llvm.SDiv, llvm.FDiv, llvm.URem, llvm.SRem, llvm.FRem,
			llvm.Shl, llvm.LShr, llvm.AShr, llvm.And, llvm.Or, llvm.Xor,
			llvm.ICmp, llvm.FCmp, llvm.Select,
			llvm.ExtractValue, llvm.InsertValue,
			llvm.ExtractElement, llvm.InsertElement, llvm.ShuffleVector:
			// Pure/read-only instruction cannot write or escape base.
		default:
			return false
		}
	}
	return true
}

func llvmTypeHasPointers(t llvm.Type) bool {
	if t.IsNil() {
		return false
	}
	switch t.TypeKind() {
	case llvm.PointerTypeKind:
		return true
	case llvm.StructTypeKind:
		for _, elem := range t.StructElementTypes() {
			if llvmTypeHasPointers(elem) {
				return true
			}
		}
		return false
	case llvm.ArrayTypeKind:
		return t.ArrayLength() > 0 && llvmTypeHasPointers(t.ElementType())
	default:
		return false
	}
}

func (b Builder) canSplitForWriteBarrier() bool {
	if b.Func == nil || b.blk == nil {
		return false
	}
	cur := b.impl.GetInsertBlock()
	if cur.IsNil() || b.blk.last != cur {
		return false
	}
	// Do not split blocks that already end with a terminator (e.g. BeforeLast
	// insertions while materializing Phi incoming values or AtStart/afterInit):
	// splitting them would change predecessor identities for earlier PHIs.
	return !isTerminatorInst(cur.LastInstruction())
}

func (b Builder) emitCompilerBarrier() {
	fnTy := llvm.FunctionType(b.Prog.Void().ll, nil, false)
	asm := llvm.InlineAsm(fnTy, "", "~{memory}", true, false, llvm.InlineAsmDialectATT, false)
	b.impl.CreateCall(fnTy, asm, nil, "")
}

// wbTLSStateAddr materializes the current thread's @hgc_tls_state address once
// via @llvm.threadlocal.address so enter/exit blocks reuse a single SSA pointer
// and LLVM GVN/CSE can share it across dominating write barriers in a function.
func (b Builder) wbTLSStateAddr() (llvm.Value, llvm.Type) {
	tlsGlobal, tlsTy := b.Pkg.wbTLSStateGlobal()
	if id := llvm.LookupIntrinsicID("llvm.threadlocal.address"); id != 0 {
		addr := b.impl.CreateIntrinsic(b.Prog.tyVoidPtr(), id, []llvm.Value{tlsGlobal}, "")
		return addr, tlsTy
	}
	return tlsGlobal, tlsTy
}

// emitWriteBarrierProtected wraps the entire [check hgc_wb_enabled -> optional
// barrier -> actual write] sequence inside a per-thread non-preemptible
// critical region (hgc_tls_state.crit_depth) bounded by zero-instruction
// compiler memory barriers. Async SIGURG defers suspension while crit_depth > 0
// and sets hgc_tls_state.sig_pending, which is honored immediately after the
// write completes.
func (b Builder) emitWriteBarrierProtected(slowBody func(Builder), doWrite func(Builder)) {
	prog := b.Prog
	i32 := prog.tyInt32()
	tlsPtr, tlsTy := b.wbTLSStateAddr()

	oldDepth := llvm.CreateLoad(b.impl, i32, tlsPtr)
	oldDepth.SetVolatile(true)
	oldDepth.SetAlignment(4)
	newDepth := b.impl.CreateAdd(oldDepth, llvm.ConstInt(i32, 1, false), "")
	enterStore := b.impl.CreateStore(newDepth, tlsPtr)
	enterStore.SetVolatile(true)
	enterStore.SetAlignment(4)
	b.emitCompilerBarrier()

	wbFlag := b.Pkg.wbEnabledGlobal()
	load := llvm.CreateLoad(b.impl, i32, wbFlag)
	load.SetOrdering(llvm.AtomicOrderingMonotonic)
	load.SetAlignment(4)
	active := llvm.CreateICmp(b.impl, llvm.IntNE, load, llvm.ConstNull(i32))
	active = b.impl.CreateIntrinsic(prog.Bool().ll, llvm.LookupIntrinsicID("llvm.expect"), []llvm.Value{
		active, prog.BoolVal(false).impl,
	}, "")

	cur := b.impl.GetInsertBlock()
	blks := b.Func.MakeBlocks(4)
	blks[0].first.MoveAfter(cur)
	blks[1].first.MoveAfter(blks[0].first)
	blks[2].first.MoveAfter(blks[1].first)
	blks[3].first.MoveAfter(blks[2].first)
	b.If(Expr{active, prog.Bool()}, blks[0], blks[1])

	b.SetBlockEx(blks[0], AtEnd, false)
	slowBody(b)
	b.Jump(blks[1])

	b.SetBlockEx(blks[1], AtEnd, false)
	doWrite(b)
	b.emitCompilerBarrier()
	exitStore := b.impl.CreateStore(oldDepth, tlsPtr)
	exitStore.SetVolatile(true)
	exitStore.SetAlignment(4)
	b.emitCompilerBarrier()

	pendPtr := llvm.CreateStructGEP(b.impl, tlsTy, tlsPtr, 1)
	pend := llvm.CreateLoad(b.impl, i32, pendPtr)
	pend.SetVolatile(true)
	pend.SetAlignment(4)
	needPark := llvm.CreateICmp(b.impl, llvm.IntNE, pend, llvm.ConstNull(i32))
	needPark = b.impl.CreateIntrinsic(prog.Bool().ll, llvm.LookupIntrinsicID("llvm.expect"), []llvm.Value{
		needPark, prog.BoolVal(false).impl,
	}, "")
	b.If(Expr{needPark, prog.Bool()}, blks[2], blks[3])

	b.SetBlockEx(blks[2], AtEnd, false)
	parkFn, parkTy := b.Pkg.wbParkFunc()
	b.impl.CreateCall(parkTy, parkFn, nil, "")
	b.Jump(blks[3])

	b.SetBlockEx(blks[3], AtEnd, false)
	b.blk.last = blks[3].last
}

// emitWriteBarrierNoSplit protects [checked barrier -> actual write] without
// splitting the current basic block (used when inserting before an existing
// terminator).
func (b Builder) emitWriteBarrierNoSplit(checkedSlowBody func(Builder), doWrite func(Builder)) {
	enterFn, enterTy := b.Pkg.wbCritEnterFunc()
	b.impl.CreateCall(enterTy, enterFn, nil, "")
	checkedSlowBody(b)
	doWrite(b)
	exitFn, exitTy := b.Pkg.wbCritExitFunc()
	b.impl.CreateCall(exitTy, exitFn, nil, "")
}

type wbPtrFieldPath struct {
	indices []int
}

// collectPointerFieldPaths walks nested LLVM structs and fixed-size arrays to
// collect exact index paths to pointer leaf fields. Returns ok=false if the
// total number of pointer leaves exceeds maxPtrs.
func collectPointerFieldPaths(t llvm.Type, prefix []int, maxPtrs int, out *[]wbPtrFieldPath) bool {
	if t.IsNil() {
		return true
	}
	switch t.TypeKind() {
	case llvm.PointerTypeKind:
		if len(*out) >= maxPtrs {
			return false
		}
		path := make([]int, len(prefix))
		copy(path, prefix)
		*out = append(*out, wbPtrFieldPath{indices: path})
		return true
	case llvm.StructTypeKind:
		elems := t.StructElementTypes()
		for i, et := range elems {
			if !llvmTypeHasPointers(et) {
				continue
			}
			if !collectPointerFieldPaths(et, append(prefix, i), maxPtrs, out) {
				return false
			}
		}
		return true
	case llvm.ArrayTypeKind:
		n := t.ArrayLength()
		et := t.ElementType()
		if n == 0 || !llvmTypeHasPointers(et) {
			return true
		}
		for i := 0; i < n; i++ {
			if !collectPointerFieldPaths(et, append(prefix, i), maxPtrs, out) {
				return false
			}
		}
		return true
	default:
		return true
	}
}

func (b Builder) gepForPath(vt llvm.Type, dst llvm.Value, indices []int) llvm.Value {
	if len(indices) == 0 {
		return dst
	}
	i32 := b.Prog.tyInt32()
	gepIdx := make([]llvm.Value, len(indices)+1)
	gepIdx[0] = llvm.ConstInt(i32, 0, false)
	for i, idx := range indices {
		gepIdx[i+1] = llvm.ConstInt(i32, uint64(idx), false)
	}
	return llvm.CreateInBoundsGEP(b.impl, vt, dst, gepIdx)
}

func (b Builder) extractForPath(val llvm.Value, indices []int) llvm.Value {
	cur := val
	for _, idx := range indices {
		cur = b.impl.CreateExtractValue(cur, idx, "")
	}
	return cur
}

// llvmTypePointerBitmap computes a 1-bit-per-word pointer bitmap for an LLVM
// aggregate type using target data layout offsets.
func (p Program) llvmTypePointerBitmap(t llvm.Type) (ptrBytes uint64, mask []byte, ok bool) {
	ptrSize := uint64(p.GoWordSize())
	totalSize := p.td.TypeAllocSize(t)
	if totalSize == 0 || totalSize > hgcMaxInlineGCBitmapBytes {
		return 0, nil, false
	}
	nwords := (totalSize + ptrSize - 1) / ptrSize
	buf := make([]byte, (nwords+7)/8)
	var maxWord uint64
	hasPtr := false
	var walk func(cur llvm.Type, baseOff uint64) bool
	walk = func(cur llvm.Type, baseOff uint64) bool {
		switch cur.TypeKind() {
		case llvm.PointerTypeKind:
			if baseOff%ptrSize != 0 {
				return false
			}
			w := baseOff / ptrSize
			buf[w>>3] |= 1 << (w & 7)
			if !hasPtr || w > maxWord {
				maxWord = w
				hasPtr = true
			}
			return true
		case llvm.StructTypeKind:
			elems := cur.StructElementTypes()
			for i, et := range elems {
				if !llvmTypeHasPointers(et) {
					continue
				}
				if !walk(et, baseOff+p.td.ElementOffset(cur, i)) {
					return false
				}
			}
			return true
		case llvm.ArrayTypeKind:
			n := cur.ArrayLength()
			et := cur.ElementType()
			if n == 0 || !llvmTypeHasPointers(et) {
				return true
			}
			stride := p.td.TypeAllocSize(et)
			for i := 0; i < n; i++ {
				if !walk(et, baseOff+uint64(i)*stride) {
					return false
				}
			}
			return true
		default:
			return true
		}
	}
	if !walk(t, 0) || !hasPtr {
		return 0, nil, false
	}
	ptrWords := maxWord + 1
	maskLen := (ptrWords + 7) / 8
	return ptrWords * ptrSize, buf[:maskLen], true
}

func (b Builder) emitWBPtrSlot(dst, val llvm.Value, checked, freshZero bool) {
	nonHeap := isNonHeapConst(val)
	if freshZero {
		if nonHeap {
			return
		}
		fn, fnTy := b.Pkg.wbShadePtrFunc()
		b.impl.CreateCall(fnTy, fn, []llvm.Value{val}, "")
		return
	}
	if nonHeap {
		var fn llvm.Value
		var fnTy llvm.Type
		if checked {
			fn, fnTy = b.Pkg.wbClearPtrCheckedFunc()
		} else {
			fn, fnTy = b.Pkg.wbClearPtrFunc()
		}
		b.impl.CreateCall(fnTy, fn, []llvm.Value{dst}, "")
		return
	}
	var fn llvm.Value
	var fnTy llvm.Type
	if checked {
		fn, fnTy = b.Pkg.wbPtrCheckedFunc()
	} else {
		fn, fnTy = b.Pkg.wbPtrFunc()
	}
	b.impl.CreateCall(fnTy, fn, []llvm.Value{dst, val}, "")
}

// emitWBValue emits write-barrier calls for storing val into dst.
// When checked is true, it calls self-checking runtime entry points so no
// basic-block split is required (used when inserting before an existing
// terminator). When freshZero is true, *dst is proven to contain no heap
// pointers, so only Dijkstra shading of non-constant pointer fields is needed.
func (b Builder) emitWBValue(dst, val llvm.Value, sizeBytes uint64, checked, freshZero bool) {
	vt := val.Type()
	if vt.TypeKind() == llvm.PointerTypeKind {
		b.emitWBPtrSlot(dst, val, checked, freshZero)
		return
	}

	// Recursive scalar-extraction path for structs and fixed arrays with up to
	// hgcMaxScalarWBFields pointer leaves (covers string, slice, interface,
	// closure, and nested structs with zero stack spill and zero non-pointer
	// word scanning).
	var paths []wbPtrFieldPath
	if collectPointerFieldPaths(vt, nil, hgcMaxScalarWBFields, &paths) {
		for _, p := range paths {
			fieldVal := b.extractForPath(val, p.indices)
			if freshZero && isNonHeapConst(fieldVal) {
				continue
			}
			var fieldDst llvm.Value
			if !freshZero {
				fieldDst = b.gepForPath(vt, dst, p.indices)
			}
			b.emitWBPtrSlot(fieldDst, fieldVal, checked, freshZero)
		}
		return
	}

	if sizeBytes == 0 {
		sizeBytes = b.Prog.td.TypeAllocSize(vt)
	}
	if sizeBytes == 0 {
		return
	}
	// Large aggregate (> 8 pointer leaves): spill val to an entry-hoisted slot
	// and run a sparse bitmap bulk barrier so non-pointer fields are never
	// buffered or scanned.
	tmp := llvm.CreateAlloca(b.Func.entryAllocaBuilder(), vt)
	b.impl.CreateStore(val, tmp)
	if ptrBytes, mask, ok := b.Prog.llvmTypePointerBitmap(vt); ok && len(mask) > 0 {
		gcdata := b.Pkg.gcBitmapGlobal(mask)
		fn, fnTy := b.Pkg.wbStructBitmapFunc()
		ptrBytesVal := b.Prog.IntVal(ptrBytes, b.Prog.Uintptr()).impl
		b.impl.CreateCall(fnTy, fn, []llvm.Value{dst, tmp, gcdata, ptrBytesVal}, "")
		return
	}
	fn, fnTy := b.Pkg.wbStructFunc()
	sizeVal := b.Prog.IntVal(sizeBytes, b.Prog.Uintptr()).impl
	b.impl.CreateCall(fnTy, fn, []llvm.Value{dst, tmp, sizeVal}, "")
}

func (b Builder) emitStoreWithWriteBarrier(dst llvm.Value, storageType Type, storedVal llvm.Value, doWrite func(Builder)) {
	if !b.Prog.WriteBarrierEnabled() || b.Func == nil || b.blk == nil ||
		dst.IsNull() || isLocalAllocaAddr(dst) || !llvmTypeHasPointers(storedVal.Type()) {
		doWrite(b)
		return
	}
	cur := b.impl.GetInsertBlock()
	canSplit := b.canSplitForWriteBarrier()
	freshZero := canSplit && isFreshZeroedAlloc(dst, cur)
	if freshZero && isNonHeapConst(storedVal) {
		// Storing nil / static globals / function pointers into a freshly
		// zeroed object is a proven no-op for both Yuasa and Dijkstra barriers.
		doWrite(b)
		return
	}
	sizeBytes := b.Prog.SizeOf(storageType)
	if !canSplit {
		b.emitWriteBarrierNoSplit(func(sb Builder) {
			sb.emitWBValue(dst, storedVal, sizeBytes, true, freshZero)
		}, doWrite)
		return
	}
	b.emitWriteBarrierProtected(func(sb Builder) {
		sb.emitWBValue(dst, storedVal, sizeBytes, false, freshZero)
	}, doWrite)
}

func (b Builder) emitAtomicPtrWithWriteBarrier(dst llvm.Value, storageType Type, newVal llvm.Value, doWrite func(Builder)) {
	if !b.Prog.WriteBarrierEnabled() || b.Func == nil || b.blk == nil ||
		dst.IsNull() || isLocalAllocaAddr(dst) ||
		(newVal.Type().TypeKind() != llvm.PointerTypeKind && !b.Prog.abi.HasPointers(storageType.RawType())) {
		doWrite(b)
		return
	}
	ptrVal := newVal
	if ptrVal.Type().TypeKind() != llvm.PointerTypeKind {
		ptrVal = b.impl.CreateIntToPtr(ptrVal, b.Prog.tyVoidPtr(), "")
	}
	if !b.canSplitForWriteBarrier() {
		b.emitWriteBarrierNoSplit(func(sb Builder) {
			sb.emitWBPtrSlot(dst, ptrVal, true, false)
		}, doWrite)
		return
	}
	b.emitWriteBarrierProtected(func(sb Builder) {
		sb.emitWBPtrSlot(dst, ptrVal, false, false)
	}, doWrite)
}

func (b Builder) emitBulkWithWriteBarrier(dst, src, byteLen llvm.Value, doWrite func(Builder)) {
	if !b.Prog.WriteBarrierEnabled() || b.Func == nil || b.blk == nil {
		doWrite(b)
		return
	}
	if !b.canSplitForWriteBarrier() {
		b.emitWriteBarrierNoSplit(func(sb Builder) {
			fn, fnTy := sb.Pkg.wbStructFunc()
			sb.impl.CreateCall(fnTy, fn, []llvm.Value{dst, src, byteLen}, "")
		}, doWrite)
		return
	}
	b.emitWriteBarrierProtected(func(sb Builder) {
		fn, fnTy := sb.Pkg.wbStructFunc()
		sb.impl.CreateCall(fnTy, fn, []llvm.Value{dst, src, byteLen}, "")
	}, doWrite)
}

func (b Builder) emitAggregateInitWithWriteBarrier(ptr llvm.Value, t Type, wrappedFlds []llvm.Value, doWrite func(Builder)) {
	if !b.Prog.WriteBarrierEnabled() || b.Func == nil || b.blk == nil ||
		ptr.IsNull() || isLocalAllocaAddr(ptr) {
		doWrite(b)
		return
	}
	cur := b.impl.GetInsertBlock()
	canSplit := b.canSplitForWriteBarrier()
	freshZero := canSplit && isFreshZeroedAlloc(ptr, cur)
	needWB := false
	for _, fld := range wrappedFlds {
		if !llvmTypeHasPointers(fld.Type()) {
			continue
		}
		if freshZero && isNonHeapConst(fld) {
			continue
		}
		needWB = true
		break
	}
	if !needWB {
		doWrite(b)
		return
	}
	if !canSplit {
		b.emitWriteBarrierNoSplit(func(sb Builder) {
			for i, fld := range wrappedFlds {
				if !llvmTypeHasPointers(fld.Type()) || (freshZero && isNonHeapConst(fld)) {
					continue
				}
				fieldDst := llvm.CreateStructGEP(sb.impl, t.ll, ptr, i)
				sb.emitWBValue(fieldDst, fld, 0, true, freshZero)
			}
		}, doWrite)
		return
	}
	b.emitWriteBarrierProtected(func(sb Builder) {
		for i, fld := range wrappedFlds {
			if !llvmTypeHasPointers(fld.Type()) || (freshZero && isNonHeapConst(fld)) {
				continue
			}
			fieldDst := llvm.CreateStructGEP(sb.impl, t.ll, ptr, i)
			sb.emitWBValue(fieldDst, fld, 0, false, freshZero)
		}
	}, doWrite)
}

// llvmTypePtrBytes computes the exact pointer prefix byte length of a physical
// LLVM storage type using target DataLayout offsets (matching LLGo's 2-word
// closures, HostLayout/packed records, and exact field alignment). If any
// pointer field is not word-aligned, it falls back conservatively to totalSize.
func (p Program) llvmTypePtrBytes(t llvm.Type) uint64 {
	if t.IsNil() || !llvmTypeHasPointers(t) {
		return 0
	}
	ptrSize := uint64(p.GoWordSize())
	totalSize := p.td.TypeAllocSize(t)
	var maxEnd uint64
	var walk func(cur llvm.Type, baseOff uint64) bool
	walk = func(cur llvm.Type, baseOff uint64) bool {
		switch cur.TypeKind() {
		case llvm.PointerTypeKind:
			if baseOff%ptrSize != 0 {
				return false
			}
			if end := baseOff + ptrSize; end > maxEnd {
				maxEnd = end
			}
			return true
		case llvm.StructTypeKind:
			elems := cur.StructElementTypes()
			for i, et := range elems {
				if !llvmTypeHasPointers(et) {
					continue
				}
				if !walk(et, baseOff+p.td.ElementOffset(cur, i)) {
					return false
				}
			}
			return true
		case llvm.ArrayTypeKind:
			n := cur.ArrayLength()
			et := cur.ElementType()
			if n == 0 || !llvmTypeHasPointers(et) {
				return true
			}
			stride := p.td.TypeAllocSize(et)
			if !walk(et, baseOff+uint64(n-1)*stride) {
				return false
			}
			return true
		default:
			return true
		}
	}
	if !walk(t, 0) {
		return totalSize
	}
	return maxEnd
}

// llvmTypeAllocBitmap computes the exact 1-bit-per-word pointer bitmap for
// count contiguous elements of physical LLVM storage type elem using target
// DataLayout offsets. dense is true when every word in [0, ptrBytes) is a
// pointer word (so AllocTypedZ/AllocZ needs no separate bitmap global).
func (p Program) llvmTypeAllocBitmap(elem llvm.Type, count uint64) (ptrBytes uint64, mask []byte, dense bool) {
	if elem.IsNil() || count == 0 || !llvmTypeHasPointers(elem) {
		return 0, nil, true
	}
	target := elem
	if count > 1 {
		target = llvm.ArrayType(elem, int(count))
	}
	pb, buf, ok := p.llvmTypePointerBitmap(target)
	if !ok || pb == 0 || len(buf) == 0 {
		return p.llvmTypePtrBytes(target), nil, true
	}
	ptrSize := uint64(p.GoWordSize())
	ptrWords := pb / ptrSize
	isDense := true
	fullBytes := ptrWords >> 3
	for i := uint64(0); i < fullBytes; i++ {
		if buf[i] != 0xff {
			isDense = false
			break
		}
	}
	if isDense {
		if rem := ptrWords & 7; rem != 0 {
			want := byte((1 << rem) - 1)
			if buf[fullBytes] != want {
				isDense = false
			}
		}
	}
	return pb, buf, isDense
}
