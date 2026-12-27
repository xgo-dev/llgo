package llvmfmv

import (
	"testing"

	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/ssa"
	"github.com/xgo-dev/llgo/target"
)

func testSpecInternal(goos, goarch, cpu, features string) *target.Spec {
	spec, err := target.Resolve(goos, goarch, "")
	if err != nil {
		panic(err)
	}
	spec.CPU = cpu
	spec.Features = features
	return spec
}

func TestX86BaselineAndVersionMasks(t *testing.T) {
	if got := x86BaselineFeatures(testSpecInternal("linux", "amd64", "x86-64", "")); got != 0 {
		t.Fatalf("x86-64 baseline = %#x, want 0", got)
	}
	v3 := x86BaselineFeatures(testSpecInternal("linux", "amd64", "x86-64-v3", ""))
	if v3&(featAVX|featAVX2|featFMA) != (featAVX|featAVX2|featFMA) || v3&featAVX512 != 0 {
		t.Fatalf("x86-64-v3 baseline = %#x, want AVX|AVX2|FMA only", v3)
	}
	v4 := x86BaselineFeatures(testSpecInternal("linux", "amd64", "x86-64-v4", ""))
	if v4&(featAVX|featAVX2|featFMA|featAVX512) != (featAVX | featAVX2 | featFMA | featAVX512) {
		t.Fatalf("x86-64-v4 baseline = %#x, want AVX|AVX2|FMA|AVX512", v4)
	}
	partial512 := x86BaselineFeatures(testSpecInternal("linux", "amd64", "", "+avx512f,+avx512vl"))
	if partial512&featAVX512 != 0 {
		t.Fatalf("partial AVX512 flags should not imply full AVX512 bundle, got %#x", partial512)
	}
	full512 := x86BaselineFeatures(testSpecInternal("linux", "amd64", "", "+avx512f,+avx512cd,+avx512bw,+avx512dq,+avx512vl"))
	if full512&featAVX512 == 0 {
		t.Fatalf("full 5-flag AVX512 bundle should imply featAVX512, got %#x", full512)
	}

	masks := x86VersionMasks(featAVX2 | featAVX512)
	if len(masks) != 2 || masks[0] != featAVX2 || masks[1] != (featAVX2|featAVX512) {
		t.Fatalf("x86VersionMasks(AVX2|AVX512) = %#x, want [AVX2, AVX2|AVX512]", masks)
	}
	if got := x86MinimalQueryBits(featAVX2 | featAVX512); got != featAVX512 {
		t.Fatalf("x86MinimalQueryBits(AVX2|AVX512) = %#x, want AVX512 only", got)
	}
	vbmi2Masks := x86VersionMasks(featAVX2 | featAVX512VBMI2)
	if len(vbmi2Masks) != 2 || vbmi2Masks[0] != featAVX2 || vbmi2Masks[1] != (featAVX2|featAVX512VBMI2) {
		t.Fatalf("x86VersionMasks(AVX2|VBMI2) = %#x, want [AVX2, AVX2|VBMI2]", vbmi2Masks)
	}
}

func TestX86GuardDataflow(t *testing.T) {
	cgu := lir.NewCGU("guard.test", 8)
	i1T := cgu.AddType(lir.PhysI1, 1, 1)
	i32T := cgu.AddType(lir.PhysI32, 4, 4)
	emptyT := cgu.AddStructType(0, 1, false)
	fn := cgu.AddFunc(lir.FuncSpec{
		Sym: "demo.GuardFlow",
		Sig: lir.FuncSig{CallConv: lir.CCGo, Results: []lir.TypeID{i32T}},
	})
	b0 := fn.AddBlock()
	bAVX2 := fn.AddBlock()
	bBoth := fn.AddBlock()
	bFallback := fn.AddBlock()

	zeroE := fn.AddValue(b0, lir.OpConstZero, emptyT, 0, "")
	qAVX2 := fn.AddValue(b0, lir.OpCall, i1T, int64(lir.CCGo), X86QuerySym("AVX2"), zeroE)
	cTrue := fn.AddValue(b0, lir.OpConstInt, i1T, 1, "")
	expAVX2 := fn.AddValue(b0, lir.OpLLVMIntrinsic, i1T, 0, "llvm.expect.i1", qAVX2, cTrue)
	fn.SetBlock(b0, lir.BlockIf, []ssa.ValueID{expAVX2}, []ssa.BlockID{bAVX2, bFallback})

	qFMA := fn.AddValue(bAVX2, lir.OpCall, i1T, int64(lir.CCGo), X86QuerySym("FMA"), zeroE)
	notFMA := fn.AddValue(bAVX2, lir.OpXor, i1T, 0, "", qFMA, cTrue)
	fn.SetBlock(bAVX2, lir.BlockIf, []ssa.ValueID{notFMA}, []ssa.BlockID{bFallback, bBoth})

	r1 := fn.AddValue(bBoth, lir.OpConstInt, i32T, 2, "")
	fn.SetBlock(bBoth, lir.BlockRet, []ssa.ValueID{r1}, nil)
	r0 := fn.AddValue(bFallback, lir.OpConstInt, i32T, 0, "")
	fn.SetBlock(bFallback, lir.BlockRet, []ssa.ValueID{r0}, nil)

	guards := blockGuards(fn, x86QuerySymToBit)
	if guards[b0] != 0 {
		t.Fatalf("b0 guard = %#x, want 0", guards[b0])
	}
	if guards[bAVX2] != featAVX2 {
		t.Fatalf("bAVX2 guard = %#x, want featAVX2 (%#x)", guards[bAVX2], featAVX2)
	}
	if guards[bBoth] != (featAVX2 | featFMA) {
		t.Fatalf("bBoth guard = %#x, want AVX2|FMA (%#x)", guards[bBoth], featAVX2|featFMA)
	}
	if guards[bFallback] != 0 {
		t.Fatalf("bFallback guard = %#x, want 0 (join of unguarded and AVX2-only)", guards[bFallback])
	}
}
