package opt_test

import (
	"bytes"
	"fmt"
	"go/ast"
	"go/token"
	gotypes "go/types"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/coro"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower"
	"github.com/xgo-dev/llgo/internal/opt"
	"github.com/xgo-dev/llgo/internal/parser"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/internal/ssa"
	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/types"
)

func buildGoIRFromSrc(t *testing.T, pkgPath, src string) (*goir.Package, *target.Spec) {
	t.Helper()
	spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	pf, err := parser.ParseFile(fset, "p.go", []byte(src), spec.GOOS, spec.GOARCH, directive.ScopeUser)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	info := &gotypes.Info{
		Types:      make(map[ast.Expr]gotypes.TypeAndValue),
		Instances:  make(map[*ast.Ident]gotypes.Instance),
		Defs:       make(map[*ast.Ident]gotypes.Object),
		Uses:       make(map[*ast.Ident]gotypes.Object),
		Implicits:  make(map[ast.Node]gotypes.Object),
		Selections: make(map[*ast.SelectorExpr]*gotypes.Selection),
		Scopes:     make(map[ast.Node]*gotypes.Scope),
	}
	tpkg, err := (&types.Config{
		Target:    spec,
		GoVersion: "go1.25",
		Scope:     directive.ScopeUser,
	}).Check(fset, pkgPath, []*ast.File{pf.AST}, []*directive.FileDirectives{pf.Directives}, info)
	if err != nil {
		t.Fatalf("typecheck: %v", err)
	}
	gpkg, err := goir.BuildPackage(goir.BuildConfig{
		Dirs:         []*directive.FileDirectives{pf.Directives},
		GOOS:         spec.GOOS,
		GOARCH:       spec.GOARCH,
		Scope:        directive.ScopeUser,
		GoWordSize:   spec.WordSize(),
		PhysAddrSize: spec.PtrSize(),
	}, tpkg, fset, []*ast.File{pf.AST}, info)
	if err != nil {
		t.Fatalf("goir.BuildPackage: %v", err)
	}
	if err := gpkg.Verify(); err != nil {
		t.Fatalf("gpkg.Verify: %v", err)
	}
	return gpkg, spec
}

func countOpInPkg(pkg *goir.Package, op goir.Op) int {
	n := 0
	for fi := range pkg.NumFuncs() {
		fn := pkg.FuncAt(fi)
		if !fn.Valid() || !fn.IsDefined() {
			continue
		}
		for bi := range fn.NumBlocks() {
			b := fn.BlockAt(bi)
			for vi := range b.NumValues() {
				if b.Value(vi).Op() == op {
					n++
				}
			}
		}
	}
	return n
}

func runOptCoroLower(t *testing.T, src *goir.Package, spec *target.Spec, opts opt.Options) (*goir.Package, *lir.CGU) {
	t.Helper()
	facts := ipa.NewFactsFromSummaries([]*goir.RawSummary{src.Summary()}, [32]byte{1})
	work := src.Derive()
	opts.Target = spec
	opts.CheckIR = true
	opts.Cache = &ssa.Cache{}
	if err := opt.RunOn(work, facts, opts); err != nil {
		t.Fatalf("opt.RunOn: %v", err)
	}
	if err := coro.LowerInto(work, facts, coro.Options{
		Cache: opts.Cache,
	}); err != nil {
		t.Fatalf("coro.LowerInto: %v", err)
	}
	if err := work.VerifyAndFreeze(); err != nil {
		t.Fatalf("work.VerifyAndFreeze: %v", err)
	}
	cgu, err := lower.Run(work, facts, lower.Options{
		Target: spec,
		GCCaps: gc.ProfilePrecise.Caps(),
	})
	if err != nil {
		t.Fatalf("lower.Run: %v", err)
	}
	if err := cgu.Verify(); err != nil {
		t.Fatalf("cgu.Verify: %v", err)
	}
	return work, cgu
}

