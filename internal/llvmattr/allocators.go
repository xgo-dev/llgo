package llvmattr

import (
	"github.com/xgo-dev/llgo/internal/env"
	"github.com/xgo-dev/llvm"
)

// LLVM AllocFnKind bits, checked against the IR parser in tests.
const (
	allocKindAlloc         uint64 = 1 << 0
	allocKindUninitialized uint64 = 1 << 3
	allocKindZeroed        uint64 = 1 << 4
)

const runtimePrefix = env.LLGoRuntimePkg + "/internal/runtime."

type allocatorModel struct {
	params int
	fresh  bool   // For positive sizes only; zero bytes may return zerobase.
	kind   uint64 // Allocation-base contract eligible for heap-to-stack.
}

var allocators = func() map[string]allocatorModel {
	uninit := allocatorModel{params: 1, fresh: true, kind: allocKindAlloc | allocKindUninitialized}
	zeroed := allocatorModel{params: 1, fresh: true, kind: allocKindAlloc | allocKindZeroed}
	// Aligned allocations may return an interior pointer. Keep their size and
	// freshness guarantees separate from allocation-base and elision contracts.
	aligned := allocatorModel{params: 2, fresh: true}
	return map[string]allocatorModel{
		runtimePrefix + "AllocU":              uninit,
		runtimePrefix + "AllocAtomicU":        uninit,
		runtimePrefix + "AllocZ":              zeroed,
		runtimePrefix + "AllocAtomicZ":        zeroed,
		runtimePrefix + "AllocUAligned":       aligned,
		runtimePrefix + "AllocAtomicUAligned": aligned,
		runtimePrefix + "AllocZAligned":       aligned,
		runtimePrefix + "AllocAtomicZAligned": aligned,
		// Wasm AllocRoot publishes the backing object in its intrusive root list.
		runtimePrefix + "AllocRoot": {params: 1},
	}
}()

// ApplyAllocatorFunction is shared by SSA declarations and late ABI lowering.
// The raw allocators return shared zerobase for zero bytes, so fresh-allocation
// properties belong on proven-positive calls, not on these declarations.
func ApplyAllocatorFunction(ctx llvm.Context, fn llvm.Value) {
	model, ok := allocators[fn.Name()]
	if !ok {
		return
	}
	fn.AddAttributeAtIndex(0, ctx.CreateEnumAttribute(llvm.AttributeKindID("nonnull"), 0))
	fn.AddAttributeAtIndex(0, ctx.CreateEnumAttribute(llvm.AttributeKindID("noundef"), 0))
	if model.kind != 0 {
		fn.AddFunctionAttr(ctx.CreateEnumAttribute(llvm.AttributeKindID("allocsize"), AllocSize(0, AllocSizeNoCount)))
	}
}

// ApplyAllocatorCall records the extent of positive constant allocations.
// Sizes above the signed maximum of the argument type are excluded.
// Ordinary scanned and atomic allocations also return fresh storage. With
// explicit GC roots, the collector cannot trace pointers in stack objects
// introduced by heap-to-stack, so those calls must omit allockind.
func ApplyAllocatorCall(ctx llvm.Context, call, callee llvm.Value, args []llvm.Value, gcRoots bool) {
	if (len(args) != 1 && len(args) != 2) || callee.IsAFunction().IsNil() {
		return
	}
	model, ok := allocators[callee.Name()]
	if !ok || len(args) != model.params {
		return
	}
	size := args[0].IsAConstantInt()
	if size.IsNil() {
		return
	}
	width := size.Type().IntTypeWidth()
	if width < 2 || width > 64 {
		return
	}
	n := size.ZExtValue()
	maxSize := (uint64(1) << (width - 1)) - 1
	if n == 0 || n > maxSize {
		return
	}
	call.AddCallSiteAttribute(0, ctx.CreateEnumAttribute(llvm.AttributeKindID("dereferenceable"), n))
	if model.fresh {
		call.AddCallSiteAttribute(0, ctx.CreateEnumAttribute(llvm.AttributeKindID("noalias"), 0))
	}
	if !gcRoots && model.kind != 0 {
		call.AddCallSiteAttribute(-1, ctx.CreateEnumAttribute(llvm.AttributeKindID("allockind"), model.kind))
	}
}
