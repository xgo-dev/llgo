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

	"github.com/xgo-dev/llgo/internal/optlevel"
	"github.com/xgo-dev/llvm"
)

const (
	hgcWBEnabledGlobal           = "hgc_wb_enabled"
	hgcTLSStateGlobal            = "hgc_tls_state"
	hgcWBPtrFunc                 = "llgo_hgc_wb_ptr"
	hgcWBPtrCheckedFunc          = "llgo_hgc_wb_ptr_checked"
	hgcWBClearPtrFunc            = "llgo_hgc_wb_clear_ptr"
	hgcWBClearPtrCheckedFunc     = "llgo_hgc_wb_clear_ptr_checked"
	hgcWBShadePtrFunc            = "llgo_hgc_wb_shade_ptr"
	hgcWBStructFunc              = "llgo_hgc_wb_struct"
	hgcWBStructBitmapFunc        = "llgo_hgc_wb_struct_bitmap"
	hgcWBClearFunc               = "llgo_hgc_wb_clear"
	hgcWBParkFunc                = "llgo_hgc_wb_park"
	hgcWBCritEnterFunc           = "llgo_hgc_wb_crit_enter"
	hgcWBCritExitFunc            = "llgo_hgc_wb_crit_exit"
	hgcStorePtrFunc              = "llgo_hgc_store_ptr"
	hgcStorePtrConstFunc         = "llgo_hgc_store_ptr_const"
	hgcStorePtrFreshFunc         = "llgo_hgc_store_ptr_fresh"
	hgcStorePtrAtomicFunc        = "llgo_hgc_store_ptr_atomic"
	hgcStoreStructBitmapFunc     = "llgo_hgc_store_struct_bitmap"
	hgcStoreStructFunc           = "llgo_hgc_store_struct"
	hgcStoreMemmoveFunc          = "llgo_hgc_store_memmove"
	hgcMaxScalarWBFields         = 8
	hgcMaxOutOfLineScalarPtrs    = 4
	hgcMaxOutOfLineScalarNonPtrs = 4
	hgcMaxInlineGCBitmapBytes    = 65536
	llvmPreserveMostCallConv     = llvm.CallConv(14) // LLVMPreserveMostCallConv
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

// wbUsesPreserveMost reports whether Clang + LLVM on this target are verified
// to compile, link, and execute preserve_most write-barrier helpers. Must stay
// in lockstep with HGC_PRESERVE_MOST in hybridgc.h.
func (p Program) wbUsesPreserveMost() bool {
	if p.target == nil {
		return false
	}
	goos := p.target.effectiveGOOS()
	goarch := p.target.effectiveGOARCH()
	return (goos == "darwin" && goarch == "arm64") ||
		(goos == "linux" && (goarch == "amd64" || goarch == "arm64"))
}

// isPackageInitFunc reports whether fnName is a once-executed package
// initializer (<pkg>.init or <pkg>.init#<digits>), excluding methods such as
// <pkg>.(*T).init and closures defined inside init such as <pkg>.init#1$1.
func isPackageInitFunc(pkgPath, fnName string) bool {
	local := fnName
	if pkgPath != "" {
		if !strings.HasPrefix(fnName, pkgPath+".") {
			return false
		}
		local = fnName[len(pkgPath)+1:]
	} else if dot := strings.LastIndexByte(fnName, '.'); dot >= 0 {
		local = fnName[dot+1:]
	}
	if local == "init" {
		return true
	}
	if !strings.HasPrefix(local, "init#") || len(local) == len("init#") {
		return false
	}
	for i := len("init#"); i < len(local); i++ {
		if local[i] < '0' || local[i] > '9' {
			return false
		}
	}
	return true
}

func (b Builder) wbPreferOutOfLine() bool {
	if b.Prog != nil && b.Prog.target != nil {
		switch b.Prog.target.effectiveOptLevel() {
		case optlevel.Os, optlevel.Oz:
			return true
		}
	}
	if b.Func != nil && isPackageInitFunc(b.Pkg.Path(), b.Func.impl.Name()) {
		return true
	}
	return false
}

func (p Package) wbApplyPreserveMost(fn llvm.Value) {
	if p.Prog.wbUsesPreserveMost() {
		fn.SetFunctionCallConv(llvmPreserveMostCallConv)
	}
}

func (p Package) wbApplyCold(fn llvm.Value) {
	if kind := llvm.AttributeKindID("cold"); kind != 0 {
		fn.AddFunctionAttr(p.Prog.ctx.CreateEnumAttribute(kind, 0))
	}
}

func (b Builder) wbCall(fn llvm.Value, fnTy llvm.Type, args []llvm.Value) llvm.Value {
	call := b.impl.CreateCall(fnTy, fn, args, "")
	if cc := fn.FunctionCallConv(); cc != llvm.CCallConv {
		call.SetInstructionCallConv(cc)
	}
	return call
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

func (p Package) wbDeclareFunc(name string, paramTypes []llvm.Type, preserveMost, cold bool) (llvm.Value, llvm.Type) {
	fnTy := llvm.FunctionType(p.Prog.Void().ll, paramTypes, false)
	fn := p.mod.NamedFunction(name)
	if fn.IsNil() {
		fn = llvm.AddFunction(p.mod, name, fnTy)
		fn.SetLinkage(llvm.ExternalLinkage)
		if preserveMost {
			p.wbApplyPreserveMost(fn)
		}
		if cold {
			p.wbApplyCold(fn)
		}
	}
	return fn, fnTy
}

func (p Package) wbParkFunc() (llvm.Value, llvm.Type) {
	return p.wbDeclareFunc(hgcWBParkFunc, nil, true, true)
}

func (p Package) wbCritEnterFunc() (llvm.Value, llvm.Type) {
	return p.wbDeclareFunc(hgcWBCritEnterFunc, nil, false, false)
}

func (p Package) wbCritExitFunc() (llvm.Value, llvm.Type) {
	return p.wbDeclareFunc(hgcWBCritExitFunc, nil, false, false)
}

func (p Package) wbPtrFunc() (llvm.Value, llvm.Type) {
	ptrTy := p.Prog.tyVoidPtr()
	return p.wbDeclareFunc(hgcWBPtrFunc, []llvm.Type{ptrTy, ptrTy}, true, true)
}

func (p Package) wbPtrCheckedFunc() (llvm.Value, llvm.Type) {
	ptrTy := p.Prog.tyVoidPtr()
	return p.wbDeclareFunc(hgcWBPtrCheckedFunc, []llvm.Type{ptrTy, ptrTy}, false, false)
}

func (p Package) wbClearPtrFunc() (llvm.Value, llvm.Type) {
	return p.wbDeclareFunc(hgcWBClearPtrFunc, []llvm.Type{p.Prog.tyVoidPtr()}, true, true)
}

func (p Package) wbClearPtrCheckedFunc() (llvm.Value, llvm.Type) {
	return p.wbDeclareFunc(hgcWBClearPtrCheckedFunc, []llvm.Type{p.Prog.tyVoidPtr()}, false, false)
}

func (p Package) wbShadePtrFunc() (llvm.Value, llvm.Type) {
	return p.wbDeclareFunc(hgcWBShadePtrFunc, []llvm.Type{p.Prog.tyVoidPtr()}, true, true)
}

func (p Package) wbStructFunc() (llvm.Value, llvm.Type) {
	ptrTy := p.Prog.tyVoidPtr()
	sizeTy := p.Prog.Uintptr().ll
	return p.wbDeclareFunc(hgcWBStructFunc, []llvm.Type{ptrTy, ptrTy, sizeTy}, false, false)
}

func (p Package) wbStructBitmapFunc() (llvm.Value, llvm.Type) {
	ptrTy := p.Prog.tyVoidPtr()
	sizeTy := p.Prog.Uintptr().ll
	return p.wbDeclareFunc(hgcWBStructBitmapFunc, []llvm.Type{ptrTy, ptrTy, ptrTy, sizeTy}, true, true)
}

func (p Package) wbStorePtrFunc() (llvm.Value, llvm.Type) {
	ptrTy := p.Prog.tyVoidPtr()
	return p.wbDeclareFunc(hgcStorePtrFunc, []llvm.Type{ptrTy, ptrTy}, true, false)
}

func (p Package) wbStorePtrConstFunc() (llvm.Value, llvm.Type) {
	ptrTy := p.Prog.tyVoidPtr()
	return p.wbDeclareFunc(hgcStorePtrConstFunc, []llvm.Type{ptrTy, ptrTy}, true, false)
}

func (p Package) wbStorePtrFreshFunc() (llvm.Value, llvm.Type) {
	ptrTy := p.Prog.tyVoidPtr()
	return p.wbDeclareFunc(hgcStorePtrFreshFunc, []llvm.Type{ptrTy, ptrTy}, true, false)
}

func (p Package) wbStoreStructBitmapFunc() (llvm.Value, llvm.Type) {
	ptrTy := p.Prog.tyVoidPtr()
	sizeTy := p.Prog.Uintptr().ll
	return p.wbDeclareFunc(hgcStoreStructBitmapFunc, []llvm.Type{ptrTy, ptrTy, ptrTy, sizeTy, sizeTy}, true, false)
}

func (p Package) wbStoreStructFunc() (llvm.Value, llvm.Type) {
	ptrTy := p.Prog.tyVoidPtr()
	sizeTy := p.Prog.Uintptr().ll
	return p.wbDeclareFunc(hgcStoreStructFunc, []llvm.Type{ptrTy, ptrTy, sizeTy}, true, false)
}

func (p Package) wbStoreMemmoveFunc() (llvm.Value, llvm.Type) {
	ptrTy := p.Prog.tyVoidPtr()
	sizeTy := p.Prog.Uintptr().ll
	return p.wbDeclareFunc(hgcStoreMemmoveFunc, []llvm.Type{ptrTy, ptrTy, sizeTy}, true, false)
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
const freshAllocScanLimit = 64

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
	// Fall back to a full barrier for long initialization sequences.
	remaining := freshAllocScanLimit
	for inst := llvm.NextInstruction(base); !inst.IsNil(); inst = llvm.NextInstruction(inst) {
		if remaining == 0 {
			return false
		}
		remaining--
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

// emitOpaquePinPointer emits a zero-instruction inline asm pass-through
// (`"=r,0"`, without a memory clobber) that forces LLVM to materialize ptr into
// a live register before a subsequent @hgc_wb_enabled load and thread that
// exact opaque register/stack value to the committing store without
// rematerializing it from memory.
func (b Builder) emitOpaquePinPointer(ptr llvm.Value) llvm.Value {
	if ptr.IsNil() || isNonHeapConst(ptr) {
		return ptr
	}
	ptrTy := b.Prog.tyVoidPtr()
	fnTy := llvm.FunctionType(ptrTy, []llvm.Type{ptrTy}, false)
	asm := llvm.InlineAsm(fnTy, "", "=r,0", true, false, llvm.InlineAsmDialectATT, false)
	return b.impl.CreateCall(fnTy, asm, []llvm.Value{ptr}, "")
}

func (b Builder) insertForPath(agg llvm.Value, indices []int, leaf llvm.Value) llvm.Value {
	if len(indices) == 0 {
		return leaf
	}
	if len(indices) == 1 {
		return b.impl.CreateInsertValue(agg, leaf, indices[0], "")
	}
	sub := b.impl.CreateExtractValue(agg, indices[0], "")
	sub = b.insertForPath(sub, indices[1:], leaf)
	return b.impl.CreateInsertValue(agg, sub, indices[0], "")
}

func (b Builder) pinValueWithPaths(val llvm.Value, paths []wbPtrFieldPath) llvm.Value {
	if val.Type().TypeKind() == llvm.PointerTypeKind {
		return b.emitOpaquePinPointer(val)
	}
	cur := val
	for _, p := range paths {
		fv := b.extractForPath(cur, p.indices)
		if !isNonHeapConst(fv) {
			pfv := b.emitOpaquePinPointer(fv)
			cur = b.insertForPath(cur, p.indices, pfv)
		}
	}
	return cur
}

// emitWriteBarrierFast emits a 3-instruction fast-path write barrier without
// per-store TLS crit_depth or sig_pending checks.
//
// Soundness (paired with STW #1 active stack scan + STW #2 full stack rescan):
// Callers pin every non-constant stored pointer leaf via emitOpaquePinPointer
// (`"=r,0"`) strictly before this helper's volatile atomic load of
// @hgc_wb_enabled, and thread those opaque pinned SSA values directly into
// doWrite. Because the committing store consumes the opaque asm result, LLVM
// cannot rematerialize any stored pointer from memory after @hgc_wb_enabled is
// loaded; every stored pointer stays live in registers or stack across every
// machine instruction from the pin through its committing store. If async
// SIGURG interrupts after reading @hgc_wb_enabled == 0 and before a store,
// STW #1 scans the thread's registers/stack and shades every remaining new
// pointer; any already-committed store is part of the pre-STW #1 heap snapshot;
// any old pointer overwritten after STW #1 without a Yuasa barrier is either
// dead, already shaded at STW #1, shaded by another thread's Dijkstra barrier
// on heap/global store, or caught by STW #2's unconditional full stack rescan.
// Bulk memory-to-memory copies and aggregates with > 8 total pointer leaves
// retain emitWriteBarrierProtected.
func (b Builder) emitWriteBarrierFast(slowBody func(Builder), doWrite func(Builder)) {
	prog := b.Prog
	i32 := prog.tyInt32()

	wbFlag := b.Pkg.wbEnabledGlobal()
	load := llvm.CreateLoad(b.impl, i32, wbFlag)
	load.SetOrdering(llvm.AtomicOrderingMonotonic)
	load.SetVolatile(true)
	load.SetAlignment(4)
	active := llvm.CreateICmp(b.impl, llvm.IntNE, load, llvm.ConstNull(i32))
	active = b.impl.CreateIntrinsic(prog.Bool().ll, llvm.LookupIntrinsicID("llvm.expect"), []llvm.Value{
		active, prog.BoolVal(false).impl,
	}, "")

	cur := b.impl.GetInsertBlock()
	blks := b.Func.MakeBlocks(2)
	blks[0].first.MoveAfter(cur)
	blks[1].first.MoveAfter(blks[0].first)
	b.If(Expr{active, prog.Bool()}, blks[0], blks[1])

	b.SetBlockEx(blks[0], AtEnd, false)
	slowBody(b)
	b.Jump(blks[1])

	b.SetBlockEx(blks[1], AtEnd, false)
	doWrite(b)
	b.blk.last = blks[1].last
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
	b.wbCall(parkFn, parkTy, nil)
	b.Jump(blks[3])

	b.SetBlockEx(blks[3], AtEnd, false)
	b.blk.last = blks[3].last
}

// emitWriteBarrierNoSplit protects [checked barrier -> actual write] without
// splitting the current basic block (used when inserting before an existing
// terminator).
func (b Builder) emitWriteBarrierNoSplit(checkedSlowBody func(Builder), doWrite func(Builder)) {
	enterFn, enterTy := b.Pkg.wbCritEnterFunc()
	b.wbCall(enterFn, enterTy, nil)
	checkedSlowBody(b)
	doWrite(b)
	exitFn, exitTy := b.Pkg.wbCritExitFunc()
	b.wbCall(exitFn, exitTy, nil)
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

// collectOutOfLineFieldLeaves splits a small pointer-bearing aggregate into
// pointer leaf paths and pointer-free field paths so common values (string,
// slice, interface, closure, small structs) avoid stack spill + memcpy in
// out-of-line write-barrier mode.
func collectOutOfLineFieldLeaves(t llvm.Type, prefix []int, maxPtrs, maxNonPtrs int, ptrs, nonPtrs *[]wbPtrFieldPath) bool {
	if t.IsNil() {
		return true
	}
	if t.TypeKind() == llvm.PointerTypeKind {
		if len(*ptrs) >= maxPtrs {
			return false
		}
		path := make([]int, len(prefix))
		copy(path, prefix)
		*ptrs = append(*ptrs, wbPtrFieldPath{indices: path})
		return true
	}
	if !llvmTypeHasPointers(t) {
		if len(*nonPtrs) >= maxNonPtrs {
			return false
		}
		path := make([]int, len(prefix))
		copy(path, prefix)
		*nonPtrs = append(*nonPtrs, wbPtrFieldPath{indices: path})
		return true
	}
	switch t.TypeKind() {
	case llvm.StructTypeKind:
		elems := t.StructElementTypes()
		for i, et := range elems {
			if !collectOutOfLineFieldLeaves(et, append(prefix, i), maxPtrs, maxNonPtrs, ptrs, nonPtrs) {
				return false
			}
		}
		return true
	case llvm.ArrayTypeKind:
		n := t.ArrayLength()
		et := t.ElementType()
		for i := 0; i < n; i++ {
			if !collectOutOfLineFieldLeaves(et, append(prefix, i), maxPtrs, maxNonPtrs, ptrs, nonPtrs) {
				return false
			}
		}
		return true
	default:
		return false
	}
}

func (b Builder) emitWBPtrSlot(dst, val llvm.Value, checked, freshZero bool) {
	nonHeap := isNonHeapConst(val)
	if freshZero {
		if nonHeap {
			return
		}
		fn, fnTy := b.Pkg.wbShadePtrFunc()
		b.wbCall(fn, fnTy, []llvm.Value{val})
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
		b.wbCall(fn, fnTy, []llvm.Value{dst})
		return
	}
	var fn llvm.Value
	var fnTy llvm.Type
	if checked {
		fn, fnTy = b.Pkg.wbPtrCheckedFunc()
	} else {
		fn, fnTy = b.Pkg.wbPtrFunc()
	}
	b.wbCall(fn, fnTy, []llvm.Value{dst, val})
}

func (b Builder) emitStorePtrOutOfLine(dst, val llvm.Value, freshZero bool) llvm.Value {
	nonHeap := isNonHeapConst(val)
	if freshZero {
		if nonHeap {
			return b.impl.CreateStore(val, dst)
		}
		fn, fnTy := b.Pkg.wbStorePtrFreshFunc()
		return b.wbCall(fn, fnTy, []llvm.Value{dst, val})
	}
	if nonHeap {
		fn, fnTy := b.Pkg.wbStorePtrConstFunc()
		return b.wbCall(fn, fnTy, []llvm.Value{dst, val})
	}
	fn, fnTy := b.Pkg.wbStorePtrFunc()
	return b.wbCall(fn, fnTy, []llvm.Value{dst, val})
}

// emitStoreOutOfLine emits straight-line out-of-line write-barrier store
// helper calls (preserving [check -> barrier -> store] inside the runtime
// helper's non-preemptible critical region without splitting the caller block).
func (b Builder) emitStoreOutOfLine(dst, val llvm.Value, sizeBytes uint64, freshZero bool) llvm.Value {
	vt := val.Type()
	if vt.TypeKind() == llvm.PointerTypeKind {
		return b.emitStorePtrOutOfLine(dst, val, freshZero)
	}
	var ptrs, nonPtrs []wbPtrFieldPath
	if collectOutOfLineFieldLeaves(vt, nil, hgcMaxOutOfLineScalarPtrs, hgcMaxOutOfLineScalarNonPtrs, &ptrs, &nonPtrs) {
		var last llvm.Value
		for _, p := range nonPtrs {
			fieldVal := b.extractForPath(val, p.indices)
			fieldDst := b.gepForPath(vt, dst, p.indices)
			last = b.impl.CreateStore(fieldVal, fieldDst)
		}
		for _, p := range ptrs {
			fieldVal := b.extractForPath(val, p.indices)
			fieldDst := b.gepForPath(vt, dst, p.indices)
			last = b.emitStorePtrOutOfLine(fieldDst, fieldVal, freshZero)
		}
		return last
	}
	if sizeBytes == 0 {
		sizeBytes = b.Prog.td.TypeAllocSize(vt)
	}
	if sizeBytes == 0 {
		return b.impl.CreateStore(val, dst)
	}
	tmp := llvm.CreateAlloca(b.Func.entryAllocaBuilder(), vt)
	b.impl.CreateStore(val, tmp)
	totalVal := b.Prog.IntVal(sizeBytes, b.Prog.Uintptr()).impl
	if ptrBytes, mask, ok := b.Prog.llvmTypePointerBitmap(vt); ok && len(mask) > 0 {
		gcdata := b.Pkg.gcBitmapGlobal(mask)
		fn, fnTy := b.Pkg.wbStoreStructBitmapFunc()
		ptrBytesVal := b.Prog.IntVal(ptrBytes, b.Prog.Uintptr()).impl
		return b.wbCall(fn, fnTy, []llvm.Value{dst, tmp, gcdata, ptrBytesVal, totalVal})
	}
	fn, fnTy := b.Pkg.wbStoreStructFunc()
	return b.wbCall(fn, fnTy, []llvm.Value{dst, tmp, totalVal})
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
		b.wbCall(fn, fnTy, []llvm.Value{dst, tmp, gcdata, ptrBytesVal})
		return
	}
	fn, fnTy := b.Pkg.wbStructFunc()
	sizeVal := b.Prog.IntVal(sizeBytes, b.Prog.Uintptr()).impl
	b.wbCall(fn, fnTy, []llvm.Value{dst, tmp, sizeVal})
}

func (b Builder) emitStoreWithWriteBarrier(dst llvm.Value, storageType Type, storedVal llvm.Value, doWrite func(Builder, llvm.Value) llvm.Value) llvm.Value {
	if !b.Prog.WriteBarrierEnabled() || b.Func == nil || b.blk == nil ||
		dst.IsNull() || isLocalAllocaAddr(dst) || !llvmTypeHasPointers(storedVal.Type()) {
		return doWrite(b, storedVal)
	}
	cur := b.impl.GetInsertBlock()
	canSplit := b.canSplitForWriteBarrier()
	freshZero := canSplit && isFreshZeroedAlloc(dst, cur)
	if freshZero && isNonHeapConst(storedVal) {
		// Storing nil / static globals / function pointers into a freshly
		// zeroed object is a proven no-op for both Yuasa and Dijkstra barriers.
		return doWrite(b, storedVal)
	}
	sizeBytes := b.Prog.SizeOf(storageType)
	if b.wbPreferOutOfLine() || !canSplit {
		return b.emitStoreOutOfLine(dst, storedVal, sizeBytes, freshZero)
	}
	var stored llvm.Value
	var paths []wbPtrFieldPath
	if storedVal.Type().TypeKind() == llvm.PointerTypeKind ||
		collectPointerFieldPaths(storedVal.Type(), nil, hgcMaxScalarWBFields, &paths) {
		pinnedVal := b.pinValueWithPaths(storedVal, paths)
		b.emitWriteBarrierFast(func(sb Builder) {
			sb.emitWBValue(dst, pinnedVal, sizeBytes, false, freshZero)
		}, func(wb Builder) {
			stored = doWrite(wb, pinnedVal)
		})
		return stored
	}
	b.emitWriteBarrierProtected(func(sb Builder) {
		sb.emitWBValue(dst, storedVal, sizeBytes, false, freshZero)
	}, func(wb Builder) {
		stored = doWrite(wb, storedVal)
	})
	return stored
}

func (b Builder) emitAtomicPtrWithWriteBarrier(dst llvm.Value, storageType Type, newVal, storedVal llvm.Value, doWrite func(Builder, llvm.Value)) {
	if !b.Prog.WriteBarrierEnabled() || b.Func == nil || b.blk == nil ||
		dst.IsNull() || isLocalAllocaAddr(dst) ||
		(newVal.Type().TypeKind() != llvm.PointerTypeKind && !b.Prog.abi.HasPointers(storageType.RawType())) {
		doWrite(b, storedVal)
		return
	}
	ptrVal := newVal
	if ptrVal.Type().TypeKind() != llvm.PointerTypeKind {
		ptrVal = b.impl.CreateIntToPtr(ptrVal, b.Prog.tyVoidPtr(), "")
	}
	pinnedPtr := b.emitOpaquePinPointer(ptrVal)
	pinnedStored := storedVal
	if pinnedPtr != ptrVal {
		if storedVal.Type().TypeKind() == llvm.PointerTypeKind {
			pinnedStored = pinnedPtr
		} else {
			pinnedStored = b.impl.CreatePtrToInt(pinnedPtr, storedVal.Type(), "")
		}
	}
	if !b.canSplitForWriteBarrier() {
		b.emitWBPtrSlot(dst, pinnedPtr, true, false)
		doWrite(b, pinnedStored)
		return
	}
	b.emitWriteBarrierFast(func(sb Builder) {
		sb.emitWBPtrSlot(dst, pinnedPtr, false, false)
	}, func(wb Builder) {
		doWrite(wb, pinnedStored)
	})
}

func (b Builder) emitBulkWithWriteBarrier(dst, src, byteLen llvm.Value, doWrite func(Builder)) {
	if !b.Prog.WriteBarrierEnabled() || b.Func == nil || b.blk == nil {
		doWrite(b)
		return
	}
	smallConst := false
	if c := byteLen.IsAConstantInt(); !c.IsNil() && c.ZExtValue() <= 64 {
		smallConst = true
	}
	if b.wbPreferOutOfLine() || !b.canSplitForWriteBarrier() || !smallConst {
		fn, fnTy := b.Pkg.wbStoreMemmoveFunc()
		b.wbCall(fn, fnTy, []llvm.Value{dst, src, byteLen})
		return
	}
	b.emitWriteBarrierProtected(func(sb Builder) {
		fn, fnTy := sb.Pkg.wbStructFunc()
		sb.wbCall(fn, fnTy, []llvm.Value{dst, src, byteLen})
	}, doWrite)
}

func (b Builder) emitAggregateInitWithWriteBarrier(ptr llvm.Value, t Type, wrappedFlds []llvm.Value, doWrite func(Builder, []llvm.Value)) {
	if !b.Prog.WriteBarrierEnabled() || b.Func == nil || b.blk == nil ||
		ptr.IsNull() || isLocalAllocaAddr(ptr) {
		doWrite(b, wrappedFlds)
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
		doWrite(b, wrappedFlds)
		return
	}
	if b.wbPreferOutOfLine() || !canSplit {
		for i, fld := range wrappedFlds {
			fieldDst := llvm.CreateStructGEP(b.impl, t.ll, ptr, i)
			if !llvmTypeHasPointers(fld.Type()) || (freshZero && isNonHeapConst(fld)) {
				b.impl.CreateStore(fld, fieldDst)
				continue
			}
			b.emitStoreOutOfLine(fieldDst, fld, 0, freshZero)
		}
		return
	}
	fieldPaths := make([][]wbPtrFieldPath, len(wrappedFlds))
	totalPtrs := 0
	allScalar := true
	for i, fld := range wrappedFlds {
		if !llvmTypeHasPointers(fld.Type()) || (freshZero && isNonHeapConst(fld)) {
			continue
		}
		if fld.Type().TypeKind() == llvm.PointerTypeKind {
			totalPtrs++
			if totalPtrs > hgcMaxScalarWBFields {
				allScalar = false
				break
			}
			continue
		}
		var paths []wbPtrFieldPath
		remaining := hgcMaxScalarWBFields - totalPtrs
		if remaining <= 0 || !collectPointerFieldPaths(fld.Type(), nil, remaining, &paths) {
			allScalar = false
			break
		}
		totalPtrs += len(paths)
		fieldPaths[i] = paths
	}
	if allScalar {
		pinnedFlds := make([]llvm.Value, len(wrappedFlds))
		for i, fld := range wrappedFlds {
			if !llvmTypeHasPointers(fld.Type()) || (freshZero && isNonHeapConst(fld)) {
				pinnedFlds[i] = fld
				continue
			}
			pinnedFlds[i] = b.pinValueWithPaths(fld, fieldPaths[i])
		}
		b.emitWriteBarrierFast(func(sb Builder) {
			for i, fld := range pinnedFlds {
				if !llvmTypeHasPointers(fld.Type()) || (freshZero && isNonHeapConst(fld)) {
					continue
				}
				fieldDst := llvm.CreateStructGEP(sb.impl, t.ll, ptr, i)
				sb.emitWBValue(fieldDst, fld, 0, false, freshZero)
			}
		}, func(wb Builder) {
			doWrite(wb, pinnedFlds)
		})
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
	}, func(wb Builder) {
		doWrite(wb, wrappedFlds)
	})
}

func isOutOfLineWBStoreCall(inst llvm.Value) (string, bool) {
	if inst.IsNil() || inst.IsACallInst().IsNil() {
		return "", false
	}
	fn := inst.CalledValue().IsAFunction()
	if fn.IsNil() {
		return "", false
	}
	switch name := fn.Name(); name {
	case hgcStorePtrFunc, hgcStorePtrConstFunc, hgcStorePtrFreshFunc, hgcStorePtrAtomicFunc,
		hgcStoreStructBitmapFunc, hgcStoreStructFunc:
		return name, true
	default:
		return "", false
	}
}

func upgradeOutOfLineStoreOrdering(inst llvm.Value, ordering AtomicOrdering) (llvm.Value, bool) {
	name, ok := isOutOfLineWBStoreCall(inst)
	if !ok {
		return llvm.Value{}, false
	}
	if ordering == OrderingNotAtomic || name == hgcStorePtrAtomicFunc {
		return inst, true
	}
	switch name {
	case hgcStorePtrFunc, hgcStorePtrConstFunc, hgcStorePtrFreshFunc:
		oldFn := inst.CalledValue().IsAFunction()
		mod := oldFn.GlobalParent()
		fnTy := inst.CalledFunctionType()
		cc := inst.InstructionCallConv()
		atomicFn := mod.NamedFunction(hgcStorePtrAtomicFunc)
		if atomicFn.IsNil() {
			atomicFn = llvm.AddFunction(mod, hgcStorePtrAtomicFunc, fnTy)
			atomicFn.SetLinkage(llvm.ExternalLinkage)
			atomicFn.SetFunctionCallConv(cc)
		}
		args := []llvm.Value{inst.Operand(0), inst.Operand(1)}
		ib := mod.Context().NewBuilder()
		defer ib.Dispose()
		ib.SetInsertPointBefore(inst)
		newCall := ib.CreateCall(fnTy, atomicFn, args, "")
		if acc := atomicFn.FunctionCallConv(); acc != llvm.CCallConv {
			newCall.SetInstructionCallConv(acc)
		}
		inst.EraseFromParentAsInstruction()
		return newCall, true
	default:
		panic("ssa: SetOrdering on non-scalar write-barrier store " + name)
	}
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
