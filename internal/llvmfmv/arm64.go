package llvmfmv

import (
	"strings"

	"github.com/xgo-dev/llgo/internal/goarch"
	"github.com/xgo-dev/llvm"
)

const (
	ARM64PMULLQuery = "arm64.pmull"
	// ARM64PMULLAttribute records the input lanes of archsimd's two-operand
	// polynomial multiply. These Go calls also implement the baseline path.
	ARM64PMULLAttribute = "llgo.arm64.pmull"
	// A PMULL execution contract is narrower than LLVM's +aes feature.
	pmullFloorAttr = "llgo.cpu.pmull-floor"

	featurePMULL = 1 << 19 // effective ARM64.HasPMULL published by internal/cpu
	pmullSuffix  = symbolPrefix + "guard_pmull"
)

// EnableARM64PMULL grants a function the machine instructions for PMULL.
// LLVM groups the 64-bit polynomial multiply under its AArch64 AES feature.
func EnableARM64PMULL(fn llvm.Value) {
	fn.AddTargetDependentFunctionAttr(pmullFloorAttr, "")
	features := "+aes,+neon"
	old := stringAttribute(fn, "target-features")
	if old == features || strings.HasSuffix(old, ","+features) {
		return
	}
	if old != "" {
		features = old + "," + features
	}
	fn.AddTargetDependentFunctionAttr("target-features", features)
}

// MarkARM64MidwayFloor records the execution contract of Midway's native
// implementation. Go's PMULL query can still be disabled independently.
func MarkARM64MidwayFloor(fn llvm.Value, width int) {
	if width == 128 {
		EnableARM64PMULL(fn)
	}
}

// EmitARM64PMULL builds the lane multiply in a body authorized to execute it.
func EmitARM64PMULL(b llvm.Builder, x, y llvm.Value, xLane, yLane int) llvm.Value {
	ctx := x.Type().Context()
	lane := func(v llvm.Value, index int) llvm.Value {
		return b.CreateExtractElement(v, llvm.ConstInt(ctx.Int32Type(), uint64(index), false), "")
	}
	product := b.CreateIntrinsic(llvm.VectorType(ctx.Int8Type(), 16), llvm.LookupIntrinsicID("llvm.aarch64.neon.pmull64"),
		[]llvm.Value{lane(x, xLane), lane(y, yLane)}, "")
	return b.CreateBitCast(product, x.Type(), "")
}

func arm64PMULLCall(call, callee llvm.Value) bool {
	// Keep exceptional edges, musttail transfers and operand bundles intact.
	return !call.IsACallInst().IsNil() && call.CalledValue() == callee && call.CalledFunctionType() == callee.GlobalValueType() &&
		call.TailCallKind() != llvm.TailCallKindMustTail && !hasOutlineBundles(call)
}

func validPMULLPrimitive(fn llvm.Value) bool {
	ft := fn.GlobalValueType()
	vector := llvm.VectorType(fn.Type().Context().Int64Type(), 2)
	params := ft.ParamTypes()
	return !ft.IsFunctionVarArg() && ft.ReturnType() == vector && len(params) == 2 && params[0] == vector && params[1] == vector
}

func lowerPMULL(call llvm.Value, lanes string) {
	b := call.Type().Context().NewBuilder()
	defer b.Dispose()
	b.SetInsertPointBefore(call)
	if loc := call.InstructionDebugLoc(); !loc.IsNil() {
		b.SetCurrentDebugLocation(loc.LocationLine(), loc.LocationColumn(), loc.LocationScope(), loc.LocationInlinedAt())
	}
	v := EmitARM64PMULL(b, call.Operand(0), call.Operand(1), int(lanes[0]-'0'), int(lanes[1]-'0'))
	call.ReplaceAllUsesWith(v)
	call.EraseFromParentAsInstruction()
}

func arm64CanDispatch(fn llvm.Value) bool {
	// LLVM cannot musttail-forward a byval copy or an aggregate it may
	// return indirectly. An explicit sret parameter is already ABI-lowered.
	switch fn.GlobalValueType().ReturnType().TypeKind() {
	case llvm.ArrayTypeKind, llvm.StructTypeKind:
		return false
	}
	for i := 1; i <= fn.ParamsCount(); i++ {
		if !fn.GetEnumAttributeAtIndex(i, llvm.AttributeKindID("byval")).IsNil() {
			return false
		}
	}
	return supported(fn)
}

