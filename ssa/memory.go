/*
 * Copyright (c) 2024 The XGo Authors (xgo.dev). All rights reserved.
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
	"go/token"
	"go/types"

	llabi "github.com/xgo-dev/llgo/internal/abi"
	"github.com/xgo-dev/llvm"
)

// -----------------------------------------------------------------------------

func (b Builder) aggregateAllocU(t Type, flds ...llvm.Value) llvm.Value {
	prog := b.Prog
	size := prog.SizeOf(t)
	ptr := b.allocTyped(t, prog.IntVal(size, prog.Uintptr()), false).impl
	b.aggregateInit(ptr, t, flds...)
	return ptr
}

/* TODO(xsw): to be removed
func (b Builder) aggregateAlloca(t Type, flds ...llvm.Value) llvm.Value {
	prog := b.Prog
	size := prog.SizeOf(t)
	ptr := b.Alloca(prog.IntVal(size, prog.Uintptr())).impl
	b.aggregateInit(ptr, t, flds...)
	return ptr
}

func (b Builder) aggregateMalloc(t Type, flds ...llvm.Value) llvm.Value {
	prog := b.Prog
	size := prog.SizeOf(t)
	ptr := b.malloc(prog.IntVal(size, prog.Uintptr())).impl
	b.aggregateInit(ptr, t, flds...)
	return ptr
}
*/

// Aggregate constructs an aggregate value from Expr fields.
func (b Builder) Aggregate(t Type, flds ...Expr) Expr {
	vals := make([]llvm.Value, len(flds))
	for i, fld := range flds {
		vals[i] = fld.impl
	}
	return b.aggregateValue(t, vals...)
}

// aggregateValue yields the value of the aggregate X with the fields
func (b Builder) aggregateValue(t Type, flds ...llvm.Value) Expr {
	if t.kind == vkSIMD {
		stored := b.aggregateValue(b.Prog.rawType(t.RawType().Underlying()), flds...)
		return Expr{b.simdFromStorage(stored.impl, t), t}
	}
	agg := llvm.Undef(t.ll)
	for i, fld := range flds {
		agg = b.impl.CreateInsertValue(agg, b.wrapStructField(t, i, fld), i, "")
	}
	return Expr{agg, t}
}

func (b Builder) aggregateInit(ptr llvm.Value, t Type, flds ...llvm.Value) {
	for i, fld := range flds {
		fld = b.wrapStructField(t, i, fld)
		b.impl.CreateStore(fld, llvm.CreateStructGEP(b.impl, t.ll, ptr, i))
	}
}

func (b Builder) wrapStructField(t Type, index int, value llvm.Value) llvm.Value {
	if _, ok := simdTagIndex(t.RawType()); ok {
		return llvm.ConstNull(t.ll.StructElementTypes()[index])
	}
	if t.kind == vkTuple && t.ll.StructElementTypes()[index] == b.Prog.aggregateElementType(t, index).ll {
		return value
	}
	elem := t.ll.StructElementTypes()[index]
	layout, ok := b.Prog.structLayout(t)
	wrapped := ok && index < len(layout.wrapped) && layout.wrapped[index]
	physical := elem
	if wrapped {
		physical = elem.StructElementTypes()[0]
	}
	// The aggregate owns the physical slot. A native field view can still
	// occupy a widened Go pointer slot on Memory32.
	value = b.fitLLVMValue(value, b.Prog.aggregateElementType(t, index), physical)
	if !wrapped {
		return value
	}
	aggregate := llvm.Undef(elem)
	return b.impl.CreateInsertValue(aggregate, value, 0, "")
}

func (b Builder) unwrapStructField(t Type, index int, value llvm.Value) llvm.Value {
	if _, ok := simdTagIndex(t.RawType()); ok {
		return b.Prog.Zero(b.Prog.Field(t, index)).impl
	}
	layout, ok := b.Prog.structLayout(t)
	if ok && index < len(layout.wrapped) && layout.wrapped[index] {
		// LLVM instructions such as cmpxchg have a fixed native aggregate result
		// type even when the attached Go semantic type needs explicit padding.
		// Such an extracted value is already the field scalar and must not be
		// treated as the in-memory wrapper.
		if value.Type() == t.ll.StructElementTypes()[index] {
			value = b.impl.CreateExtractValue(value, 0, "")
		}
	}
	return b.fromStorageValue(b.Prog.aggregateElementType(t, index), value)
}