func TestOutlineGiantSwitchPackedEscapeShardsAndDeterminism(t *testing.T) {
	// Generate a giant switch inside a loop (> 8192 values) containing:
	// - non-suspending pure arms with > 8 live-ins + local &acc pointer (exercises packed *argsStruct + ParamNoCapture + zero extra heap allocs)
	// - suspending arms with //go:noinline calls + early returns (exercises coro lowering + independent $outline#N$sb$resume)
	var sb strings.Builder
	sb.WriteString(`package giantsw

type State struct {
	A, B, C, D int64
}

//go:noinline
func extStep(x int64) int64 { return x*3 + 7 }

func Dispatch(ops []int, p0, p1, p2, p3, p4, p5, p6, p7, p8, p9 int64) int64 {
	var st State
	st.A = p0
	st.B = p1
	total := p2
	for _, op := range ops {
		switch op {
`)
	// 14 pure arms (non-suspending, > 8 live-ins + local &st pointer)
	for c := range 14 {
		fmt.Fprintf(&sb, "\t\tcase %d:\n", c)
		fmt.Fprintf(&sb, "\t\t\tacc := p0 + p1 + p2 + p3 + p4 + p5 + p6 + p7 + p8 + p9 + st.A + st.B + %d\n", c)
		for k := range 95 {
			fmt.Fprintf(&sb, "\t\t\tacc = (acc ^ %d) + (acc >> 3) + p%d\n", (c+1)*31+k, k%10)
			if k%15 == 0 {
				fmt.Fprintf(&sb, "\t\t\tif acc&1 == 0 { st.A += acc } else { st.B ^= acc }\n")
			}
		}
		sb.WriteString("\t\t\tst.C += acc\n\t\t\ttotal += acc\n")
	}
	// 8 suspending arms with early return
	for c := 14; c < 22; c++ {
		fmt.Fprintf(&sb, "\t\tcase %d:\n", c)
		fmt.Fprintf(&sb, "\t\t\tacc := extStep(total + p0 + %d)\n", c)
		for k := range 95 {
			fmt.Fprintf(&sb, "\t\t\tacc = (acc + %d) ^ (p%d + 1)\n", k+c, k%10)
			if k%18 == 0 {
				fmt.Fprintf(&sb, "\t\t\tif acc == %d { return acc }\n", -999999-c-k)
			}
		}
		sb.WriteString("\t\t\ttotal += extStep(acc)\n")
	}
	sb.WriteString("\t\t}\n\t}\n\treturn total + st.A + st.B + st.C\n}\n")

	srcPkg, spec := buildGoIRFromSrc(t, "example.com/giantsw", sb.String())
	beforeHeapAllocs := countOpInPkg(srcPkg, goir.OpHeapAlloc)

	// 1. Default Stage 4->5->6 lowering outlines multiple independent helpers.
	optPkg, cgu := runOptCoroLower(t, srcPkg, spec, opt.Options{})

	var outlinedSyms []string
	for fi := range optPkg.NumFuncs() {
		fn := optPkg.FuncAt(fi)
		if !fn.Valid() || !fn.IsDefined() {
			continue
		}
		if strings.Contains(fn.Sym(), "$outline#") && !fn.IsCoroResume() && !fn.IsCoroResumeUnwind() {
			outlinedSyms = append(outlinedSyms, fn.Sym())
			if !fn.IsNoInline() {
				t.Fatalf("outlined helper %s must have PolicyNoInline", fn.Sym())
			}
		}
	}
	if len(outlinedSyms) < 4 {
		t.Fatalf("expected >= 4 outlined helpers for giant switch, got %d: %v", len(outlinedSyms), outlinedSyms)
	}

	// Zero extra heap escapes introduced by outlining.
	afterHeapAllocs := countOpInPkg(optPkg, goir.OpHeapAlloc)
	if afterHeapAllocs > beforeHeapAllocs {
		t.Fatalf("outlining introduced extra OpHeapAlloc: before=%d after=%d", beforeHeapAllocs, afterHeapAllocs)
	}

	// Verify LIR properties: AttrNoInline, empty OwnerSym, and ParamNoCapture on packed args struct.
	foundPackedNoCapture := false
	var debugInfo []string
	for _, sym := range outlinedSyms {
		lf := cgu.Func(sym)
		if lf == nil {
			t.Fatalf("missing LIR func for outlined helper %s", sym)
		}
		if !lf.Spec.HasAttr(lir.AttrNoInline) {
			t.Fatalf("LIR outlined helper %s must have AttrNoInline", sym)
		}
		if lf.Spec.OwnerSym != "" {
			t.Fatalf("LIR outlined helper %s must have empty OwnerSym so PlanShards distributes it, got %q", sym, lf.Spec.OwnerSym)
		}
		df, _ := optPkg.DerivedFuncFacts(sym)
		debugInfo = append(debugInfo, fmt.Sprintf("%s(params=%v,esc=%+v)", sym, lf.Spec.Sig.Params, df.Escape))
		for _, ps := range lf.Spec.Sig.Params {
			if ps.Attr&lir.ParamNoCapture != 0 {
				foundPackedNoCapture = true
			}
		}
	}
	if !foundPackedNoCapture {
		t.Fatalf("expected at least one packed non-suspending outlined helper with lir.ParamNoCapture; helpers=%v", debugInfo)
	}

	// Verify lir.PlanShards distributes outlined helpers across distinct shards.
	plan, err := lir.PlanShards(cgu, lir.ShardOptions{
		MinFuncsToShard:   2,
		FixedBuckets:      4,
		TargetShardWeight: 200,
		SoloFuncWeight:    150,
	})
	if err != nil {
		t.Fatalf("lir.PlanShards: %v", err)
	}
	outlineShards := make(map[int]bool)
	for si := range plan.NumShards() {
		e := plan.Entry(si)
		for _, idx := range e.FuncIndices() {
			sym := cgu.Funcs[idx].Spec.Sym
			if strings.Contains(sym, "$outline#") && !strings.HasSuffix(sym, "$resume") {
				outlineShards[e.Index] = true
			}
		}
	}
	if len(outlineShards) < 2 {
		t.Fatalf("expected outlined helpers distributed across >= 2 shards, got %d shard(s) out of %d", len(outlineShards), plan.NumShards())
	}

	// Verify 100% deterministic GoIR + LIR output across two independent Stage 4->5->6 runs.
	_, cgu2 := runOptCoroLower(t, srcPkg, spec, opt.Options{})
	if cgu.Hash != cgu2.Hash {
		t.Fatalf("outlined CGU hash non-deterministic: %x != %x", cgu.Hash, cgu2.Hash)
	}
	b1, err := lir.EncodeCGU(cgu)
	if err != nil {
		t.Fatalf("lir.EncodeCGU #1: %v", err)
	}
	b2, err := lir.EncodeCGU(cgu2)
	if err != nil {
		t.Fatalf("lir.EncodeCGU #2: %v", err)
	}
	if !bytes.Equal(b1, b2) {
		t.Fatal("outlined LIR EncodeCGU bytes are non-deterministic")
	}

	// Verify FastO0 skips outlining completely.
	facts := ipa.NewFactsFromSummaries([]*goir.RawSummary{srcPkg.Summary()}, [32]byte{1})
	o0Pkg, err := opt.Run(srcPkg, facts, opt.Options{Target: spec, FastO0: true, Cache: &ssa.Cache{}})
	if err != nil {
		t.Fatalf("opt.Run FastO0: %v", err)
	}
	for fi := range o0Pkg.NumFuncs() {
		if sym := o0Pkg.FuncAt(fi).Sym(); strings.Contains(sym, "$outline#") {
			t.Fatalf("FastO0 must skip outlining, found %s", sym)
		}
	}
}

