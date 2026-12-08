package llvmgen_test

import (
	"github.com/xgo-dev/llgo/types"
	"go/constant"
	"go/token"
	"strings"
	"testing"

	llabi "github.com/xgo-dev/llgo/cmd/compiler/abi"
	"github.com/xgo-dev/llgo/cmd/compiler/llvmgen"
	"github.com/xgo-dev/llgo/cmd/compiler/llvmgen/ssatest"
	"github.com/xgo-dev/llvm"
)

func TestOpenCodedDirectDeferSlotIR(t *testing.T) {
	prog := ssatest.NewProgram(t, nil)
	pkg := prog.NewPackage("opendefer", "opendefer")

	params := types.NewTuple(types.NewParam(token.NoPos, nil, "x", types.Typ[types.Int64]))
	sig := types.NewSignatureType(nil, nil, nil, params, nil, false)
	callee := pkg.NewFunc("callee", sig, llvmgen.GoDecl)
	cb := callee.MakeBody(1)
	cb.Return()
	cb.EndBuild()

	// SJLJ mode: direct stack slot uses { i64 } (no prev/id header) and volatile accesses.
	fn := pkg.NewFunc("sjljDirect", sig, llvmgen.GoDecl)
	b := fn.MakeBody(1)
	attachOpenDeferRecover(fn, b)
	b.Defer(llvmgen.DeferAlways, callee.Expr, llvmgen.Builder.Call, fn.Param(0))
	b.RunDefers()
	b.Return()
	b.EndBuild()

	// Second DeferAlways after an active defer gets a deferBits guard.
	fn2 := pkg.NewFunc("twoAlways", sig, llvmgen.GoDecl)
	b2 := fn2.MakeBody(1)
	attachOpenDeferRecover(fn2, b2)
	b2.Defer(llvmgen.DeferAlways, callee.Expr, llvmgen.Builder.Call, fn2.Param(0))
	b2.Defer(llvmgen.DeferAlways, callee.Expr, llvmgen.Builder.Call, b2.Const(constant.MakeInt64(99), prog.Int64()))
	b2.RunDefers()
	b2.Return()
	b2.EndBuild()

	// noSetjmp mode with single RunDefers: zero ThreadDeferSlot, zero sigsetjmp, zero indirectbr, zero switch.
	fnNoSJ := pkg.NewFunc("noSetjmpSingle", sig, llvmgen.GoDecl)
	bNoSJ := fnNoSJ.MakeBody(1)
	attachOpenDeferRecover(fnNoSJ, bNoSJ)
	fnNoSJ.SetDeferNoSetjmp(true)
	bNoSJ.Defer(llvmgen.DeferAlways, callee.Expr, llvmgen.Builder.Call, fnNoSJ.Param(0))
	bNoSJ.RunDefers()
	bNoSJ.Return()
	bNoSJ.EndBuild()

	// noSetjmp mode with two RunDefers: uses local switch instead of indirectbr/blockaddress.
	fnMulti := pkg.NewFunc("noSetjmpMulti", sig, llvmgen.GoDecl)
	bMulti := fnMulti.MakeBody(1)
	attachOpenDeferRecover(fnMulti, bMulti)
	fnMulti.SetDeferNoSetjmp(true)
	bMulti.Defer(llvmgen.DeferInCond, callee.Expr, llvmgen.Builder.Call, fnMulti.Param(0))
	bMulti.RunDefers()
	bMulti.RunDefers()
	bMulti.Return()
	bMulti.EndBuild()

	if err := llvm.VerifyModule(pkg.Module(), llvm.ReturnStatusAction); err != nil {
		t.Fatalf("VerifyModule failed: %v\n%s", err, pkg.Module().String())
	}

	ir := pkg.Module().String()

	sjljIR := openDeferFunctionIR(t, ir, "sjljDirect")
	if strings.Contains(sjljIR, "{ ptr, i64, i64 }") {
		t.Fatalf("sjljDirect still allocated linked-list node header:\n%s", sjljIR)
	}
	if !strings.Contains(sjljIR, "store volatile i64") || !strings.Contains(sjljIR, "load volatile i64") {
		t.Fatalf("sjljDirect direct stack slot must use volatile load/store across sigsetjmp:\n%s", sjljIR)
	}

	twoIR := openDeferFunctionIR(t, ir, "twoAlways")
	if !strings.Contains(twoIR, "or i64") || !strings.Contains(twoIR, "and i64") {
		t.Fatalf("twoAlways must guard subsequent DeferAlways with deferBits:\n%s", twoIR)
	}

	noSJIR := openDeferFunctionIR(t, ir, "noSetjmpSingle")
	for _, forbidden := range []string{"ThreadDeferSlot", "sigsetjmp", "setjmp", "Rethrow", "indirectbr", "blockaddress", "switch ", "volatile"} {
		if strings.Contains(noSJIR, forbidden) {
			t.Fatalf("noSetjmpSingle unexpectedly contains %q:\n%s", forbidden, noSJIR)
		}
	}
	if !strings.Contains(noSJIR, "call void @callee(i64") {
		t.Fatalf("noSetjmpSingle missing deferred call:\n%s", noSJIR)
	}

	multiIR := openDeferFunctionIR(t, ir, "noSetjmpMulti")
	for _, forbidden := range []string{"ThreadDeferSlot", "sigsetjmp", "setjmp", "Rethrow", "indirectbr", "blockaddress"} {
		if strings.Contains(multiIR, forbidden) {
			t.Fatalf("noSetjmpMulti unexpectedly contains %q:\n%s", forbidden, multiIR)
		}
	}
	if !strings.Contains(multiIR, "switch i64") {
		t.Fatalf("noSetjmpMulti expected local switch dispatch for multiple RunDefers:\n%s", multiIR)
	}
}

