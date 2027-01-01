package lower_test

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"go/ast"
	"go/token"
	gotypes "go/types"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/backend/llvm"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower"
	"github.com/xgo-dev/llgo/internal/lower/gcshadow"
	"github.com/xgo-dev/llgo/internal/parser"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/internal/ssa"
	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/types"
)

type stubStructsImporter struct {
	pkgs map[string]*gotypes.Package
}

func (s stubStructsImporter) Import(path string) (*gotypes.Package, error) {
	if pkg, ok := s.pkgs[path]; ok {
		return pkg, nil
	}
	return nil, fmt.Errorf("unexpected import %q", path)
}

func newStubStructsImporter() gotypes.Importer {
	sp := gotypes.NewPackage("structs", "structs")
	tn := gotypes.NewTypeName(0, sp, "HostLayout", nil)
	gotypes.NewNamed(tn, gotypes.NewStruct(nil, nil), nil)
	sp.Scope().Insert(tn)
	sp.MarkComplete()
	return stubStructsImporter{pkgs: map[string]*gotypes.Package{"structs": sp}}
}

func buildLowerFromGoSrcForTarget(t *testing.T, goos, goarch, board, pkgPath, src string, gcProf gc.Profile) (*goir.Package, *lir.CGU, *target.Spec) {
	t.Helper()
	spec, err := target.Resolve(goos, goarch, board)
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
		Importer:  newStubStructsImporter(),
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
	cgu, err := lower.Run(gpkg, nil, lower.Options{
		Target: spec,
		GCCaps: gcProf.Caps(),
	})
	if err != nil {
		t.Fatalf("lower.Run: %v", err)
	}
	return gpkg, cgu, spec
}

func buildLowerFromGoSrc(t *testing.T, pkgPath, src string, gcProf gc.Profile) (*goir.Package, *lir.CGU) {
	t.Helper()
	gpkg, cgu, _ := buildLowerFromGoSrcForTarget(t, "linux", "amd64", "", pkgPath, src, gcProf)
	return gpkg, cgu
}

func TestGlobalGCRootsTableAndRegistration(t *testing.T) {
	const srcWithPtr = `package roots
var GlobalPtr *int
var GlobalScalar int64
`
	gpkg, cgu := buildLowerFromGoSrc(t, "example.com/roots", srcWithPtr, gc.ProfilePrecise)
	if !lower.HasGlobalGCRoots(gpkg) {
		t.Fatal("expected HasGlobalGCRoots == true for package with mutable pointer global")
	}
	regSym := lower.GCRootRegisterSym("example.com/roots")
	regFn := cgu.Func(regSym)
	if regFn == nil || regFn.NumBlocks() == 0 {
		t.Fatalf("expected defined %s function in CGU", regSym)
	}
	sawRegCall := false
	for vi := range regFn.NumValues() {
		v := regFn.Value(ssa.ValueID(vi))
		if v.Op == lir.OpCall && v.AuxSym == "runtime.gcRegisterRootTable" {
			sawRegCall = true
		}
	}
	if !sawRegCall {
		t.Fatalf("%s did not call runtime.gcRegisterRootTable", regSym)
	}
	// Verify only GlobalPtr (not GlobalScalar) appears in .$gcRoots relocs.
	var foundTable bool
	for _, g := range cgu.Globals {
		if g.Sym == "example.com/roots.$gcRoots" {
			foundTable = true
			if len(g.Relocs) != 1 || g.Relocs[0].Sym != "example.com/roots.GlobalPtr" {
				t.Fatalf("unexpected $gcRoots relocs: %+v", g.Relocs)
			}
		}
	}
	if !foundTable {
		t.Fatal("missing example.com/roots.$gcRoots global")
	}

	// Under ProfileNoGC, no root registration helper should be emitted.
	_, cguNoGC := buildLowerFromGoSrc(t, "example.com/roots", srcWithPtr, gc.ProfileNoGC)
	if cguNoGC.Func(regSym) != nil {
		t.Fatalf("unexpected %s under ProfileNoGC", regSym)
	}

	// Scalar-only package should report HasGlobalGCRoots == false.
	const srcScalarOnly = `package scalar
var Count int64
`
	gpkgScalar, cguScalar := buildLowerFromGoSrc(t, "example.com/scalar", srcScalarOnly, gc.ProfilePrecise)
	if lower.HasGlobalGCRoots(gpkgScalar) {
		t.Fatal("expected HasGlobalGCRoots == false for scalar-only package")
	}
	if cguScalar.Func(lower.GCRootRegisterSym("example.com/scalar")) != nil {
		t.Fatal("unexpected $registerGCRoots for scalar-only package")
	}
}