/*
func (b Builder) dupMalloc(v Expr) Expr {
	prog := b.Prog
	n := prog.SizeOf(v.Type)
	tptr := prog.Pointer(v.Type)
	ptr := b.malloc(prog.Val(uintptr(n))).impl
	b.Store(Expr{ptr, tptr}, v)
	return Expr{ptr, tptr}
}
*/

// -----------------------------------------------------------------------------

// The Alloc instruction reserves space for a variable of the given type,
// zero-initializes it, and yields its address.
//
// If heap is false, Alloc zero-initializes the same local variable in
// the call frame and returns its address; in this case the Alloc must
// be present in Function.Locals. We call this a "local" alloc.
//
// If heap is true, Alloc allocates a new zero-initialized variable
// each time the instruction is executed. We call this a "new" alloc.
//
// When Alloc is applied to a channel, map or slice type, it returns
// the address of an uninitialized (nil) reference of that kind; store
// the result of MakeSlice, MakeMap or MakeChan in that location to
// instantiate these types.
//
// Example printed form:
//
//	t0 = local int
//	t1 = new int
//
// Alloc allocates space for a variable of type elem.
func (b Builder) Alloc(elem Type, heap bool) (ret Expr) {
	return b.AllocEx(elem, heap, true)
}

// AllocEx allocates space for a variable of type elem with hoistToEntry control.
func (b Builder) AllocEx(elem Type, heap bool, hoistToEntry bool) Expr {
	return b.allocEx(elem, heap, hoistToEntry, false)
}

// AllocRecover places a local in the entry frame and zeroes it with a volatile
// operation at its declaration so recovery sees the initialized storage.
func (b Builder) AllocRecover(elem Type) Expr {
	return b.allocEx(elem, false, true, true)
}

func (b Builder) allocEx(elem Type, heap, hoistToEntry, volatile bool) (ret Expr) {
	dbgInstrf("Alloc %v, %v\n", elem.RawType(), heap)
	prog := b.Prog
	pkg := b.Pkg
	size := SizeOf(prog, elem)
	// The stack-variable gate shares the fixed-stack budget with make backing
	// arrays: an alloca larger than the goroutine stack itself would overflow
	// before any yield-point guard could run (see Program.stackVarBudget).
	if !heap && prog.SizeOf(elem) > prog.stackVarBudget(llabi.MaxStackVarSize) {
		heap = true
	}
	if heap {
		if prog.SizeOf(elem) == 0 {
			return pkg.moduleZeroSizedAlloc(elem)
		}
		ret = b.allocTyped(elem, size, true)
	} else {
		// Stack-local zero-sized variables keep a distinct alloca. Only heap
		// allocations and package globals use the shared module sentinel.
		// A local denotes one slot per call, even if its declaration is inside
		// a loop. Keep the reservation in the entry block and initialization at
		// the declaration, otherwise LLVM grows the stack on every iteration.
		// Reuse the function's cached alloca builder (its insertion point is
		// re-anchored at the entry block per call): allocating and disposing a
		// fresh builder on every Alloc turned large functions (e.g.
		// cmplxdivide.go's init, with thousands of locals) into a severe
		// compile-time regression (issue #2611).
		// When hoistToEntry is false (e.g. non-loop package initializers), emit
		// directly in the current block so LLVM's single-block alloca promotion
		// fast path can eliminate it without multi-block iterated dominance
		// frontier calculations.
		var alloca llvm.Value
		if !hoistToEntry {
			alloca = llvm.CreateAlloca(b.impl, prog.storageType(elem))
		} else {
			entryBuilder := b.Func.entryAllocaBuilder()
			alloca = llvm.CreateAlloca(entryBuilder, prog.storageType(elem))
		}
		prog.requireStorageAlignment(alloca, elem)
		ret = Expr{alloca, prog.VoidPtr()}
		b.memset(ret, prog.IntVal(0, prog.Byte()), size, prog.Val(volatile))
		b.registerStackRoots(alloca, elem)
	}
	ret.Type = prog.Pointer(elem)
	return
}

