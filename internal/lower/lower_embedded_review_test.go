package lower_test

import (
	"go/ast"
	"go/parser"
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
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/internal/ssa"
	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/types"
)

func buildGoIRFromSource(t *testing.T, pkgPath, src string, spec *target.Spec, scope directive.PackageScope) *goir.Package {
	t.Helper()
	if spec == nil {
		var err error
		spec, err = target.Resolve("linux", "amd64", "")
		if err != nil {
			t.Fatalf("target.Resolve: %v", err)
		}
	}
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "main.go", src, parser.ParseComments)
	if err != nil {
		t.Fatalf("ParseFile: %v", err)
	}
	fd := directive.ParseFile(fset, file, spec.GOOS, spec.GOARCH, scope)
	info := &gotypes.Info{
		Types:      make(map[ast.Expr]gotypes.TypeAndValue),
		Defs:       make(map[*ast.Ident]gotypes.Object),
		Uses:       make(map[*ast.Ident]gotypes.Object),
		Implicits:  make(map[ast.Node]gotypes.Object),
		Selections: make(map[*ast.SelectorExpr]*gotypes.Selection),
		Scopes:     make(map[ast.Node]*gotypes.Scope),
		Instances:  make(map[*ast.Ident]gotypes.Instance),
	}
	tpkg, err := (&types.Config{
		Target:    spec,
		GoVersion: "go1.24",
		Scope:     scope,
	}).Check(fset, pkgPath, []*ast.File{file}, []*directive.FileDirectives{fd}, info)
	if err != nil {
		t.Fatalf("types.Check: %v", err)
	}
	pkg, err := goir.BuildPackage(goir.BuildConfig{
		Dirs:         []*directive.FileDirectives{fd},
		GOOS:         spec.GOOS,
		GOARCH:       spec.GOARCH,
		Scope:        scope,
		GoWordSize:   spec.WordSize(),
		PhysAddrSize: spec.PtrSize(),
	}, tpkg, fset, []*ast.File{file}, info)
	if err != nil {
		t.Fatalf("goir.BuildPackage: %v", err)
	}
	return pkg
}

func TestLowerEmbeddedInlineAsmDefaultConstraintsAndWeakStringSlice(t *testing.T) {
	spec, err := target.Resolve("", "", "riscv32-none")
	if err != nil {
		t.Fatal(err)
	}

	src := `package embasm

import _ "unsafe"

//go:linkname llgoAsm llgo.asm
func llgoAsm(tmpl string)

//go:linkname llgoAsmAdd llgo.asm
func llgoAsmAdd(tmpl string, a, b int32) int32

//llgo:weak
//llgo:section .rodata.weak
var weakStr = "hi"

//llgo:weak
//llgo:section .data.weak
var weakSlice = []byte{1, 2, 3}

func AsmAdd(a, b int32) int32 {
	return llgoAsmAdd("add $0, $1, $2", a, b)
}

func AsmBarrier() {
	llgoAsm("wfi")
}

func Touch() (string, []byte) {
	return weakStr, weakSlice
}
`
	pkg := buildGoIRFromSource(t, "example.com/embasm", src, spec, directive.ScopeUser)
	cgu, err := lower.Run(pkg, nil, lower.Options{Target: spec})
	if err != nil {
		t.Fatalf("lower.Run: %v", err)
	}
	if err := cgu.Verify(); err != nil {
		t.Fatalf("cgu.Verify: %v", err)
	}

	checkAsm := func(sym, wantConstraints string) {
		t.Helper()
		fn := cgu.Func(sym)
		if fn == nil {
			t.Fatalf("missing %s", sym)
		}
		for bi := range fn.NumBlocks() {
			b := fn.Block(ssa.BlockID(bi))
			for vi := range b.NumValues() {
				v := fn.Value(b.ValueID(vi))
				if v.Op == lir.OpInlineAsm {
					_, gotC, ok := lir.DecodeInlineAsm(v.AuxSym)
					if !ok || gotC != wantConstraints {
						t.Fatalf("%s inline asm constraints = %q (ok=%v), want %q", sym, gotC, ok, wantConstraints)
					}
					return
				}
			}
		}
		t.Fatalf("%s missing OpInlineAsm", sym)
	}
	checkAsm("example.com/embasm.AsmAdd", "=r,r,r,~{memory}")
	checkAsm("example.com/embasm.AsmBarrier", "~{memory}")

	var foundWeakStr, foundWeakSlice bool
	for _, g := range cgu.Globals {
		switch g.Sym {
		case "example.com/embasm.weakStr":
			foundWeakStr = true
			if g.Linkage != lir.LinkWeak || g.Vis != lir.VisDefault {
				t.Fatalf("weakStr linkage/vis = %v/%v, want LinkWeak/VisDefault", g.Linkage, g.Vis)
			}
		case "example.com/embasm.weakSlice":
			foundWeakSlice = true
			if g.Linkage != lir.LinkWeak || g.Vis != lir.VisDefault {
				t.Fatalf("weakSlice linkage/vis = %v/%v, want LinkWeak/VisDefault", g.Linkage, g.Vis)
			}
		}
	}
	if !foundWeakStr || !foundWeakSlice {
		t.Fatalf("missing weak globals: str=%v slice=%v", foundWeakStr, foundWeakSlice)
	}
}

