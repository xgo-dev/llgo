package goir_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	gotypes "go/types"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/types"
)

func TestBuildPackageNoPreemptDirectivesAndPkgPolicy(t *testing.T) {
	for _, pkgPath := range []string{
		"runtime",
		"internal/runtime/atomic",
		"internal/runtime/maps",
		"internal/runtime/sys",
	} {
		pol := goir.NewPackage(pkgPath, 8, 8).Policy()
		if !pol.IsRuntimePkg() || !pol.SuppressLoopPreempt() {
			t.Fatalf("expected IsRuntimePkg()==true and SuppressLoopPreempt()==true for %q", pkgPath)
		}
	}
	for _, pkgPath := range []string{
		"internal/abi",
		"internal/bytealg",
		"internal/chacha8rand",
		"internal/cpu",
		"internal/goarch",
		"internal/goos",
		"internal/profilerecord",
	} {
		pol := goir.NewPackage(pkgPath, 8, 8).Policy()
		if pol.IsRuntimePkg() {
			t.Fatalf("expected IsRuntimePkg()==false for non-runtime pkg %q", pkgPath)
		}
		if !pol.SuppressLoopPreempt() {
			t.Fatalf("expected SuppressLoopPreempt()==true for %q", pkgPath)
		}
	}
	userPol := goir.NewPackage("example.com/app", 8, 8).Policy()
	if userPol.IsRuntimePkg() || userPol.SuppressLoopPreempt() {
		t.Fatal("user package must report IsRuntimePkg()==false and SuppressLoopPreempt()==false")
	}

	const src = `package p

//go:nosplit
func noSplitLoop(n int) int {
	s := 0
	for i := 0; i < n; i++ {
		s += i
	}
	return s
}

//go:nowritebarrier // trailing comment accepted by gc
func noWBLoop(n int) int {
	s := 0
	for i := 0; i < n; i++ {
		s += i
	}
	return s
}

//go:nowritebarrierrec // trailing comment accepted by gc
func noWBRecLoop(n int) int {
	s := 0
	for i := 0; i < n; i++ {
		s += i
	}
	return s
}

//go:yeswritebarrierrec // trailing comment accepted by gc
func yesWBRecLoop(n int) int {
	s := 0
	for i := 0; i < n; i++ {
		s += i
	}
	return s
}

//go:systemstack // trailing comment accepted by gc
func sysStackLoop(n int) int {
	s := 0
	for i := 0; i < n; i++ {
		s += i
	}
	return s
}

//go:nowritebarrier

func detachedNoWBLoop(n int) int {
	s := 0
	for i := 0; i < n; i++ {
		s += i
	}
	return s
}

func normalLoop(n int) int {
	s := 0
	for i := 0; i < n; i++ {
		s += i
	}
	return s
}
`
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "p.go", src, parser.ParseComments)
	if err != nil {
		t.Fatalf("ParseFile: %v", err)
	}
	spec, err := target.Resolve("darwin", "arm64", "")
	if err != nil {
		t.Fatalf("target.Resolve: %v", err)
	}
	fd := directive.ParseFile(fset, file, spec.GOOS, spec.GOARCH, directive.ScopeRuntime)
	info := &gotypes.Info{
		Types:      make(map[ast.Expr]gotypes.TypeAndValue),
		Defs:       make(map[*ast.Ident]gotypes.Object),
		Uses:       make(map[*ast.Ident]gotypes.Object),
		Selections: make(map[*ast.SelectorExpr]*gotypes.Selection),
		Scopes:     make(map[ast.Node]*gotypes.Scope),
		Implicits:  make(map[ast.Node]gotypes.Object),
		Instances:  make(map[*ast.Ident]gotypes.Instance),
	}
	tpkg, err := (&types.Config{
		Target:    spec,
		Scope:     directive.ScopeRuntime,
		GoVersion: "go1.24",
	}).Check(fset, "example.com/p", []*ast.File{file}, []*directive.FileDirectives{fd}, info)
	if err != nil {
		t.Fatalf("types.Check: %v", err)
	}
	pkg, err := goir.BuildPackage(goir.BuildConfig{
		Dirs:   []*directive.FileDirectives{fd},
		GOOS:   spec.GOOS,
		GOARCH: spec.GOARCH,
		Scope:  directive.ScopeRuntime,
	}, tpkg, fset, []*ast.File{file}, info)
	if err != nil {
		t.Fatalf("BuildPackage: %v", err)
	}

	sum := pkg.Summary()
	for _, tc := range []struct {
		sym       string
		noPreempt bool
		noWB      bool
		noWBRec   bool
		yesWBRec  bool
	}{
		{"example.com/p.noSplitLoop", true, false, false, false},
		{"example.com/p.noWBLoop", true, true, false, false},
		{"example.com/p.noWBRecLoop", true, true, true, false},
		{"example.com/p.yesWBRecLoop", false, false, false, true},
		{"example.com/p.sysStackLoop", true, false, false, false},
		{"example.com/p.detachedNoWBLoop", false, false, false, false},
		{"example.com/p.normalLoop", false, false, false, false},
	} {
		fn := pkg.Func(tc.sym)
		if !fn.Valid() {
			t.Fatalf("missing func %s", tc.sym)
		}
		if fn.SuppressLoopPreempt() != tc.noPreempt ||
			fn.IsNoWriteBarrier() != tc.noWB ||
			fn.IsNoWriteBarrierRec() != tc.noWBRec ||
			fn.IsYesWriteBarrierRec() != tc.yesWBRec {
			t.Errorf("%s: policy = (noPreempt=%v noWB=%v noWBRec=%v yesWBRec=%v), want (%v %v %v %v)",
				tc.sym, fn.SuppressLoopPreempt(), fn.IsNoWriteBarrier(), fn.IsNoWriteBarrierRec(), fn.IsYesWriteBarrierRec(),
				tc.noPreempt, tc.noWB, tc.noWBRec, tc.yesWBRec)
		}
		fs, ok := sum.Func(tc.sym)
		if !ok {
			t.Fatalf("missing FuncSummary %s", tc.sym)
		}
		if fs.SuppressLoopPreempt != tc.noPreempt ||
			fs.IsNoWriteBarrier != tc.noWB ||
			fs.IsNoWriteBarrierRec != tc.noWBRec {
			t.Errorf("%s: FuncSummary = (noPreempt=%v noWB=%v noWBRec=%v), want (%v %v %v)",
				tc.sym, fs.SuppressLoopPreempt, fs.IsNoWriteBarrier, fs.IsNoWriteBarrierRec,
				tc.noPreempt, tc.noWB, tc.noWBRec)
		}
	}

	// Verify BuildPackage with nil Dirs auto-parses directives identically.
	autoPkg, err := goir.BuildPackage(goir.BuildConfig{
		GOOS:   spec.GOOS,
		GOARCH: spec.GOARCH,
		Scope:  directive.ScopeRuntime,
	}, tpkg, fset, []*ast.File{file}, info)
	if err != nil {
		t.Fatalf("BuildPackage(nil Dirs): %v", err)
	}
	if fn := autoPkg.Func("example.com/p.noWBRecLoop"); !fn.Valid() || !fn.IsNoWriteBarrier() || !fn.IsNoWriteBarrierRec() || !fn.SuppressLoopPreempt() {
		t.Fatalf("BuildPackage(nil Dirs) lost //go:nowritebarrierrec policy on noWBRecLoop")
	}
	if fn := autoPkg.Func("example.com/p.yesWBRecLoop"); !fn.Valid() || !fn.IsYesWriteBarrierRec() || fn.SuppressLoopPreempt() {
		t.Fatalf("BuildPackage(nil Dirs) wrong policy on yesWBRecLoop")
	}
	if fn := autoPkg.Func("example.com/p.sysStackLoop"); !fn.Valid() || !fn.SuppressLoopPreempt() {
		t.Fatalf("BuildPackage(nil Dirs) lost //go:systemstack policy on sysStackLoop")
	}

	// Verify OpPreemptCheck sets LocalSuspend=true and runtime.newproc sets UsesGoSpawn in ComputeSummary.
	chkPkg := goir.NewPackage("example.com/chk", 8, 8)
	sig := chkPkg.AddFuncType(nil, nil, 0, false)
	fb := chkPkg.NewFuncBuilder("example.com/chk.Poll", sig)
	b0 := fb.AddBlock()
	m0 := fb.InitMem()
	_, m1 := fb.Block(b0).AddMemOp(goir.OpPreemptCheck, m0, 0, 0, 0, nil)
	npSym := chkPkg.InternSymbol("runtime.newprocFunc")
	_, _ = fb.AddCall(b0, m1.ID(), npSym, nil)
	fb.SetBlock(b0, goir.Ret())
	chkPkg.AddFunc(fb)
	fb2 := chkPkg.NewFuncBuilder("example.com/chk.NonBlockPoll", sig)
	nb0 := fb2.AddBlock()
	nm0 := fb2.InitMem()
	_, nm1 := fb2.Block(nb0).AddMemOp(goir.OpPreemptCheck, nm0, 0, 0, 0, nil)
	nm1.AddFlags(goir.FlagNonBlock)
	fb2.SetBlock(nb0, goir.Ret())
	chkPkg.AddFunc(fb2)

	fb3 := chkPkg.NewFuncBuilder("example.com/chk.FinalizerSpawn", sig)
	f3b0 := fb3.AddBlock()
	f3m0 := fb3.InitMem()
	finSym := chkPkg.InternSymbol("runtime.SetFinalizer")
	_, _ = fb3.AddCall(f3b0, f3m0, finSym, nil)
	fb3.SetBlock(f3b0, goir.Ret())
	chkPkg.AddFunc(fb3)

	chkPkg.Freeze()
	chkSum := goir.ComputeSummary(chkPkg)
	fs, ok := chkSum.Func("example.com/chk.Poll")
	if !ok || !fs.LocalSuspend || !fs.LocalSafepoint || fs.RuntimeInit&goir.UsesGoSpawn == 0 {
		t.Fatalf("expected OpPreemptCheck+newprocFunc to set LocalSuspend, LocalSafepoint, UsesGoSpawn; got ok=%v fs=%+v", ok, fs)
	}
	nbFS, ok := chkSum.Func("example.com/chk.NonBlockPoll")
	if !ok || nbFS.LocalSuspend || !nbFS.LocalSafepoint {
		t.Fatalf("expected FlagNonBlock OpPreemptCheck to set LocalSuspend=false, LocalSafepoint=true; got ok=%v fs=%+v", ok, nbFS)
	}
	finFS, ok := chkSum.Func("example.com/chk.FinalizerSpawn")
	if !ok || finFS.RuntimeInit&goir.UsesGoSpawn == 0 {
		t.Fatalf("expected runtime.SetFinalizer call to set UsesGoSpawn; got ok=%v fs=%+v", ok, finFS)
	}
}

