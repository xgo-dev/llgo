package llvmfmv_test

import (
	"os/exec"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/backend/llvm"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/llvmfmv"
	"github.com/xgo-dev/llgo/internal/ssa"
)

func buildWideABICGU() *lir.CGU {
	cgu := lir.NewCGU("demo.wideabi", 8)
	voidT, i1T, _, i32T, _, ptrT, emptyT := addBaseTypes(cgu)
	v8i32 := cgu.AddVecType(i32T, 8)
	v16i32 := cgu.AddVecType(i32T, 16)
	lpadT := cgu.AddStructType(16, 8, false, ptrT, i32T)

	// 1. Wide 512-bit callee with no explicit TargetFeatures (simulates
	//    bridge.Uint32x16 methods and vectorcall.Add512).
	add512 := cgu.AddFunc(lir.FuncSpec{
		Sym:     "demo.Add512",
		Linkage: lir.LinkExternal,
		Sig: lir.FuncSig{
			CallConv: lir.CCGo,
			Params:   []lir.ParamSpec{{TypeID: v16i32}, {TypeID: v16i32}},
			Results:  []lir.TypeID{v16i32},
		},
	})
	ab0 := add512.AddBlock()
	ap0 := add512.AddValue(ab0, lir.OpParam, v16i32, 0, "")
	ap1 := add512.AddValue(ab0, lir.OpParam, v16i32, 1, "")
	asum := add512.AddValue(ab0, lir.OpIAdd, v16i32, 0, "", ap0, ap1)
	add512.SetBlock(ab0, lir.BlockRet, []ssa.ValueID{asum}, nil)

	// 2. Wide 256-bit callee that also checks archsimd.X86.AVX() dynamically;
	//    its +avx signature floor must NOT fold the independent Go AVX() query.
	check256 := cgu.AddFunc(lir.FuncSpec{
		Sym:     "demo.Check256",
		Linkage: lir.LinkExternal,
		Sig: lir.FuncSig{
			CallConv: lir.CCGo,
			Params:   []lir.ParamSpec{{TypeID: v8i32}},
			Results:  []lir.TypeID{i1T},
		},
	})
	cb0 := check256.AddBlock()
	_ = check256.AddValue(cb0, lir.OpParam, v8i32, 0, "")
	cz := check256.AddValue(cb0, lir.OpConstZero, emptyT, 0, "")
	cq := check256.AddValue(cb0, lir.OpCall, i1T, int64(lir.CCGo), llvmfmv.X86QuerySym("AVX"), cz)
	check256.SetBlock(cb0, lir.BlockRet, []ssa.ValueID{cq}, nil)

	// 3. Scalar-signature caller with an unguarded indirect 256-bit BlockInvoke
	//    (exercises FMV fast direct call + guard_base transfer adapter + invoke reload).
	inv256 := cgu.AddFunc(lir.FuncSpec{
		Sym:     "demo.InvokeWide256",
		Linkage: lir.LinkExternal,
		Sig: lir.FuncSig{
			CallConv: lir.CCGo,
			Params:   []lir.ParamSpec{{TypeID: ptrT}, {TypeID: ptrT}, {TypeID: ptrT}},
		},
	})
	ib0 := inv256.AddBlock()
	ibNorm := inv256.AddBlock()
	ibUnw := inv256.AddBlock()
	ipFn := inv256.AddValue(ib0, lir.OpParam, ptrT, 0, "")
	ipSrc := inv256.AddValue(ib0, lir.OpParam, ptrT, 1, "")
	ipDst := inv256.AddValue(ib0, lir.OpParam, ptrT, 2, "")
	iv := inv256.AddValue(ib0, lir.OpLoad, v8i32, 8, "", ipSrc)
	icall := inv256.AddValue(ib0, lir.OpCallIndirect, v8i32, int64(lir.CCGo), "", ipFn, iv)
	inv256.SetCallSig(icall, lir.FuncSig{
		CallConv: lir.CCGo,
		Params:   []lir.ParamSpec{{TypeID: v8i32}},
		Results:  []lir.TypeID{v8i32},
	})
	inv256.SetBlock(ib0, lir.BlockInvoke, []ssa.ValueID{icall}, []ssa.BlockID{ibNorm, ibUnw})
	_ = inv256.AddValue(ibNorm, lir.OpStore, voidT, 8, "", ipDst, icall)
	inv256.SetBlock(ibNorm, lir.BlockRet, nil, nil)
	lp := inv256.AddValue(ibUnw, lir.OpLandingPad, lpadT, 0, "")
	_ = inv256.AddValue(ibUnw, lir.OpResume, voidT, 0, "", lp)
	inv256.SetBlock(ibUnw, lir.BlockUnreachable, nil, nil)

	// 4. VBMI2-guarded 512-bit call returning an independent X86.AVX512() query:
	//    VBMI2 must authorize ZMM calls without folding X86.AVX512() to true.
	vbmi2 := cgu.AddFunc(lir.FuncSpec{
		Sym:     "demo.VBMI2Calls512",
		Linkage: lir.LinkExternal,
		Sig: lir.FuncSig{
			CallConv: lir.CCGo,
			Params:   []lir.ParamSpec{{TypeID: ptrT}, {TypeID: ptrT}},
			Results:  []lir.TypeID{i1T},
		},
	})
	vb0 := vbmi2.AddBlock()
	vbTake := vbmi2.AddBlock()
	vbSkip := vbmi2.AddBlock()
	vpDst := vbmi2.AddValue(vb0, lir.OpParam, ptrT, 0, "")
	vpSrc := vbmi2.AddValue(vb0, lir.OpParam, ptrT, 1, "")
	vz := vbmi2.AddValue(vb0, lir.OpConstZero, emptyT, 0, "")
	vqVBMI2 := vbmi2.AddValue(vb0, lir.OpCall, i1T, int64(lir.CCGo), llvmfmv.X86QuerySym("AVX512VBMI2"), vz)
	vbmi2.SetBlock(vb0, lir.BlockIf, []ssa.ValueID{vqVBMI2}, []ssa.BlockID{vbTake, vbSkip})

	vx := vbmi2.AddValue(vbTake, lir.OpLoad, v16i32, 8, "", vpSrc)
	vy := vbmi2.AddValue(vbTake, lir.OpCall, v16i32, int64(lir.CCGo), "demo.Add512", vx, vx)
	_ = vbmi2.AddValue(vbTake, lir.OpStore, voidT, 8, "", vpDst, vy)
	vq512 := vbmi2.AddValue(vbTake, lir.OpCall, i1T, int64(lir.CCGo), llvmfmv.X86QuerySym("AVX512"), vz)
	vbmi2.SetBlock(vbTake, lir.BlockRet, []ssa.ValueID{vq512}, nil)

	vFalse := vbmi2.AddValue(vbSkip, lir.OpConstInt, i1T, 0, "")
	vbmi2.SetBlock(vbSkip, lir.BlockRet, []ssa.ValueID{vFalse}, nil)

	if err := cgu.VerifyAndFreeze(); err != nil {
		panic(err)
	}
	return cgu
}