func TestLowerEmbeddedVolatileIntrinsicsISRWeakAndBareMetalNative(t *testing.T) {
	spec, err := target.Resolve("", "", "riscv32-none")
	if err != nil {
		t.Fatal(err)
	}
	src := `package embfull

import "unsafe"

//go:linkname vload8 llgo.volatileLoadUint8
func vload8(p *uint8) uint8

//go:linkname vstore8 llgo.volatileStoreUint8
func vstore8(p *uint8, v uint8)

//go:linkname vload16 llgo.volatileLoadUint16
func vload16(p *uint16) uint16

//go:linkname vstore16 llgo.volatileStoreUint16
func vstore16(p *uint16, v uint16)

//go:linkname vload32 llgo.volatileLoadUint32
func vload32(p *uint32) uint32

//go:linkname vstore32 llgo.volatileStoreUint32
func vstore32(p *uint32, v uint32)

//go:linkname vload64 llgo.volatileLoadUint64
func vload64(p *uint64) uint64

//go:linkname vstore64 llgo.volatileStoreUint64
func vstore64(p *uint64, v uint64)

//go:linkname vloadPtr llgo.volatileLoadUintptr
func vloadPtr(p *uintptr) uintptr

//go:linkname vstorePtr llgo.volatileStoreUintptr
func vstorePtr(p *uintptr, v uintptr)

//go:linkname asmExplicit llgo.asm
func asmExplicit(tmpl, constraints string, x int32) int32

//llgo:volatile
var mmioReg uint32

//go:linkname weakHook C.bm_weak_hook
//llgo:weak
func weakHook(x int32) int32 { return x + 1 }

//go:linkname strongNative C.bm_strong_entry
//llgo:section .text.entry
func strongNative(x int32) int32 { return weakHook(x) }

//go:linkname timerISR C.Timer_ISR
//llgo:interrupt machine
//llgo:section .isr_text
//llgo:weak
func timerISR() {
	mmioReg = mmioReg + 1
}

//llgo:cdecl
type cCb func(int32) int32

func goTarget(x int32) int32 { return x * 2 }

func Exercise(p8 *uint8, p16 *uint16, p32 *uint32, p64 *uint64, pu *uintptr) uint64 {
	vstore8(p8, vload8(p8)+1)
	vstore16(p16, vload16(p16)+1)
	vstore32(p32, vload32(p32)+1)
	vstore64(p64, vload64(p64)+1)
	vstorePtr(pu, vloadPtr(pu)+1)
	mmioReg = mmioReg + 2
	cb := cCb(goTarget)
	_ = unsafe.Pointer(&cb)
	return uint64(asmExplicit("mv $0, $1", "=r,r", strongNative(3)))
}
`
	pkg := buildGoIRFromSource(t, "example.com/embfull", src, spec, directive.ScopeUser)
	cgu, err := lower.Run(pkg, nil, lower.Options{Target: spec})
	if err != nil {
		t.Fatalf("lower.Run: %v", err)
	}
	if err := cgu.Verify(); err != nil {
		t.Fatalf("cgu.Verify: %v", err)
	}

	isr := cgu.Func("Timer_ISR")
	if isr == nil || isr.Spec.Platform.Interrupt != "machine" || isr.Spec.Linkage != lir.LinkWeak ||
		isr.Spec.Section.Name != ".isr_text" || !isr.Spec.HasAttr(lir.AttrNoUnwind) || isr.Spec.HasAttr(lir.AttrPreserveFP) {
		t.Fatalf("unexpected Timer_ISR spec: %+v", isr)
	}
	wh := cgu.Func("bm_weak_hook")
	if wh == nil || wh.Spec.Linkage != lir.LinkWeak || !wh.Spec.HasAttr(lir.AttrNoInline) || !wh.Spec.HasAttr(lir.AttrNoUnwind) {
		t.Fatalf("unexpected bm_weak_hook spec: %+v", wh)
	}
	sn := cgu.Func("bm_strong_entry")
	if sn == nil || sn.Spec.Section.Name != ".text.entry" || !sn.Spec.HasAttr(lir.AttrNoUnwind) || sn.Spec.HasAttr(lir.AttrPreserveFP) {
		t.Fatalf("unexpected bm_strong_entry spec: %+v", sn)
	}
	ex := cgu.Func("example.com/embfull.Exercise")
	if ex == nil {
		t.Fatal("missing Exercise")
	}
	volLoads, volStores := 0, 0
	for bi := range ex.NumBlocks() {
		b := ex.Block(ssa.BlockID(bi))
		for vi := range b.NumValues() {
			v := ex.Value(b.ValueID(vi))
			if v.Op == lir.OpLoad && v.Flags&lir.FlagVolatile != 0 {
				volLoads++
			}
			if v.Op == lir.OpStore && v.Flags&lir.FlagVolatile != 0 {
				volStores++
			}
		}
	}
	if volLoads < 6 || volStores < 6 {
		t.Fatalf("Exercise volatile ops = (%d loads, %d stores), want >= 6 each", volLoads, volStores)
	}
}

