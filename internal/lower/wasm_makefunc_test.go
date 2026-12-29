package lower_test

import (
	"os/exec"
	"slices"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/backend/llvm"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower"
	"github.com/xgo-dev/llgo/target"
)

// TestWasmMakeFuncCollectAndBuildCGU verifies normalized Wasm signature
// extraction from both defined functions and OpCallIndirect sites, sorted
// rtWasmSigTable construction, and LLVM IR / clang wasm32 compilation of the
// synthesized llgo.wasm.makefunc adapter module.
func TestWasmMakeFuncCollectAndBuildCGU(t *testing.T) {
	spec, err := target.Resolve("wasip1", "wasm", "")
	if err != nil {
		t.Fatalf("target.Resolve(wasip1/wasm): %v", err)
	}

	src := lir.NewCGU("example.com/wasmprobe", spec.PtrSize())
	voidT := src.AddType(lir.PhysVoid, 0, 1)
	i32T := src.AddType(lir.PhysI32, 4, 4)
	i64T := src.AddType(lir.PhysI64, 8, 8)
	f32T := src.AddType(lir.PhysF32, 4, 4)
	f64T := src.AddType(lir.PhysF64, 8, 8)
	ptrT := src.AddType(lir.PhysPtr, spec.PtrSize(), spec.PtrSize())
	strT := src.AddStructType(16, 8, false, ptrT, i64T)
	sliceT := src.AddStructType(24, 8, false, ptrT, i64T, i64T)
	pairF64T := src.AddStructType(16, 8, false, f64T, f32T)

	// 1. Defined scalar function: (i64, f64) -> f32  => "jd_f"
	fn1 := src.AddFunc(lir.FuncSpec{
		Sym:     "example.com/wasmprobe.f1",
		Linkage: lir.LinkExternal,
		Sig: lir.FuncSig{
			CallConv: lir.CCGo,
			Params:   []lir.ParamSpec{{TypeID: i64T}, {TypeID: f64T}},
			Results:  []lir.TypeID{f32T},
		},
	})
	b1 := fn1.AddBlock()
	cZeroF32 := fn1.AddValue(b1, lir.OpConstFloat, f32T, 0, "")
	fn1.SetBlock(b1, lir.BlockRet, []lir.ValueID{cZeroF32}, nil)

	// 2. Defined function returning 2-leaf aggregate (hidden sret on Wasm32):
	//    (str) -> {f64, f32} => leading hidden sret 'i' + "ij" => "iij_v"
	fn2 := src.AddFunc(lir.FuncSpec{
		Sym:     "example.com/wasmprobe.f2",
		Linkage: lir.LinkExternal,
		Sig: lir.FuncSig{
			CallConv: lir.CCGo,
			Params:   []lir.ParamSpec{{TypeID: strT}},
			Results:  []lir.TypeID{pairF64T},
		},
	})
	b2 := fn2.AddBlock()
	zPair := fn2.AddValue(b2, lir.OpConstZero, pairF64T, 0, "")
	fn2.SetBlock(b2, lir.BlockRet, []lir.ValueID{zPair}, nil)

	// 3. OpCallIndirect with explicit sret + slice param: (ptr, ptr, slice) -> void => "iiijj_v"
	fn3 := src.AddFunc(lir.FuncSpec{
		Sym:     "example.com/wasmprobe.caller",
		Linkage: lir.LinkExternal,
		Sig: lir.FuncSig{
			CallConv: lir.CCGo,
			Params:   []lir.ParamSpec{{TypeID: ptrT}, {TypeID: ptrT}, {TypeID: ptrT}, {TypeID: sliceT}},
			Results:  []lir.TypeID{i32T},
		},
	})
	b3 := fn3.AddBlock()
	pFn := fn3.AddValue(b3, lir.OpParam, ptrT, 0, "")
	pSret := fn3.AddValue(b3, lir.OpParam, ptrT, 1, "")
	pRecv := fn3.AddValue(b3, lir.OpParam, ptrT, 2, "")
	pSl := fn3.AddValue(b3, lir.OpParam, sliceT, 3, "")
	callID := fn3.AddValue(b3, lir.OpCallIndirect, voidT, int64(lir.CCGo), "", pFn, pSret, pRecv, pSl)
	fn3.SetCallSig(callID, lir.FuncSig{
		CallConv: lir.CCGo,
		Params: []lir.ParamSpec{
			{TypeID: ptrT, Attr: lir.ParamSRet, ByValSize: 24},
			{TypeID: ptrT},
			{TypeID: sliceT},
		},
	})
	cZeroI32 := fn3.AddValue(b3, lir.OpConstInt, i32T, 0, "")
	fn3.SetBlock(b3, lir.BlockRet, []lir.ValueID{cZeroI32}, nil)
	src.Freeze()

	sigs := lower.CollectWasmCallSigs(src, spec)
	for _, want := range []string{"jd_f", "iij_v", "iiijj_v"} {
		if !slices.Contains(sigs, want) {
			t.Fatalf("CollectWasmCallSigs missing %q; got %v", want, sigs)
		}
	}

	cgu, err := lower.BuildWasmMakeFuncCGU(spec, sigs)
	if err != nil {
		t.Fatalf("BuildWasmMakeFuncCGU: %v", err)
	}
	for _, wantSym := range []string{
		"runtime.rtWasmSigTablePtr",
		"runtime.rtWasmSigTableLen",
		"__llgo.wasm.mf.jd_f",
		"__llgo.wasm.mv.jd_f",
		"__llgo.wasm.rc.jd_f",
		"__llgo.wasm.mf.iij_v",
		"__llgo.wasm.mv.iij_v",
		"__llgo.wasm.rc.iij_v",
		"__llgo.wasm.mf.iiijj_v",
		"__llgo.wasm.mv.iiijj_v",
		"__llgo.wasm.rc.iiijj_v",
		"__llgo.wasm.mf.jj_j",
	} {
		fn := cgu.Func(wantSym)
		if fn == nil || fn.NumBlocks() == 0 {
			t.Fatalf("BuildWasmMakeFuncCGU missing defined func %q", wantSym)
		}
	}

	ir, err := llvm.EmitIR(cgu, backend.Options{Target: spec, EmitIR: true})
	if err != nil {
		t.Fatalf("llvm.EmitIR(llgo.wasm.makefunc): %v", err)
	}
	if !strings.Contains(ir, `@"__llgo.wasm.mf.jd_f"`) || !strings.Contains(ir, `@"runtime.rtWasmSigTablePtr"`) {
		t.Fatalf("emitted IR missing expected adapter or table accessor")
	}

	if clangPath, err := exec.LookPath("clang"); err == nil {
		cmd := exec.Command(clangPath, "--target=wasm32-unknown-wasip1", "-x", "ir", "-c", "-O1", "-o", t.TempDir()+"/adapters.o", "-")
		cmd.Stdin = strings.NewReader(ir)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("clang wasm32 compile of llgo.wasm.makefunc failed: %v\n%s", err, string(out))
		}
	}
}
