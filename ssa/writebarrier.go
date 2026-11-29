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
	"github.com/xgo-dev/llvm"
)

const (
	hgcWBEnabledGlobal  = "hgc_wb_enabled"
	hgcTLSStateGlobal   = "hgc_tls_state"
	hgcWBPtrFunc        = "llgo_hgc_wb_ptr"
	hgcWBPtrCheckedFunc = "llgo_hgc_wb_ptr_checked"
	hgcWBStructFunc     = "llgo_hgc_wb_struct"
	hgcWBClearFunc      = "llgo_hgc_wb_clear"
	hgcWBParkFunc       = "llgo_hgc_wb_park"
	hgcWBCritEnterFunc  = "llgo_hgc_wb_crit_enter"
	hgcWBCritExitFunc   = "llgo_hgc_wb_crit_exit"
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

func isLocalAllocaAddr(v llvm.Value) bool {
	for !v.IsNil() && !v.IsAInstruction().IsNil() {
		switch v.InstructionOpcode() {
		case llvm.Alloca:
			return true
		case llvm.GetElementPtr, llvm.BitCast:
			v = v.Operand(0)
		default:
			return false
		}
	}
	return false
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
	tlsGlobal, tlsTy := b.wbTLSStateAddr()

	oldDepth := llvm.CreateLoad(b.impl, i32, tlsGlobal)
	oldDepth.SetVolatile(true)
	oldDepth.SetAlignment(4)
	newDepth := b.impl.CreateAdd(oldDepth, llvm.ConstInt(i32, 1, false), "")
	enterStore := b.impl.CreateStore(newDepth, tlsGlobal)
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
	exitStore := b.impl.CreateStore(oldDepth, tlsGlobal)
	exitStore.SetVolatile(true)
	exitStore.SetAlignment(4)
	b.emitCompilerBarrier()

	pendPtr := llvm.CreateStructGEP(b.impl, tlsTy, tlsGlobal, 1)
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

// emitWBValue emits write-barrier calls for storing val into dst.
// When checked is true, it calls self-checking runtime entry points so no
// basic-block split is required (used when inserting before an existing
// terminator).
func (b Builder) emitWBValue(dst, val llvm.Value, sizeBytes uint64, checked bool) {
	vt := val.Type()
	ptrFunc := b.Pkg.wbPtrFunc
	if checked {
		ptrFunc = b.Pkg.wbPtrCheckedFunc
	}
	switch vt.TypeKind() {
	case llvm.PointerTypeKind:
		fn, fnTy := ptrFunc()
		b.impl.CreateCall(fnTy, fn, []llvm.Value{dst, val}, "")
		return
	case llvm.StructTypeKind:
		elems := vt.StructElementTypes()
		// Fast scalar-extraction path for small Go headers (string, slice,
		// interface, closure) and small flat structs: avoids any stack spill.
		if len(elems) <= 4 {
			flat := true
			for _, et := range elems {
				k := et.TypeKind()
				if k != llvm.PointerTypeKind && k != llvm.IntegerTypeKind &&
					k != llvm.FloatTypeKind && k != llvm.DoubleTypeKind {
					flat = false
					break
				}
			}
			if flat {
				fn, fnTy := ptrFunc()
				for i, et := range elems {
					if et.TypeKind() != llvm.PointerTypeKind {
						continue
					}
					fieldDst := dst
					if i != 0 {
						fieldDst = llvm.CreateStructGEP(b.impl, vt, dst, i)
					}
					fieldVal := b.impl.CreateExtractValue(val, i, "")
					b.impl.CreateCall(fnTy, fn, []llvm.Value{fieldDst, fieldVal}, "")
				}
				return
			}
		}
	}

	if sizeBytes == 0 {
		sizeBytes = b.Prog.td.TypeAllocSize(vt)
	}
	if sizeBytes == 0 {
		return
	}
	// General nested struct/array aggregate: spill val to an entry-hoisted slot
	// and run the bulk barrier (llgo_hgc_wb_struct self-checks hgc_wb_enabled).
	tmp := llvm.CreateAlloca(b.Func.entryAllocaBuilder(), vt)
	b.impl.CreateStore(val, tmp)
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
	sizeBytes := b.Prog.SizeOf(storageType)
	if !b.canSplitForWriteBarrier() {
		b.emitWriteBarrierNoSplit(func(sb Builder) {
			sb.emitWBValue(dst, storedVal, sizeBytes, true)
		}, doWrite)
		return
	}
	b.emitWriteBarrierProtected(func(sb Builder) {
		sb.emitWBValue(dst, storedVal, sizeBytes, false)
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
			fn, fnTy := sb.Pkg.wbPtrCheckedFunc()
			sb.impl.CreateCall(fnTy, fn, []llvm.Value{dst, ptrVal}, "")
		}, doWrite)
		return
	}
	b.emitWriteBarrierProtected(func(sb Builder) {
		fn, fnTy := sb.Pkg.wbPtrFunc()
		sb.impl.CreateCall(fnTy, fn, []llvm.Value{dst, ptrVal}, "")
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
	hasPtr := false
	for _, fld := range wrappedFlds {
		if llvmTypeHasPointers(fld.Type()) {
			hasPtr = true
			break
		}
	}
	if !hasPtr {
		doWrite(b)
		return
	}
	if !b.canSplitForWriteBarrier() {
		b.emitWriteBarrierNoSplit(func(sb Builder) {
			for i, fld := range wrappedFlds {
				if !llvmTypeHasPointers(fld.Type()) {
					continue
				}
				fieldDst := llvm.CreateStructGEP(sb.impl, t.ll, ptr, i)
				sb.emitWBValue(fieldDst, fld, 0, true)
			}
		}, doWrite)
		return
	}
	b.emitWriteBarrierProtected(func(sb Builder) {
		for i, fld := range wrappedFlds {
			if !llvmTypeHasPointers(fld.Type()) {
				continue
			}
			fieldDst := llvm.CreateStructGEP(sb.impl, t.ll, ptr, i)
			sb.emitWBValue(fieldDst, fld, 0, false)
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