func TestLowerVolatilePointerStorePreservesWriteBarrierUnderPreciseGC(t *testing.T) {
	spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatal(err)
	}
	src := `package volwb

//llgo:volatile
func StoreBoth(pp **int, p *int, reg *uint32, v uint32) {
	*pp = p
	*reg = v
}
`
	pkg := buildGoIRFromSource(t, "example.com/volwb", src, spec, directive.ScopeUser)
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
	fn := cgu.Func("example.com/volwb.StoreBoth")
	if fn == nil {
		t.Fatal("missing StoreBoth")
	}
	var sawWB bool
	var volStores int
	for bi := range fn.NumBlocks() {
		b := fn.Block(ssa.BlockID(bi))
		for vi := range b.NumValues() {
			v := fn.Value(b.ValueID(vi))
			if v.Op == lir.OpCall && v.AuxSym == "runtime.gcWriteBarrier" {
				sawWB = true
			}
			if v.Op == lir.OpStore && v.Flags&lir.FlagVolatile != 0 {
				volStores++
			}
		}
	}
	if !sawWB {
		t.Fatalf("pointer-bearing volatile store under precise GC dropped runtime.gcWriteBarrier: %+v", fn)
	}
	if volStores < 1 {
		t.Fatalf("expected volatile store for non-pointer MMIO uint32 store, got %d: %+v", volStores, fn)
	}
}

