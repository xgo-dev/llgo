package goir_test

import (
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/target"
)

func TestInternSymbolAndDeriveIsolation(t *testing.T) {
	p := goir.NewPackage("example.com/sym", 8, 8)
	s0 := p.InternSymbol("a")
	s1 := p.InternSymbol("b")
	if got := p.InternSymbol("a"); got != s0 {
		t.Fatalf("InternSymbol(a) = %d, want %d", got, s0)
	}
	if p.NumSymbols() != 2 {
		t.Fatalf("NumSymbols = %d, want 2", p.NumSymbols())
	}

	d := p.Derive()
	if got := d.InternSymbol("b"); got != s1 {
		t.Fatalf("derived InternSymbol(b) = %d, want %d", got, s1)
	}
	s2 := d.InternSymbol("c")
	if s2 != 2 || d.NumSymbols() != 3 || p.NumSymbols() != 2 {
		t.Fatalf("derived symbol isolation failed: s2=%d d=%d p=%d", s2, d.NumSymbols(), p.NumSymbols())
	}
}

func TestHasLoopsAndAuxTypeHandleAndDeterministicMem2Reg(t *testing.T) {
	src := `package p

var pureGlobal = 42

func sum(n int) int {
	a, b, c, d := 1, 2, 3, 4
	for i := 0; i < n; i++ {
		if i%2 == 0 {
			a += i
			b += a
		} else {
			c += i
			d += c
		}
	}
	return a + b + c + d
}

func straight(x int) int {
	if x > 0 {
		return x + 1
	}
	return x - 1
}
`
	spec, err := target.Resolve("darwin", "arm64", "")
	if err != nil {
		t.Fatalf("target.Resolve: %v", err)
	}

	buildOnce := func() *goir.Package {
		return buildFromSource(t, "example.com/det", src, spec, directive.ScopeUser, nil, nil)
	}

	basePkg := buildOnce()
	sumFn := basePkg.Func("example.com/det.sum")
	if !sumFn.Valid() || !sumFn.HasLoops() {
		t.Fatalf("expected sum to report HasLoops() == true")
	}
	straightFn := basePkg.Func("example.com/det.straight")
	if !straightFn.Valid() || straightFn.HasLoops() {
		t.Fatalf("expected straight to report HasLoops() == false")
	}
	// Verify pure package init is NOT marked IsRoot (allowing Stage 3 pure-init pruning).
	raw := basePkg.Summary()
	if initFS, ok := raw.Func("example.com/det.init"); ok && initFS.IsRoot {
		t.Fatalf("pure package init must not set IsRoot=true; Reach.InitStmts drives init reachability")
	}

	baseHash := goir.FuncBodyHash(sumFn)
	baseDigest := raw.Digest()
	for i := range 8 {
		pkg := buildOnce()
		fn := pkg.Func("example.com/det.sum")
		if h := goir.FuncBodyHash(fn); h != baseHash {
			t.Fatalf("iter %d: non-deterministic Mem2Reg FuncBodyHash", i)
		}
		if d := pkg.Summary().Digest(); d != baseDigest {
			t.Fatalf("iter %d: non-deterministic RawSummary.Digest", i)
		}
	}

	// Verify Op.UsesAuxType + Value.AuxTypeHandle on an OpAlloc value.
	p2 := goir.NewPackage("example.com/aux", 8, 8)
	i64T := p2.AddBasicType(goir.TypeInt64)
	ptrI64 := p2.AddPointerType(i64T)
	sig := p2.AddFuncType(nil, []goir.TypeID{ptrI64}, directive.CallConvGo, false)
	fb := p2.NewFuncBuilder("example.com/aux.Alloc", sig)
	b0 := fb.NewBlock()
	res, _ := b0.AddMemOp(goir.OpAlloc, fb.InitMem(), 0, 0, i64T, []goir.TypeID{ptrI64})
	b0.Set(goir.Ret(res[0].ID()))
	p2.AddFunc(fb)
	p2.Freeze()
	fn := p2.Func("example.com/aux.Alloc")
	found := false
	for vi := range fn.BlockAt(0).NumValues() {
		v := fn.Value(fn.BlockAt(0).ValueID(vi))
		if v.Op() == goir.OpAlloc {
			found = true
			if !v.Op().UsesAuxType() || v.Op().UsesAuxSym() {
				t.Fatalf("OpAlloc UsesAuxType=%v UsesAuxSym=%v", v.Op().UsesAuxType(), v.Op().UsesAuxSym())
			}
			ht, ok := v.AuxTypeHandle()
			if !ok || ht.ID() != i64T {
				t.Fatalf("AuxTypeHandle = (%v, %v), want TypeID %d", ht, ok, i64T)
			}
		}
	}
	if !found {
		t.Fatal("missing OpAlloc in test func")
	}
}
