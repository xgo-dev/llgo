package compiler_test

import (
	"bytes"
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/compiler"
	"github.com/xgo-dev/llgo/internal/coro"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/internal/ssa"
	"github.com/xgo-dev/llgo/target"
)

func buildLoopBenchFunc(tb testing.TB) goir.Func {
	tb.Helper()
	pkg := goir.NewPackage("example.com/loopbench", 8, 8)
	i64 := pkg.AddBasicType(goir.TypeInt64)
	boolT := pkg.AddBasicType(goir.TypeBool)
	sig := pkg.AddFuncType([]goir.TypeID{i64}, []goir.TypeID{i64}, directive.CallConvGo, false)
	fb := pkg.NewFuncBuilder("example.com/loopbench.Work", sig)
	b0 := fb.NewBlock()
	n := fb.Param(0)
	c0 := b0.AddConstInt(i64, 0)
	c1 := b0.AddConstInt(i64, 1)

	bOuter := fb.NewBlock()
	bInner := fb.NewBlock()
	bInnerBody := fb.NewBlock()
	bOuterLatch := fb.NewBlock()
	bExit := fb.NewBlock()
	b0.Set(goir.Plain(bOuter.BlockID()))

	iPhi := bOuter.AddPhi(i64, c0.ID())
	sumPhi := bOuter.AddPhi(i64, c0.ID())
	oCond := bOuter.AddOp(goir.OpCmpLT, boolT, 0, 0, 0, 0, iPhi.ID(), n)
	bOuter.Set(goir.If(oCond.ID(), bInner.BlockID(), bExit.BlockID()))

	jPhi := bInner.AddPhi(i64, c0.ID())
	inSumPhi := bInner.AddPhi(i64, sumPhi.ID())
	iCond := bInner.AddOp(goir.OpCmpLT, boolT, 0, 0, 0, 0, jPhi.ID(), n)
	bInner.Set(goir.If(iCond.ID(), bInnerBody.BlockID(), bOuterLatch.BlockID()))

	jNext := bInnerBody.AddOp(goir.OpAdd, i64, 0, 0, 0, 0, jPhi.ID(), c1.ID())
	sNext := bInnerBody.AddOp(goir.OpAdd, i64, 0, 0, 0, 0, inSumPhi.ID(), jPhi.ID())
	bInnerBody.Set(goir.Plain(bInner.BlockID(),
		goir.PhiIncoming{Phi: jPhi.ID(), Value: jNext.ID()},
		goir.PhiIncoming{Phi: inSumPhi.ID(), Value: sNext.ID()},
	))

	iNext := bOuterLatch.AddOp(goir.OpAdd, i64, 0, 0, 0, 0, iPhi.ID(), c1.ID())
	bOuterLatch.Set(goir.Plain(bOuter.BlockID(),
		goir.PhiIncoming{Phi: iPhi.ID(), Value: iNext.ID()},
		goir.PhiIncoming{Phi: sumPhi.ID(), Value: inSumPhi.ID()},
	))
	bExit.Set(goir.Ret(sumPhi.ID()))

	fn := pkg.AddFunc(fb)
	if err := pkg.VerifyAndFreeze(); err != nil {
		tb.Fatal(err)
	}
	_ = fn.DomTree()
	_ = fn.Loops()
	return fn
}

func compileFixturePkg(tb testing.TB, src string) (*goir.Package, *ipa.ProgramFacts, *target.Spec) {
	tb.Helper()
	spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		tb.Fatal(err)
	}
	cc := new(compiler.Local)
	out, err := cc.CompilePackage(context.Background(), &compiler.CompileRequest{
		PkgPath: "example.com/benchpkg",
		Target:  spec,
		Files:   []compiler.SourceFile{{Name: "bench.go", Data: []byte(src)}},
	})
	if err != nil {
		tb.Fatal(err)
	}
	plan, err := cc.AnalyzeProgram(context.Background(), &compiler.AnalyzeRequest{
		Summaries: []*goir.RawSummary{out.Package.Summary()},
		Options:   ipa.PlanOptions{EntryID: "example.com/benchpkg"},
	})
	if err != nil {
		tb.Fatal(err)
	}
	return out.Package, plan.Facts, spec
}

func makeMultiFuncLoopWBSrc(nFuncs int) string {
	var sb strings.Builder
	sb.WriteString("package benchpkg\n\ntype Node struct { next *Node; val int }\n\n")
	sb.WriteString("func leaf(x int) int { return x*3 + 1 }\n\n")
	for i := range nFuncs {
		fmt.Fprintf(&sb, "func F%d(head *Node, n int) int {\n", i)
		fmt.Fprintf(&sb, "\tsum := 0\n")
		fmt.Fprintf(&sb, "\tfor i := 0; i < n; i++ {\n")
		fmt.Fprintf(&sb, "\t\tif head != nil {\n")
		fmt.Fprintf(&sb, "\t\t\thead.next = &Node{val: leaf(i + %d)}\n", i)
		fmt.Fprintf(&sb, "\t\t\tsum += head.next.val\n")
		fmt.Fprintf(&sb, "\t\t}\n")
		fmt.Fprintf(&sb, "\t}\n")
		fmt.Fprintf(&sb, "\treturn sum\n}\n\n")
	}
	sb.WriteString("func Entry(p *Node, n int) int {\n\ts := 0\n")
	for i := range nFuncs {
		fmt.Fprintf(&sb, "\ts += F%d(p, n)\n", i)
	}
	sb.WriteString("\treturn s\n}\n")
	return sb.String()
}

