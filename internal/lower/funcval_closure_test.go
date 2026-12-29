package lower_test

import (
	"go/ast"
	"go/token"
	gotypes "go/types"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower"
	"github.com/xgo-dev/llgo/internal/parser"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/internal/ssa"
	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/types"
)

func TestZeroSizedClosureAndScalarClosureLowering(t *testing.T) {
	const src = `package clolower

type Empty struct{}

func (Empty) Work(x int) int { return x + 1 }

type ScalarPair struct {
	A, B int
}

func (p ScalarPair) Sum(x int) int { return p.A + p.B + x }

type PtrBox struct {
	P *int
}

func (b PtrBox) Read() int { return *b.P }

var GlobalWork func(int) int
var GlobalAny any
var GlobalSum func(int) int
var GlobalRead func() int

func EscapeEmptyMethodVal() {
	var e Empty
	GlobalWork = e.Work
	GlobalAny = e.Work
}

func EscapeScalarMethodVal(a, b int) {
	p := ScalarPair{A: a, B: b}
	GlobalSum = p.Sum
}

func EscapePtrMethodVal(x *int) {
	b := PtrBox{P: x}
	GlobalRead = b.Read
}
`
	_, cgu := buildLowerFromGoSrc(t, "example.com/clolower", src, gc.ProfilePrecise)
	if err := cgu.Verify(); err != nil {
		t.Fatalf("cgu.Verify: %v", err)
	}

	// 1. EscapeEmptyMethodVal: zero makeClosure, zero gcAlloc*, zero stack slot, zero gcPush!
	fnEmpty := cgu.Func("example.com/clolower.EscapeEmptyMethodVal")
	if fnEmpty == nil {
		t.Fatal("missing EscapeEmptyMethodVal")
	}
	if got := countCallSym(fnEmpty, "runtime.makeClosure"); got != 0 {
		t.Fatalf("EscapeEmptyMethodVal called runtime.makeClosure %d times, want 0", got)
	}
	if got := countCallSym(fnEmpty, "runtime.gcAlloc"); got != 0 {
		t.Fatalf("EscapeEmptyMethodVal called runtime.gcAlloc %d times, want 0", got)
	}
	if got := countCallSym(fnEmpty, "runtime.gcAllocNoScan"); got != 0 {
		t.Fatalf("EscapeEmptyMethodVal called runtime.gcAllocNoScan %d times, want 0", got)
	}
	if got := countCallPrefix(fnEmpty, "runtime.gcPush"); got != 0 {
		t.Fatalf("EscapeEmptyMethodVal emitted %d gcPush calls, want 0", got)
	}
	for bi := range fnEmpty.NumBlocks() {
		blk := fnEmpty.Block(ssa.BlockID(bi))
		for vi := range blk.NumValues() {
			if blk.Value(vi).Op == lir.OpStackAlloc {
				t.Fatalf("EscapeEmptyMethodVal unexpectedly allocated stack slot %v", blk.Value(vi))
			}
		}
	}

	// 2. EscapeScalarMethodVal: uses runtime.gcAllocNoScan (NOT runtime.makeClosure).
	fnScalar := cgu.Func("example.com/clolower.EscapeScalarMethodVal")
	if fnScalar == nil {
		t.Fatal("missing EscapeScalarMethodVal")
	}
	if got := countCallSym(fnScalar, "runtime.makeClosure"); got != 0 {
		t.Fatalf("EscapeScalarMethodVal called runtime.makeClosure %d times, want 0 (expected gcAllocNoScan)", got)
	}
	if got := countCallSym(fnScalar, "runtime.gcAllocNoScan"); got != 1 {
		t.Fatalf("EscapeScalarMethodVal called runtime.gcAllocNoScan %d times, want 1", got)
	}

	// 3. EscapePtrMethodVal: pointer-bearing capture uses runtime.makeClosure.
	fnPtr := cgu.Func("example.com/clolower.EscapePtrMethodVal")
	if fnPtr == nil {
		t.Fatal("missing EscapePtrMethodVal")
	}
	if got := countCallSym(fnPtr, "runtime.makeClosure"); got != 1 {
		t.Fatalf("EscapePtrMethodVal called runtime.makeClosure %d times, want 1", got)
	}
}