func TestRuntimeUnmanagedGlobalsExcludedFromGCRoots(t *testing.T) {
	if err := lower.ValidateRuntimeGCRootRegistry(); err != nil {
		t.Fatalf("ValidateRuntimeGCRootRegistry: %v", err)
	}

	excluded := []string{
		"runtime.gcNewSpanBuckets",
		"runtime.gcNewSpanCross",
		"runtime.gcCoroDescNodes",
		"runtime.cframeFree",
		"runtime.gMainM",
		"runtime.rtAllM",
		"runtime.rtNetpollOwnerM",
		"runtime.ehCrashingM",
		"runtime.rtSysmonLastRunnext",
		"runtime.rtWorkerEntryPC",
		"runtime.rtSysmonEntryPC",
		"runtime.rtMainLockedParkG",
		"runtime.rtAllP",
		"runtime.rtSched",
		"runtime.rtAllGBoot",
		"runtime.rtAllGPtr",
		"runtime.rtAllGDetachedPtr",
		"runtime.rtTraceReaderG",
		"runtime.darwinPollEvents",
		"runtime.darwinPollEventsBlock",
		"runtime.darwinBootEv",
		"runtime.darwinBootOut",
		"runtime.rtWinSigWaitG",
		"runtime.rtWinSTWSnapPtr",
		"runtime.rtWinVEHHandle",
		"runtime.winProfEntryPC",
		"runtime.rtCgoSetenvPtr",
		"runtime.rtCgoUnsetenvPtr",
		"runtime.rtSelectActiveOSHead",
		"runtime.rtSelectScratchCache",
		"runtime.vgetrandomAlloc",
		"runtime.rtPanicRing",
		"runtime.rtPanicOverflowRing",
		"runtime.itabCache",
		"runtime.rtSemaTable",
		"runtime.rtDynItabSnapPtr",
		"runtime.rtTypelinkSortedPtr",
		"runtime.rtTypelinkOffPtr",
		"runtime.rtProfTagsBuf",
		"runtime.rtWasmDynIfaceWrapSnapPtr",
		"runtime.rtWasmLayoutPtr",
		"runtime.rtReflectSigCache",
		"runtime.rtPCLNTablePtr",
		"runtime.jsEventG",
		"rtti.runtime$synthetic",
	}
	tracked := []string{
		"runtime.rtArgs",
		"runtime.rtEnvs",
		"os.executablePath",
		"internal/runtime/maps.errNilAssign",
		"runtime.rtProfDrainTags",
		"runtime.rtTraceQueue",
	}

	buildRuntimePkg := func(includeTracked bool) *goir.Package {
		pkg := goir.NewPackage("runtime", 8, 8)
		unsafePtrT := pkg.AddBasicType(goir.TypeUnsafePtr)
		for _, sym := range excluded {
			pkg.AddGlobal(goir.Global{Sym: sym, TypeID: unsafePtrT})
		}
		if includeTracked {
			for _, sym := range tracked {
				pkg.AddGlobal(goir.Global{Sym: sym, TypeID: unsafePtrT})
			}
			pkg.AddGlobal(goir.Global{Sym: "runtime.$static.0", TypeID: unsafePtrT, Internal: true})
		}
		pkg.Freeze()
		return pkg
	}

	onlyExcluded := buildRuntimePkg(false)
	if lower.HasGlobalGCRoots(onlyExcluded) {
		t.Fatal("expected HasGlobalGCRoots == false when runtime only defines unmanaged/explicitly-scanned globals")
	}

	withTracked := buildRuntimePkg(true)
	if !lower.HasGlobalGCRoots(withTracked) {
		t.Fatal("expected HasGlobalGCRoots == true when runtime defines tracked Go-heap pointer globals")
	}
	cgu, err := lower.Run(withTracked, nil, lower.Options{GCCaps: gc.ProfilePrecise.Caps()})
	if err != nil {
		t.Fatalf("lower.Run: %v", err)
	}
	var got []string
	for _, g := range cgu.Globals {
		if g.Sym == "runtime.$gcRoots" {
			for _, rel := range g.Relocs {
				got = append(got, rel.Sym)
			}
		}
	}
	want := append(append([]string{}, tracked...), "runtime.$static.0")
	if len(got) != len(want) {
		t.Fatalf("runtime.$gcRoots relocs = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("runtime.$gcRoots relocs = %v, want %v", got, want)
		}
	}

	// Fail-closed compile-time error: any unclassified mutable pointer-bearing
	// global in package runtime (including gc*/cframe* names!) must be rejected.
	for _, badSym := range []string{
		"runtime.rtUnclassifiedTestPtr",
		"runtime.gcUnclassifiedTestPtr",
		"runtime.cframeUnclassifiedTestPtr",
	} {
		pkg := goir.NewPackage("runtime", 8, 8)
		unsafePtrT := pkg.AddBasicType(goir.TypeUnsafePtr)
		pkg.AddGlobal(goir.Global{Sym: badSym, TypeID: unsafePtrT})
		pkg.Freeze()
		_, err := lower.Run(pkg, nil, lower.Options{GCCaps: gc.ProfilePrecise.Caps()})
		if err == nil {
			t.Fatalf("expected fail-closed compile error for unclassified runtime global %s", badSym)
		}
		if !strings.Contains(err.Error(), "unclassified mutable pointer-bearing runtime global") || !strings.Contains(err.Error(), badSym) {
			t.Fatalf("unexpected error for %s: %v", badSym, err)
		}
	}
}

