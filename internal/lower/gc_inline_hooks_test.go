package lower_test

import (
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/backend/llvm"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower"
	"github.com/xgo-dev/llgo/internal/ssa"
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

	spec, err := target.Resolve("darwin", "arm64", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := lower.AttachRuntimeInlineHooksForTarget(cgu, 8, spec); err != nil {
		t.Fatalf("AttachRuntimeInlineHooksForTarget: %v", err)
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
		`load atomic i32, ptr @"runtime.gcPhase" acquire, align 4`,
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

	spec, err := target.Resolve("wasip1", "wasm", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := lower.AttachRuntimeInlineHooksForTarget(cgu, 4, spec); err != nil {
		t.Fatalf("AttachRuntimeInlineHooksForTarget(wasm32): %v", err)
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

func TestAttachRuntimeInlineHooksExternalTLS(t *testing.T) {
	makeCGU := func(addrSize int64) *lir.CGU {
		cgu := lir.NewCGU("example.com/tlshook", addrSize)
		voidT := cgu.AddType(lir.PhysVoid, 0, 1)
		ptrT := cgu.AddType(lir.PhysPtr, addrSize, addrSize)
		fn := cgu.AddFunc(lir.FuncSpec{
			Sym:     "example.com/tlshook.UseTLS",
			Linkage: lir.LinkExternal,
			Sig:     lir.FuncSig{Results: []lir.TypeID{ptrT}},
		})
		b0 := fn.AddBlock()
		tls := fn.AddValue(b0, lir.OpCall, ptrT, 0, "runtime.tlsPtr")
		_ = fn.AddValue(b0, lir.OpCall, voidT, 0, "runtime.setClosureCtx", tls)
		ctx := fn.AddValue(b0, lir.OpCall, ptrT, 0, "runtime.getClosureCtx")
		fn.SetBlock(b0, lir.BlockRet, []ssa.ValueID{ctx}, nil)
		return cgu
	}

	// Native OS target emits external thread_local(initialexec) global i8.
	nativeSpec, err := target.Resolve("darwin", "arm64", "")
	if err != nil {
		t.Fatal(err)
	}
	cguNative := makeCGU(8)
	if err := lower.AttachRuntimeInlineHooksForTarget(cguNative, 8, nativeSpec); err != nil {
		t.Fatalf("AttachRuntimeInlineHooksForTarget(darwin/arm64): %v", err)
	}
	irNative, err := llvm.EmitIR(cguNative, backend.Options{Target: nativeSpec, OptLevel: backend.OptO2})
	if err != nil {
		t.Fatalf("EmitIR(native): %v", err)
	}
	for _, want := range []string{
		`@"runtime.gTLS" = external thread_local(initialexec) global i8`,
		`define available_externally ptr @"runtime.tlsPtr"`,
		`define available_externally ptr @"runtime.getClosureCtx"`,
		`define available_externally void @"runtime.setClosureCtx"`,
	} {
		if !strings.Contains(irNative, want) {
			t.Fatalf("missing %q in native IR:\n%s", want, irNative)
		}
	}

	// Wasm and baremetal targets must NOT emit thread_local on runtime.gTLS.
	wasmSpec, err := target.Resolve("wasip1", "wasm", "")
	if err != nil {
		t.Fatal(err)
	}
	bareSpec := &target.Spec{GOOS: "none", GOARCH: "arm", Triple: "armv7em-none-eabi"}
	for _, tc := range []struct {
		name     string
		addrSize int64
		wordSize int64
		spec     *target.Spec
	}{
		{"wasip1/wasm", 4, 8, wasmSpec},
		{"none/arm", 4, 4, bareSpec},
	} {
		cgu := makeCGU(tc.addrSize)
		if err := lower.AttachRuntimeInlineHooksForTarget(cgu, tc.wordSize, tc.spec); err != nil {
			t.Fatalf("AttachRuntimeInlineHooksForTarget(%s): %v", tc.name, err)
		}
		var gTLS *lir.Global
		for i := range cgu.Globals {
			if cgu.Globals[i].Sym == "runtime.gTLS" {
				gTLS = &cgu.Globals[i]
				break
			}
		}
		if gTLS == nil {
			t.Fatalf("%s: expected external runtime.gTLS decl", tc.name)
		}
		if gTLS.TLSModel != lir.TLSNone {
			t.Fatalf("%s: expected TLSNone for runtime.gTLS, got %v", tc.name, gTLS.TLSModel)
		}
	}

	// A CGU referencing only runtime.coroSuspend also references runtime.gTLS
	// and must emit the matching external thread_local(initialexec) decl on OS targets.
	cguCoro := lir.NewCGU("example.com/corohook", 8)
	voidT := cguCoro.AddType(lir.PhysVoid, 0, 1)
	ptrT := cguCoro.AddType(lir.PhysPtr, 8, 8)
	i32T := cguCoro.AddType(lir.PhysI32, 4, 4)
	cfn := cguCoro.AddFunc(lir.FuncSpec{
		Sym:     "example.com/corohook.SuspendOnly",
		Linkage: lir.LinkExternal,
		Sig:     lir.FuncSig{Params: []lir.ParamSpec{{TypeID: ptrT}}},
	})
	cb0 := cfn.AddBlock()
	cframe := cfn.AddValue(cb0, lir.OpParam, ptrT, 0, "frame")
	c1 := cfn.AddValue(cb0, lir.OpConstInt, i32T, 1, "")
	_ = cfn.AddValue(cb0, lir.OpCall, voidT, 0, "runtime.coroSuspend", c1, cframe)
	cfn.SetBlock(cb0, lir.BlockRet, nil, nil)
	if err := lower.AttachRuntimeInlineHooksForTarget(cguCoro, 8, nativeSpec); err != nil {
		t.Fatalf("AttachRuntimeInlineHooksForTarget(coroSuspend): %v", err)
	}
	var coroGTLS *lir.Global
	for i := range cguCoro.Globals {
		if cguCoro.Globals[i].Sym == "runtime.gTLS" {
			coroGTLS = &cguCoro.Globals[i]
			break
		}
	}
	if coroGTLS == nil || coroGTLS.TLSModel != lir.TLSInitialExec {
		t.Fatalf("coroSuspend: expected TLSInitialExec external runtime.gTLS decl, got %+v", coroGTLS)
	}
}
