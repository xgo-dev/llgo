package lower_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/backend/llvm"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/internal/ssa"
	"github.com/xgo-dev/llgo/target"
)

func buildSmallAllocPkg(pkgPath string, wordSz, addrSz int64) *goir.Package {
	pkg := goir.NewPackage(pkgPath, wordSz, addrSz)
	i64T := pkg.AddBasicType(goir.TypeInt64)
	ptrI64 := pkg.AddPointerType(i64T)

	scan32T := pkg.AddStructType("Scan32", []goir.FieldDesc{
		{Name: "p0", TypeID: ptrI64},
		{Name: "p1", TypeID: ptrI64},
		{Name: "p2", TypeID: ptrI64},
		{Name: "p3", TypeID: ptrI64},
	})
	ptrScan32 := pkg.AddPointerType(scan32T)
	mixedScan32T := pkg.AddStructType("MixedScan32", []goir.FieldDesc{
		{Name: "p", TypeID: ptrI64},
		{Name: "a", TypeID: i64T},
		{Name: "b", TypeID: i64T},
		{Name: "c", TypeID: i64T},
	})
	ptrMixedScan32 := pkg.AddPointerType(mixedScan32T)
	noscan64T := pkg.AddArrayType(i64T, 8)
	ptrNoScan64 := pkg.AddPointerType(noscan64T)
	noscan1024T := pkg.AddArrayType(i64T, 128)
	ptrNoScan1024 := pkg.AddPointerType(noscan1024T)

	addAllocFn := func(name string, elemT, retT goir.TypeID) {
		sig := pkg.AddFuncType(nil, []goir.TypeID{retT}, directive.CallConvGo, false)
		fb := pkg.NewFuncBuilder(pkgPath+"."+name, sig)
		b0 := fb.NewBlock()
		res, _ := b0.AddMemOp(goir.OpHeapAlloc, fb.InitMem(), 0, 0, elemT, []goir.TypeID{retT})
		b0.Set(goir.Ret(res[0].ID()))
		pkg.AddFunc(fb)
	}
	addAllocFn("Alloc32Scan", scan32T, ptrScan32)
	addAllocFn("Alloc32MixedScan", mixedScan32T, ptrMixedScan32)
	addAllocFn("Alloc64NoScan", noscan64T, ptrNoScan64)
	addAllocFn("Alloc1024NoScan", noscan1024T, ptrNoScan1024)
	addAllocFn("init", scan32T, ptrScan32)

	if err := pkg.VerifyAndFreeze(); err != nil {
		panic(err)
	}
	return pkg
}

func lirFuncHasCall(fn *lir.Func, sym string) bool {
	if fn == nil {
		return false
	}
	for bi := range fn.NumBlocks() {
		b := fn.Block(fn.EntryBlock() + ssa.BlockID(bi))
		for vi := range b.NumValues() {
			if v := fn.Value(b.ValueID(vi)); v.Op == lir.OpCall && v.AuxSym == sym {
				return true
			}
		}
	}
	return false
}

func lirFuncHasFieldOff(fn *lir.Func, off int64) bool {
	if fn == nil {
		return false
	}
	for bi := range fn.NumBlocks() {
		b := fn.Block(fn.EntryBlock() + ssa.BlockID(bi))
		for vi := range b.NumValues() {
			if v := fn.Value(b.ValueID(vi)); v.Op == lir.OpFieldPtr && v.AuxInt == off {
				return true
			}
		}
	}
	return false
}