func TestPhase2LowerRegressions_GoVariadicSliceArrayAndI2I(t *testing.T) {
	const src = `package p2

type Writer interface {
	Write([]byte) int
}

type ReadWriter interface {
	Read([]byte) int
	Write([]byte) int
}

func GoVariadic(x int, rest ...int) int {
	return x + len(rest)
}

func SliceToArrayPtr(s []byte) *[4]byte {
	return (*[4]byte)(s)
}

func SliceToArrayVal(s []byte) [4]byte {
	return [4]byte(s)
}

func NarrowInterface(rw ReadWriter) Writer {
	return rw
}
`
	_, cgu := buildLowerFromGoSrc(t, "example.com/p2", src, gc.ProfilePrecise)

	// 1. Go variadic function MUST NOT emit C-ABI variadic flag.
	vf := cgu.Func("example.com/p2.GoVariadic")
	if vf == nil {
		t.Fatal("missing GoVariadic")
	}
	if vf.Spec.Sig.Variadic {
		t.Fatal("CallConvGo variadic function must not set lir.FuncSig.Variadic = true")
	}

	// 2. Non-empty interface -> different non-empty interface MUST call runtime.assertI2ITab.
	nf := cgu.Func("example.com/p2.NarrowInterface")
	if nf == nil {
		t.Fatal("missing NarrowInterface")
	}
	sawAssertI2I := false
	for vi := range nf.NumValues() {
		v := nf.Value(ssa.ValueID(vi))
		if v.Op == lir.OpCall && strings.Contains(v.AuxSym, "runtime.assertI2ITab") {
			sawAssertI2I = true
		}
	}
	if !sawAssertI2I {
		t.Fatal("NarrowInterface (ReadWriter -> Writer) must call runtime.assertI2ITab")
	}
}

