package lower_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/internal/ssa"
)

func TestGlobalGCRootsStaticCompositeBacking(t *testing.T) {
	const src = `package compgc

type Range16 struct {
	Lo, Hi, Stride uint16
}

type Holder struct {
	Ranges []Range16
	Label  string
}

var Names = []string{"alpha", "beta"}
var Ranges = []Range16{{1, 2, 1}, {3, 4, 1}}
var Box = &Holder{
	Ranges: []Range16{{5, 6, 1}},
	Label:  "ok",
}
`
	gpkg, cgu := buildLowerFromGoSrc(t, "example.com/compgc", src, gc.ProfilePrecise)
	if err := cgu.Verify(); err != nil {
		t.Fatalf("cgu.Verify: %v", err)
	}
	if !lower.HasGlobalGCRoots(gpkg) {
		t.Fatal("expected HasGlobalGCRoots == true")
	}

	var namesArrSym, boxBackingSym, boxRangesArrSym string
	for i := range gpkg.NumGlobals() {
		g := gpkg.Global(i)
		switch g.Sym {
		case "example.com/compgc.Names":
			if g.RelocsLen() > 0 {
				namesArrSym = g.Reloc(0).Sym
			}
		case "example.com/compgc.Box":
			if g.RelocsLen() > 0 {
				boxBackingSym = g.Reloc(0).Sym
			}
		}
	}
	if boxBackingSym != "" {
		for i := range gpkg.NumGlobals() {
			g := gpkg.Global(i)
			if g.Sym == boxBackingSym && g.RelocsLen() > 0 {
				boxRangesArrSym = g.Reloc(0).Sym
			}
		}
	}
	if namesArrSym == "" || boxBackingSym == "" || boxRangesArrSym == "" {
		t.Fatalf("expected backing symbols for Names=%q Box=%q Box.Ranges=%q", namesArrSym, boxBackingSym, boxRangesArrSym)
	}

	entries, _ := decodeGCRootsTable(t, cgu, "example.com/compgc", 8)

	// Names backing array is [2]string (32B total): words 0 and 2 are pointers,
	// so exact ptrData is 24 bytes with mask 0b101 (0x05).
	if got := entries[namesArrSym]; got.ptrData != 24 || len(got.maskBytes) != 1 || got.maskBytes[0] != 0x05 {
		t.Fatalf("Names backing array %q GC root = %+v, want ptrData=24 mask=[0x05]", namesArrSym, got)
	}
	// Box backing struct Holder{Ranges []Range16; Label string} (40B total):
	// word 0 (Ranges.ptr) and word 3 (Label.ptr) are pointers -> ptrData=32, mask=0b1001 (0x09).
	if got := entries[boxBackingSym]; got.ptrData != 32 || len(got.maskBytes) != 1 || got.maskBytes[0] != 0x09 {
		t.Fatalf("Box backing struct %q GC root = %+v, want ptrData=32 mask=[0x09]", boxBackingSym, got)
	}
	if _, found := entries[boxRangesArrSym]; found {
		t.Fatalf("pointer-free Box.Ranges backing array %q must not be in $gcRoots", boxRangesArrSym)
	}
	const rangesBackingSym = "example.com/compgc.Ranges$slicedata"
	foundRangesBacking := false
	for i := range cgu.Globals {
		if cgu.Globals[i].Sym == rangesBackingSym {
			foundRangesBacking = true
			break
		}
	}
	if !foundRangesBacking {
		t.Fatalf("missing expected LIR global %q (cannot vacuously verify $gcRoots exclusion)", rangesBackingSym)
	}
	if _, found := entries[rangesBackingSym]; found {
		t.Fatalf("pointer-free %q backing array must not be in $gcRoots", rangesBackingSym)
	}
}