func TestLowerRuntimeVolatileStdCallsAndMalformedError(t *testing.T) {
	spec, err := target.Resolve("", "", "riscv32-none")
	if err != nil {
		t.Fatal(err)
	}
	pkg := goir.NewPackage("example.com/usevol", 4, 4)
	u32T := pkg.AddBasicType(goir.TypeUint32)
	ptrU32 := pkg.AddPointerType(u32T)
	regT := pkg.AddStructType("runtime/volatile.Register32", []goir.FieldDesc{{Name: "Reg", TypeID: u32T}})
	ptrReg := pkg.AddPointerType(regT)

	loadSig := pkg.AddFuncType([]goir.TypeID{ptrU32}, []goir.TypeID{u32T}, directive.CallConvGo, false)
	storeSig := pkg.AddFuncType([]goir.TypeID{ptrU32, u32T}, nil, directive.CallConvGo, false)
	regLoadSig := pkg.AddFuncType([]goir.TypeID{ptrReg}, []goir.TypeID{u32T}, directive.CallConvGo, false)
	regStoreSig := pkg.AddFuncType([]goir.TypeID{ptrReg, u32T}, nil, directive.CallConvGo, false)
	pkg.NewFunc("runtime/volatile.LoadUint32", loadSig)
	pkg.NewFunc("runtime/volatile.StoreUint32", storeSig)
	pkg.NewFunc("(*runtime/volatile.Register32).Load", regLoadSig)
	pkg.NewFunc("(*runtime/volatile.Register32).Store", regStoreSig)

	useSig := pkg.AddFuncType([]goir.TypeID{ptrReg, ptrU32}, []goir.TypeID{u32T}, directive.CallConvGo, false)
	fb := pkg.NewFuncBuilder("example.com/usevol.Use", useSig)
	b0 := fb.NewBlock()
	a, m1 := b0.AddCall(fb.InitMem(), pkg.InternSymbol("(*runtime/volatile.Register32).Load"), []goir.TypeID{u32T}, fb.Param(0))
	_, m2 := b0.AddCall(m1.ID(), pkg.InternSymbol("(*runtime/volatile.Register32).Store"), nil, fb.Param(0), a[0].ID())
	c, m3 := b0.AddCall(m2.ID(), pkg.InternSymbol("runtime/volatile.LoadUint32"), []goir.TypeID{u32T}, fb.Param(1))
	_, _ = b0.AddCall(m3.ID(), pkg.InternSymbol("runtime/volatile.StoreUint32"), nil, fb.Param(1), c[0].ID())
	b0.Set(goir.Ret(c[0].ID()))
	pkg.AddFunc(fb)
	pkg.Freeze()

	cgu, err := lower.Run(pkg, nil, lower.Options{Target: spec})
	if err != nil {
		t.Fatalf("lower.Run: %v", err)
	}
	fn := cgu.Func("example.com/usevol.Use")
	volLoads, volStores := 0, 0
	for bi := range fn.NumBlocks() {
		b := fn.Block(ssa.BlockID(bi))
		for vi := range b.NumValues() {
			v := fn.Value(b.ValueID(vi))
			if v.Op == lir.OpCall && strings.Contains(v.AuxSym, "runtime/volatile.") {
				t.Fatalf("unexpected non-lowered call to %s", v.AuxSym)
			}
			if v.Op == lir.OpLoad && v.Flags&lir.FlagVolatile != 0 {
				volLoads++
			}
			if v.Op == lir.OpStore && v.Flags&lir.FlagVolatile != 0 {
				volStores++
			}
		}
	}
	if volLoads != 2 || volStores != 2 {
		t.Fatalf("volatile ops = (%d loads, %d stores), want 2/2", volLoads, volStores)
	}

	// Malformed 0-arg runtime/volatile.LoadUint32 must return an error.
	badPkg := goir.NewPackage("example.com/badvol", 4, 4)
	bu32 := badPkg.AddBasicType(goir.TypeUint32)
	badSig := badPkg.AddFuncType(nil, []goir.TypeID{bu32}, directive.CallConvGo, false)
	badPkg.NewFunc("runtime/volatile.LoadUint32", badSig)
	bfb := badPkg.NewFuncBuilder("example.com/badvol.Bad", badSig)
	bb0 := bfb.AddBlock()
	res, _ := bfb.Block(bb0).AddCall(bfb.InitMem(), badPkg.InternSymbol("runtime/volatile.LoadUint32"), []goir.TypeID{bu32})
	bfb.SetBlock(bb0, goir.BlockSpec{Kind: goir.BlockRet, Controls: []ssa.ValueID{res[0].ID()}})
	badPkg.AddFunc(bfb)
	badPkg.Freeze()
	if _, err := lower.Run(badPkg, nil, lower.Options{Target: spec}); err == nil {
		t.Fatal("expected lower.Run error for malformed 0-arg runtime/volatile.LoadUint32")
	}
}