func TestLowerPostRewritesAndIntToPtrRoot(t *testing.T) {
	pkg := goir.NewPackage("main", 8, 8)
	uptrT, unsafePtrT := pkg.AddBasicType(goir.TypeUintptr), pkg.AddBasicType(goir.TypeUnsafePtr)
	i64T := pkg.AddBasicType(goir.TypeInt64)
	valT := pkg.AddStructType("main.T", []goir.FieldDesc{{Name: "X", PkgPath: "main", TypeID: i64T}})
	ptrValT := pkg.AddPointerType(valT)
	voidSig := pkg.AddFuncType(nil, nil, directive.CallConvGo, false)
	valMethodSig := pkg.AddFuncType([]goir.TypeID{valT}, nil, directive.CallConvGo, false)
	srcIfaceT := pkg.AddInterfaceType("main.I", []goir.MethodDesc{{Name: "F", PkgPath: "main", SigID: voidSig}})
	dstIfaceT := pkg.AddInterfaceType("main.J", []goir.MethodDesc{
		{Name: "F", PkgPath: "main", SigID: voidSig},
		{Name: "G", PkgPath: "main", SigID: voidSig},
	})
	for _, m := range []string{"(main.T).F", "(main.T).Other"} {
		fb := pkg.NewFuncBuilder(m, valMethodSig)
		fb.NewBlock().Set(goir.Ret())
		pkg.AddFunc(fb)
	}
	pkg.AddFunc(pkg.NewFuncBuilder("runtime.GC", voidSig))

	// 1. OpConvert uintptr -> unsafe.Pointer must be rooted across safepoint.
	f1 := pkg.NewFuncBuilder("main.intToPtrRoot", pkg.AddFuncType([]goir.TypeID{uptrT}, []goir.TypeID{unsafePtrT}, directive.CallConvGo, false))
	b1 := f1.NewBlock()
	ptrVal := b1.AddOp(goir.OpConvert, unsafePtrT, ssa.NoValue, 0, 0, unsafePtrT, f1.Param(0))
	_, _ = b1.AddCall(f1.InitMem(), pkg.InternSymbol("runtime.GC"), nil)
	b1.Set(goir.Ret(ptrVal.ID()))
	pkg.AddFunc(f1)

	// 2. Non-empty OpTypeAssert and OpMakeIface rewrite panicAssert -> rtPanicAssertIface.
	f2 := pkg.NewFuncBuilder("main.assertIface", pkg.AddFuncType([]goir.TypeID{srcIfaceT}, []goir.TypeID{valT, dstIfaceT}, directive.CallConvGo, false))
	b2 := f2.NewBlock()
	asserted, m2 := b2.AddMemOp(goir.OpTypeAssert, f2.InitMem(), 0, 0, valT, []goir.TypeID{valT}, f2.Param(0))
	convIface, _ := b2.AddMemOp(goir.OpMakeIface, m2.ID(), 0, 0, srcIfaceT, []goir.TypeID{dstIfaceT}, f2.Param(0))
	b2.Set(goir.Ret(asserted[0].ID(), convIface[0].ID()))
	pkg.AddFunc(f2)

	// 3. OpNilCheck(OpIfaceData(ifc)) rewrites checkNil -> rtPanicWrap; multi-method matches SSA receiver "F", not unrelated "Other"; FlagNonNil skips rewrite.
	f3Sig := pkg.AddFuncType([]goir.TypeID{srcIfaceT}, nil, directive.CallConvGo, false)
	f3 := pkg.NewFuncBuilder("main.devirtFallback", f3Sig)
	b3 := f3.NewBlock()
	_, _ = b3.AddMemOp(goir.OpNilCheck, f3.InitMem(), 0, 0, 0, nil, b3.AddOp(goir.OpIfaceData, ptrValT, ssa.NoValue, 0, 0, 0, f3.Param(0)).ID())
	b3.Set(goir.Ret())
	pkg.AddFunc(f3)

	f5 := pkg.NewFuncBuilder("main.devirtMultiUnrelated", pkg.AddFuncType([]goir.TypeID{dstIfaceT, valT}, nil, directive.CallConvGo, false))
	b5 := f5.NewBlock()
	dp5 := b5.AddOp(goir.OpIfaceData, ptrValT, ssa.NoValue, 0, 0, 0, f5.Param(0))
	_, m5 := b5.AddMemOp(goir.OpNilCheck, f5.InitMem(), 0, 0, 0, nil, dp5.ID())
	ld5 := b5.AddOp(goir.OpLoad, valT, m5.ID(), 0, 0, valT, dp5.ID())
	_, m5b := b5.AddCall(m5.ID(), pkg.InternSymbol("(main.T).Other"), nil, f5.Param(1))
	_, _ = b5.AddCall(m5b.ID(), pkg.InternSymbol("(main.T).F"), nil, ld5.ID())
	b5.Set(goir.Ret())
	pkg.AddFunc(f5)

	f6 := pkg.NewFuncBuilder("main.devirtNonNil", f3Sig)
	b6 := f6.NewBlock()
	_, m6 := b6.AddMemOp(goir.OpNilCheck, f6.InitMem(), 0, 0, 0, nil, b6.AddOp(goir.OpIfaceData, ptrValT, ssa.NoValue, 0, 0, 0, f6.Param(0)).ID())
	m6.SetFlags(goir.FlagNonNil)
	b6.Set(goir.Ret())
	pkg.AddFunc(f6)
	pkg.Freeze()

	cgu, err := lower.Run(pkg, nil, lower.Options{GCCaps: gc.ProfilePrecise.Caps()})
	if err != nil {
		t.Fatalf("lower.Run: %v", err)
	}
	if countCallPrefix(cgu.Func("main.intToPtrRoot"), "runtime.gcPush") == 0 {
		t.Fatal("expected runtime.gcPush* for OpIntToPtr live across safepoint")
	}
	if lf2 := cgu.Func("main.assertIface"); countCallSym(lf2, "runtime.rtPanicAssertIface") != 2 || countCallSym(lf2, "runtime.panicAssert") != 0 {
		t.Fatal("main.assertIface expected 2 rtPanicAssertIface and 0 panicAssert")
	}
	if lf3 := cgu.Func("main.devirtFallback"); countCallSym(lf3, "runtime.rtPanicWrap") != 1 || countCallSym(lf3, "runtime.checkNil") != 0 {
		t.Fatal("main.devirtFallback expected 1 rtPanicWrap and 0 checkNil")
	}
	var wrapSym string
	lf5 := cgu.Func("main.devirtMultiUnrelated")
	for bi := range lf5.NumBlocks() {
		blk := lf5.BlockAt(bi)
		for vi := range blk.NumValues() {
			if v := blk.Value(vi); v.Op == lir.OpCall && v.AuxSym == "runtime.rtPanicWrap" && v.NumArgs() == 3 {
				wrapSym = lf5.Value(v.ArgID(1)).AuxSym
			}
		}
	}
	if g := findGlobal(cgu, wrapSym); g == nil || string(g.Data) != "F" {
		t.Fatalf("devirtMultiUnrelated wrapped method = %v, want F", g)
	}
	if countCallSym(cgu.Func("main.devirtNonNil"), "runtime.rtPanicWrap") != 0 {
		t.Fatal("devirtNonNil unexpectedly emitted rtPanicWrap")
	}
	for _, g := range cgu.Globals {
		if strings.HasPrefix(g.Sym, "main.$str.") && string(g.Data) == "Other" {
			t.Fatalf("unexpectedly interned unused method string Other in %s", g.Sym)
		}
	}
	if wd := cgu.Func("runtime.rtPanicWrap"); wd == nil || !wd.Spec.HasAttr(lir.AttrCold) {
		t.Fatal("runtime.rtPanicWrap missing AttrCold")
	}
	if !gcshadow.IsNoHeapArgTrapCall(&lir.Value{Op: lir.OpCall, AuxSym: "runtime.rtPanicWrap"}) ||
		gcshadow.IsNoHeapArgTrapCall(&lir.Value{Op: lir.OpCall, AuxSym: "runtime.rtPanicAssertIface"}) {
		t.Fatal("unexpected gcshadow.IsNoHeapArgTrapCall classification for rtPanicWrap/rtPanicAssertIface")
	}
}