func planARM64(mod llvm.Module, baseline string) error {
	target, err := goarch.ParseARM64(baseline)
	if err != nil {
		return err
	}
	queries := map[llvm.Value]uint64{}
	calls := map[llvm.Value][]llvm.Value{}
	lanes := map[llvm.Value]string{}
	for fn := mod.FirstFunction(); !fn.IsNil(); fn = llvm.NextFunction(fn) {
		if checkedQueryFor(fn, emptyReceiver) == ARM64PMULLQuery {
			queries[fn] = featurePMULL
		}
		switch selector := stringAttribute(fn, ARM64PMULLAttribute); selector {
		case "00", "01", "10", "11":
			if !validPMULLPrimitive(fn) {
				continue
			}
			lanes[fn] = selector
			for use := fn.FirstUse(); !use.IsNil(); use = use.NextUse() {
				call := use.User()
				if arm64PMULLCall(call, fn) {
					parent := call.InstructionParent().Parent()
					calls[parent] = append(calls[parent], call)
				}
			}
		}
	}

	var direct, specialize []llvm.Value
	for fn := mod.FirstFunction(); !fn.IsNil(); fn = llvm.NextFunction(fn) {
		if len(calls[fn]) == 0 {
			continue
		}
		// An archsimd PMULL method has the hardware precondition itself,
		// including when it is called through a function value.
		if lanes[fn] != "" || target.Crypto || hasAttribute(fn, pmullFloorAttr) {
			direct = append(direct, fn)
			continue
		}
		if len(queries) == 0 || !arm64CanDispatch(fn) {
			continue
		}
		guards := blockGuards(fn, queries)
		for _, call := range calls[fn] {
			if guards[call.InstructionParent()]&featurePMULL != 0 {
				if err := checkVersionSymbols(mod, fn, []string{symbolPrefix + "guard_base", pmullSuffix, resolverSuffix, slotSuffix}); err != nil {
					return err
				}
				specialize = append(specialize, fn)
				break
			}
		}
	}

	if !target.Crypto {
		// LLVM uses +aes for both AES and PMULL. A raw operation must stay
		// behind a call even if LTO sees an AES-only caller. Authorized
		// callers emit the intrinsic in place below, independently of LTO.
		for fn := range lanes {
			fn.RemoveEnumAttributeAtIndex(-1, llvm.AttributeKindID("alwaysinline"))
			fn.AddFunctionAttr(mod.Context().CreateEnumAttribute(llvm.AttributeKindID("noinline"), 0))
		}
	}
	for _, fn := range direct {
		EnableARM64PMULL(fn)
		for _, call := range calls[fn] {
			lowerPMULL(call, lanes[call.CalledValue()])
		}
	}
	if len(specialize) == 0 {
		return nil
	}
	source := newSourceInfo(mod)
	for _, fn := range specialize {
		base := cloneBody(fn, symbolPrefix+"guard_base", source)
		fast := cloneBody(fn, pmullSuffix, source)
		EnableARM64PMULL(fast)
		var fold []llvm.Value
		for bb := fast.FirstBasicBlock(); !bb.IsNil(); bb = llvm.NextBasicBlock(bb) {
			for i := bb.FirstInstruction(); !i.IsNil(); {
				next := llvm.NextInstruction(i)
				if !i.IsACallInst().IsNil() {
					callee := i.CalledValue()
					if queries[callee] == featurePMULL {
						fold = append(fold, i)
					} else if selector := lanes[callee]; selector != "" && arm64PMULLCall(i, callee) {
						lowerPMULL(i, selector)
					}
				}
				i = next
			}
		}
		foldTrue(fast, fold)
		emitDispatch(mod, source, fn, dispatchPlan{baseline: base, choices: []dispatchChoice{{bits: featurePMULL, fn: fast}}, forwarding: llvm.TailCallKindMustTail})
	}
	return nil
}