func TestOpenCodedDeferDynamicFallbackIR(t *testing.T) {
	prog := ssatest.NewProgram(t, nil)
	pkg := prog.NewPackage("opendeferfallback", "opendeferfallback")

	params := types.NewTuple(types.NewParam(token.NoPos, nil, "x", types.Typ[types.Int64]))
	sig := types.NewSignatureType(nil, nil, nil, params, nil, false)
	callee := pkg.NewFunc("callee", sig, llvmgen.GoDecl)
	cb := callee.MakeBody(1)
	cb.Return()
	cb.EndBuild()

	// 1. Interleaved loop -> non-loop -> loop: once a loop defer activates the
	//    dynamic list, subsequent non-loop defers also push onto the list.
	fnInterleave := pkg.NewFunc("loopMidLoop", sig, llvmgen.GoDecl)
	bi := fnInterleave.MakeBody(2)
	attachOpenDeferRecover(fnInterleave, bi)
	bi.Jump(fnInterleave.Block(1))
	bi.SetBlock(fnInterleave.Block(1))
	bi.Defer(llvmgen.DeferInLoop, callee.Expr, llvmgen.Builder.Call, bi.Const(constant.MakeInt64(1), prog.Int64()))
	bi.Defer(llvmgen.DeferAlways, callee.Expr, llvmgen.Builder.Call, bi.Const(constant.MakeInt64(2), prog.Int64()))
	bi.Defer(llvmgen.DeferInLoop, callee.Expr, llvmgen.Builder.Call, bi.Const(constant.MakeInt64(3), prog.Int64()))
	bi.RunDefers()
	bi.Return()
	bi.EndBuild()

	// 2. 65 sequential DeferAlways + 1 DeferInCond + 1 DeferAlways: bits 0..63
	//    are used by defers #2..#65, then #66 and #67 spill to the dynamic list.
	fnOverflow := pkg.NewFunc("overflow65AlwaysPlusCond", sig, llvmgen.GoDecl)
	// Leave room for the frame, the direct sites and just one list node.
	slotSize := prog.SizeOf(prog.Struct(prog.Int64()))
	listSize := prog.SizeOf(prog.Struct(prog.VoidPtr(), prog.Uintptr(), prog.Int64()))
	fnOverflow.SetEscapeStackBytes(llabi.MaxEscapeStackBytes - prog.SizeOf(prog.Defer()) - 65*slotSize - listSize)
	bo := fnOverflow.MakeBody(1)
	attachOpenDeferRecover(fnOverflow, bo)
	for i := int64(1); i <= 65; i++ {
		bo.Defer(llvmgen.DeferAlways, callee.Expr, llvmgen.Builder.Call, bo.Const(constant.MakeInt64(i), prog.Int64()))
	}
	bo.Defer(llvmgen.DeferInCond, callee.Expr, llvmgen.Builder.Call, bo.Const(constant.MakeInt64(66), prog.Int64()))
	bo.Defer(llvmgen.DeferAlways, callee.Expr, llvmgen.Builder.Call, bo.Const(constant.MakeInt64(67), prog.Int64()))
	bo.RunDefers()
	bo.Return()
	bo.EndBuild()

	if err := llvm.VerifyModule(pkg.Module(), llvm.ReturnStatusAction); err != nil {
		t.Fatalf("VerifyModule failed: %v\n%s", err, pkg.Module().String())
	}

	ir := pkg.Module().String()

	interleaveIR := openDeferFunctionIR(t, ir, "loopMidLoop")
	if !strings.Contains(interleaveIR, "alloca { ptr, i64, i64 }") {
		t.Fatalf("the non-loop list node should use its stack slot:\n%s", interleaveIR)
	}
	const freeNode = `call void @"github.com/xgo-dev/llgo/runtime/internal/runtime.FreeDeferNode"`
	if got := strings.Count(interleaveIR, freeNode); got != 2 {
		t.Fatalf("expected only the two repeated sites to free heap nodes, got %d:\n%s", got, interleaveIR)
	}
	overflowIR := openDeferFunctionIR(t, ir, "overflow65AlwaysPlusCond")
	if !strings.Contains(overflowIR, "load volatile { ptr, i64, i64 }") ||
		strings.Count(overflowIR, freeNode) != 1 {
		t.Fatalf("expected one stack-backed node and one heap node after bit overflow:\n%s", overflowIR)
	}
}