func makeChain4096Src() string {
	var sb strings.Builder
	sb.WriteString("package benchpkg\n\n")
	sb.WriteString("type Box struct { p *Box; v int }\n\n")
	sb.WriteString("//go:noinline\nfunc C0(b *Box, x int) int {\n\tif b != nil {\n\t\tb.p = b\n\t}\n\treturn x + 1\n}\n")
	for i := 1; i < 4096; i++ {
		fmt.Fprintf(&sb, "//go:noinline\nfunc C%d(b *Box, x int) int {\n\ts := x\n\tfor k := 0; k < 2; k++ {\n\t\ts += C%d(b, k)\n\t}\n\treturn s\n}\n", i, i-1)
	}
	sb.WriteString("func Run(b *Box, x int) int { return C4095(b, x) }\n")
	return sb.String()
}

func TestGenerateCodeConcurrentSSACacheRaceFree(t *testing.T) {
	pkg, facts, spec := compileFixturePkg(t, makeMultiFuncLoopWBSrc(16))
	cc := new(compiler.Local)
	baseReq := compiler.CodegenRequest{
		Package: pkg,
		Facts:   facts,
		Options: compiler.LowerOptions{
			Target:             spec,
			GCCaps:             gc.ProfilePrecise.Caps(),
			CoroMode:           coro.ModeStackless,
			OptimizeSize:       true,
			InlineRuntimeHooks: true,
		},
	}
	refRes, err := cc.GenerateCode(context.Background(), &baseReq)
	if err != nil {
		t.Fatal(err)
	}
	wantBytes, err := lir.EncodeCGU(refRes.CGU)
	if err != nil {
		t.Fatal(err)
	}

	const workers = 8
	errs := make([]error, workers)
	var wg sync.WaitGroup
	wg.Add(workers)
	for w := range workers {
		go func(idx int) {
			defer wg.Done()
			req := baseReq
			res, err := cc.GenerateCode(context.Background(), &req)
			if err != nil {
				errs[idx] = err
				return
			}
			gotBytes, err := lir.EncodeCGU(res.CGU)
			if err != nil {
				errs[idx] = err
				return
			}
			if !bytes.Equal(gotBytes, wantBytes) {
				errs[idx] = fmt.Errorf("worker %d CGU diverged from reference", idx)
			}
		}(w)
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("worker %d: %v", i, err)
		}
	}
}

func BenchmarkLoopQuery_DomTreeLoops_Nested(b *testing.B) {
	fn := buildLoopBenchFunc(b)
	targetBlk := ssa.BlockID(3)
	b.ReportAllocs()
	b.ResetTimer()
	var sink bool
	for range b.N {
		inLoop := false
		for _, lp := range fn.DomTree().Loops(fn) {
			for _, bid := range lp.Blocks {
				if bid == targetBlk {
					inLoop = true
				}
			}
		}
		sink = inLoop
	}
	_ = sink
}

func BenchmarkLoopQuery_LoopsClone_Nested(b *testing.B) {
	fn := buildLoopBenchFunc(b)
	targetBlk := ssa.BlockID(3)
	b.ReportAllocs()
	b.ResetTimer()
	var sink int
	for range b.N {
		loops := fn.Loops()
		depths := make([]int, fn.NumBlocks())
		for _, lp := range loops {
			for _, bid := range lp.Blocks {
				if lp.Depth > depths[bid] {
					depths[bid] = lp.Depth
				}
			}
		}
		sink = depths[targetBlk]
	}
	_ = sink
}

func BenchmarkLoopQuery_IsInLoop_Nested(b *testing.B) {
	fn := buildLoopBenchFunc(b)
	targetBlk := ssa.BlockID(3)
	b.ReportAllocs()
	b.ResetTimer()
	var sink bool
	for range b.N {
		sink = fn.IsInLoop(targetBlk)
	}
	_ = sink
}

func BenchmarkLoopQuery_LoopDepth_Nested(b *testing.B) {
	fn := buildLoopBenchFunc(b)
	targetBlk := ssa.BlockID(3)
	b.ReportAllocs()
	b.ResetTimer()
	var sink int
	for range b.N {
		sink = fn.LoopDepth(targetBlk)
	}
	_ = sink
}

