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
	"github.com/xgo-dev/llgo/target"
)

func testSpec(goos, goarch, cpu, features string) *target.Spec {
	spec, err := target.Resolve(goos, goarch, "")
	if err != nil {
		panic(err)
	}
	spec.CPU = cpu
	spec.Features = features
	return spec
}

func addBaseTypes(cgu *lir.CGU) (voidT, i1T, i8T, i32T, i64T, ptrT, emptyT lir.TypeID) {
	voidT = cgu.AddType(lir.PhysVoid, 0, 1)
	i1T = cgu.AddType(lir.PhysI1, 1, 1)
	i8T = cgu.AddType(lir.PhysI8, 1, 1)
	i32T = cgu.AddType(lir.PhysI32, 4, 4)
	i64T = cgu.AddType(lir.PhysI64, 8, 8)
	ptrT = cgu.AddType(lir.PhysPtr, 8, 8)
	emptyT = cgu.AddStructType(0, 1, false)
	return
}

func buildTieredX86CGU(linkage lir.Linkage) *lir.CGU {
	cgu := lir.NewCGU("demo.tiered", 8)
	_, i1T, _, i32T, _, ptrT, emptyT := addBaseTypes(cgu)
	v8i32 := cgu.AddVecType(i32T, 8)
	v16i32 := cgu.AddVecType(i32T, 16)

	fn := cgu.AddFunc(lir.FuncSpec{
		Sym:     "demo.TieredAdd",
		Linkage: linkage,
		Sig: lir.FuncSig{
			CallConv: lir.CCGo,
			Params:   []lir.ParamSpec{{TypeID: ptrT}, {TypeID: ptrT}},
			Results:  []lir.TypeID{i32T},
		},
	})
	b0 := fn.AddBlock()
	b512 := fn.AddBlock()
	bCheck2 := fn.AddBlock()
	b256 := fn.AddBlock()
	bBase := fn.AddBlock()

	pa := fn.AddValue(b0, lir.OpParam, ptrT, 0, "")
	pb := fn.AddValue(b0, lir.OpParam, ptrT, 1, "")
	zeroE := fn.AddValue(b0, lir.OpConstZero, emptyT, 0, "")
	q512 := fn.AddValue(b0, lir.OpCall, i1T, int64(lir.CCGo), llvmfmv.X86QuerySym("AVX512"), zeroE)
	fn.SetBlock(b0, lir.BlockIf, []ssa.ValueID{q512}, []ssa.BlockID{b512, bCheck2})

	a512 := fn.AddValue(b512, lir.OpLoad, v16i32, 4, "", pa)
	b512v := fn.AddValue(b512, lir.OpLoad, v16i32, 4, "", pb)
	s512 := fn.AddValue(b512, lir.OpIAdd, v16i32, 0, "", a512, b512v)
	c0a := fn.AddValue(b512, lir.OpConstInt, i32T, 0, "")
	r512 := fn.AddValue(b512, lir.OpSIMD, i32T, int64(lir.SIMDExtract), "", s512, c0a)
	fn.SetBlock(b512, lir.BlockRet, []ssa.ValueID{r512}, nil)

	q256 := fn.AddValue(bCheck2, lir.OpCall, i1T, int64(lir.CCGo), llvmfmv.X86QuerySym("AVX2"), zeroE)
	fn.SetBlock(bCheck2, lir.BlockIf, []ssa.ValueID{q256}, []ssa.BlockID{b256, bBase})

	a256 := fn.AddValue(b256, lir.OpLoad, v8i32, 4, "", pa)
	b256v := fn.AddValue(b256, lir.OpLoad, v8i32, 4, "", pb)
	s256 := fn.AddValue(b256, lir.OpIAdd, v8i32, 0, "", a256, b256v)
	c0b := fn.AddValue(b256, lir.OpConstInt, i32T, 0, "")
	r256 := fn.AddValue(b256, lir.OpSIMD, i32T, int64(lir.SIMDExtract), "", s256, c0b)
	fn.SetBlock(b256, lir.BlockRet, []ssa.ValueID{r256}, nil)

	as := fn.AddValue(bBase, lir.OpLoad, i32T, 4, "", pa)
	bs := fn.AddValue(bBase, lir.OpLoad, i32T, 4, "", pb)
	rs := fn.AddValue(bBase, lir.OpIAdd, i32T, 0, "", as, bs)
	fn.SetBlock(bBase, lir.BlockRet, []ssa.ValueID{rs}, nil)

	if err := cgu.VerifyAndFreeze(); err != nil {
		panic(err)
	}
	return cgu
}