func TestHugeLoopFreeInitMarksOptSize(t *testing.T) {
	buildInitSrc := func(pkgName string, nOps int, addLoop bool) string {
		var sb strings.Builder
		fmt.Fprintf(&sb, "package %s\n\nvar sink int64\n\nfunc init() {\n\tacc := sink\n", pkgName)
		for i := range nOps {
			fmt.Fprintf(&sb, "\tacc = (acc + %d) ^ %d\n", i+1, (i%17)+3)
		}
		if addLoop {
			sb.WriteString("\tfor i := int64(0); i < 10; i++ {\n\t\tacc += i\n\t}\n")
		}
		sb.WriteString("\tsink = acc\n}\n")
		return sb.String()
	}

	_, hugeStraight := buildLowerFromGoSrc(t, "example.com/huge", buildInitSrc("huge", 400, false), gc.ProfilePrecise)
	fnHuge := hugeStraight.Func("example.com/huge.init#1")
	wantAttr := lir.AttrCold | lir.AttrOptSize | lir.AttrMinSize | lir.AttrNoInline
	if fnHuge == nil || (fnHuge.Spec.Attr&wantAttr) != wantAttr || (fnHuge.Spec.Attr&lir.AttrOptNone) != 0 {
		t.Fatalf("huge loop-free init expected Cold|OptSize|MinSize|NoInline without OptNone, got fn=%v", fnHuge)
	}

	_, smallStraight := buildLowerFromGoSrc(t, "example.com/small", buildInitSrc("small", 10, false), gc.ProfilePrecise)
	fnSmall := smallStraight.Func("example.com/small.init#1")
	if fnSmall == nil || (fnSmall.Spec.Attr&lir.AttrOptNone) != 0 {
		t.Fatalf("small init must not set OptNone, got fn=%v", fnSmall)
	}

	_, hugeLooped := buildLowerFromGoSrc(t, "example.com/looped", buildInitSrc("looped", 400, true), gc.ProfilePrecise)
	fnLooped := hugeLooped.Func("example.com/looped.init#1")
	if fnLooped == nil || (fnLooped.Spec.Attr&lir.AttrOptNone) != 0 {
		t.Fatalf("init with loops must not set OptNone, got fn=%v", fnLooped)
	}

	// Extreme (> 32768 values) loop-free init still falls back to AttrOptNone for compile-time safety.
	pkgExt := goir.NewPackage("example.com/extinit", 8, 8)
	i64T := pkgExt.AddBasicType(goir.TypeInt64)
	sig := pkgExt.AddFuncType(nil, nil, directive.CallConvGo, false)
	fb := pkgExt.NewFuncBuilder("example.com/extinit.init#1", sig)
	b0 := fb.NewBlock()
	acc := b0.AddConstInt(i64T, 0).ID()
	one := b0.AddConstInt(i64T, 1).ID()
	for range 32800 {
		acc = b0.AddOp(goir.OpAdd, i64T, 0, 0, 0, 0, acc, one).ID()
	}
	b0.Set(goir.Ret())
	pkgExt.AddFunc(fb)
	pkgExt.Freeze()
	extCGU, err := lower.Run(pkgExt, nil, lower.Options{GCCaps: gc.ProfilePrecise.Caps()})
	if err != nil {
		t.Fatalf("lower.Run(extinit): %v", err)
	}
	fnExt := extCGU.Func("example.com/extinit.init#1")
	if fnExt == nil || (fnExt.Spec.Attr&lir.AttrOptNone) == 0 || (fnExt.Spec.Attr&lir.AttrNoInline) == 0 {
		t.Fatalf("extreme (>32768 values) loop-free init expected AttrOptNone|AttrNoInline, got fn=%v", fnExt)
	}
}

