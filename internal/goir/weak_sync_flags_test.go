package goir_test

import (
	"go/ast"
	goparser "go/parser"
	"go/token"
	gotypes "go/types"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/types"
)

func buildCrossPkgGoIR(
	t *testing.T,
	spec *target.Spec,
	pkgPath string,
	scope directive.PackageScope,
	src string,
	exports map[string][]byte,
) (*goir.Package, []byte) {
	t.Helper()
	fset := token.NewFileSet()
	f, err := goparser.ParseFile(fset, pkgPath+".go", src, goparser.ParseComments)
	if err != nil {
		t.Fatalf("parse %s: %v", pkgPath, err)
	}
	fd := directive.ParseFile(fset, f, spec.GOOS, spec.GOARCH, scope)
	if ds := fd.Diagnostics(); len(ds) > 0 {
		t.Fatalf("directive errors in %s: %v", pkgPath, ds)
	}
	info := &gotypes.Info{
		Types:      make(map[ast.Expr]gotypes.TypeAndValue),
		Defs:       make(map[*ast.Ident]gotypes.Object),
		Uses:       make(map[*ast.Ident]gotypes.Object),
		Implicits:  make(map[ast.Node]gotypes.Object),
		Selections: make(map[*ast.SelectorExpr]*gotypes.Selection),
		Scopes:     make(map[ast.Node]*gotypes.Scope),
		Instances:  make(map[*ast.Ident]gotypes.Instance),
	}
	tcfg := &types.Config{
		Target: spec,
		Scope:  scope,
	}
	if len(exports) > 0 {
		tcfg.Importer = types.ImporterFromExportData(exports, nil)
	}
	tpkg, err := tcfg.Check(fset, pkgPath, []*ast.File{f}, []*directive.FileDirectives{fd}, info)
	if err != nil {
		t.Fatalf("typecheck %s: %v", pkgPath, err)
	}
	gpkg, err := goir.BuildPackage(goir.BuildConfig{
		Dirs:         []*directive.FileDirectives{fd},
		GOOS:         spec.GOOS,
		GOARCH:       spec.GOARCH,
		Scope:        scope,
		GoWordSize:   spec.WordSize(),
		PhysAddrSize: spec.PtrSize(),
	}, tpkg, fset, []*ast.File{f}, info)
	if err != nil {
		t.Fatalf("BuildPackage %s: %v", pkgPath, err)
	}
	return gpkg, tpkg.ExportData()
}