func extractLLVMFunc(ir, sym string) string {
	ir = strings.ReplaceAll(ir, "\r\n", "\n")
	needle := `@"` + sym + `"(`
	offset := 0
	for {
		idx := strings.Index(ir[offset:], "define ")
		if idx < 0 {
			return ""
		}
		start := offset + idx
		lineEnd := strings.IndexByte(ir[start:], '\n')
		if lineEnd < 0 {
			return ""
		}
		header := ir[start : start+lineEnd]
		if (start == 0 || ir[start-1] == '\n') && strings.Contains(header, needle) {
			end := strings.Index(ir[start:], "\n}\n")
			if end < 0 {
				return ir[start:]
			}
			return ir[start : start+end+3]
		}
		offset = start + lineEnd + 1
	}
}

func TestX86TieredFMVCloningAndZeroHoisting(t *testing.T) {
	for _, tc := range []struct {
		name    string
		goos    string
		linkage lir.Linkage
	}{
		{name: "linux_amd64", goos: "linux", linkage: lir.LinkExternal},
		{name: "windows_amd64_weakodr", goos: "windows", linkage: lir.LinkWeakODR},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spec := testSpec(tc.goos, "amd64", "", "")
			cgu := buildTieredX86CGU(tc.linkage)
			ir, err := llvm.EmitIR(cgu, backend.Options{Target: spec, EmitIR: true})
			if err != nil {
				t.Fatalf("EmitIR(%s): %v", tc.name, err)
			}

			dispBody := extractLLVMFunc(ir, "demo.TieredAdd")
			baseBody := extractLLVMFunc(ir, "demo.TieredAdd.__llgo_fmv_guard_base")
			avx2Body := extractLLVMFunc(ir, "demo.TieredAdd.__llgo_fmv_guard_avx2")
			avx512Body := extractLLVMFunc(ir, "demo.TieredAdd.__llgo_fmv_guard_avx2_avx512")
			if dispBody == "" || baseBody == "" || avx2Body == "" || avx512Body == "" {
				t.Fatalf("missing FMV functions in IR:\n%s", ir)
			}

			for _, bad := range []string{"<8 x i32>", "<16 x i32>"} {
				if strings.Contains(dispBody, bad) {
					t.Errorf("dispatcher leaked %s:\n%s", bad, dispBody)
				}
				if strings.Contains(baseBody, bad) {
					t.Errorf("guard_base leaked dead %s:\n%s", bad, baseBody)
				}
			}
			if !strings.Contains(avx2Body, "<8 x i32>") || strings.Contains(avx2Body, "<16 x i32>") {
				t.Errorf("guard_avx2 unexpected body:\n%s", avx2Body)
			}
			if !strings.Contains(avx512Body, "<16 x i32>") || strings.Contains(avx512Body, "<8 x i32>") {
				t.Errorf("guard_avx2_avx512 unexpected body:\n%s", avx512Body)
			}
			if !strings.Contains(ir, `"target-features"="+avx,+avx2"`) {
				t.Errorf("missing +avx,+avx2 attribute group in IR:\n%s", ir)
			}
			if !strings.Contains(ir, `"target-features"="+avx,+avx2,+avx512f,+avx512cd,+avx512bw,+avx512dq,+avx512vl"`) {
				t.Errorf("missing AVX-512 attribute group in IR:\n%s", ir)
			}
			if tc.goos == "windows" && !strings.Contains(ir, `$"demo.TieredAdd" = comdat any`) {
				t.Errorf("missing Windows COFF COMDAT on WeakODR FMV dispatcher:\n%s", ir)
			}

			if _, err := exec.LookPath("clang"); err == nil {
				be, err := llvm.New(llvm.Config{})
				if err != nil {
					t.Fatalf("llvm.New: %v", err)
				}
				defer be.Close()
				out, err := be.CompileCGU(cgu, backend.Options{Target: spec, OptLevel: 2, EmitObject: true})
				if err != nil {
					t.Fatalf("CompileCGU(%s): %v", tc.name, err)
				}
				if len(out.Object) == 0 {
					t.Fatalf("CompileCGU(%s) returned empty object", tc.name)
				}
			}
		})
	}
}