func TestZeroArgAndZeroSizedOpMakeClosureDirectFVal(t *testing.T) {
	pkg := goir.NewPackage("demo/zclo", 8, 8)
	intT := pkg.AddBasicType(goir.TypeInt)
	emptyStructT := pkg.AddStructType("demo/zclo.Empty", nil)
	zeroArrT := pkg.AddArrayType(intT, 0)
	fnSig := pkg.AddFuncType(nil, []goir.TypeID{intT}, directive.CallConvGo, false)
	mkSig := pkg.AddFuncType([]goir.TypeID{emptyStructT, zeroArrT}, []goir.TypeID{fnSig}, directive.CallConvGo, false)

	fbT := pkg.NewFuncBuilder("demo/zclo.target", fnSig)
	bt := fbT.NewBlock()
	c42 := bt.AddConstInt(intT, 42)
	bt.Set(goir.Ret(c42.ID()))
	pkg.AddFunc(fbT)
	symTarget := pkg.AddSymbol("demo/zclo.target")

	// 0-arg OpMakeClosure
	fb0 := pkg.NewFuncBuilder("demo/zclo.Make0", pkg.AddFuncType(nil, []goir.TypeID{fnSig}, directive.CallConvGo, false))
	b0 := fb0.NewBlock()
	res0, _ := b0.AddMemOp(goir.OpMakeClosure, fb0.InitMem(), 0, symTarget, 0, []goir.TypeID{fnSig})
	b0.Set(goir.Ret(res0[0].ID()))
	pkg.AddFunc(fb0)

	// 0-sized-arg OpMakeClosure (struct{} + [0]int) with FlagDStack set
	fbZ := pkg.NewFuncBuilder("demo/zclo.MakeZeroSized", mkSig)
	bZ := fbZ.NewBlock()
	resZ, _ := bZ.AddMemOp(goir.OpMakeClosure, fbZ.InitMem(), 0, symTarget, 0, []goir.TypeID{fnSig}, fbZ.Param(0), fbZ.Param(1))
	resZ[0].Arg(0).AddFlags(goir.FlagDStack)
	bZ.Set(goir.Ret(resZ[0].ID()))
	pkg.AddFunc(fbZ)

	// 4. Non-escaping scalar closure (FlagDStack) allocates on stack slot (zero heap alloc).
	fbStack := pkg.NewFuncBuilder("demo/zclo.MakeStackScalar", pkg.AddFuncType([]goir.TypeID{intT}, []goir.TypeID{intT}, directive.CallConvGo, false))
	bS := fbStack.NewBlock()
	resS, mS := bS.AddMemOp(goir.OpMakeClosure, fbStack.InitMem(), 0, symTarget, 0, []goir.TypeID{fnSig}, fbStack.Param(0))
	resS[0].Arg(0).AddFlags(goir.FlagDStack)
	callS, _ := bS.AddMemOp(goir.OpCallIndirect, mS.ID(), 0, 0, 0, []goir.TypeID{intT}, resS[0].ID())
	bS.Set(goir.Ret(callS[0].ID()))
	pkg.AddFunc(fbStack)

	pkg.Freeze()
	spec := &target.Spec{GOOS: "darwin", GOARCH: "arm64"}
	cgu, err := lower.Run(pkg, nil, lower.Options{
		Target: spec,
		GCCaps: gc.ProfilePrecise.Caps(),
	})
	if err != nil {
		t.Fatalf("lower.Run: %v", err)
	}

	for _, name := range []string{"demo/zclo.Make0", "demo/zclo.MakeZeroSized"} {
		lf := cgu.Func(name)
		if lf == nil {
			t.Fatalf("missing %s", name)
		}
		if countCallSym(lf, "runtime.makeClosure") != 0 || countCallSym(lf, "runtime.gcAllocNoScan") != 0 {
			t.Fatalf("%s unexpectedly allocated closure", name)
		}
		foundFVal := false
		for bi := range lf.NumBlocks() {
			blk := lf.Block(ssa.BlockID(bi))
			for vi := range blk.NumValues() {
				v := blk.Value(vi)
				if v.Op == lir.OpStackAlloc {
					t.Fatalf("%s unexpectedly allocated stack slot", name)
				}
				if v.Op == lir.OpSymAddr && v.AuxSym == "demo/zclo.target$fval" {
					foundFVal = true
				}
			}
		}
		if !foundFVal {
			t.Fatalf("%s did not emit OpSymAddr demo/zclo.target$fval", name)
		}
	}
}