// AllocU allocates uninitialized space for n*sizeof(elem) bytes.
func (b Builder) AllocU(elem Type, n ...int64) (ret Expr) {
	prog := b.Prog
	size := SizeOf(prog, elem, n...)
	return Expr{b.allocTyped(elem, size, false).impl, prog.Pointer(elem)}
}

func (b Builder) allocTyped(elem Type, size Expr, zero bool) Expr {
	hasPointers := b.Prog.abi.HasPointers(elem.raw.Type)
	helper := "AllocAtomicU"
	if hasPointers {
		helper = "AllocU"
		if zero {
			helper = "AllocZ"
		}
	}
	var ret Expr
	alignment := b.Prog.AlignOf(elem)
	if alignment > uint64(b.Prog.GoWordSize()) {
		ret = b.InlineCall(b.Pkg.rtFunc(RuntimeSymbol(helper+"Aligned", "AllocUAligned", "AllocZAligned", "AllocAtomicUAligned")), size, b.Prog.IntVal(alignment, b.Prog.Uintptr()))
	} else {
		ret = b.InlineCall(b.Pkg.rtFunc(RuntimeSymbol(helper, "AllocU", "AllocZ", "AllocAtomicU")), size)
	}
	if zero && !hasPointers {
		// Keep initialization at the call site. LLVM can specialize a constant
		// size and eliminate stores overwritten by the object's initializer.
		ret = b.zeroinit(ret, size)
	}
	return ret
}

func (b Builder) allocUninited(size Expr) (ret Expr) {
	return b.InlineCall(b.Pkg.rtFunc("AllocU"), size)
}

// AllocZ allocates zero initialized space for n bytes.
func (b Builder) AllocZ(n Expr) (ret Expr) {
	return b.InlineCall(b.Pkg.rtFunc("AllocZ"), n)
}

// Alloca allocates uninitialized space for n bytes.
func (b Builder) Alloca(n Expr) (ret Expr) {
	dbgInstrf("Alloca %v\n", n.impl)
	prog := b.Prog
	telem := prog.tyInt8()
	ret.impl = llvm.CreateArrayAlloca(b.impl, telem, n.impl)
	ret.Type = prog.VoidPtr()
	return
}

func (b Builder) AllocaT(t Type) (ret Expr) {
	dbgInstrf("AllocaT %v\n", t.RawType())
	prog := b.Prog
	ret.impl = llvm.CreateAlloca(b.impl, prog.storageType(t))
	prog.requireStorageAlignment(ret.impl, t)
	ret.Type = prog.Pointer(t)
	b.registerStackRoots(ret.impl, t)
	return
}

/* TODO(xsw):
// AllocaU allocates uninitialized space for n*sizeof(elem) bytes.
func (b Builder) AllocaU(elem Type, n ...int64) (ret Expr) {
	prog := b.Prog
	size := SizeOf(prog, elem, n...)
	return Expr{b.Alloca(size).impl, prog.Pointer(elem)}
}
*/

// AllocaCStr allocates space for copy it from a Go string.
func (b Builder) AllocaCStr(gostr Expr) (ret Expr) {
	dbgInstrf("AllocaCStr %v\n", gostr.impl)
	n := b.StringLen(gostr)
	n1 := b.BinOp(token.ADD, n, b.Prog.Val(1))
	cstr := b.Alloca(n1)
	return b.InlineCall(b.Pkg.rtFunc("CStrCopy"), cstr, gostr)
}