func TestInlineTLABBumpEmissionAndCoreGates(t *testing.T) {
	pkg := buildSmallAllocPkg("example.com/tlabtest", 8, 8)
	tlsOff := gc.TLSLayoutForTarget(8, 8).MCacheOffset
	bin32, elem32, ok32 := gc.TLABSmallBin(32, false)
	bin64, elem64, ok64 := gc.TLABSmallBin(64, true)
	if !ok32 || !ok64 || elem32 != 32 || elem64 != 64 {
		t.Fatalf("unexpected TLABSmallBin: 32=(%d,%d,%v) 64=(%d,%d,%v)", bin32, elem32, ok32, bin64, elem64, ok64)
	}

	for _, tc := range []struct {
		goos, goarch string
		wantPM       bool
	}{
		{"darwin", "arm64", true},
		{"linux", "amd64", true},
		{"windows", "amd64", false},
	} {
		t.Run("Emit_"+tc.goos+"_"+tc.goarch, func(t *testing.T) {
			spec, err := target.Resolve(tc.goos, tc.goarch, "")
			if err != nil {
				t.Fatal(err)
			}
			cgu, err := lower.Run(pkg, nil, lower.Options{
				Target:              spec,
				GCCaps:              gc.ProfilePrecise.Caps(),
				InlineRuntimeHooks:  true,
				HideInternalSymbols: true,
			})
			if err != nil {
				t.Fatalf("lower.Run: %v", err)
			}
			if err := cgu.Verify(); err != nil {
				t.Fatalf("cgu.Verify: %v", err)
			}

			fn32 := cgu.Func("example.com/tlabtest.Alloc32Scan")
			fn32Mixed := cgu.Func("example.com/tlabtest.Alloc32MixedScan")
			fn64 := cgu.Func("example.com/tlabtest.Alloc64NoScan")
			fn1024 := cgu.Func("example.com/tlabtest.Alloc1024NoScan")
			fnInit := cgu.Func("example.com/tlabtest.init")

			if !lirFuncHasFieldOff(fn32, tlsOff) ||
				!lirFuncHasFieldOff(fn32, gc.TLABCurOffset(bin32, 8)) ||
				!lirFuncHasFieldOff(fn32, gc.TLABEndOffset(bin32, 8)) ||
				!lirFuncHasFieldOff(fn64, gc.TLABCurOffset(bin64, 8)) ||
				!lirFuncHasFieldOff(fn64, gc.TLABEndOffset(bin64, 8)) {
				t.Fatal("missing inline TLAB SoA offsets")
			}
			if lirFuncHasFieldOff(fn32Mixed, tlsOff) || !lirFuncHasCall(fn32Mixed, "runtime.gcAlloc") {
				t.Fatal("Alloc32MixedScan (mixed ptr/scalar) must call runtime.gcAlloc directly for precise heapBits")
			}
			if lirFuncHasFieldOff(fn1024, tlsOff) || !lirFuncHasCall(fn1024, "runtime.gcAllocNoScan") {
				t.Fatal("Alloc1024NoScan (> 512B) must call runtime.gcAllocNoScan directly")
			}
			if lirFuncHasFieldOff(fnInit, tlsOff) || !lirFuncHasCall(fnInit, "runtime.gcAlloc") {
				t.Fatal("init() must call runtime.gcAlloc directly")
			}

			if tc.wantPM {
				if !lirFuncHasCall(fn32, "__llgo.pm.gcAlloc") || !lirFuncHasCall(fn64, "__llgo.pm.gcAllocNoScan") {
					t.Fatal("Unix cold fallback must call __llgo.pm.gcAlloc*")
				}
				for _, thSpec := range []struct{ sym, target string }{
					{"__llgo.pm.gcAlloc", "runtime.gcAllocFromPM"},
					{"__llgo.pm.gcAllocNoScan", "runtime.gcAllocNoScanFromPM"},
				} {
					th := cgu.Func(thSpec.sym)
					if th == nil || th.Spec.Sig.CallConv != lir.CCPreserveMost ||
						th.Spec.Attr&lir.AttrPreserveFPNonLeaf == 0 || !lirFuncHasCall(th, thSpec.target) {
						t.Fatalf("%s must use preserve_mostcc + AttrPreserveFPNonLeaf and call %s", thSpec.sym, thSpec.target)
					}
				}
			} else if !lirFuncHasCall(fn32, "runtime.gcAlloc") || !lirFuncHasCall(fn64, "runtime.gcAllocNoScan") {
				t.Fatal("Windows fallback must call runtime.gcAlloc* directly")
			}

			ir, err := llvm.EmitIR(cgu, backend.Options{Target: spec, OptLevel: backend.OptO2, EmitIR: true})
			if err != nil {
				t.Fatalf("llvm.EmitIR: %v", err)
			}
			fn32IR := llvm.ExtractFuncIR(ir, "example.com/tlabtest.Alloc32Scan")
			for _, want := range []string{
				"swiftself",
				fmt.Sprintf("i64 %d", tlsOff),
				fmt.Sprintf("i64 %d", gc.TLABCurOffset(bin32, 8)),
				fmt.Sprintf("i64 %d", gc.TLABEndOffset(bin32, 8)),
				"runtime.MemProfileRate",
			} {
				if !strings.Contains(fn32IR, want) {
					t.Errorf("Alloc32Scan LLVM IR missing %q", want)
				}
			}
		})
	}

	// MemProfile-pruned closed-world executable mode elides the runtime.MemProfileRate guard.
	linSpec, _ := target.Resolve("linux", "amd64", "")
	t.Run("MemProfilePrunedElidesRateGuard", func(t *testing.T) {
		cgu, err := lower.Run(pkg, nil, lower.Options{
			Target:              linSpec,
			GCCaps:              gc.ProfilePrecise.Caps(),
			InlineRuntimeHooks:  true,
			HideInternalSymbols: true,
			DisableMemProfile:   true,
		})
		if err != nil {
			t.Fatalf("lower.Run(DisableMemProfile): %v", err)
		}
		if err := cgu.Verify(); err != nil {
			t.Fatalf("cgu.Verify: %v", err)
		}
		ir, err := llvm.EmitIR(cgu, backend.Options{Target: linSpec, OptLevel: backend.OptO2, EmitIR: true})
		if err != nil {
			t.Fatalf("llvm.EmitIR: %v", err)
		}
		fn32IR := llvm.ExtractFuncIR(ir, "example.com/tlabtest.Alloc32Scan")
		for _, want := range []string{
			"swiftself",
			fmt.Sprintf("i64 %d", tlsOff),
			fmt.Sprintf("i64 %d", gc.TLABCurOffset(bin32, 8)),
			fmt.Sprintf("i64 %d", gc.TLABEndOffset(bin32, 8)),
			"__llgo.pm.gcAlloc",
		} {
			if !strings.Contains(fn32IR, want) {
				t.Errorf("pruned Alloc32Scan LLVM IR missing %q", want)
			}
		}
		if strings.Contains(fn32IR, "runtime.MemProfileRate") || strings.Contains(ir, "runtime.MemProfileRate") {
			t.Fatalf("DisableMemProfile=true unexpectedly emitted runtime.MemProfileRate guard:\n%s", fn32IR)
		}
	})

	// Core safety gates: sanitizer, -Oz, package runtime, and freestanding wasm.
	wasmSpec, _ := target.Resolve("wasip1", "wasm", "")
	for _, g := range []struct {
		name string
		pkg  *goir.Package
		opts lower.Options
	}{
		{"Sanitizer", pkg, lower.Options{Target: linSpec, GCCaps: gc.ProfilePrecise.Caps(), InlineRuntimeHooks: true, Sanitizer: true}},
		{"MinSize", pkg, lower.Options{Target: linSpec, GCCaps: gc.ProfilePrecise.Caps(), InlineRuntimeHooks: true, MinSize: true}},
		{"RuntimePkg", buildSmallAllocPkg("runtime", 8, 8), lower.Options{Target: linSpec, GCCaps: gc.ProfilePrecise.Caps(), InlineRuntimeHooks: true}},
		{"Wasm", buildSmallAllocPkg("example.com/tlabwasm", wasmSpec.WordSize(), wasmSpec.PtrSize()), lower.Options{Target: wasmSpec, GCCaps: gc.ProfilePrecise.Caps(), InlineRuntimeHooks: true}},
	} {
		t.Run("GateOff_"+g.name, func(t *testing.T) {
			cgu, err := lower.Run(g.pkg, nil, g.opts)
			if err != nil {
				t.Fatalf("lower.Run(%s): %v", g.name, err)
			}
			fn := cgu.Func(g.pkg.PkgPath() + ".Alloc32Scan")
			if lirFuncHasFieldOff(fn, tlsOff) || lirFuncHasCall(fn, "__llgo.pm.gcAlloc") {
				t.Fatalf("%s unexpectedly emitted inline TLAB bump", g.name)
			}
		})
	}
}