func TestAttachRuntimeInlineHooksExternalTLS(t *testing.T) {
	makeCGU := func(addrSize int64) *lir.CGU {
		cgu := lir.NewCGU("example.com/tlshook", addrSize)
		voidT := cgu.AddType(lir.PhysVoid, 0, 1)
		ptrT := cgu.AddType(lir.PhysPtr, addrSize, addrSize)
		fn := cgu.AddFunc(lir.FuncSpec{
			Sym: "example.com/tlshook.UseTLS", Linkage: lir.LinkExternal,
			Sig: lir.FuncSig{Results: []lir.TypeID{ptrT}},
		})
		b0 := fn.AddBlock()
		tls := fn.AddValue(b0, lir.OpCall, ptrT, 0, "runtime.tlsPtr")
		_ = fn.AddValue(b0, lir.OpCall, voidT, 0, "runtime.setClosureCtx", tls)
		ctx := fn.AddValue(b0, lir.OpCall, ptrT, 0, "runtime.getClosureCtx")
		fn.SetBlock(b0, lir.BlockRet, []ssa.ValueID{ctx}, nil)
		return cgu
	}

	nativeSpec, err := target.Resolve("darwin", "arm64", "")
	if err != nil {
		t.Fatal(err)
	}
	cguNative := makeCGU(8)
	if err := lower.AttachRuntimeInlineHooksForTarget(cguNative, 8, nativeSpec); err != nil {
		t.Fatalf("AttachRuntimeInlineHooksForTarget(native): %v", err)
	}
	irNative, err := llvm.EmitIR(cguNative, backend.Options{Target: nativeSpec, OptLevel: backend.OptO2})
	if err != nil {
		t.Fatalf("EmitIR(native): %v", err)
	}
	for _, want := range []string{
		`@"runtime.gTLS" = external thread_local(initialexec) global i8`,
		`define available_externally ptr @"runtime.tlsPtr"`,
		`define available_externally ptr @"runtime.getClosureCtx"`,
		`define available_externally void @"runtime.setClosureCtx"`,
	} {
		if !strings.Contains(irNative, want) {
			t.Fatalf("missing %q in native IR:\n%s", want, irNative)
		}
	}

	wasmSpec, err := target.Resolve("wasip1", "wasm", "")
	if err != nil {
		t.Fatal(err)
	}
	bareSpec := &target.Spec{GOOS: "none", GOARCH: "arm", Triple: "armv7em-none-eabi"}
	for _, tc := range []struct {
		name               string
		addrSize, wordSize int64
		spec               *target.Spec
	}{
		{"wasip1/wasm", 4, 8, wasmSpec},
		{"none/arm", 4, 4, bareSpec},
	} {
		cgu := makeCGU(tc.addrSize)
		if err := lower.AttachRuntimeInlineHooksForTarget(cgu, tc.wordSize, tc.spec); err != nil {
			t.Fatalf("AttachRuntimeInlineHooksForTarget(%s): %v", tc.name, err)
		}
		if g := findGlobal(cgu, "runtime.gTLS"); g == nil || g.TLSModel != lir.TLSNone {
			t.Fatalf("%s: expected TLSNone runtime.gTLS decl, got %+v", tc.name, g)
		}
	}

	// CGU referencing only runtime.coroSuspend still needs external TLSInitialExec runtime.gTLS on OS targets.
	cguCoro := lir.NewCGU("example.com/corohook", 8)
	voidT := cguCoro.AddType(lir.PhysVoid, 0, 1)
	ptrT := cguCoro.AddType(lir.PhysPtr, 8, 8)
	i32T := cguCoro.AddType(lir.PhysI32, 4, 4)
	cfn := cguCoro.AddFunc(lir.FuncSpec{
		Sym: "example.com/corohook.SuspendOnly", Linkage: lir.LinkExternal,
		Sig: lir.FuncSig{Params: []lir.ParamSpec{{TypeID: ptrT}}},
	})
	cb0 := cfn.AddBlock()
	_ = cfn.AddValue(cb0, lir.OpCall, voidT, 0, "runtime.coroSuspend",
		cfn.AddValue(cb0, lir.OpConstInt, i32T, 1, ""),
		cfn.AddValue(cb0, lir.OpParam, ptrT, 0, "frame"))
	cfn.SetBlock(cb0, lir.BlockRet, nil, nil)
	if err := lower.AttachRuntimeInlineHooksForTarget(cguCoro, 8, nativeSpec); err != nil {
		t.Fatalf("AttachRuntimeInlineHooksForTarget(coroSuspend): %v", err)
	}
	if g := findGlobal(cguCoro, "runtime.gTLS"); g == nil || g.TLSModel != lir.TLSInitialExec {
		t.Fatalf("coroSuspend: expected TLSInitialExec runtime.gTLS decl, got %+v", g)
	}
}