// AllocCStr allocates space on the heap for copy it from a Go string.
func (b Builder) AllocCStr(gostr Expr) (ret Expr) {
	dbgInstrf("AllocCStr %v\n", gostr.impl)
	n := b.StringLen(gostr)
	n1 := b.BinOp(token.ADD, n, b.Prog.Val(1))
	cstr := b.allocUninited(n1)
	return b.InlineCall(b.Pkg.rtFunc("CStrCopy"), cstr, gostr)
}

// func allocaCStrs(strs []string, endWithNil bool) **int8
func (b Builder) AllocaCStrs(strs Expr, endWithNil bool) (cstrs Expr) {
	dbgInstrf("AllocaCStrs %v, %v\n", strs.impl, endWithNil)
	prog := b.Prog
	n := b.SliceLen(strs)
	n1 := n
	if endWithNil {
		n1 = b.BinOp(token.ADD, n, prog.Val(1))
	}
	tcstr := prog.CStr()
	cstrs = b.ArrayAlloca(tcstr, n1)
	b.Times(n, func(i Expr) {
		pstr := b.IndexAddr(strs, i)
		s := b.Load(pstr)
		b.Store(b.Advance(cstrs, i), b.AllocaCStr(s))
	})
	if endWithNil {
		b.Store(b.Advance(cstrs, n), prog.Nil(tcstr))
	}
	return
}

// -----------------------------------------------------------------------------

func (p Program) tyMalloc() *types.Signature {
	if p.mallocTy == nil {
		paramSize := types.NewParam(token.NoPos, nil, "", p.Uintptr().raw.Type)
		paramPtr := types.NewParam(token.NoPos, nil, "", p.VoidPtr().raw.Type)
		params := types.NewTuple(paramSize)
		results := types.NewTuple(paramPtr)
		p.mallocTy = types.NewSignatureType(nil, nil, nil, params, results, false)
	}
	return p.mallocTy
}

func (p Program) tyFree() *types.Signature {
	if p.freeTy == nil {
		paramPtr := types.NewParam(token.NoPos, nil, "", p.VoidPtr().raw.Type)
		params := types.NewTuple(paramPtr)
		p.freeTy = types.NewSignatureType(nil, nil, nil, params, nil, false)
	}
	return p.freeTy
}

func (p Program) tyMemsetInline() *types.Signature {
	if p.memsetInlineTy == nil {
		paramPtr := types.NewParam(token.NoPos, nil, "", p.VoidPtr().raw.Type)
		paramInt := types.NewParam(token.NoPos, nil, "", p.Byte().raw.Type)
		paramSize := types.NewParam(token.NoPos, nil, "", p.Uintptr().raw.Type)
		paramBool := types.NewParam(token.NoPos, nil, "", p.Bool().raw.Type)
		params := types.NewTuple(paramPtr, paramInt, paramSize, paramBool)
		p.memsetInlineTy = types.NewSignatureType(nil, nil, nil, params, nil, false)
	}
	return p.memsetInlineTy
}

func (b Builder) malloc(size Expr) Expr {
	fn := b.Pkg.cFunc("malloc", b.Prog.tyMalloc())
	return b.Call(fn, size)
}

func (b Builder) free(ptr Expr) Expr {
	fn := b.Pkg.cFunc("free", b.Prog.tyFree())
	return b.Call(fn, ptr)
}

// declare void @llvm.memset.inline.p0.p0i8.i32(ptr <dest>, i8 <val>, i32 <len>, i1 <isvolatile>)
// declare void @llvm.memset.inline.p0.p0.i64(ptr <dest>, i8 <val>, i64 <len>, i1 <isvolatile>)
func (b Builder) memset(ptr, val, len, isvolatile Expr) Expr {
	b.impl.CreateIntrinsic(b.Prog.Void().ll, llvm.LookupIntrinsicID("llvm.memset"), []llvm.Value{
		ptr.impl, val.impl, len.impl, isvolatile.impl,
	}, "")
	return ptr
}