func TestHugeLoopFreeColdFuncMarksOptNoneUnlessPGOHotOrLooped(t *testing.T) {
	makeHugeFuncPkg := func(pkgPath, sym string, nOps int, addLoop, pgoHot bool) *goir.Package {
		pkg := goir.NewPackage(pkgPath, 8, 8)
		i64 := pkg.AddBasicType(goir.TypeInt64)
		sig := pkg.AddFuncType([]goir.TypeID{i64}, []goir.TypeID{i64}, directive.CallConvGo, false)
		fb := pkg.NewFuncBuilder(sym, sig)
		b0 := fb.NewBlock()
		acc := fb.Param(0)
		one := fb.AddConstInt(b0.BlockID(), i64, 1)
		for range nOps {
			acc = b0.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, acc, one).ID()
		}
		if addLoop {
			bLoop := fb.NewBlock()
			bExit := fb.NewBlock()
			b0.Set(goir.Plain(bLoop.BlockID()))
			phi := fb.AddPhi(bLoop.BlockID(), i64, acc)
			next := bLoop.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, phi, one).ID()
			zero := fb.AddConstInt(bLoop.BlockID(), i64, 0)
			cond := bLoop.AddOp(goir.OpCmpLT, pkg.AddBasicType(goir.TypeBool), ssa.NoValue, 0, 0, 0, next, zero).ID()
			spec := goir.If(cond, bLoop.BlockID(), bExit.BlockID())
			spec.NewEdgePhis = map[int][]goir.PhiIncoming{0: {{Phi: phi, Value: next}}}
			bLoop.Set(spec)
			bExit.Set(goir.Ret(next))
		} else {
			b0.Set(goir.Ret(acc))
		}
		pkg.AddFunc(fb)
		if pgoHot {
			pkg.SetPGOHot(sym)
		}
		pkg.Freeze()
		return pkg
	}

	const ops = 16500
	coldCGU, err := lower.Run(makeHugeFuncPkg("example.com/giantcold", "example.com/giantcold.Work", ops, false, false), nil, lower.Options{GCCaps: gc.ProfilePrecise.Caps()})
	if err != nil {
		t.Fatalf("lower.Run(cold): %v", err)
	}
	if fn := coldCGU.Func("example.com/giantcold.Work"); fn == nil || !fn.Spec.HasAttr(lir.AttrOptNone) || !fn.Spec.HasAttr(lir.AttrNoInline) {
		t.Fatalf("huge loop-free cold func expected AttrOptNone|AttrNoInline, got %v", fn)
	}

	hotCGU, err := lower.Run(makeHugeFuncPkg("example.com/gianthot", "example.com/gianthot.Work", ops, false, true), nil, lower.Options{GCCaps: gc.ProfilePrecise.Caps()})
	if err != nil {
		t.Fatalf("lower.Run(pgoHot): %v", err)
	}
	if fn := hotCGU.Func("example.com/gianthot.Work"); fn == nil || fn.Spec.HasAttr(lir.AttrOptNone) {
		t.Fatalf("PGO-hot huge func must NOT set AttrOptNone, got %v", fn)
	}

	loopCGU, err := lower.Run(makeHugeFuncPkg("example.com/giantloop", "example.com/giantloop.Work", ops, true, false), nil, lower.Options{GCCaps: gc.ProfilePrecise.Caps()})
	if err != nil {
		t.Fatalf("lower.Run(loop): %v", err)
	}
	if fn := loopCGU.Func("example.com/giantloop.Work"); fn == nil || fn.Spec.HasAttr(lir.AttrOptNone) {
		t.Fatalf("huge looped func must NOT set AttrOptNone, got %v", fn)
	}
}

func TestParallelShadowLoweringDeterminism(t *testing.T) {
	// Generate >= 64 pointer-rooting functions so lower.Run exercises the parallel
	// Stage 6.4 worker pool and produces deterministic, verified LIR output.
	var sb strings.Builder
	sb.WriteString("package parshadow\n\n//go:noinline\nfunc sink(p *int) *int { return p }\n\n")
	for i := range 70 {
		fmt.Fprintf(&sb, "//go:noinline\nfunc F%02d(a, b *int) int {\n\tp := sink(a)\n\tq := sink(b)\n\treturn *p + *q + %d\n}\n", i, i)
	}
	src := sb.String()

	_, cgu1 := buildLowerFromGoSrc(t, "example.com/parshadow", src, gc.ProfilePrecise)
	_, cgu2 := buildLowerFromGoSrc(t, "example.com/parshadow", src, gc.ProfilePrecise)
	if err := cgu1.Verify(); err != nil {
		t.Fatalf("cgu1.Verify: %v", err)
	}
	if cgu1.Hash != cgu2.Hash {
		t.Fatalf("parallel Stage 6.4 lowering hash non-deterministic: %x != %x", cgu1.Hash, cgu2.Hash)
	}
	for i := range 70 {
		sym := fmt.Sprintf("example.com/parshadow.F%02d", i)
		fn := cgu1.Func(sym)
		if fn == nil {
			t.Fatalf("missing %s", sym)
		}
		if err := verifyLIRShadowFrameBalance(fn, map[string]bool{"example.com/parshadow.sink": true}); err != nil {
			t.Fatalf("%s shadow balance failed: %v", sym, err)
		}
	}
}
