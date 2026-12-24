package lower_test

import (
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/backend/llvm"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower"
	"github.com/xgo-dev/llgo/target"
)

func TestAttachRuntimeInlineHooks(t *testing.T) {
	cgu := lir.NewCGU("example.com/hooktest", 8)
	voidT := cgu.AddType(lir.PhysVoid, 0, 1)
	ptrT := cgu.AddType(lir.PhysPtr, 8, 8)
	i64T := cgu.AddType(lir.PhysI64, 8, 8)

	fn := cgu.AddFunc(lir.FuncSpec{
		Sym:     "example.com/hooktest.Work",
		Linkage: lir.LinkExternal,
		Sig: lir.FuncSig{
			Params: []lir.ParamSpec{{TypeID: ptrT}, {TypeID: ptrT}, {TypeID: ptrT}},
		},
	})
	b0 := fn.AddBlock()
	tls := fn.AddValue(b0, lir.OpParam, ptrT, 0, "tls")
	dst := fn.AddValue(b0, lir.OpParam, ptrT, 1, "dst")
	val := fn.AddValue(b0, lir.OpParam, ptrT, 2, "val")
	frame := fn.AddValue(b0, lir.OpStackAlloc, ptrT, 24, "sf")
	sz := fn.AddValue(b0, lir.OpConstInt, i64T, 16, "")

	_ = fn.AddValue(b0, lir.OpCall, voidT, 0, "runtime.gcPush1", tls, frame)
	_ = fn.AddValue(b0, lir.OpCall, voidT, 0, "runtime.gcWriteBarrier", tls, dst, val)
	_ = fn.AddValue(b0, lir.OpCall, voidT, 0, "runtime.gcWriteBarrierRange", tls, dst, sz)
	_ = fn.AddValue(b0, lir.OpCall, voidT, 0, "runtime.gcPop", tls, frame)
	fn.SetBlock(b0, lir.BlockRet, nil, nil)

	if err := lower.AttachRuntimeInlineHooks(cgu, 8); err != nil {
		t.Fatalf("AttachRuntimeInlineHooks: %v", err)
	}

	spec, err := target.Resolve("darwin", "arm64", "")
	if err != nil {
		t.Fatal(err)
	}
	ir, err := llvm.EmitIR(cgu, backend.Options{Target: spec, OptLevel: backend.OptO2})
	if err != nil {
		t.Fatalf("EmitIR: %v", err)
	}

	for _, want := range []string{
		`define available_externally void @"runtime.gcPush1"`,
		`define available_externally void @"runtime.gcPop"`,
		`define internal void @"__llgo.inline.gcWriteBarrier"`,
		`define internal void @"__llgo.inline.gcWriteBarrierRange"`,
		`alwaysinline`,
		`@"runtime.gcPhase"`,
		`tail call void @"runtime.gcWriteBarrier"`,
		`tail call void @"runtime.gcWriteBarrierRange"`,
	} {
		if !strings.Contains(ir, want) {
			t.Fatalf("missing %q in emitted LLVM IR:\n%s", want, ir)
		}
	}
}

func TestAttachRuntimeInlineHooksWasm32(t *testing.T) {
	cgu := lir.NewCGU("example.com/hookwasm", 4)
	voidT := cgu.AddType(lir.PhysVoid, 0, 1)
	ptrT := cgu.AddType(lir.PhysPtr, 4, 4)
	i32T := cgu.AddType(lir.PhysI32, 4, 4)

	// Pre-register a 0-block declaration for runtime.gcPush2 to ensure it is upgraded cleanly.
	_ = cgu.AddFunc(lir.FuncSpec{
		Sym:     "runtime.gcPush2",
		Linkage: lir.LinkExternal,
		Sig: lir.FuncSig{
			Params: []lir.ParamSpec{{TypeID: ptrT}, {TypeID: ptrT}},
		},
	})

	fn := cgu.AddFunc(lir.FuncSpec{
		Sym:     "example.com/hookwasm.Work",
		Linkage: lir.LinkExternal,
		Sig: lir.FuncSig{
			Params: []lir.ParamSpec{{TypeID: ptrT}, {TypeID: ptrT}},
		},
	})
	b0 := fn.AddBlock()
	tls := fn.AddValue(b0, lir.OpParam, ptrT, 0, "tls")
	dst := fn.AddValue(b0, lir.OpParam, ptrT, 1, "dst")
	frame := fn.AddValue(b0, lir.OpStackAlloc, ptrT, 16, "sf")
	sz := fn.AddValue(b0, lir.OpConstInt, i32T, 8, "")
	_ = fn.AddValue(b0, lir.OpCall, voidT, 0, "runtime.gcPush2", tls, frame)
	_ = fn.AddValue(b0, lir.OpCall, voidT, 0, "runtime.gcWriteBarrierRange", tls, dst, sz)
	fn.SetBlock(b0, lir.BlockRet, nil, nil)

	if err := lower.AttachRuntimeInlineHooks(cgu, 4); err != nil {
		t.Fatalf("AttachRuntimeInlineHooks(wasm32): %v", err)
	}
	spec, err := target.Resolve("wasip1", "wasm", "")
	if err != nil {
		t.Fatal(err)
	}
	ir, err := llvm.EmitIR(cgu, backend.Options{Target: spec, OptLevel: backend.OptO2})
	if err != nil {
		t.Fatalf("EmitIR(wasm32): %v", err)
	}
	for _, want := range []string{
		`define available_externally void @"runtime.gcPush2"`,
		`define internal void @"__llgo.inline.gcWriteBarrierRange"`,
		`i32 %p2`,
	} {
		if !strings.Contains(ir, want) {
			t.Fatalf("missing %q in wasm32 IR:\n%s", want, ir)
		}
	}
}