func TestLowerPrunedDeadStaticFuncTablesAndNoOpGCRootHelper(t *testing.T) {
	spec, err := target.Resolve("darwin", "arm64", "")
	if err != nil {
		t.Fatal(err)
	}
	buildPkg := func(pkgPath, src string) *goir.Package {
		fset := token.NewFileSet()
		pf, err := parser.ParseFile(fset, "p.go", []byte(src), spec.GOOS, spec.GOARCH, directive.ScopeUser)
		if err != nil {
			t.Fatalf("parse %s: %v", pkgPath, err)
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
			t.Fatalf("check %s: %v", pkgPath, err)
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
			t.Fatalf("build %s: %v", pkgPath, err)
		}
		return gpkg
	}

	// Case 1: Package where ONLY a dead static func table exists (all mutable pointer globals pruned).
	const deadOnlySrc = `package deadonly

func deadFn() int { return 99 }
func AliveScalar() int { return 1 }

var DeadTable = [...]func() int{deadFn}
var DeadSlice = []func() int{deadFn}
var OverriddenStr = "default"
`
	deadPkg := buildPkg("example.com/deadonly", deadOnlySrc)
	if !lower.HasGlobalGCRoots(deadPkg) {
		t.Fatal("expected L2 HasGlobalGCRoots == true before IPA pruning")
	}

	mainSum := &goir.RawSummary{
		PkgPath: "main",
		Reach: &goir.ReachSummary{
			InitPure: true,
			Imports:  []string{"example.com/deadonly"},
		},
		Funcs: []goir.FuncSummary{
			{
				Sym:         "main.main",
				IsRoot:      true,
				DirectCalls: []string{"example.com/deadonly.AliveScalar"},
			},
		},
	}

	facts := ipa.Analyze([]*goir.RawSummary{mainSum, deadPkg.Summary()}, ipa.PlanOptions{EntryID: "main"})

	// Case 1a: No StringOverrides -> ALL mutable pointer globals pruned -> zero $gcRoots + no-op $registerGCRoots.
	cgu, err := lower.Run(deadPkg, facts, lower.Options{
		Target:              spec,
		GCCaps:              gc.ProfilePrecise.Caps(),
		HideInternalSymbols: true,
	})
	if err != nil {
		t.Fatalf("lower.Run: %v", err)
	}
	for _, g := range cgu.Globals {
		if strings.Contains(g.Sym, "DeadTable") || strings.Contains(g.Sym, "DeadSlice") || strings.Contains(g.Sym, "deadFn") {
			t.Fatalf("pruned dead global %q leaked into CGU", g.Sym)
		}
		if g.Sym == "example.com/deadonly.$gcRoots" {
			t.Fatal("$gcRoots must not be emitted when all mutable pointer globals are pruned")
		}
	}
	if cgu.Func("example.com/deadonly.deadFn") != nil {
		t.Fatal("deadFn must not be lowered when only referenced by pruned tables")
	}
	// No-op $registerGCRoots must still exist so L2 entry main does not fail to link!
	regFn := cgu.Func(lower.GCRootRegisterSym("example.com/deadonly"))
	if regFn == nil || regFn.NumBlocks() != 1 || countCallSym(regFn, "runtime.gcRegisterRootTable") != 0 {
		t.Fatalf("expected trivial no-op $registerGCRoots, got %v", regFn)
	}

	// Case 1b: -ldflags -X StringOverrides retains OverriddenStr while still pruning dead tables.
	cguOv, err := lower.Run(deadPkg, facts, lower.Options{
		Target:          spec,
		GCCaps:          gc.ProfilePrecise.Caps(),
		StringOverrides: map[string]string{"example.com/deadonly.OverriddenStr": "override"},
	})
	if err != nil {
		t.Fatalf("lower.Run(StringOverrides): %v", err)
	}
	foundOverridden := false
	for _, g := range cguOv.Globals {
		if g.Sym == "example.com/deadonly.OverriddenStr" {
			foundOverridden = true
		}
	}
	if !foundOverridden {
		t.Fatal("StringOverrides target OverriddenStr must not be pruned")
	}

	// Case 2: Open-world plugin host must retain DeadTable and deadFn conservatively.
	openFacts := ipa.Analyze([]*goir.RawSummary{mainSum, deadPkg.Summary()}, ipa.PlanOptions{
		EntryID:             "main",
		PluginHostOpenWorld: true,
	})
	cguOpen, err := lower.Run(deadPkg, openFacts, lower.Options{
		Target: spec,
		GCCaps: gc.ProfilePrecise.Caps(),
	})
	if err != nil {
		t.Fatalf("lower.Run(open-world): %v", err)
	}
	foundDeadInOpen := false
	for _, g := range cguOpen.Globals {
		if g.Sym == "example.com/deadonly.DeadTable" {
			foundDeadInOpen = true
		}
	}
	if !foundDeadInOpen {
		t.Fatal("PluginHostOpenWorld must not prune DeadTable")
	}

	// Case 3: Mixed live static slice (backing $static.* retained via BFS) + impure dynamic var + dead table.
	const mixedSrc = `package mixedprune

func liveFn() int { return 11 }
func deadFn() int { return 22 }
func sideEffect() int { return 33 }

var ImpureVar = sideEffect()
var LiveSlice = []func() int{liveFn}
var DeadTable = [...]func() int{deadFn}

func Run() int {
	return LiveSlice[0]() + ImpureVar
}
`
	mixedPkg := buildPkg("example.com/mixedprune", mixedSrc)
	mainMixed := &goir.RawSummary{
		PkgPath: "main",
		Reach: &goir.ReachSummary{
			InitPure: true,
			Imports:  []string{"example.com/mixedprune"},
		},
		Funcs: []goir.FuncSummary{
			{
				Sym:         "main.main",
				IsRoot:      true,
				DirectCalls: []string{"example.com/mixedprune.Run"},
			},
		},
	}
	mixedFacts := ipa.Analyze([]*goir.RawSummary{mainMixed, mixedPkg.Summary()}, ipa.PlanOptions{EntryID: "main"})
	cguMixed, err := lower.Run(mixedPkg, mixedFacts, lower.Options{
		Target: spec,
		GCCaps: gc.ProfilePrecise.Caps(),
	})
	if err != nil {
		t.Fatalf("lower.Run(mixed): %v", err)
	}
	var sawLiveSlice, sawLiveBacking, sawLiveFVal bool
	for _, g := range cguMixed.Globals {
		if strings.Contains(g.Sym, "DeadTable") || strings.Contains(g.Sym, "deadFn") {
			t.Fatalf("mixedprune leaked dead global %q", g.Sym)
		}
		if g.Sym == "example.com/mixedprune.LiveSlice" {
			sawLiveSlice = true
		}
		if strings.HasPrefix(g.Sym, "example.com/mixedprune.$static.") {
			sawLiveBacking = true
		}
		if g.Sym == "example.com/mixedprune.liveFn$fval" {
			sawLiveFVal = true
		}
	}
	if !sawLiveSlice || !sawLiveBacking || !sawLiveFVal {
		t.Fatalf("mixedprune missing live globals: slice=%v backing=%v fval=%v", sawLiveSlice, sawLiveBacking, sawLiveFVal)
	}
	if cguMixed.Func("example.com/mixedprune.deadFn") != nil {
		t.Fatal("mixedprune lowered deadFn")
	}
}