// declare void @llvm.memmove.p0.p0.i32(ptr <dest>, ptr <src>, i32 <len>, i1 <isvolatile>)
// declare void @llvm.memmove.p0.p0.i64(ptr <dest>, ptr <src>, i64 <len>, i1 <isvolatile>)
func (b Builder) memmove(dst, src, length, isvolatile Expr) llvm.Value {
	return b.impl.CreateIntrinsic(b.Prog.Void().ll, llvm.LookupIntrinsicID("llvm.memmove"), []llvm.Value{
		dst.impl, src.impl, length.impl, isvolatile.impl,
	}, "")
}

func (b Builder) zeroinit(ptr, size Expr) Expr {
	return b.memset(ptr, b.Prog.IntVal(0, b.Prog.Byte()), size, b.Prog.Val(false))
}

// -----------------------------------------------------------------------------

// ArrayAlloca reserves space for an array of n elements of type telem.
func (b Builder) ArrayAlloca(telem Type, n Expr) (ret Expr) {
	dbgInstrf("ArrayAlloca %v, %v\n", telem.raw.Type, n.impl)
	ret.impl = llvm.CreateArrayAlloca(b.impl, b.Prog.storageType(telem), n.impl)
	b.Prog.requireStorageAlignment(ret.impl, telem)
	ret.Type = b.Prog.Pointer(telem)
	return
}

/* TODO(xsw):
// ArrayAlloc allocates zero initialized space for an array of n elements of type telem.
func (b Builder) ArrayAlloc(telem Type, n Expr) (ret Expr) {
	prog := b.Prog
	elemSize := SizeOf(prog, telem)
	size := b.BinOp(token.MUL, n, elemSize)
	ret.impl = b.AllocZ(size).impl
	ret.Type = prog.Pointer(telem)
	return
}
*/

// -----------------------------------------------------------------------------

// AtomicOp is an atomic operation.
type AtomicOp = llvm.AtomicRMWBinOp

const (
	OpXchg = llvm.AtomicRMWBinOpXchg
	OpAdd  = llvm.AtomicRMWBinOpAdd
	OpSub  = llvm.AtomicRMWBinOpSub
	OpAnd  = llvm.AtomicRMWBinOpAnd
	OpNand = llvm.AtomicRMWBinOpNand
	OpOr   = llvm.AtomicRMWBinOpOr
	OpXor  = llvm.AtomicRMWBinOpXor
	OpMax  = llvm.AtomicRMWBinOpMax
	OpMin  = llvm.AtomicRMWBinOpMin
	OpUMax = llvm.AtomicRMWBinOpUMax
	OpUMin = llvm.AtomicRMWBinOpUMin
)

// Atomic performs an atomic operation on the memory location pointed to by ptr.
func (b Builder) Atomic(op AtomicOp, ptr, val Expr) Expr {
	return b.AtomicWithOrdering(op, ptr, val, OrderingSeqConsistent)
}

// AtomicWithOrdering performs an atomic RMW operation with an explicit memory ordering.
func (b Builder) AtomicWithOrdering(op AtomicOp, ptr, val Expr, ordering AtomicOrdering) Expr {
	dbgInstrf("Atomic %v, %v, %v\n", op, ptr.impl, val.impl)
	storageType := b.Prog.Elem(ptr.Type)
	t := b.Prog.withoutNativeStorage(storageType)
	val = b.ChangeType(t, val)
	stored := b.toAtomicStorageValue(storageType, val.impl)
	ret := b.impl.CreateAtomicRMW(op, ptr.impl, stored, ordering, false)
	return Expr{b.fromAtomicStorageValue(storageType, ret), t}
}