func TestOutlineGuardrailsSmallFuncDeferAndSequentialChain(t *testing.T) {
	// 1. Small normal function must NEVER be outlined.
	const smallSrc = `package smallok
func Add(a, b int) int {
	if a > b { return a - b }
	return a + b
}
`
	smallPkg, spec := buildGoIRFromSrc(t, "example.com/smallok", smallSrc)
	smallOut, _ := runOptCoroLower(t, smallPkg, spec, opt.Options{})
	for fi := range smallOut.NumFuncs() {
		if sym := smallOut.FuncAt(fi).Sym(); strings.Contains(sym, "$outline#") {
			t.Fatalf("small function must not be outlined, found %s", sym)
		}
	}

	// 2. Giant function with defer/recover: defer/recover ops must NEVER be outlined.
	var dsb strings.Builder
	dsb.WriteString(`package deferguard

//go:noinline
func cleanup(x *int64) { *x += 1 }

func WithDefer(op int, x int64) (res int64) {
	defer func() {
		if r := recover(); r != nil {
			res = -1
		}
	}()
	switch op {
`)
	// Arm 0 has an inner defer push + big body; arms 1..15 are plain big bodies without returns.
	dsb.WriteString("\tcase 0:\n\t\tdefer cleanup(&res)\n\t\tacc := x\n")
	for k := range 120 {
		fmt.Fprintf(&dsb, "\t\tacc = (acc + %d) ^ (acc >> 2)\n", k+1)
	}
	dsb.WriteString("\t\tres = acc\n")
	for c := 1; c <= 16; c++ {
		fmt.Fprintf(&dsb, "\tcase %d:\n\t\tacc := x + %d\n", c, c)
		for k := range 120 {
			fmt.Fprintf(&dsb, "\t\tacc = (acc ^ %d) + (acc >> 1)\n", c*17+k)
		}
		dsb.WriteString("\t\tres = acc\n")
	}
	dsb.WriteString("\t}\n\treturn res\n}\n")

	deferPkg, spec := buildGoIRFromSrc(t, "example.com/deferguard", dsb.String())
	deferOut, _ := runOptCoroLower(t, deferPkg, spec, opt.Options{})
	outlineCount := 0
	for fi := range deferOut.NumFuncs() {
		fn := deferOut.FuncAt(fi)
		if !fn.Valid() || !fn.IsDefined() || !strings.Contains(fn.Sym(), "$outline#") {
			continue
		}
		outlineCount++
		for bi := range fn.NumBlocks() {
			b := fn.BlockAt(bi)
			for vi := range b.NumValues() {
				switch b.Value(vi).Op() {
				case goir.OpDeferPush, goir.OpDeferRun, goir.OpRecover:
					t.Fatalf("outlined helper %s illegally contains %v", fn.Sym(), b.Value(vi).Op())
				}
			}
		}
	}
	if outlineCount == 0 {
		t.Fatal("expected non-defer sibling arms in WithDefer to still outline cleanly")
	}

	// 3. Giant loop-free sequential chain outlines via post-dominator hammocks.
	var csb strings.Builder
	csb.WriteString("package seqchain\n\nfunc Chain(dst *int64, x, y int64) int64 {\n\tacc := x + *dst\n")
	for seg := range 24 {
		fmt.Fprintf(&csb, "\tif (acc+%d)&1 == 0 {\n", seg)
		for k := range 70 {
			fmt.Fprintf(&csb, "\t\tacc = (acc + y + %d) ^ (acc >> 2)\n", seg*100+k)
		}
		csb.WriteString("\t\t*dst = acc\n\t} else {\n")
		for k := range 70 {
			fmt.Fprintf(&csb, "\t\tacc = (acc ^ (y + %d)) + (acc >> 3)\n", seg*100+k)
		}
		csb.WriteString("\t\t*dst = acc + 1\n\t}\n")
	}
	csb.WriteString("\treturn acc\n}\n")

	chainPkg, spec := buildGoIRFromSrc(t, "example.com/seqchain", csb.String())
	chainOut, _ := runOptCoroLower(t, chainPkg, spec, opt.Options{})
	chainHelpers := 0
	for fi := range chainOut.NumFuncs() {
		fn := chainOut.FuncAt(fi)
		if fn.Valid() && fn.IsDefined() && strings.Contains(fn.Sym(), "$outline#") && !fn.IsCoroResume() {
			chainHelpers++
		}
	}
	if chainHelpers < 2 {
		t.Fatalf("expected >= 2 outlined helpers for giant sequential chain, got %d", chainHelpers)
	}
}

