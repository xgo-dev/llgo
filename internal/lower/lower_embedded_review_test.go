package lower_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	gotypes "go/types"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/internal/ssa"
	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/types"
)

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

func TestLowerRuntimeVolatileLoadStoreAndErrorPropagation(t *testing.T) {
	spec, err := target.Resolve("", "", "riscv32-none")
	if err != nil {
		t.Fatal(err)
	}

	// Build a minimal runtime/volatile stub package imported by user code so
	// Register32.{Load,Store,Get,Set} and LoadUint32/StoreUint32 lower directly.
	volSrc := `package volatile

type Register32 struct{ Reg uint32 }

func (r *Register32) Load() uint32  { return r.Reg }
func (r *Register32) Store(v uint32) { r.Reg = v }
func (r *Register32) Get() uint32   { return r.Reg }
func (r *Register32) Set(v uint32)  { r.Reg = v }

func LoadUint32(addr *uint32) uint32    { return *addr }
func StoreUint32(addr *uint32, v uint32) { *addr = v }
`
	fset := token.NewFileSet()
	volAF, err := parser.ParseFile(fset, "volatile.go", volSrc, 0)
	if err != nil {
		t.Fatal(err)
	}
	volGoPkg, err := (&gotypes.Config{Sizes: gotypes.SizesFor("gc", "arm")}).Check("runtime/volatile", fset, []*ast.File{volAF}, nil)
	if err != nil {
		t.Fatal(err)
	}

	userSrc := `package usevol

import "runtime/volatile"

func Use(r *volatile.Register32, p *uint32) uint32 {
	a := r.Load()
	r.Store(a + 1)
	b := r.Get()
	r.Set(b + 2)
	c := volatile.LoadUint32(p)
	volatile.StoreUint32(p, c+3)
	return a + b + c
}
`
	userAF, err := parser.ParseFile(fset, "use.go", userSrc, parser.ParseComments)
	if err != nil {
		t.Fatal(err)
	}
	fd := directive.ParseFile(fset, userAF, spec.GOOS, spec.GOARCH, directive.ScopeUser)
	info := &gotypes.Info{
		Types:      make(map[ast.Expr]gotypes.TypeAndValue),
		Instances:  make(map[*ast.Ident]gotypes.Instance),
		Defs:       make(map[*ast.Ident]gotypes.Object),
		Uses:       make(map[*ast.Ident]gotypes.Object),
		Implicits:  make(map[ast.Node]gotypes.Object),
		Selections: make(map[*ast.SelectorExpr]*gotypes.Selection),
		Scopes:     make(map[ast.Node]*gotypes.Scope),
	}
	imp := staticImporter(map[string]*gotypes.Package{"runtime/volatile": volGoPkg})
	tpkg, err := (&types.Config{
		Target:    spec,
		Scope:     directive.ScopeUser,
		GoVersion: "go1.24",
		Importer:  imp,
	}).Check(fset, "example.com/usevol", []*ast.File{userAF}, []*directive.FileDirectives{fd}, info)
	if err != nil {
		t.Fatalf("types.Check: %v", err)
	}
	pkg, err := goir.BuildPackage(goir.BuildConfig{
		Dirs:         []*directive.FileDirectives{fd},
		GOOS:         spec.GOOS,
		GOARCH:       spec.GOARCH,
		Scope:        directive.ScopeUser,
		GoWordSize:   spec.WordSize(),
		PhysAddrSize: spec.PtrSize(),
	}, tpkg, fset, []*ast.File{userAF}, info)
	if err != nil {
		t.Fatalf("goir.BuildPackage: %v", err)
	}
	cgu, err := lower.Run(pkg, nil, lower.Options{Target: spec})
	if err != nil {
		t.Fatalf("lower.Run: %v", err)
	}
	fn := cgu.Func("example.com/usevol.Use")
	if fn == nil {
		t.Fatal("missing Use")
	}
	volLoads, volStores := 0, 0
	for bi := range fn.NumBlocks() {
		b := fn.Block(ssa.BlockID(bi))
		for vi := range b.NumValues() {
			v := fn.Value(b.ValueID(vi))
			if v.Op == lir.OpCall && strings.Contains(v.AuxSym, "runtime/volatile.") {
				t.Fatalf("unexpected non-lowered call to %s in %s", v.AuxSym, fn.Spec.Sym)
			}
			if v.Op == lir.OpLoad && v.Flags&lir.FlagVolatile != 0 {
				volLoads++
			}
			if v.Op == lir.OpStore && v.Flags&lir.FlagVolatile != 0 {
				volStores++
			}
		}
	}
	if volLoads != 3 || volStores != 3 {
		t.Fatalf("expected 3 volatile loads + 3 volatile stores (Load/Store + Get/Set + LoadUint32/StoreUint32), got %d/%d", volLoads, volStores)
	}

	// Malformed runtime/volatile.LoadUint32 call (0 args) must return an error,
	// never silently fall through to a non-volatile OpCall.
	badPkg := goir.NewPackage("example.com/badvol", 4, 4)
	u32T := badPkg.AddBasicType(goir.TypeUint32)
	fnSig := badPkg.AddFuncType(nil, []goir.TypeID{u32T}, directive.CallConvGo, false)
	badPkg.NewFunc("runtime/volatile.LoadUint32", fnSig)
	fb := badPkg.NewFuncBuilder("example.com/badvol.Bad", fnSig)
	b0 := fb.AddBlock()
	mem0 := fb.InitMem()
	callResults, _ := fb.Block(b0).AddCall(mem0, badPkg.InternSymbol("runtime/volatile.LoadUint32"), []goir.TypeID{u32T})
	fb.SetBlock(b0, goir.BlockSpec{Kind: goir.BlockRet, Controls: []ssa.ValueID{callResults[0].ID()}})
	badPkg.AddFunc(fb)
	badPkg.Freeze()

	if _, err := lower.Run(badPkg, nil, lower.Options{Target: spec}); err == nil {
		t.Fatal("expected lower.Run error for malformed 0-arg runtime/volatile.LoadUint32 call, got nil")
	}
}

type staticImporter map[string]*gotypes.Package

func (m staticImporter) Import(path string) (*gotypes.Package, error) {
	if p, ok := m[path]; ok {
		return p, nil
	}
	return nil, gotypes.Error{Msg: "unknown import " + path}
}