func TestX86BaselineV3V4FoldsGuards(t *testing.T) {
	cgu := buildTieredX86CGU(lir.LinkExternal)

	v4Spec := testSpec("linux", "amd64", "x86-64-v4", "")
	irV4, err := llvm.EmitIR(cgu, backend.Options{Target: v4Spec, EmitIR: true})
	if err != nil {
		t.Fatalf("EmitIR(v4): %v", err)
	}
	if strings.Contains(irV4, "__llgo_fmv_guard_") {
		t.Fatalf("x86-64-v4 should fold AVX512 guard inline without FMV clones:\n%s", irV4)
	}
	bodyV4 := extractLLVMFunc(irV4, "demo.TieredAdd")
	if !strings.Contains(bodyV4, "<16 x i32>") || strings.Contains(bodyV4, "<8 x i32>") {
		t.Fatalf("x86-64-v4 should keep only 512-bit path:\n%s", bodyV4)
	}

	v3Spec := testSpec("linux", "amd64", "x86-64-v3", "")
	irV3, err := llvm.EmitIR(cgu, backend.Options{Target: v3Spec, EmitIR: true})
	if err != nil {
		t.Fatalf("EmitIR(v3): %v", err)
	}
	if !strings.Contains(irV3, "demo.TieredAdd.__llgo_fmv_guard_avx512") {
		t.Fatalf("x86-64-v3 expected avx512 clone:\n%s", irV3)
	}
	if strings.Contains(irV3, `demo.TieredAdd.__llgo_fmv_guard_avx2"`) {
		t.Fatalf("x86-64-v3 should not emit redundant avx2 clone:\n%s", irV3)
	}
	baseV3 := extractLLVMFunc(irV3, "demo.TieredAdd.__llgo_fmv_guard_base")
	if !strings.Contains(baseV3, "<8 x i32>") || strings.Contains(baseV3, "<16 x i32>") {
		t.Fatalf("x86-64-v3 base clone should keep 256-bit path and prune 512-bit:\n%s", baseV3)
	}
}