func attachOpenDeferRecover(fn llvmgen.Function, b llvmgen.Builder) {
	rec := fn.MakeBlock()
	fn.SetRecover(rec)
	b.SetBlock(rec)
	b.Return()
	b.SetBlock(fn.Block(0))
}

func openDeferFunctionIR(t *testing.T, ir, name string) string {
	t.Helper()
	_, body, ok := strings.Cut(ir, "define void @"+name+"(")
	if !ok {
		t.Fatalf("missing function %s in IR:\n%s", name, ir)
	}
	body, _, _ = strings.Cut(body, "\n}\n")
	return body
}

func TestOpenCodedDeferRejectsInvalidNoSetjmpUses(t *testing.T) {
	prog := ssatest.NewProgram(t, &llvmgen.Target{GOOS: "wasip1", GOARCH: "wasm"})
	pkg := prog.NewPackage("deferlimits", "deferlimits")
	callee := pkg.NewFunc("callee", llvmgen.NoArgsNoRet, llvmgen.GoDecl)
	for _, tc := range []struct {
		name, want string
		build      func(llvmgen.Function, llvmgen.Builder)
	}{
		{"stack", "defer stack requires a runtime defer frame", func(_ llvmgen.Function, b llvmgen.Builder) { b.DeferStack() }},
		{"drain", "defer stack requires a runtime defer frame", func(_ llvmgen.Function, b llvmgen.Builder) { b.DeferStackDrain() }},
		{"push", "defer stack requires a runtime defer frame", func(fn llvmgen.Function, b llvmgen.Builder) {
			b.DeferTo(fn, prog.Nil(prog.VoidPtr()), callee.Expr, llvmgen.Builder.Call)
		}},
		{"loop", "loop defer requires a runtime defer frame", func(_ llvmgen.Function, b llvmgen.Builder) {
			b.Defer(llvmgen.DeferInLoop, callee.Expr, llvmgen.Builder.Call)
		}},
		{"overflow", "too many conditional defers", func(_ llvmgen.Function, b llvmgen.Builder) {
			for i := 0; i <= prog.MaxDeferBits(); i++ {
				b.DeferRecover(llvmgen.DeferInCond, false, callee.Expr, llvmgen.Builder.Call)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fn := pkg.NewFunc(tc.name, llvmgen.NoArgsNoRet, llvmgen.GoDecl)
			b := fn.MakeBody(1)
			attachOpenDeferRecover(fn, b)
			fn.SetDeferNoSetjmp(true)
			defer func() {
				if got := recover(); got != tc.want {
					t.Errorf("panic = %v, want %q", got, tc.want)
				}
			}()
			tc.build(fn, b)
		})
	}
}

func TestOpenCodedDeferDirectStorageBoundaries(t *testing.T) {
	prog := ssatest.NewProgram(t, &llvmgen.Target{GOOS: "wasip1", GOARCH: "wasm"})
	prog.EnableGCRoots(true)
	pkg := prog.NewPackage("deferstorage", "deferstorage")
	zeroType := types.NewStruct(nil, nil)
	ptrType := types.NewPointer(types.Typ[types.Int64])
	params := types.NewTuple(
		types.NewParam(token.NoPos, nil, "p", ptrType),
		types.NewParam(token.NoPos, nil, "z", zeroType),
	)
	sig := types.NewSignatureType(nil, nil, nil, params, nil, false)
	callee := pkg.NewFunc("callee", sig, llvmgen.GoDecl)

	for _, tc := range []struct {
		name     string
		heap     bool
		noSetjmp bool
	}{
		{name: "stack"},
		{name: "heap", heap: true},
		{name: "heapWithoutSetjmp", heap: true, noSetjmp: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fn := pkg.NewFunc(tc.name, sig, llvmgen.GoDecl)
			if tc.heap {
				fn.SetEscapeStackBytes(llabi.MaxEscapeStackBytes)
			}
			b := fn.MakeBody(1)
			attachOpenDeferRecover(fn, b)
			fn.SetDeferNoSetjmp(tc.noSetjmp)
			b.DeferRecover(llvmgen.DeferAlways, false, callee.Expr, llvmgen.Builder.Call, fn.Param(0), fn.Param(1))
			b.RunDefers()
			b.Return()
			b.EndBuild()

			ir := openDeferFunctionIR(t, pkg.Module().String(), tc.name)
			if got := strings.Contains(ir, "FreeDeferNode"); got != tc.heap {
				t.Errorf("heap cleanup = %v, want %v:\n%s", got, tc.heap, ir)
			}
			if tc.heap && !strings.Contains(ir, "ptr null, ptr ") {
				t.Errorf("heap cleanup did not clear its root slot:\n%s", ir)
			}
			if !tc.heap && (strings.Contains(ir, "store volatile {},") || strings.Contains(ir, "load volatile {},")) {
				t.Errorf("emitted a volatile access to the empty argument:\n%s", ir)
			}
		})
	}
	if err := llvm.VerifyModule(pkg.Module(), llvm.ReturnStatusAction); err != nil {
		t.Fatalf("VerifyModule: %v\n%s", err, pkg.Module().String())
	}
}