func TestUninitSliceMakeLowering(t *testing.T) {
	spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatal(err)
	}
	pkg := goir.NewPackage("example.com/uninitlower", 8, 8)
	intT := pkg.AddBasicType(goir.TypeInt)
	u8T := pkg.AddBasicType(goir.TypeUint8)
	byteSliceT := pkg.AddSliceType(u8T)

	// 1. FlagNoZero + OpSliceLen -> direct runtime.gcAllocNoScanUninit.
	{
		sig := pkg.AddFuncType([]goir.TypeID{byteSliceT}, []goir.TypeID{byteSliceT}, directive.CallConvGo, false)
		fb := pkg.NewFuncBuilder("example.com/uninitlower.DirectUninit", sig)
		b0 := fb.NewBlock()
		n := b0.AddOp(goir.OpSliceLen, intT, ssa.NoValue, 0, 0, 0, fb.Param(0))
		mk, m1 := b0.AddMemOp(goir.OpSliceMake, fb.InitMem(), 0, 0, byteSliceT, []goir.TypeID{byteSliceT}, n.ID(), n.ID())
		fb.Value(mk[0].ArgID(0)).AddFlags(goir.FlagNoZero)
		_, _ = b0.AddMemOp(goir.OpSliceCopy, m1.ID(), 0, 0, 0, []goir.TypeID{intT}, mk[0].ID(), fb.Param(0))
		b0.Set(goir.Ret(mk[0].ID()))
		pkg.AddFunc(fb)
	}

	// 2. FlagNoZero + dynamic len -> runtime.makesliceNoScanUninit (keeps range check).
	{
		sig := pkg.AddFuncType([]goir.TypeID{byteSliceT, intT}, []goir.TypeID{byteSliceT}, directive.CallConvGo, false)
		fb := pkg.NewFuncBuilder("example.com/uninitlower.CheckedUninit", sig)
		b0 := fb.NewBlock()
		mk, m1 := b0.AddMemOp(goir.OpSliceMake, fb.InitMem(), 0, 0, byteSliceT, []goir.TypeID{byteSliceT}, fb.Param(1), fb.Param(1))
		fb.Value(mk[0].ArgID(0)).AddFlags(goir.FlagNoZero)
		_, _ = b0.AddMemOp(goir.OpSliceCopy, m1.ID(), 0, 0, 0, []goir.TypeID{intT}, mk[0].ID(), fb.Param(0))
		b0.Set(goir.Ret(mk[0].ID()))
		pkg.AddFunc(fb)
	}

	if err := pkg.VerifyAndFreeze(); err != nil {
		t.Fatal(err)
	}
	cgu, err := lower.Run(pkg, nil, lower.Options{
		Target:             spec,
		GCCaps:             gc.ProfilePrecise.Caps(),
		InlineRuntimeHooks: true,
	})
	if err != nil {
		t.Fatalf("lower.Run: %v", err)
	}
	if err := cgu.Verify(); err != nil {
		t.Fatalf("cgu.Verify: %v", err)
	}
	if fn := cgu.Func("example.com/uninitlower.DirectUninit"); !lirFuncHasCall(fn, "runtime.gcAllocNoScanUninit") || lirFuncHasCall(fn, "runtime.makeslice") {
		t.Fatal("DirectUninit must call runtime.gcAllocNoScanUninit without runtime.makeslice")
	}
	if fn := cgu.Func("example.com/uninitlower.CheckedUninit"); !lirFuncHasCall(fn, "runtime.makesliceNoScanUninit") || lirFuncHasCall(fn, "runtime.makeslice") {
		t.Fatal("CheckedUninit must call runtime.makesliceNoScanUninit without runtime.makeslice")
	}
}