func TestX86VPCLMULQDQAndUnguardedIntrinsicOutlining(t *testing.T) {
	cgu := lir.NewCGU("demo.clmul", 8)
	_, i1T, i8T, i32T, i64T, _, emptyT := addBaseTypes(cgu)
	v8i64 := cgu.AddVecType(i64T, 8)
	v4i32 := cgu.AddVecType(i32T, 4)

	fn := cgu.AddFunc(lir.FuncSpec{
		Sym: "demo.Clmul512",
		Sig: lir.FuncSig{
			CallConv: lir.CCGo,
			Params:   []lir.ParamSpec{{TypeID: v8i64}, {TypeID: v8i64}, {TypeID: i8T}},
			Results:  []lir.TypeID{v8i64},
		},
	})
	b0 := fn.AddBlock()
	bFast := fn.AddBlock()
	bSlow := fn.AddBlock()
	px := fn.AddValue(b0, lir.OpParam, v8i64, 0, "")
	py := fn.AddValue(b0, lir.OpParam, v8i64, 1, "")
	psel := fn.AddValue(b0, lir.OpParam, i8T, 2, "")
	zeroE := fn.AddValue(b0, lir.OpConstZero, emptyT, 0, "")
	q := fn.AddValue(b0, lir.OpCall, i1T, int64(lir.CCGo), llvmfmv.X86QuerySym("AVX512VPCLMULQDQ"), zeroE)
	fn.SetBlock(b0, lir.BlockIf, []ssa.ValueID{q}, []ssa.BlockID{bFast, bSlow})

	c0 := fn.AddValue(bFast, lir.OpConstInt, i8T, 0, "")
	pConst := fn.AddValue(bFast, lir.OpSIMD, v8i64, int64(lir.SIMDClmul), "", px, py, c0)
	pDyn := fn.AddValue(bFast, lir.OpSIMD, v8i64, int64(lir.SIMDClmul), "", pConst, py, psel)
	fn.SetBlock(bFast, lir.BlockRet, []ssa.ValueID{pDyn}, nil)

	xorv := fn.AddValue(bSlow, lir.OpXor, v8i64, 0, "", px, py)
	fn.SetBlock(bSlow, lir.BlockRet, []ssa.ValueID{xorv}, nil)

	shaFn := cgu.AddFunc(lir.FuncSpec{
		Sym: "demo.RawSHA",
		Sig: lir.FuncSig{
			CallConv: lir.CCGo,
			Params:   []lir.ParamSpec{{TypeID: v4i32}, {TypeID: v4i32}, {TypeID: v4i32}},
			Results:  []lir.TypeID{v4i32},
		},
	})
	sb := shaFn.AddBlock()
	s0 := shaFn.AddValue(sb, lir.OpParam, v4i32, 0, "")
	s1 := shaFn.AddValue(sb, lir.OpParam, v4i32, 1, "")
	s2 := shaFn.AddValue(sb, lir.OpParam, v4i32, 2, "")
	sRes := shaFn.AddValue(sb, lir.OpLLVMIntrinsic, v4i32, 0, "llvm.x86.sha256rnds2", s0, s1, s2)
	shaFn.SetBlock(sb, lir.BlockRet, []ssa.ValueID{sRes}, nil)

	if err := cgu.VerifyAndFreeze(); err != nil {
		t.Fatalf("VerifyAndFreeze: %v", err)
	}
	spec := testSpec("linux", "amd64", "", "")
	ir, err := llvm.EmitIR(cgu, backend.Options{Target: spec, EmitIR: true})
	if err != nil {
		t.Fatalf("EmitIR: %v", err)
	}
	fastBody := extractLLVMFunc(ir, "demo.Clmul512.__llgo_fmv_guard_avx512vpclmulqdq")
	if !strings.Contains(fastBody, `"llvm.x86.pclmulqdq.512"`) {
		t.Errorf("expected constant SIMDClmul upgrade to llvm.x86.pclmulqdq.512:\n%s", fastBody)
	}
	if !strings.Contains(ir, `switch i8`) {
		t.Errorf("expected 4-way switch in outlined dynamic VPCLMULQDQ leaf:\n%s", ir)
	}
	if !strings.Contains(ir, `"target-features"="+sha"`) {
		t.Errorf("expected unguarded SHA intrinsic outlined with +sha:\n%s", ir)
	}
	rawSHABody := extractLLVMFunc(ir, "demo.RawSHA")
	if strings.Contains(rawSHABody, `"llvm.x86.sha256rnds2"`) {
		t.Errorf("demo.RawSHA should call outlined leaf rather than raw sha256rnds2:\n%s", rawSHABody)
	}
}

