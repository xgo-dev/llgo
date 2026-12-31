package lower_test

import (
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/internal/ssa"
	"github.com/xgo-dev/llgo/target"
)

func buildRuntimeAtomicGoIRPkg(pkgPath string, addrSize, wordSize int64) *goir.Package {
	pkg := goir.NewPackage(pkgPath, addrSize, wordSize)
	u8T := pkg.AddBasicType(goir.TypeUint8)
	u32T := pkg.AddBasicType(goir.TypeUint32)
	u64T := pkg.AddBasicType(goir.TypeUint64)
	uptrT := pkg.AddBasicType(goir.TypeUintptr)
	unsafePtrT := pkg.AddBasicType(goir.TypeUnsafePtr)
	pU8T := pkg.AddPointerType(u8T)
	pU32T := pkg.AddPointerType(u32T)
	pU64T := pkg.AddPointerType(u64T)
	pUptrT := pkg.AddPointerType(uptrT)
	pUnsafePtrT := pkg.AddPointerType(unsafePtrT)

	addLoadFn := func(name string, paramT, resT goir.TypeID) {
		sig := pkg.AddFuncType([]goir.TypeID{paramT}, []goir.TypeID{resT}, directive.CallConvGo, false)
		fb := pkg.NewFuncBuilder(pkgPath+"."+name, sig)
		b0 := fb.NewBlock()
		res, _ := b0.AddMemOp(goir.OpLoad, fb.InitMem(), 0, 0, 0, []goir.TypeID{resT}, fb.Param(0))
		b0.Set(goir.Ret(res[0].ID()))
		pkg.AddFunc(fb)
	}

	addLoadFn("Load", pU32T, u32T)
	addLoadFn("Load64", pU64T, u64T)
	addLoadFn("Loadp", pUnsafePtrT, unsafePtrT)
	addLoadFn("Load8", pU8T, u8T)
	addLoadFn("LoadAcq", pU32T, u32T)
	addLoadFn("LoadAcq64", pU64T, u64T)
	addLoadFn("LoadAcquintptr", pUptrT, uptrT)
	addLoadFn("goXchg8", pU32T, u32T)
	addLoadFn("And64", pU64T, u64T)

	// Load via a local OpAlloc slot (models unpromoted parameter stack slot):
	// loading the pointer from the local OpAlloc must stay plain OpLoad, while
	// dereferencing the loaded pointer must become OpAtomicLoad.
	{
		sig := pkg.AddFuncType([]goir.TypeID{pU32T}, []goir.TypeID{u32T}, directive.CallConvGo, false)
		fb := pkg.NewFuncBuilder(pkgPath+".Loadint32", sig)
		b0 := fb.NewBlock()
		slot, m1 := b0.AddMemOp(goir.OpAlloc, fb.InitMem(), 0, 0, 0, []goir.TypeID{pkg.AddPointerType(pU32T)})
		_, m2 := b0.AddMemOp(goir.OpStore, m1.ID(), 0, 0, 0, nil, slot[0].ID(), fb.Param(0))
		loadedPtr, m3 := b0.AddMemOp(goir.OpLoad, m2.ID(), 0, 0, 0, []goir.TypeID{pU32T}, slot[0].ID())
		val, _ := b0.AddMemOp(goir.OpLoad, m3.ID(), 0, 0, 0, []goir.TypeID{u32T}, loadedPtr[0].ID())
		b0.Set(goir.Ret(val[0].ID()))
		pkg.AddFunc(fb)
	}

	addStoreFn := func(name string, ptrT, valT goir.TypeID) {
		sig := pkg.AddFuncType([]goir.TypeID{ptrT, valT}, nil, directive.CallConvGo, false)
		fb := pkg.NewFuncBuilder(pkgPath+"."+name, sig)
		b0 := fb.NewBlock()
		_, _ = b0.AddMemOp(goir.OpStore, fb.InitMem(), 0, 0, 0, nil, fb.Param(0), fb.Param(1))
		b0.Set(goir.Ret())
		pkg.AddFunc(fb)
	}
	addStoreFn("StoreRel", pU32T, u32T)
	addStoreFn("StoreRel64", pU64T, u64T)
	addStoreFn("StoreReluintptr", pUptrT, uptrT)

	pkg.Freeze()
	return pkg
}