func TestLowerCrossSuspendClosurePackedAndUnpacked(t *testing.T) {
	pkg := goir.NewPackage("demo/csclo", 8, 8)
	i64 := pkg.AddBasicType(goir.TypeInt64)
	uptr := pkg.AddBasicType(goir.TypeUnsafePtr)
	anyT := pkg.AddInterfaceType("any", nil)
	fnSig := pkg.AddFuncType(nil, []goir.TypeID{i64}, directive.CallConvGo, false)

	fbT := pkg.NewFuncBuilder("demo/csclo.target", fnSig)
	bt := fbT.NewBlock()
	c1 := bt.AddConstInt(i64, 1)
	bt.Set(goir.Ret(c1.ID()))
	pkg.AddFunc(fbT)
	symTarget := pkg.AddSymbol("demo/csclo.target")

	// (1) Unpacked FlagCrossSuspend OpMakeClosure with (i64, i64) captures:
	// MUST NOT treat capture 1 (i64) as a dstack slot; uses runtime.gcAllocNoScan.
	fbInt := pkg.NewFuncBuilder("demo/csclo.UnpackedIntCaps", pkg.AddFuncType([]goir.TypeID{i64, i64}, []goir.TypeID{fnSig}, directive.CallConvGo, false))
	bInt := fbInt.NewBlock()
	resInt, _ := bInt.AddMemOp(goir.OpMakeClosure, fbInt.InitMem(), 0, symTarget, 0, []goir.TypeID{fnSig}, fbInt.Param(0), fbInt.Param(1))
	resInt[0].Arg(0).AddFlags(goir.FlagNoScan | goir.FlagCrossSuspend)
	bInt.Set(goir.Ret(resInt[0].ID()))
	pkg.AddFunc(fbInt)

	// (2) Unpacked FlagCrossSuspend OpMakeClosure with (i64, any) captures:
	// MUST NOT treat capture 1 ({ptr, ptr}) as a dstack slot; uses runtime.makeClosure.
	fbAny := pkg.NewFuncBuilder("demo/csclo.UnpackedIfaceCaps", pkg.AddFuncType([]goir.TypeID{i64, anyT}, []goir.TypeID{fnSig}, directive.CallConvGo, false))
	bAny := fbAny.NewBlock()
	resAny, _ := bAny.AddMemOp(goir.OpMakeClosure, fbAny.InitMem(), 0, symTarget, 0, []goir.TypeID{fnSig}, fbAny.Param(0), fbAny.Param(1))
	resAny[0].Arg(0).AddFlags(goir.FlagCrossSuspend)
	bAny.Set(goir.Ret(resAny[0].ID()))
	pkg.AddFunc(fbAny)

	// (3) Packed FlagDStackSlot OpMakeClosure with (i64, i64, unsafe.Pointer):
	// stores fnAddr + both i64 captures into trailing ptr slot with zero heap alloc.
	fbPack := pkg.NewFuncBuilder("demo/csclo.PackedSlot", pkg.AddFuncType([]goir.TypeID{i64, i64, uptr}, []goir.TypeID{fnSig}, directive.CallConvGo, false))
	bPack := fbPack.NewBlock()
	resPack, _ := bPack.AddMemOp(goir.OpMakeClosure, fbPack.InitMem(), 0, symTarget, 0, []goir.TypeID{fnSig}, fbPack.Param(0), fbPack.Param(1), fbPack.Param(2))
	resPack[0].Arg(0).AddFlags(goir.FlagNoScan | goir.FlagDStackSlot)
	bPack.Set(goir.Ret(resPack[0].ID()))
	pkg.AddFunc(fbPack)

	pkg.Freeze()
	if err := pkg.Verify(); err != nil {
		t.Fatalf("pkg.Verify: %v", err)
	}

	spec := &target.Spec{GOOS: "darwin", GOARCH: "arm64"}
	cgu, err := lower.Run(pkg, nil, lower.Options{
		Target: spec,
		GCCaps: gc.ProfilePrecise.Caps(),
	})
	if err != nil {
		t.Fatalf("lower.Run: %v", err)
	}
	if err := cgu.Verify(); err != nil {
		t.Fatalf("cgu.Verify: %v", err)
	}

	if got := countCallSym(cgu.Func("demo/csclo.UnpackedIntCaps"), "runtime.gcAllocNoScan"); got != 1 {
		t.Fatalf("UnpackedIntCaps gcAllocNoScan = %d, want 1", got)
	}
	if got := countCallSym(cgu.Func("demo/csclo.UnpackedIfaceCaps"), "runtime.makeClosure"); got != 1 {
		t.Fatalf("UnpackedIfaceCaps makeClosure = %d, want 1", got)
	}
	lfPack := cgu.Func("demo/csclo.PackedSlot")
	if countCallSym(lfPack, "runtime.gcAllocNoScan") != 0 || countCallSym(lfPack, "runtime.makeClosure") != 0 {
		t.Fatalf("PackedSlot unexpectedly heap-allocated closure")
	}

	// (4) Malformed FlagDStackSlot with non-ptr trailing arg must be rejected by both Verify and lower.Run.
	badPkg := goir.NewPackage("demo/badclo", 8, 8)
	bi64 := badPkg.AddBasicType(goir.TypeInt64)
	bfnSig := badPkg.AddFuncType(nil, []goir.TypeID{bi64}, directive.CallConvGo, false)
	bfbT := badPkg.NewFuncBuilder("demo/badclo.target", bfnSig)
	bbt := bfbT.NewBlock()
	bc1 := bbt.AddConstInt(bi64, 1)
	bbt.Set(goir.Ret(bc1.ID()))
	badPkg.AddFunc(bfbT)
	bsym := badPkg.AddSymbol("demo/badclo.target")

	bfb := badPkg.NewFuncBuilder("demo/badclo.BadSlot", badPkg.AddFuncType([]goir.TypeID{bi64, bi64}, []goir.TypeID{bfnSig}, directive.CallConvGo, false))
	bb := bfb.NewBlock()
	bres, _ := bb.AddMemOp(goir.OpMakeClosure, bfb.InitMem(), 0, bsym, 0, []goir.TypeID{bfnSig}, bfb.Param(0), bfb.Param(1))
	bres[0].Arg(0).AddFlags(goir.FlagDStackSlot)
	bb.Set(goir.Ret(bres[0].ID()))
	badPkg.AddFunc(bfb)

	if err := badPkg.VerifyAndFreeze(); err == nil {
		t.Fatal("badPkg.VerifyAndFreeze unexpectedly accepted non-ptr FlagDStackSlot OpMakeClosure")
	}
	if _, err := lower.Run(badPkg, nil, lower.Options{Target: spec, GCCaps: gc.ProfilePrecise.Caps()}); err == nil {
		t.Fatal("lower.Run unexpectedly accepted non-ptr FlagDStackSlot OpMakeClosure")
	}
}