func TestGoIR_CrossPkgExternWeakFlagsAndDecls(t *testing.T) {
	spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatal(err)
	}
	depSrc := `package dep

//llgointernal:weak
//llgo:link OptVar C.opt_var
var OptVar int32

//llgointernal:weak
//llgo:link OptFn C.opt_fn
func OptFn() int32 { return 0 }

//llgointernal:weak
func OptHook()

var StrongVar int32

func StrongFn() int32 { return 1 }
`
	_, depExport := buildCrossPkgGoIR(t, spec, "example.com/dep", directive.ScopeStdPatch, depSrc, nil)

	userSrc := `package consumer

import "example.com/dep"

func UseWeak() (int32, func() int32, func()) {
	p := &dep.OptVar
	var v int32
	if p != nil {
		v = *p
	}
	return v, dep.OptFn, dep.OptHook
}

func UseStrong() (int32, func() int32) {
	p := &dep.StrongVar
	return *p, dep.StrongFn
}
`
	gpkg, _ := buildCrossPkgGoIR(t, spec, "example.com/consumer", directive.ScopeUser, userSrc, map[string][]byte{
		"example.com/dep": depExport,
	})

	// Cross-package extern_weak symbols must receive FlagExternWeak.
	fnWeak := gpkg.Func("example.com/consumer.UseWeak")
	var weakVarFlag, weakFnFlag, weakHookFlag bool
	for bi := range fnWeak.NumBlocks() {
		b := fnWeak.BlockAt(bi)
		for vi := range b.NumValues() {
			v := b.Value(vi)
			switch v.Op() {
			case goir.OpGlobalAddr:
				if v.SymName() == "opt_var" && v.HasFlag(goir.FlagExternWeak) {
					weakVarFlag = true
				}
			case goir.OpFuncAddr:
				if v.SymName() == "opt_fn" && v.HasFlag(goir.FlagExternWeak) {
					weakFnFlag = true
				}
				if v.SymName() == "example.com/dep.OptHook" && v.HasFlag(goir.FlagExternWeak) {
					weakHookFlag = true
				}
			}
		}
	}
	if !weakVarFlag || !weakFnFlag || !weakHookFlag {
		t.Fatalf("missing FlagExternWeak on cross-pkg weak refs: var=%v fn=%v hook=%v\n%s",
			weakVarFlag, weakFnFlag, weakHookFlag, fnWeak.String())
	}

	// Cross-package foreign weak global & func must register External+Weak decls in consumer pkg.
	var foundWeakGlobal bool
	for gi := range gpkg.NumGlobals() {
		g := gpkg.Global(gi)
		if g.Sym == "opt_var" && g.External && g.Weak {
			foundWeakGlobal = true
		}
	}
	if !foundWeakGlobal {
		t.Fatal("consumer package missing External+Weak Global decl for cross-pkg opt_var")
	}
	optFnDecl := gpkg.Func("opt_fn")
	if !optFnDecl.Valid() || !optFnDecl.IsDecl() || !optFnDecl.IsWeak() {
		t.Fatalf("consumer package missing weak decl for cross-pkg opt_fn (valid=%v decl=%v weak=%v)",
			optFnDecl.Valid(), optFnDecl.IsDecl(), optFnDecl.IsWeak())
	}

	// Strong cross-package symbols must NOT receive FlagExternWeak.
	fnStrong := gpkg.Func("example.com/consumer.UseStrong")
	for bi := range fnStrong.NumBlocks() {
		b := fnStrong.BlockAt(bi)
		for vi := range b.NumValues() {
			v := b.Value(vi)
			if v.HasFlag(goir.FlagExternWeak) {
				t.Fatalf("strong cross-pkg value unexpectedly tagged FlagExternWeak: %s", v.LongString())
			}
		}
	}
}