func TestARM64PMULLFMVAndDarwinInline(t *testing.T) {
	cgu := lir.NewCGU("demo.arm64pmull", 8)
	_, i1T, i8T, _, i64T, _, emptyT := addBaseTypes(cgu)
	v2i64 := cgu.AddVecType(i64T, 2)
	v16i8 := cgu.AddVecType(i8T, 16)

	fn := cgu.AddFunc(lir.FuncSpec{
		Sym: "demo.PMULL",
		Sig: lir.FuncSig{
			CallConv: lir.CCGo,
			Params:   []lir.ParamSpec{{TypeID: v2i64}, {TypeID: v2i64}},
			Results:  []lir.TypeID{v2i64},
		},
	})
	b0 := fn.AddBlock()
	bFast := fn.AddBlock()
	bSlow := fn.AddBlock()
	px := fn.AddValue(b0, lir.OpParam, v2i64, 0, "")
	py := fn.AddValue(b0, lir.OpParam, v2i64, 1, "")
	zeroE := fn.AddValue(b0, lir.OpConstZero, emptyT, 0, "")
	q := fn.AddValue(b0, lir.OpCall, i1T, int64(lir.CCGo), llvmfmv.ARM64QuerySym("PMULL"), zeroE)
	fn.SetBlock(b0, lir.BlockIf, []ssa.ValueID{q}, []ssa.BlockID{bFast, bSlow})
	resFast := fn.AddValue(bFast, lir.OpCall, v2i64, int64(lir.CCGo), "__llgo_simd_arm64_pmull64", px, py)
	fn.SetBlock(bFast, lir.BlockRet, []ssa.ValueID{resFast}, nil)
	resSlow := fn.AddValue(bSlow, lir.OpXor, v2i64, 0, "", px, py)
	fn.SetBlock(bSlow, lir.BlockRet, []ssa.ValueID{resSlow}, nil)

	rawFn := cgu.AddFunc(lir.FuncSpec{
		Sym: "demo.RawPMULL",
		Sig: lir.FuncSig{
			CallConv: lir.CCGo,
			Params:   []lir.ParamSpec{{TypeID: i64T}, {TypeID: i64T}},
			Results:  []lir.TypeID{v16i8},
		},
	})
	rb := rawFn.AddBlock()
	rx := rawFn.AddValue(rb, lir.OpParam, i64T, 0, "")
	ry := rawFn.AddValue(rb, lir.OpParam, i64T, 1, "")
	rr := rawFn.AddValue(rb, lir.OpLLVMIntrinsic, v16i8, 0, "llvm.aarch64.neon.pmull64", rx, ry)
	rawFn.SetBlock(rb, lir.BlockRet, []ssa.ValueID{rr}, nil)

	if err := cgu.VerifyAndFreeze(); err != nil {
		t.Fatalf("VerifyAndFreeze: %v", err)
	}

	linSpec := testSpec("linux", "arm64", "", "")
	linIR, err := llvm.EmitIR(cgu, backend.Options{Target: linSpec, EmitIR: true})
	if err != nil {
		t.Fatalf("EmitIR(linux/arm64): %v", err)
	}
	baseBody := extractLLVMFunc(linIR, "demo.PMULL.__llgo_fmv_guard_base")
	fastBody := extractLLVMFunc(linIR, "demo.PMULL.__llgo_fmv_guard_pmull")
	if baseBody == "" || fastBody == "" {
		t.Fatalf("linux/arm64 missing PMULL FMV clones:\n%s", linIR)
	}
	if strings.Contains(baseBody, "pmull64") {
		t.Errorf("linux/arm64 guard_base leaked pmull64:\n%s", baseBody)
	}
	if !strings.Contains(fastBody, `"llvm.aarch64.neon.pmull64"`) {
		t.Errorf("linux/arm64 guard_pmull should inline llvm.aarch64.neon.pmull64:\n%s", fastBody)
	}
	rawLin := extractLLVMFunc(linIR, "demo.RawPMULL")
	if strings.Contains(rawLin, `"llvm.aarch64.neon.pmull64"`) {
		t.Errorf("linux/arm64 demo.RawPMULL should call outlined +aes leaf:\n%s", rawLin)
	}

	darSpec := testSpec("darwin", "arm64", "", "")
	darIR, err := llvm.EmitIR(cgu, backend.Options{Target: darSpec, EmitIR: true})
	if err != nil {
		t.Fatalf("EmitIR(darwin/arm64): %v", err)
	}
	if strings.Contains(darIR, "demo.PMULL.__llgo_fmv_guard_") {
		t.Fatalf("darwin/arm64 should not emit PMULL FMV clones:\n%s", darIR)
	}
	darBody := extractLLVMFunc(darIR, "demo.PMULL")
	if !strings.Contains(darBody, `"llvm.aarch64.neon.pmull64"`) {
		t.Errorf("darwin/arm64 demo.PMULL should emit inline llvm.aarch64.neon.pmull64:\n%s", darBody)
	}

	if _, err := exec.LookPath("clang"); err == nil {
		be, err := llvm.New(llvm.Config{})
		if err != nil {
			t.Fatalf("llvm.New: %v", err)
		}
		defer be.Close()
		for _, tc := range []struct {
			name string
			spec *target.Spec
		}{
			{"linux/arm64", linSpec},
			{"darwin/arm64", darSpec},
		} {
			out, err := be.CompileCGU(cgu, backend.Options{Target: tc.spec, OptLevel: 2, EmitObject: true})
			if err != nil {
				t.Fatalf("CompileCGU(%s): %v", tc.name, err)
			}
			if len(out.Object) == 0 {
				t.Fatalf("CompileCGU(%s) returned empty object", tc.name)
			}
		}
	}
}