// AtomicCmpXchg performs an atomic compare-and-swap operation on the memory location pointed to by ptr.
func (b Builder) AtomicCmpXchg(ptr, old, new Expr) Expr {
	dbgInstrf("AtomicCmpXchg %v, %v, %v\n", ptr.impl, old.impl, new.impl)
	prog := b.Prog
	storageType := prog.Elem(ptr.Type)
	t := prog.withoutNativeStorage(storageType)
	old = b.ChangeType(t, old)
	new = b.ChangeType(t, new)
	ret := b.impl.CreateAtomicCmpXchg(
		ptr.impl, b.toAtomicStorageValue(storageType, old.impl), b.toAtomicStorageValue(storageType, new.impl),
		llvm.AtomicOrderingSequentiallyConsistent, llvm.AtomicOrderingSequentiallyConsistent, false)
	resultType := prog.Struct(t, prog.Bool())
	if !prog.needsWidePointerStorage(storageType) && !prog.isNativeStorage(storageType) {
		return Expr{ret, resultType}
	}
	oldValue := b.fromAtomicStorageValue(storageType, b.impl.CreateExtractValue(ret, 0, ""))
	success := b.impl.CreateExtractValue(ret, 1, "")
	return b.aggregateValue(resultType, oldValue, success)
}

func (b Builder) AssertNilDeref(ptr Expr) {
	if ptr.impl.C == nil {
		return
	}
	if ptr.impl.IsConstant() && !ptr.impl.IsNull() {
		return
	}
	nilPtr := llvm.ConstNull(ptr.impl.Type())
	isNil := Expr{llvm.CreateICmp(b.impl, llvm.IntEQ, ptr.impl, nilPtr), b.Prog.Bool()}
	// Keep the successful path free of an opaque runtime call. In particular,
	// field-address checks may fold to false only after LLVM optimization;
	// calling AssertNilDeref(false) still forces spills across that call.
	blks := b.Func.MakeBlocks(2)
	b.If(isNil, blks[0], blks[1])
	b.SetBlockEx(blks[0], AtEnd, false)
	if b.PanicSite != nil {
		b.PanicSite(b)
	}
	b.Call(b.Pkg.rtFunc("AssertNilDeref"), b.Prog.BoolVal(true))
	if b.Prog.NeedsFramePointer() {
		// AssertNilDeref(true) never returns. A self-loop here, however, lets
		// LLVM infer noreturn for statically nil callers and place their
		// callers' return PCs at the next function entry. Keep a formal return
		// so those PCs stay inside the caller. Do not join the success block:
		// that would lose its non-nil fact and force spills around cold calls.
		// These undefined results are never observed; this is not a Go return
		// and must not dispatch defers or other source-level return handling.
		ret := b.Func.impl.GlobalValueType().ReturnType()
		if ret.TypeKind() == llvm.VoidTypeKind {
			b.impl.CreateRetVoid()
		} else {
			b.impl.CreateRet(llvm.Undef(ret))
		}
	} else {
		b.Jump(blks[0])
	}
	b.SetBlockEx(blks[1], AtEnd, false)
	b.blk.last = blks[1].last
}

func (b Builder) preserveNilCheckCondition() {
	if b.Func.Name() != PkgRuntime+".AssertNilDeref" || !b.Prog.NeedsFramePointer() {
		return
	}
	// Keep the runtime helper potentially returning even when LTO sees that
	// every caller passes true. A matching-register constraint preserves the
	// condition without instructions. Put the barrier in this one noinline
	// helper, not at every nil check: per-call barriers inhibit optimization
	// of otherwise pure callers and increase code size substantially.
	b.impl.SetInsertPointBefore(b.Func.impl.EntryBasicBlock().FirstInstruction())
	param := b.Func.Param(0)
	opaque := b.InlineAsmFull("", "=r,0", b.Prog.Bool(), []Expr{param})
	param.impl.ReplaceAllUsesWith(opaque.impl)
	// Replace the body's uses, not the barrier's own input.
	opaque.impl.SetOperand(0, param.impl)
}

func (b Builder) NilDerefCheck(ptr Expr) Expr {
	checked := b.Call(b.Pkg.rtFunc("AssertNilDerefPtr"), b.Convert(b.Prog.VoidPtr(), ptr))
	return b.Convert(ptr.Type, checked)
}

func (b Builder) assertStaticNilDeref(ptr Expr) {
	if ptr.impl.IsNull() {
		b.AssertNilDeref(ptr)
	}
}