func countFuncOps(fn *lir.Func) (plainLoad, plainStore int, atomicLoads, atomicStores []int64) {
	for bi := range fn.NumBlocks() {
		b := fn.Block(ssa.BlockID(bi))
		for vi := range b.NumValues() {
			v := fn.Value(b.ValueID(vi))
			switch v.Op {
			case lir.OpLoad:
				plainLoad++
			case lir.OpStore:
				plainStore++
			case lir.OpAtomicLoad:
				atomicLoads = append(atomicLoads, v.AuxInt)
			case lir.OpAtomicStore:
				atomicStores = append(atomicStores, v.AuxInt)
			}
		}
	}
	return
}

func TestLowerRuntimeAtomicGoBodiesPromoteToLIRAtomics(t *testing.T) {
	specAMD64, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatal(err)
	}
	pkg := buildRuntimeAtomicGoIRPkg("internal/runtime/atomic", 8, 8)
	cgu, err := lower.Run(pkg, nil, lower.Options{
		Target: specAMD64,
		GCCaps: gc.ProfilePrecise.Caps(),
	})
	if err != nil {
		t.Fatalf("lower.Run(linux/amd64): %v", err)
	}
	if err := cgu.Verify(); err != nil {
		t.Fatalf("cgu.Verify(linux/amd64): %v", err)
	}

	wantLoads := map[string]int64{
		"internal/runtime/atomic.Load":           lir.AtomicSeqCst,
		"internal/runtime/atomic.Load64":         lir.AtomicSeqCst,
		"internal/runtime/atomic.Loadp":          lir.AtomicSeqCst,
		"internal/runtime/atomic.Load8":          lir.AtomicSeqCst,
		"internal/runtime/atomic.LoadAcq":        lir.AtomicAcquire,
		"internal/runtime/atomic.LoadAcq64":      lir.AtomicAcquire,
		"internal/runtime/atomic.LoadAcquintptr": lir.AtomicAcquire,
		"internal/runtime/atomic.goXchg8":        lir.AtomicMonotonic,
		"internal/runtime/atomic.And64":          lir.AtomicMonotonic,
	}
	for sym, wantOrd := range wantLoads {
		fn := cgu.Func(sym)
		if fn == nil {
			t.Fatalf("missing lowered func %s", sym)
		}
		plainLoad, _, atomicLoads, _ := countFuncOps(fn)
		if plainLoad != 0 || len(atomicLoads) != 1 || atomicLoads[0] != wantOrd {
			t.Fatalf("%s: plainLoad=%d atomicLoads=%v, want plainLoad=0 atomicLoads=[%d]",
				sym, plainLoad, atomicLoads, wantOrd)
		}
	}

	// Local OpAlloc load stays plain OpLoad; dereference becomes OpAtomicLoad.
	{
		fn := cgu.Func("internal/runtime/atomic.Loadint32")
		plainLoad, _, atomicLoads, _ := countFuncOps(fn)
		if plainLoad != 1 || len(atomicLoads) != 1 || atomicLoads[0] != lir.AtomicSeqCst {
			t.Fatalf("Loadint32: plainLoad=%d atomicLoads=%v, want plainLoad=1 atomicLoads=[%d]",
				plainLoad, atomicLoads, lir.AtomicSeqCst)
		}
	}

	// StoreRel* release-store bodies (e.g. s390x) promote to OpAtomicStore(Release).
	for _, sym := range []string{
		"internal/runtime/atomic.StoreRel",
		"internal/runtime/atomic.StoreRel64",
		"internal/runtime/atomic.StoreReluintptr",
	} {
		fn := cgu.Func(sym)
		_, plainStore, _, atomicStores := countFuncOps(fn)
		if plainStore != 0 || len(atomicStores) != 1 || atomicStores[0] != lir.AtomicRelease {
			t.Fatalf("%s: plainStore=%d atomicStores=%v, want plainStore=0 atomicStores=[%d]",
				sym, plainStore, atomicStores, lir.AtomicRelease)
		}
	}

	// 32-bit target: 32-bit Load promotes; 64-bit And64 exceeds wordSize=4 and stays plain.
	spec386, err := target.Resolve("linux", "386", "")
	if err != nil {
		t.Fatal(err)
	}
	pkg32 := buildRuntimeAtomicGoIRPkg("internal/runtime/atomic", 4, 4)
	cgu32, err := lower.Run(pkg32, nil, lower.Options{Target: spec386})
	if err != nil {
		t.Fatalf("lower.Run(linux/386): %v", err)
	}
	if p, _, a, _ := countFuncOps(cgu32.Func("internal/runtime/atomic.Load")); p != 0 || len(a) != 1 || a[0] != lir.AtomicSeqCst {
		t.Fatalf("linux/386 Load: plain=%d atomic=%v, want plain=0 atomic=[%d]", p, a, lir.AtomicSeqCst)
	}
	if p, _, a, _ := countFuncOps(cgu32.Func("internal/runtime/atomic.And64")); p != 1 || len(a) != 0 {
		t.Fatalf("linux/386 And64: plain=%d atomic=%v, want plain=1 atomic=[]", p, a)
	}

	// Negative controls: wasm, freestanding bare-metal, and non-atomic user packages
	// must keep plain OpLoad/OpStore.
	bmSpec, err := target.Resolve("", "", "cortex-m0")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name    string
		pkgPath string
		spec    *target.Spec
		addrSz  int64
	}{
		{"wasm", "internal/runtime/atomic", &target.Spec{GOOS: "wasip1", GOARCH: "wasm"}, 4},
		{"baremetal", "internal/runtime/atomic", bmSpec, 4},
		{"user_pkg", "example.com/user", specAMD64, 8},
	} {
		p := buildRuntimeAtomicGoIRPkg(tc.pkgPath, tc.addrSz, tc.addrSz)
		c, err := lower.Run(p, nil, lower.Options{Target: tc.spec})
		if err != nil {
			t.Fatalf("lower.Run(%s): %v", tc.name, err)
		}
		if pl, _, al, _ := countFuncOps(c.Func(tc.pkgPath + ".Load")); pl != 1 || len(al) != 0 {
			t.Fatalf("%s Load: plain=%d atomic=%v, want plain=1 atomic=[]", tc.name, pl, al)
		}
		if _, ps, _, as := countFuncOps(c.Func(tc.pkgPath + ".StoreRel")); ps != 1 || len(as) != 0 {
			t.Fatalf("%s StoreRel: plain=%d atomic=%v, want plain=1 atomic=[]", tc.name, ps, as)
		}
	}
}