func buildWideCFGFunc(tb testing.TB, diamonds int) goir.Func {
	tb.Helper()
	pkg := goir.NewPackage("example.com/widecfg", 8, 8)
	i64 := pkg.AddBasicType(goir.TypeInt64)
	boolT := pkg.AddBasicType(goir.TypeBool)
	sig := pkg.AddFuncType([]goir.TypeID{i64, boolT}, []goir.TypeID{i64}, directive.CallConvGo, false)
	fb := pkg.NewFuncBuilder("example.com/widecfg.Chain", sig)
	cur := fb.NewBlock()
	acc := fb.Param(0)
	cond := fb.Param(1)
	c1 := cur.AddConstInt(i64, 1)
	for range diamonds {
		bT := fb.NewBlock()
		bF := fb.NewBlock()
		bM := fb.NewBlock()
		cur.Set(goir.If(cond, bT.BlockID(), bF.BlockID()))
		vT := bT.AddOp(goir.OpAdd, i64, 0, 0, 0, 0, acc, c1.ID())
		vF := bF.AddOp(goir.OpSub, i64, 0, 0, 0, 0, acc, c1.ID())
		bT.Set(goir.Plain(bM.BlockID()))
		bF.Set(goir.Plain(bM.BlockID()))
		phi := bM.AddPhi(i64, vT.ID(), vF.ID())
		cur = bM
		acc = phi.ID()
	}
	cur.Set(goir.Ret(acc))
	fn := pkg.AddFunc(fb)
	if err := pkg.VerifyAndFreeze(); err != nil {
		tb.Fatal(err)
	}
	return fn
}

func BenchmarkBuildDomTree_NilVsCached(b *testing.B) {
	fnWide := buildWideCFGFunc(b, 85) // 256 blocks
	b.Run("256blks_nil_cache", func(b *testing.B) {
		b.ReportAllocs()
		for range b.N {
			_ = ssa.BuildDomTreeWithCache(fnWide, nil)
		}
	})
	b.Run("256blks_reused_cache", func(b *testing.B) {
		var c ssa.Cache
		b.ReportAllocs()
		for range b.N {
			c.Reset()
			_ = ssa.BuildDomTreeWithCache(fnWide, &c)
		}
	})
}

func BenchmarkGenerateCode_64LoopWBFuncs_OptSize(b *testing.B) {
	pkg, facts, spec := compileFixturePkg(b, makeMultiFuncLoopWBSrc(64))
	cc := new(compiler.Local)
	req := &compiler.CodegenRequest{
		Package: pkg,
		Facts:   facts,
		Options: compiler.LowerOptions{
			Target:       spec,
			GCCaps:       gc.ProfilePrecise.Caps(),
			CoroMode:     coro.ModeStackless,
			OptimizeSize: true,
		},
	}
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		if _, err := cc.GenerateCode(context.Background(), req); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkGenerateCode_4096FuncChain_OptSize(b *testing.B) {
	pkg, facts, spec := compileFixturePkg(b, makeChain4096Src())
	cc := new(compiler.Local)
	req := &compiler.CodegenRequest{
		Package: pkg,
		Facts:   facts,
		Options: compiler.LowerOptions{
			Target:       spec,
			GCCaps:       gc.ProfilePrecise.Caps(),
			CoroMode:     coro.ModeStackless,
			OptimizeSize: true,
		},
	}
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		if _, err := cc.GenerateCode(context.Background(), req); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkDecodeCompilerReplies compares the same frontend and lowering
// outputs under strict artifact and production compiler-reply verification.
func BenchmarkDecodeCompilerReplies(b *testing.B) {
	pkg, facts, spec := compileFixturePkg(b, makeMultiFuncLoopWBSrc(64))
	out, err := new(compiler.Local).GenerateCode(b.Context(), &compiler.CodegenRequest{
		Package: pkg, Facts: facts, Options: compiler.LowerOptions{
			Target: spec, GCCaps: gc.ProfilePrecise.Caps(), CoroMode: coro.ModeStackless, OptimizeSize: true,
		},
	})
	if err != nil {
		b.Fatal(err)
	}
	snapshot, err := goir.EncodePackage(pkg)
	if err != nil {
		b.Fatal(err)
	}
	unit, err := lir.EncodeCGU(out.CGU)
	if err != nil {
		b.Fatal(err)
	}
	goir.SetVerifyModeForTest(-1)
	lir.SetVerifyModeForTest(-1)
	defer goir.SetVerifyModeForTest(0)
	defer lir.SetVerifyModeForTest(0)
	benchmarkDecode(b, "GoIR/Strict", snapshot, goir.DecodePackage)
	benchmarkDecode(b, "LIR/Strict", unit, lir.DecodeCGU)
	benchmarkDecode(b, "GoIR/Reply", snapshot, goir.DecodePackageFromCompiler)
	benchmarkDecode(b, "LIR/Reply", unit, lir.DecodeCGUFromCompiler)
}

func benchmarkDecode[T any](b *testing.B, name string, data []byte, decode func([]byte) (T, error)) {
	b.Run(name, func(b *testing.B) {
		b.ReportAllocs()
		b.SetBytes(int64(len(data)))
		for b.Loop() {
			if _, err := decode(data); err != nil {
				b.Fatal(err)
			}
		}
	})
}