type decodedGCRoot struct {
	ptrData   uint64
	maskSym   string
	maskBytes []byte
}

func decodeGCRootsTable(t *testing.T, cgu *lir.CGU, pkgPath string, ws int64) (map[string]decodedGCRoot, int) {
	t.Helper()
	globalsBySym := make(map[string]*lir.Global, len(cgu.Globals))
	maskCount := 0
	for i := range cgu.Globals {
		g := &cgu.Globals[i]
		globalsBySym[g.Sym] = g
		if strings.HasPrefix(g.Sym, pkgPath+".$gcMask.") {
			maskCount++
		}
	}
	tbl := globalsBySym[pkgPath+".$gcRoots"]
	if tbl == nil || !tbl.Const || tbl.Linkage != lir.LinkInternal || tbl.Vis != lir.VisHidden {
		t.Fatalf("missing or invalid %s.$gcRoots global: %+v", pkgPath, tbl)
	}
	entrySz := 3 * ws
	if int64(len(tbl.Data))%entrySz != 0 {
		t.Fatalf("%s.$gcRoots data len %d not multiple of %d", pkgPath, len(tbl.Data), entrySz)
	}
	relByOff := make(map[int64]lir.Reloc, len(tbl.Relocs))
	for _, r := range tbl.Relocs {
		if rem := r.Offset % entrySz; (rem != 0 && rem != 2*ws) || r.Kind != lir.RelocAbsPtr {
			t.Fatalf("%s.$gcRoots unexpected reloc %+v", pkgPath, r)
		}
		relByOff[r.Offset] = r
	}
	out := make(map[string]decodedGCRoot)
	for off := int64(0); off < int64(len(tbl.Data)); off += entrySz {
		addrRel, ok := relByOff[off]
		if !ok {
			t.Fatalf("%s.$gcRoots entry@%d missing addr reloc", pkgPath, off)
		}
		var sz uint64
		if ws == 8 {
			sz = binary.LittleEndian.Uint64(tbl.Data[off+ws : off+2*ws])
		} else {
			sz = uint64(binary.LittleEndian.Uint32(tbl.Data[off+ws : off+2*ws]))
		}
		item := decodedGCRoot{ptrData: sz}
		if mRel, hasMask := relByOff[off+2*ws]; hasMask {
			mg := globalsBySym[mRel.Sym]
			wantBytes := ((sz / uint64(ws)) + 7) / 8
			if mg == nil || !mg.Const || !mg.UnnamedAddr || mg.Linkage != lir.LinkInternal ||
				mg.Vis != lir.VisHidden || mg.Align != 1 || uint64(len(mg.Data)) != wantBytes {
				t.Fatalf("invalid mask global %q for %q: %+v (want %d bytes)", mRel.Sym, addrRel.Sym, mg, wantBytes)
			}
			item.maskSym = mRel.Sym
			item.maskBytes = mg.Data
		}
		out[addrRel.Sym] = item
	}
	return out, maskCount
}