func TestLoopMaySpinOrBlockIgnoresColdPanicGuardExits(t *testing.T) {
	const src = `package guardloop

type box struct {
	self *box
	n    int
}

func CountedWithColdPanicGuard(b *box, xs []int) int {
	sum := 0
	for i := 0; i < len(xs); i++ {
		if b.self != b {
			panic("copied box")
		}
		sum += xs[i]
	}
	return sum
}

func InfiniteWithOnlyColdPanicExit(b *box) int {
	for {
		if b.self != b {
			panic("copied box")
		}
		b.n++
	}
}
`
	spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "guardloop.go", src, parser.ParseComments)
	if err != nil {
		t.Fatal(err)
	}
	fd := directive.ParseFile(fset, file, spec.GOOS, spec.GOARCH, directive.ScopeUser)
	info := &gotypes.Info{
		Types:      make(map[ast.Expr]gotypes.TypeAndValue),
		Instances:  make(map[*ast.Ident]gotypes.Instance),
		Defs:       make(map[*ast.Ident]gotypes.Object),
		Uses:       make(map[*ast.Ident]gotypes.Object),
		Implicits:  make(map[ast.Node]gotypes.Object),
		Selections: make(map[*ast.SelectorExpr]*gotypes.Selection),
		Scopes:     make(map[ast.Node]*gotypes.Scope),
	}
	tcfg := types.Config{
		Target:    spec,
		GoVersion: "go1.24",
		Scope:     directive.ScopeUser,
	}
	tpkg, err := tcfg.Check(fset, "example.com/guardloop", []*ast.File{file}, []*directive.FileDirectives{fd}, info)
	if err != nil {
		t.Fatal(err)
	}
	pkg, err := goir.BuildPackage(goir.BuildConfig{
		Dirs:         []*directive.FileDirectives{fd},
		GOOS:         spec.GOOS,
		GOARCH:       spec.GOARCH,
		Scope:        directive.ScopeUser,
		GoWordSize:   spec.WordSize(),
		PhysAddrSize: spec.PtrSize(),
	}, tpkg, fset, []*ast.File{file}, info)
	if err != nil {
		t.Fatal(err)
	}

	fnCounted := pkg.Func("example.com/guardloop.CountedWithColdPanicGuard")
	dtC := fnCounted.DomTree()
	loopsC := fnCounted.Loops()
	if len(loopsC) != 1 {
		t.Fatalf("CountedWithColdPanicGuard loops = %d, want 1", len(loopsC))
	}
	if goir.LoopMaySpinOrBlock(fnCounted, dtC, loopsC[0], loopsC, nil, nil) {
		t.Fatal("counted loop with cold panic guard exit must not be classified as spin-wait")
	}

	fnInf := pkg.Func("example.com/guardloop.InfiniteWithOnlyColdPanicExit")
	dtI := fnInf.DomTree()
	loopsI := fnInf.Loops()
	if len(loopsI) != 1 {
		t.Fatalf("InfiniteWithOnlyColdPanicExit loops = %d, want 1", len(loopsI))
	}
	if !goir.LoopMaySpinOrBlock(fnInf, dtI, loopsI[0], loopsI, nil, nil) {
		t.Fatal("infinite loop whose only exit is a cold panic guard must be classified as spin-wait")
	}
}
