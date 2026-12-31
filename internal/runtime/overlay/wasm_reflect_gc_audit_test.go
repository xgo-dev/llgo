package overlay_test

import (
	"testing"

	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/lir"
)

// TestWasmReflectZeroGCTriggerAudit verifies at compile-time LIR level across
// both wasip1/wasm and js/wasm that the Wasm MakeFunc, methodValue, dynamic
// interface wrapper, and reflectcall argument-marshaling helpers contain ZERO
// calls to GC-triggering allocators (gcAlloc*, growslice*, makeslice*,
// makeClosure). Any GC trigger before rawArgs are unpacked into a GC-scanned
// frame or while args live only in a raw uint64 buffer can sweep dead-in-caller
// pointer arguments under low GOGC.
func TestWasmReflectZeroGCTriggerAudit(t *testing.T) {
	t.Parallel()

	auditedFuncs := []string{
		"runtime.rtWasmMakeFuncCall",
		"runtime.rtWasmPrepareMakeFuncFrame",
		"runtime.rtWasmFinishMakeFuncReturn",
		"runtime.rtWasmPrepareCompiledDynIfaceCall",
		"runtime.rtWasmPlanFuncABI",
		"runtime.rtWasmPlanFuncABIWithRecv",
		"runtime.rtWasmFlattenType",
		"runtime.rtWasmUnpackToGo",
		"runtime.rtWasmPackFromGo",
		"runtime.rtWasmCopyResultGoToSRet",
		"runtime.rtWasmCopyResultSRetToGo",
		"runtime.rtWasmPatchMakeFunc",
		"runtime.rtWasmPatchMethodValue",
		"runtime.rtWasmWrapDynIfaceMethodLocked",
		"runtime.rtWasmInvokeReflectCallback",
		"runtime.rtWasmCallInvoker4",
		"runtime.rtWasmPlanAndLookupReflectCall",
		"runtime.rtWasmPackReflectCallArgs",
		"runtime.rtWasmFinishReflectCallReturn",
		"runtime.reflectcall",
	}

	forbiddenCallees := map[string]bool{
		"runtime.gcAlloc":             true,
		"runtime.gcAllocNoScan":       true,
		"runtime.gcAllocNoScanUninit": true,
		"runtime.gcAllocNoScanRaw":    true,
		"runtime.gcAllocObject":       true,
		"runtime.gcAllocObjectSlow":   true,
		"runtime.growslice":           true,
		"runtime.growsliceNoScan":     true,
		"runtime.makeslice":           true,
		"runtime.makesliceNoScan":     true,
		"runtime.makeClosure":         true,
	}

	targets := [][2]string{
		{"wasip1", "wasm"},
		{"js", "wasm"},
	}

	for _, tp := range targets {
		goos, goarch := tp[0], tp[1]
		t.Run(goos+"_"+goarch, func(t *testing.T) {
			t.Parallel()
			spec := resolveSpec(t, goos, goarch)
			art := getSharedRuntimePipeline(t, spec, fullOpenWorldConfig(backend.OptO2))
			cgu := art.cgu

			checkFunc := func(sym string, required bool) {
				fn := cgu.Func(sym)
				if fn == nil || fn.NumBlocks() == 0 {
					if required {
						t.Errorf("%s/%s: missing defined function %s", goos, goarch, sym)
					}
					return
				}
				for bi := range fn.NumBlocks() {
					blk := fn.BlockAt(bi)
					for vi := range blk.NumValues() {
						v := blk.Value(vi)
						if v.Op != lir.OpCall && v.Op != lir.OpSymAddr {
							continue
						}
						if forbiddenCallees[v.AuxSym] {
							t.Errorf("%s/%s: %s calls forbidden GC-triggering allocator %s", goos, goarch, sym, v.AuxSym)
						}
					}
				}
			}

			for _, sym := range auditedFuncs {
				checkFunc(sym, true)
				checkFunc(sym+"$resume", false)
			}
			t.Logf("%s/%s Wasm reflect zero-GC-trigger LIR audit PASSED (%d functions checked)", goos, goarch, len(auditedFuncs))
		})
	}
}