func (b Builder) WrapNilCheck(ptr, recvType, methodName Expr) Expr {
	isNil := b.BinOp(token.EQL, ptr, b.Prog.Nil(ptr.Type))
	// Keep the taken path free of an opaque runtime call: loading the receiver
	// type and method name strings for every call costs far more than the
	// branch, and the unconditional helper call blocks tail-call optimization
	// of generated method wrappers. The cold path reports the identical panic.
	// Unlike AssertNilDeref there is no constant early-exit for statically
	// non-nil pointers: instcombine folds the icmp and the branch away, so the
	// generic form costs nothing. PanicSite stays unset because cl does not
	// record panic sites at ssa:wrapnilchk builtin positions, matching the
	// original lowering.
	blks := b.Func.MakeBlocks(2)
	b.If(isNil, blks[0], blks[1])
	b.SetBlockEx(blks[0], AtEnd, false)
	b.Call(b.Pkg.rtFunc("PanicWrapNilPointer"), b.Prog.BoolVal(true), recvType, methodName)
	if b.Prog.NeedsFramePointer() {
		// The helper never returns. Keep a formal return so statically nil
		// callers keep their return PCs inside this function, mirroring
		// AssertNilDeref.
		ret := b.Func.impl.GlobalValueType().ReturnType()
		if ret.TypeKind() == llvm.VoidTypeKind {
			b.impl.CreateRetVoid()
		} else {
			b.impl.CreateRet(llvm.Undef(ret))
		}
	} else {
		b.Jump(blks[0])
	}
	b.SetBlockEx(blks[1], AtEnd, false)
	b.blk.last = blks[1].last
	return ptr
}

// branchyAssert lowers a runtime assertion branchy like WrapNilCheck: the hot
// path is compare-and-branch, and the panic call - first argument now the
// constant true the helper re-tests - moves to a cold block that ends in a
// formal return or self-loop per the frame-pointer target policy. The caller's
// condition keeps its original meaning and stays usable after the guard: the
// icmp dominates both blocks. Like WrapNilCheck there is no constant early-exit
// (instcombine folds the branch away, so the generic form costs nothing), and
// PanicSite stays unset because cl does not record panic sites at these
// builtin positions, matching the original lowerings.
func (b Builder) branchyAssert(check Expr, panicCall func()) {
	blks := b.Func.MakeBlocks(2)
	b.If(check, blks[0], blks[1])
	b.SetBlockEx(blks[0], AtEnd, false)
	panicCall()
	if b.Prog.NeedsFramePointer() {
		// The helper never returns. Keep a formal return so statically failing
		// callers keep their return PCs inside this function, mirroring
		// AssertNilDeref.
		ret := b.Func.impl.GlobalValueType().ReturnType()
		if ret.TypeKind() == llvm.VoidTypeKind {
			b.impl.CreateRetVoid()
		} else {
			b.impl.CreateRet(llvm.Undef(ret))
		}
	} else {
		b.Jump(blks[0])
	}
	b.SetBlockEx(blks[1], AtEnd, false)
	b.blk.last = blks[1].last
}

// WrapNilCheckText lowers the textual wrapnilchk variant branchy like
// WrapNilCheck: PanicWrapNilPointerText re-tests its boolean, so the cold
// block passes the constant true and the unconditional helper call (which
// would block tail calls in generated method wrappers) stays off the hot
// path.
func (b Builder) WrapNilCheckText(ptr, text Expr) Expr {
	isNil := b.BinOp(token.EQL, ptr, b.Prog.Nil(ptr.Type))
	b.branchyAssert(isNil, func() {
		b.Call(b.Pkg.rtFunc("PanicWrapNilPointerText"), b.Prog.BoolVal(true), text)
	})
	return ptr
}