func TestFMVDeterminismDebugAndCollision(t *testing.T) {
	cgu := buildTieredX86CGU(lir.LinkExternal).CloneMutable()
	cgu.Debug = &lir.DebugInfo{
		Producer:     "llgo",
		UnitName:     "tiered.go",
		Triple:       "x86_64-unknown-linux-gnu",
		GOOS:         "linux",
		GOARCH:       "amd64",
		AddrSize:     8,
		DWARFVersion: 5,
		Files:        []string{"/src/tiered.go"},
		Subprograms: []lir.DebugSubprogram{{
			Sym:       "demo.TieredAdd",
			Name:      "TieredAdd",
			IsDefined: true,
			Loc:       lir.SrcLoc{FileIdx: 1, Line: 10},
			Line:      10,
		}},
	}
	if err := cgu.VerifyAndFreeze(); err != nil {
		t.Fatalf("VerifyAndFreeze with debug: %v", err)
	}
	spec := testSpec("linux", "amd64", "", "")
	ir1, err := llvm.EmitIR(cgu, backend.Options{Target: spec, EmitIR: true, DebugInfo: true})
	if err != nil {
		t.Fatalf("EmitIR(1): %v", err)
	}
	ir2, err := llvm.EmitIR(cgu, backend.Options{Target: spec, EmitIR: true, DebugInfo: true})
	if err != nil {
		t.Fatalf("EmitIR(2): %v", err)
	}
	if ir1 != ir2 {
		t.Fatalf("non-deterministic FMV LLVM IR output across identical runs")
	}
	if !strings.Contains(ir1, "!DISubprogram(") {
		t.Errorf("expected DWARF subprogram metadata in DebugInfo=true IR")
	}

	col := buildTieredX86CGU(lir.LinkExternal).CloneMutable()
	cf := col.AddFunc(lir.FuncSpec{
		Sym: "demo.TieredAdd.__llgo_fmv_guard_base",
		Sig: lir.FuncSig{CallConv: lir.CCGo},
	})
	cb := cf.AddBlock()
	cf.SetBlock(cb, lir.BlockRet, nil, nil)
	if err := col.VerifyAndFreeze(); err != nil {
		t.Fatalf("VerifyAndFreeze(col): %v", err)
	}
	if _, err := llvmfmv.Run(col, spec); err == nil || !strings.Contains(err.Error(), "symbol collision") {
		t.Fatalf("expected symbol collision error, got: %v", err)
	}
}