func TestGoIR_StdSyncMutexStateRelaxedAtomicProvenance(t *testing.T) {
	spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatal(err)
	}
	syncSrc := `package sync

type Mutex struct {
	state int32
	other int32
}

func (m *Mutex) TryLock() bool {
	old := m.state
	return old == 0
}

func (m *Mutex) lockSlow() int32 {
	return m.state + m.other
}

func (m *Mutex) unlockSlow() int32 {
	return m.state
}

func (m *Mutex) OtherMethod() int32 {
	return m.state
}
`
	countRelaxed := func(pkg *goir.Package, sym string) (relaxed, plain int) {
		fn := pkg.Func(sym)
		if !fn.Valid() {
			t.Fatalf("missing func %s", sym)
		}
		for bi := range fn.NumBlocks() {
			b := fn.BlockAt(bi)
			for vi := range b.NumValues() {
				v := b.Value(vi)
				if v.Op() == goir.OpLoad {
					if v.HasFlag(goir.FlagRelaxedAtomic) {
						relaxed++
					} else {
						plain++
					}
				}
			}
		}
		return relaxed, plain
	}

	// Genuine GOROOT internal/sync (ScopeStdPatch): ONLY m.state in TryLock/lockSlow/unlockSlow.
	stdPkg, _ := buildCrossPkgGoIR(t, spec, "internal/sync", directive.ScopeStdPatch, syncSrc, nil)
	if r, p := countRelaxed(stdPkg, "(*internal/sync.Mutex).TryLock"); r != 1 || p != 0 {
		t.Fatalf("ScopeStdPatch TryLock: relaxed=%d plain=%d, want 1/0", r, p)
	}
	if r, p := countRelaxed(stdPkg, "(*internal/sync.Mutex).lockSlow"); r != 1 || p != 1 {
		t.Fatalf("ScopeStdPatch lockSlow: relaxed=%d plain=%d, want 1/1 (state=relaxed, other=plain)", r, p)
	}
	if r, p := countRelaxed(stdPkg, "(*internal/sync.Mutex).unlockSlow"); r != 1 || p != 0 {
		t.Fatalf("ScopeStdPatch unlockSlow: relaxed=%d plain=%d, want 1/0", r, p)
	}
	if r, p := countRelaxed(stdPkg, "(*internal/sync.Mutex).OtherMethod"); r != 0 || p != 1 {
		t.Fatalf("ScopeStdPatch OtherMethod: relaxed=%d plain=%d, want 0/1", r, p)
	}

	// Spoofed user module with import path "internal/sync" (ScopeUser): ZERO FlagRelaxedAtomic.
	userPkg, _ := buildCrossPkgGoIR(t, spec, "internal/sync", directive.ScopeUser, syncSrc, nil)
	for _, sym := range []string{
		"(*internal/sync.Mutex).TryLock",
		"(*internal/sync.Mutex).lockSlow",
		"(*internal/sync.Mutex).unlockSlow",
	} {
		if r, _ := countRelaxed(userPkg, sym); r != 0 {
			t.Fatalf("ScopeUser spoofed %s unexpectedly emitted %d FlagRelaxedAtomic loads", sym, r)
		}
	}

	// Spoofed //go:linkname targeting (*internal/sync.Mutex).lockSlow from user pkg: ZERO FlagRelaxedAtomic.
	linkSpoofSrc := `package spoof

type Mutex struct{ state int32 }

//go:linkname spoofLockSlow (*internal/sync.Mutex).lockSlow
func spoofLockSlow(m *Mutex) int32 { return m.state }
`
	spoofPkg, _ := buildCrossPkgGoIR(t, spec, "example.com/spoof", directive.ScopeUser, linkSpoofSrc, nil)
	if r, p := countRelaxed(spoofPkg, "(*internal/sync.Mutex).lockSlow"); r != 0 || p != 1 {
		t.Fatalf("linkname spoof expected 0 relaxed / 1 plain load, got %d/%d", r, p)
	}

	// Genuine GOROOT sync.Pool (ScopeStdPatch): ONLY p.local in (*sync.Pool).{pin,getSlow}.
	poolSrc := `package sync

import "unsafe"

type Pool struct {
	local     unsafe.Pointer
	localSize uintptr
}

func (p *Pool) pin() (unsafe.Pointer, uintptr) {
	return p.local, p.localSize
}

func (p *Pool) getSlow() (unsafe.Pointer, uintptr) {
	return p.local, p.localSize
}

func (p *Pool) pinSlow() unsafe.Pointer {
	return p.local
}
`
	stdPoolPkg, _ := buildCrossPkgGoIR(t, spec, "sync", directive.ScopeStdPatch, poolSrc, nil)
	if r, p := countRelaxed(stdPoolPkg, "(*sync.Pool).pin"); r != 1 || p != 1 {
		t.Fatalf("ScopeStdPatch (*sync.Pool).pin: relaxed=%d plain=%d, want 1/1 (local=relaxed, localSize=plain)", r, p)
	}
	if r, p := countRelaxed(stdPoolPkg, "(*sync.Pool).getSlow"); r != 1 || p != 1 {
		t.Fatalf("ScopeStdPatch (*sync.Pool).getSlow: relaxed=%d plain=%d, want 1/1 (local=relaxed, localSize=plain)", r, p)
	}
	if r, p := countRelaxed(stdPoolPkg, "(*sync.Pool).pinSlow"); r != 0 || p != 1 {
		t.Fatalf("ScopeStdPatch (*sync.Pool).pinSlow: relaxed=%d plain=%d, want 0/1", r, p)
	}
	userPoolPkg, _ := buildCrossPkgGoIR(t, spec, "sync", directive.ScopeUser, poolSrc, nil)
	for _, sym := range []string{"(*sync.Pool).pin", "(*sync.Pool).getSlow"} {
		if r, _ := countRelaxed(userPoolPkg, sym); r != 0 {
			t.Fatalf("ScopeUser spoofed %s unexpectedly emitted %d FlagRelaxedAtomic loads", sym, r)
		}
	}
}