func TestOutlineSkipsIPAUnreachableFuncs(t *testing.T) {
	var sb strings.Builder
	sb.WriteString("package main\n\nfunc main() {}\n\n//go:noinline\nfunc deadHelper(x int64) int64 { return x ^ 1 }\n\nfunc deadGiant(op int, x int64) int64 {\n\tvar res int64\n\tswitch op {\n")
	for c := range 24 {
		fmt.Fprintf(&sb, "\tcase %d:\n\t\tacc := x + %d\n", c, c)
		for k := range 120 {
			fmt.Fprintf(&sb, "\t\tacc = (acc ^ %d) + (acc >> 1)\n", c*31+k)
		}
		sb.WriteString("\t\tres = deadHelper(acc)\n")
	}
	sb.WriteString("\t}\n\treturn res\n}\n")

	pkg, spec := buildGoIRFromSrc(t, "main", sb.String())
	facts := ipa.Analyze([]*goir.RawSummary{pkg.Summary()}, ipa.PlanOptions{EntryID: "main"})
	if facts.Func("main.deadGiant").Reachable() {
		t.Fatal("expected main.deadGiant to be IPA-unreachable")
	}
	work := pkg.Derive()
	cache := &ssa.Cache{}
	if err := opt.RunOn(work, facts, opt.Options{
		Target:  spec,
		CheckIR: true,
		Cache:   cache,
	}); err != nil {
		t.Fatalf("opt.RunOn: %v", err)
	}
	for fi := range work.NumFuncs() {
		fn := work.FuncAt(fi)
		if fn.Valid() && fn.IsDefined() && strings.Contains(fn.Sym(), "$outline#") {
			t.Fatalf("unreachable function was outlined into %s", fn.Sym())
		}
	}
	if err := work.VerifyAndFreeze(); err != nil {
		t.Fatalf("work.VerifyAndFreeze: %v", err)
	}
	cgu, err := lower.Run(work, facts, lower.Options{
		Target: spec,
		GCCaps: gc.ProfilePrecise.Caps(),
	})
	if err != nil {
		t.Fatalf("lower.Run: %v", err)
	}
	for _, fn := range cgu.Funcs {
		if fn.NumBlocks() > 0 && (fn.Spec.Sym == "main.deadGiant" || fn.Spec.Sym == "main.deadHelper" || strings.Contains(fn.Spec.Sym, "$outline#")) {
			t.Fatalf("lowered CGU resurrected unreachable symbol %s", fn.Spec.Sym)
		}
	}
}