func TestGlobalGCRootsPrecisePtrDataAndPtrMask(t *testing.T) {
	const src = `package precise

import "structs"

type Iface interface{ M() }
type Mixed struct { a int64; p *int; b [8]int64; q *int; tail [16]int64 }
type PrefixOnly struct { p *int; s string; tail [4]int64 }
type Inner struct { tag int64; ptr *int; pad int64 }
type WithIface struct { tag int64; box any; tail [2]int64 }
type HostMixed struct { _ structs.HostLayout; tag uint8; big int64; ptr *int; tail int64 }

var (
	BarePtr    *int
	BareStr    string
	BareSlice  []byte
	BareAny    any
	BareIface  Iface
	PtrArr     [4]*int
	ContigPref PrefixOnly
	MixedA     Mixed
	MixedB     Mixed
	NestedArr  [3]Inner
	IfaceBox   WithIface
	HostRec    HostMixed
)
`
	cases := []struct {
		goos, goarch string
		ws           int64
		mixedSz      uint64
		mixedMask    []byte
		arrSz        uint64
		arrMask      []byte
		ifaceSz      uint64
		ifaceMask    []byte
		hostSz       uint64
		hostMask     []byte
		emitIR       bool
	}{
		{"linux", "amd64", 8, 88, []byte{0x02, 0x04}, 64, []byte{0x92}, 24, []byte{0x06}, 24, []byte{0x04}, false},
		// Windows/386 HostLayout aligns int64 to 8B: tag@0, big@8, ptr@16 (word 4).
		{"windows", "386", 4, 80, []byte{0x04, 0x00, 0x08}, 52, []byte{0x84, 0x10}, 16, []byte{0x0c}, 20, []byte{0x10}, false},
		{"wasip1", "wasm", 8, 88, []byte{0x02, 0x04}, 64, []byte{0x92}, 24, []byte{0x06}, 24, []byte{0x04}, true},
		{"js", "wasm", 8, 88, []byte{0x02, 0x04}, 64, []byte{0x92}, 24, []byte{0x06}, 24, []byte{0x04}, false},
	}

	const pkgPath = "example.com/precise"
	for _, tc := range cases {
		t.Run(tc.goos+"_"+tc.goarch, func(t *testing.T) {
			_, cgu, spec := buildLowerFromGoSrcForTarget(t, tc.goos, tc.goarch, "", pkgPath, src, gc.ProfilePrecise)
			if err := cgu.Verify(); err != nil {
				t.Fatalf("cgu.Verify: %v", err)
			}
			if _, err := lir.ShardCGU(cgu, lir.ShardOptions{MinFuncsToShard: 1, FixedBuckets: 2}); err != nil {
				t.Fatalf("ShardCGU: %v", err)
			}
			if tc.emitIR {
				if _, err := llvm.EmitIR(cgu, backend.Options{Target: spec}); err != nil {
					t.Fatalf("llvm.EmitIR: %v", err)
				}
			}

			roots, maskCount := decodeGCRootsTable(t, cgu, pkgPath, tc.ws)
			if maskCount != 4 {
				t.Fatalf("emitted %d $gcMask globals, want 4 (MixedA/MixedB deduplicated)", maskCount)
			}
			ws := uint64(tc.ws)
			checkCompact := func(name string, wantSize uint64) {
				t.Helper()
				if got, ok := roots[pkgPath+"."+name]; !ok || got.ptrData != wantSize || got.maskSym != "" {
					t.Fatalf("%s = %+v (ok=%v), want ptrData=%d nil mask", name, got, ok, wantSize)
				}
			}
			checkMasked := func(name string, wantSize uint64, wantMask []byte) decodedGCRoot {
				t.Helper()
				got, ok := roots[pkgPath+"."+name]
				if !ok || got.ptrData != wantSize || got.maskSym == "" || !bytes.Equal(got.maskBytes, wantMask) {
					t.Fatalf("%s = %+v (ok=%v), want ptrData=%d mask=%x", name, got, ok, wantSize, wantMask)
				}
				return got
			}

			for name, sz := range map[string]uint64{
				"BarePtr": ws, "BareStr": ws, "BareSlice": ws,
				"BareAny": 2 * ws, "BareIface": 2 * ws, "PtrArr": 4 * ws, "ContigPref": 2 * ws,
			} {
				checkCompact(name, sz)
			}
			mA := checkMasked("MixedA", tc.mixedSz, tc.mixedMask)
			mB := checkMasked("MixedB", tc.mixedSz, tc.mixedMask)
			if mA.maskSym != mB.maskSym || !strings.HasPrefix(mA.maskSym, pkgPath+".$gcMask.") {
				t.Fatalf("MixedA (%q) and MixedB (%q) must share one deduplicated $gcMask symbol", mA.maskSym, mB.maskSym)
			}
			checkMasked("NestedArr", tc.arrSz, tc.arrMask)
			checkMasked("IfaceBox", tc.ifaceSz, tc.ifaceMask)
			checkMasked("HostRec", tc.hostSz, tc.hostMask)
		})
	}
}