func TestLowerFlagRelaxedAtomicToMonotonicLoad(t *testing.T) {
	buildPkg := func(wordSz int64) *goir.Package {
		pkg := goir.NewPackage("example.com/relaxed", wordSz, wordSz)
		i32T := pkg.AddBasicType(goir.TypeInt32)
		pI32T := pkg.AddPointerType(i32T)
		sig := pkg.AddFuncType([]goir.TypeID{pI32T}, []goir.TypeID{i32T}, directive.CallConvGo, false)

		fbR := pkg.NewFuncBuilder("example.com/relaxed.ReadRelaxed", sig)
		bR := fbR.NewBlock()
		resR, _ := bR.AddMemOp(goir.OpLoad, fbR.InitMem(), 0, 0, 0, []goir.TypeID{i32T}, fbR.Param(0))
		resR[0].Arg(0).AddFlags(goir.FlagRelaxedAtomic)
		bR.Set(goir.Ret(resR[0].ID()))
		pkg.AddFunc(fbR)

		fbP := pkg.NewFuncBuilder("example.com/relaxed.ReadPlain", sig)
		bP := fbP.NewBlock()
		resP, _ := bP.AddMemOp(goir.OpLoad, fbP.InitMem(), 0, 0, 0, []goir.TypeID{i32T}, fbP.Param(0))
		bP.Set(goir.Ret(resP[0].ID()))
		pkg.AddFunc(fbP)

		pkg.Freeze()
		return pkg
	}

	specAMD64, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatal(err)
	}
	cgu, err := lower.Run(buildPkg(8), nil, lower.Options{Target: specAMD64, GCCaps: gc.ProfilePrecise.Caps()})
	if err != nil {
		t.Fatalf("lower.Run(linux/amd64): %v", err)
	}
	if p, _, a, _ := countFuncOps(cgu.Func("example.com/relaxed.ReadRelaxed")); p != 0 || len(a) != 1 || a[0] != lir.AtomicMonotonic {
		t.Fatalf("linux/amd64 ReadRelaxed: plain=%d atomic=%v, want plain=0 atomic=[%d]", p, a, lir.AtomicMonotonic)
	}
	if p, _, a, _ := countFuncOps(cgu.Func("example.com/relaxed.ReadPlain")); p != 1 || len(a) != 0 {
		t.Fatalf("linux/amd64 ReadPlain: plain=%d atomic=%v, want plain=1 atomic=[]", p, a)
	}

	// Freestanding/Wasm targets must keep plain OpLoad even when FlagRelaxedAtomic is set.
	wasmCGU, err := lower.Run(buildPkg(4), nil, lower.Options{Target: &target.Spec{GOOS: "wasip1", GOARCH: "wasm"}})
	if err != nil {
		t.Fatalf("lower.Run(wasm): %v", err)
	}
	if p, _, a, _ := countFuncOps(wasmCGU.Func("example.com/relaxed.ReadRelaxed")); p != 1 || len(a) != 0 {
		t.Fatalf("wasm ReadRelaxed: plain=%d atomic=%v, want plain=1 atomic=[]", p, a)
	}

	// Pointer load tagged with FlagRelaxedAtomic (sync.Pool.pin load-consume):
	// lowers to AtomicMonotonic normally (zero barrier cost on ARM64/AMD64) and
	// AtomicAcquire under -fsanitize=thread so TSan models consume-to-acquire.
	buildPtrPkg := func() *goir.Package {
		pkg := goir.NewPackage("example.com/relaxedptr", 8, 8)
		upT := pkg.AddBasicType(goir.TypeUnsafePtr)
		pUpT := pkg.AddPointerType(upT)
		sig := pkg.AddFuncType([]goir.TypeID{pUpT}, []goir.TypeID{upT}, directive.CallConvGo, false)
		fb := pkg.NewFuncBuilder("example.com/relaxedptr.ReadPtr", sig)
		b := fb.NewBlock()
		res, _ := b.AddMemOp(goir.OpLoad, fb.InitMem(), 0, 0, 0, []goir.TypeID{upT}, fb.Param(0))
		res[0].Arg(0).AddFlags(goir.FlagRelaxedAtomic)
		b.Set(goir.Ret(res[0].ID()))
		pkg.AddFunc(fb)
		pkg.Freeze()
		return pkg
	}
	ptrCGU, err := lower.Run(buildPtrPkg(), nil, lower.Options{Target: specAMD64, GCCaps: gc.ProfilePrecise.Caps()})
	if err != nil {
		t.Fatalf("lower.Run(ptr normal): %v", err)
	}
	if p, _, a, _ := countFuncOps(ptrCGU.Func("example.com/relaxedptr.ReadPtr")); p != 0 || len(a) != 1 || a[0] != lir.AtomicMonotonic {
		t.Fatalf("normal ReadPtr: plain=%d atomic=%v, want plain=0 atomic=[%d]", p, a, lir.AtomicMonotonic)
	}
	tsanSpec := *specAMD64
	tsanSpec.CFlags = append([]string{"-fsanitize=thread"}, specAMD64.CFlags...)
	ptrTSanCGU, err := lower.Run(buildPtrPkg(), nil, lower.Options{Target: &tsanSpec, GCCaps: gc.ProfilePrecise.Caps()})
	if err != nil {
		t.Fatalf("lower.Run(ptr tsan): %v", err)
	}
	if p, _, a, _ := countFuncOps(ptrTSanCGU.Func("example.com/relaxedptr.ReadPtr")); p != 0 || len(a) != 1 || a[0] != lir.AtomicAcquire {
		t.Fatalf("tsan ReadPtr: plain=%d atomic=%v, want plain=0 atomic=[%d]", p, a, lir.AtomicAcquire)
	}
}