func TestX86WideVectorSignatureFloorAndNarrowAdapters(t *testing.T) {
	for _, goos := range []string{"linux", "windows"} {
		t.Run(goos+"_amd64", func(t *testing.T) {
			spec := testSpec(goos, "amd64", "", "")
			cgu := buildWideABICGU()
			ir, err := llvm.EmitIR(cgu, backend.Options{Target: spec, EmitIR: true})
			if err != nil {
				t.Fatalf("EmitIR(%s): %v", goos, err)
			}

			// 1. Add512 receives +avx,+avx512f so callers and callees agree on ZMM ABI.
			if !strings.Contains(ir, `"target-features"="+avx,+avx512f"`) {
				t.Fatalf("expected +avx,+avx512f signature floor in IR:\n%s", ir)
			}
			// 2. Check256 gets +avx floor without folding the independent X86.AVX() call.
			checkBody := extractLLVMFunc(ir, "demo.Check256")
			if !strings.Contains(checkBody, `(simd/archsimd.X86Features).AVX`) {
				t.Errorf("wide-signature +avx floor must not fold independent X86.AVX() query:\n%s", checkBody)
			}
			// 3. InvokeWide256 gets guard_avx (direct invoke) + guard_base (adapted invoke + reload).
			fastInv := extractLLVMFunc(ir, "demo.InvokeWide256.__llgo_fmv_guard_avx")
			baseInv := extractLLVMFunc(ir, "demo.InvokeWide256.__llgo_fmv_guard_base")
			if fastInv == "" || baseInv == "" {
				t.Fatalf("missing FMV clones for demo.InvokeWide256:\n%s", ir)
			}
			if strings.Contains(fastInv, "__llgo_fmv_wide_") {
				t.Errorf("guard_avx fast path should invoke wide callee directly without adapter:\n%s", fastInv)
			}
			if !strings.Contains(baseInv, "__llgo_fmv_wide_") || !strings.Contains(baseInv, "invoke void @\"demo.wideabi.__llgo_fmv_wide_") {
				t.Errorf("guard_base should adapt narrow-to-wide invoke via transfer helper:\n%s", baseInv)
			}
			// 4. VBMI2Calls512 guard_avx512vbmi2 keeps X86.AVX512() dynamic instead of folding true.
			vbmi2Fast := extractLLVMFunc(ir, "demo.VBMI2Calls512.__llgo_fmv_guard_avx512vbmi2")
			if vbmi2Fast == "" {
				t.Fatalf("missing guard_avx512vbmi2 clone:\n%s", ir)
			}
			if !strings.Contains(vbmi2Fast, `(simd/archsimd.X86Features).AVX512`) {
				t.Errorf("VBMI2 clone must not fold independent X86.AVX512() query:\n%s", vbmi2Fast)
			}

			if _, err := exec.LookPath("clang"); err == nil {
				be, err := llvm.New(llvm.Config{})
				if err != nil {
					t.Fatalf("llvm.New: %v", err)
				}
				defer be.Close()
				out, err := be.CompileCGU(cgu, backend.Options{Target: spec, OptLevel: 2, EmitObject: true})
				if err != nil {
					t.Fatalf("CompileCGU(%s/amd64): %v", goos, err)
				}
				if len(out.Object) == 0 {
					t.Fatalf("empty object for %s/amd64", goos)
				}
			}
		})
	}
}