// Load returns the value at the pointer ptr.
func (b Builder) Load(ptr Expr) Expr {
	dbgInstrf("Load %v\n", ptr.impl)
	if ptr.kind == vkPyVarRef {
		return b.pyLoad(ptr)
	}
	b.assertStaticNilDeref(ptr)
	storageType := b.Prog.Elem(ptr.Type)
	telem := b.Prog.withoutNativeStorage(storageType)
	if b.Prog.SizeOf(storageType) == 0 {
		b.AssertNilDeref(ptr)
		return b.Prog.Zero(telem)
	}
	if storageType.kind == vkSIMD {
		stored := llvm.CreateLoad(b.impl, telem.ll, ptr.impl)
		stored.SetAlignment(int(b.Prog.AlignOf(storageType)))
		return Expr{stored, telem}
	}
	if b.Prog.needsWidePointerStorage(storageType) {
		stored := llvm.CreateLoad(b.impl, b.Prog.tyInt(), ptr.impl)
		return Expr{b.fromAtomicStorageValue(storageType, stored), telem}
	}
	return Expr{b.loadStorageValue(ptr.impl, storageType, telem), telem}
}

// Store stores val at the pointer ptr.
func (b Builder) Store(ptr, val Expr) Expr {
	raw := ptr.raw.Type
	dbgInstrf("Store %v, %v, %v\n", raw, ptr.impl, val.impl)
	storageType := b.Prog.Elem(ptr.Type)
	if storageType.kind == vkFuncPtr && val.kind == vkClosure {
		// The raw signature alone does not distinguish a C pointer slot from
		// a Go funcval. Use the actual storage representation so a two-word
		// Go value cannot overwrite the next native variable. ChangeType also
		// rejects closure environments that a native callback cannot carry.
		val = b.ChangeType(storageType, val)
	} else {
		val = checkExpr(val, raw.(*types.Pointer).Elem(), b)
	}
	b.assertStaticNilDeref(ptr)
	if storageType.kind == vkSIMD {
		stored := b.impl.CreateStore(val.impl, ptr.impl)
		stored.SetAlignment(int(b.Prog.AlignOf(storageType)))
		return Expr{stored, b.Prog.Void()}
	}
	if b.Prog.needsWidePointerStorage(storageType) {
		return Expr{b.impl.CreateStore(b.toAtomicStorageValue(storageType, val.impl), ptr.impl), b.Prog.Void()}
	}
	stored := b.impl.CreateStore(b.toStorageValue(storageType, val.impl), ptr.impl)
	b.setGoAccessAlignment(stored, storageType)
	return Expr{stored, b.Prog.Void()}
}

// On 32-bit Go targets, a pointer to a basic value or an array of basic values
// may refer to a four-byte-aligned struct field even when LLVM gives its storage
// type eight-byte ABI alignment. This includes complex values and nested arrays.
// FieldAddr can escape, so accesses must honor the Go pointer guarantee rather
// than the original allocation's alignment. An address that is more strongly
// aligned at runtime still satisfies this weaker alignment requirement.
func (b Builder) setGoAccessAlignment(inst llvm.Value, typ Type) {
	if b.Prog.GoWordSize() != 4 {
		return
	}
	// Arrays inherit their element's alignment. Unwrap named and nested arrays,
	// but leave other element types (including native, HostLayout, and SIMD
	// structs) with their own storage alignment.
	raw := typ.RawType()
	for {
		array, ok := raw.Underlying().(*types.Array)
		if !ok {
			break
		}
		raw = array.Elem()
	}
	if _, ok := raw.Underlying().(*types.Basic); ok {
		if b.Prog.AlignOf(typ) > uint64(b.Prog.GoWordSize()) {
			inst.SetAlignment(int(b.Prog.GoWordSize()))
		}
	}
}

// Advance returns the pointer ptr advanced by offset.
func (b Builder) Advance(ptr Expr, offset Expr) Expr {
	dbgInstrf("Advance %v, %v\n", ptr.impl, offset.impl)
	var elem llvm.Type
	var prog = b.Prog
	switch ptr.raw.Type.(type) {
	case *types.Basic: // void
		elem = prog.tyInt8()
	default:
		elem = prog.storageType(prog.Elem(ptr.Type))
	}
	offset = b.physicalPointerIndex(offset)
	ret := llvm.CreateGEP(b.impl, elem, ptr.impl, []llvm.Value{offset.impl})
	return Expr{ret, ptr.Type}
}

// -----------------------------------------------------------------------------