func TestGlobalGCRootsElemCountAndAVRHostLayout(t *testing.T) {
	for _, tc := range []struct {
		name, goos, goarch, board string
		ws, as                    int64
	}{
		{"amd64", "linux", "amd64", "", 8, 8},
		{"win386", "windows", "386", "", 4, 4},
		{"wasm32", "wasip1", "wasm", "", 8, 4},
		{"avr", "", "", "atmega328p", 4, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spec, err := target.Resolve(tc.goos, tc.goarch, tc.board)
			if err != nil {
				t.Fatal(err)
			}
			pkg := goir.NewPackage("example.com/ec", tc.ws, tc.as)
			i8T, i16T, i32T := pkg.AddBasicType(goir.TypeInt8), pkg.AddBasicType(goir.TypeInt16), pkg.AddBasicType(goir.TypeInt32)
			ptrI16, strT := pkg.AddPointerType(i16T), pkg.AddBasicType(goir.TypeString)
			pairT := pkg.AddStructType("example.com/ec.Pair", []goir.FieldDesc{
				{Name: "tag", TypeID: i8T},
				{Name: "p", TypeID: ptrI16},
				{Name: "tail", TypeID: i32T},
			})
			pkg.AddGlobal(goir.Global{Sym: "example.com/ec.Ptrs", TypeID: ptrI16, ElemCount: 3, Internal: true})
			pkg.AddGlobal(goir.Global{Sym: "example.com/ec.Strs", TypeID: strT, ElemCount: 3, Internal: true})
			pkg.AddGlobal(goir.Global{Sym: "example.com/ec.Pairs", TypeID: pairT, ElemCount: 2, Internal: true})
			if tc.as == 2 {
				hostMarker := pkg.AddStructType("structs.HostLayout", nil)
				unalignedHost := pkg.AddHostStructType("example.com/ec.UnalignedHost", 3, 1, []goir.FieldDesc{
					{Name: "_", TypeID: hostMarker, Offset: 0},
					{Name: "tag", TypeID: i8T, Offset: 0},
					{Name: "p", TypeID: ptrI16, Offset: 1},
				})
				pkg.AddGlobal(goir.Global{Sym: "example.com/ec.HostUnaligned", TypeID: unalignedHost})
			}
			pkg.Freeze()

			cgu, err := lower.Run(pkg, nil, lower.Options{Target: spec, GCCaps: gc.ProfilePrecise.Caps()})
			if err != nil {
				t.Fatalf("lower.Run: %v", err)
			}
			if _, err := llvm.EmitIR(cgu, backend.Options{Target: spec}); err != nil {
				t.Fatalf("llvm.EmitIR: %v", err)
			}
			roots, _ := decodeGCRootsTable(t, cgu, "example.com/ec", tc.ws)
			ws := uint64(tc.ws)
			if got := roots["example.com/ec.Ptrs"]; got.ptrData != 3*ws || got.maskSym != "" {
				t.Fatalf("Ptrs = %+v, want ptrData=%d nil mask", got, 3*ws)
			}
			if got := roots["example.com/ec.Strs"]; got.ptrData != 5*ws || !bytes.Equal(got.maskBytes, []byte{0x15}) {
				t.Fatalf("Strs = %+v, want ptrData=%d mask=15", got, 5*ws)
			}
			if got := roots["example.com/ec.Pairs"]; got.ptrData != 5*ws || !bytes.Equal(got.maskBytes, []byte{0x12}) {
				t.Fatalf("Pairs = %+v, want ptrData=%d mask=12", got, 5*ws)
			}
			if tc.as == 2 {
				if _, exists := roots["example.com/ec.HostUnaligned"]; exists {
					t.Fatal("AVR unaligned HostLayout global must be omitted from $gcRoots")
				}
			}
		})
	}
}
