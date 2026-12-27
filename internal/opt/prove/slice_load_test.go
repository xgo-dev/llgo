package prove_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	gotypes "go/types"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/opt/prove"
	"github.com/xgo-dev/llgo/internal/ssa"
	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/types"
)

// TestProveSliceMakeLenAndSieveCountingLoop verifies OpSliceMake length
// propagation for both `make([]T, len(in))` mapping loops and `make([]bool,
// limit+1)` followed by `for i := 2; i <= limit; i++` (sieve counting loop).
func TestProveSliceMakeLenAndSieveCountingLoop(t *testing.T) {
	p := goir.NewPackage("example.com/makelen", 8, 8)
	intT := p.AddBasicType(goir.TypeInt)
	boolT := p.AddBasicType(goir.TypeBool)
	u8T := p.AddBasicType(goir.TypeUint8)
	byteSliceT := p.AddSliceType(u8T)
	boolSliceT := p.AddSliceType(boolT)

	// 1. out := make([]byte, len(in)); for i := 0; i < len(in); i++ { out[i] = in[i] }
	sigMap := p.AddFuncType([]goir.TypeID{byteSliceT}, []goir.TypeID{byteSliceT}, 0, false)
	fb := p.NewFuncBuilder("example.com/makelen.MapCopy", sigMap)
	b0, bHdr, bBody, bExit := fb.AddBlock(), fb.AddBlock(), fb.AddBlock(), fb.AddBlock()
	m0 := fb.InitMem()
	inP := fb.Param(0)
	c0 := fb.AddConstInt(b0, intT, 0)
	c1 := fb.AddConstInt(b0, intT, 1)
	lenIn := fb.Block(b0).AddOp(goir.OpSliceLen, intT, ssa.NoValue, 0, 0, 0, inP)
	mkRes, mMk := fb.Block(b0).AddMemOp(goir.OpSliceMake, m0, 0, 0, byteSliceT, []goir.TypeID{byteSliceT}, lenIn.ID(), lenIn.ID())
	outS := mkRes[0].ID()
	fb.SetBlock(b0, goir.Plain(bHdr))

	mPhi := fb.AddPhi(bHdr, p.MemType(), mMk.ID())
	iPhi := fb.AddPhi(bHdr, intT, c0)
	cond := fb.Block(bHdr).AddOp(goir.OpCmpLT, boolT, ssa.NoValue, 0, 0, 0, iPhi, lenIn.ID())
	fb.SetBlock(bHdr, goir.If(cond.ID(), bBody, bExit))

	lenOut := fb.Block(bBody).AddOp(goir.OpSliceLen, intT, ssa.NoValue, 0, 0, 0, outS)
	_, mB1 := fb.Block(bBody).AddMemOp(goir.OpBoundsCheck, mPhi, 0, 0, 0, nil, iPhi, lenOut.ID())
	lenIn2 := fb.Block(bBody).AddOp(goir.OpSliceLen, intT, ssa.NoValue, 0, 0, 0, inP)
	_, mB2 := fb.Block(bBody).AddMemOp(goir.OpBoundsCheck, mB1.ID(), 0, 0, 0, nil, iPhi, lenIn2.ID())
	iNext := fb.Block(bBody).AddOp(goir.OpAdd, intT, ssa.NoValue, 0, 0, 0, iPhi, c1)
	fb.SetBlock(bBody, goir.Plain(bHdr,
		goir.PhiIncoming{Phi: mPhi, Value: mB2.ID()},
		goir.PhiIncoming{Phi: iPhi, Value: iNext.ID()},
	))
	fb.SetBlock(bExit, goir.Ret(outS))
	p.AddFunc(fb)

	// 2. comp := make([]bool, limit+1); for i := 2; i <= limit; i++ { _ = comp[i] }
	sigSieve := p.AddFuncType([]goir.TypeID{intT}, []goir.TypeID{intT}, 0, false)
	fb2 := p.NewFuncBuilder("example.com/makelen.SieveCount", sigSieve)
	s0, sHdr, sBody, sExit := fb2.AddBlock(), fb2.AddBlock(), fb2.AddBlock(), fb2.AddBlock()
	sm0 := fb2.InitMem()
	limP := fb2.Param(0)
	sc1 := fb2.AddConstInt(s0, intT, 1)
	sc2 := fb2.AddConstInt(s0, intT, 2)
	limP1 := fb2.Block(s0).AddOp(goir.OpAdd, intT, ssa.NoValue, 0, 0, 0, limP, sc1)
	compRes, smMk := fb2.Block(s0).AddMemOp(goir.OpSliceMake, sm0, 0, 0, boolSliceT, []goir.TypeID{boolSliceT}, limP1.ID(), limP1.ID())
	compS := compRes[0].ID()
	fb2.SetBlock(s0, goir.Plain(sHdr))

	smPhi := fb2.AddPhi(sHdr, p.MemType(), smMk.ID())
	siPhi := fb2.AddPhi(sHdr, intT, sc2)
	sCond := fb2.Block(sHdr).AddOp(goir.OpCmpLE, boolT, ssa.NoValue, 0, 0, 0, siPhi, limP)
	fb2.SetBlock(sHdr, goir.If(sCond.ID(), sBody, sExit))

	compLen := fb2.Block(sBody).AddOp(goir.OpSliceLen, intT, ssa.NoValue, 0, 0, 0, compS)
	_, smB := fb2.Block(sBody).AddMemOp(goir.OpBoundsCheck, smPhi, 0, 0, 0, nil, siPhi, compLen.ID())
	siNext := fb2.Block(sBody).AddOp(goir.OpAdd, intT, ssa.NoValue, 0, 0, 0, siPhi, sc1)
	fb2.SetBlock(sBody, goir.Plain(sHdr,
		goir.PhiIncoming{Phi: smPhi, Value: smB.ID()},
		goir.PhiIncoming{Phi: siPhi, Value: siNext.ID()},
	))
	fb2.SetBlock(sExit, goir.Ret(limP))
	p.AddFunc(fb2)

	p.Freeze()
	work := p.Derive()
	if err := prove.Run(work, prove.Options{Cache: &ssa.Cache{}}); err != nil {
		t.Fatalf("prove.Run: %v", err)
	}
	if err := work.Verify(); err != nil {
		t.Fatalf("Verify: %v", err)
	}
	for _, sym := range []string{"example.com/makelen.MapCopy", "example.com/makelen.SieveCount"} {
		if got := countOp(work.Func(sym), goir.OpBoundsCheck); got != 0 {
			t.Fatalf("%s: expected 0 OpBoundsCheck, got %d:\n%s", sym, got, work.Func(sym))
		}
	}
}

// TestProveClosureSliceLoadForwardingAndSoundness verifies that redundant loads
// of pointer-free-element slice headers from closure capture cells are forwarded
// across pure scalar-element-store loops (eliminating in-loop bounds checks),
// while rejecting merges, header stores, calls, and unsafe.Pointer functions.
func TestProveClosureSliceLoadForwardingAndSoundness(t *testing.T) {
	p := goir.NewPackage("example.com/clslice", 8, 8)
	intT := p.AddBasicType(goir.TypeInt)
	boolT := p.AddBasicType(goir.TypeBool)
	u8T := p.AddBasicType(goir.TypeUint8)
	uptrT := p.AddBasicType(goir.TypeUnsafePtr)
	byteSliceT := p.AddSliceType(u8T)
	ptrByteSliceT := p.AddPointerType(byteSliceT)
	ptrU8T := p.AddPointerType(u8T)
	envStructT := p.AddStructType("", []goir.FieldDesc{
		{Name: "src", TypeID: ptrByteSliceT, Offset: 0},
		{Name: "dst", TypeID: ptrByteSliceT, Offset: 8},
	})
	ptrEnvT := p.AddPointerType(envStructT)
	ptrPtrSliceT := p.AddPointerType(ptrByteSliceT)
	helperSym := p.InternSymbol("example.com/clslice.MayMutate")
	p.AddFunc(p.NewFuncBuilder("example.com/clslice.MayMutate", p.AddFuncType(nil, nil, 0, false)))

	buildClosureLoop := func(name string, mode string) {
		var params []goir.TypeID
		if mode == "branch_mutate" {
			params = []goir.TypeID{boolT, byteSliceT}
		} else if mode == "unsafe" {
			params = []goir.TypeID{uptrT}
		}
		sig := p.AddFuncType(params, []goir.TypeID{intT}, 0, false)
		fb := p.NewFuncBuilder(name, sig)
		b0 := fb.AddBlock()
		var bMut, bMerge ssa.BlockID
		if mode == "branch_mutate" {
			bMut = fb.AddBlock()
			bMerge = fb.AddBlock()
		}
		bHdr, bBody, bExit := fb.AddBlock(), fb.AddBlock(), fb.AddBlock()
		m0 := fb.InitMem()
		c0 := fb.AddConstInt(b0, intT, 0)
		c1 := fb.AddConstInt(b0, intT, 1)

		env := fb.Block(b0).AddOp(goir.OpClosureEnv, ptrEnvT, ssa.NoValue, 0, 0, 0)
		srcField := fb.Block(b0).AddOp(goir.OpFieldAddr, ptrPtrSliceT, ssa.NoValue, 0, 0, 0, env.ID())
		srcCellRes, m1 := fb.Block(b0).AddMemOp(goir.OpLoad, m0, 0, 0, 0, []goir.TypeID{ptrByteSliceT}, srcField.ID())
		srcCell := srcCellRes[0].ID()
		dstField := fb.Block(b0).AddOp(goir.OpFieldAddr, ptrPtrSliceT, ssa.NoValue, 1, 0, 0, env.ID())
		dstCellRes, m2 := fb.Block(b0).AddMemOp(goir.OpLoad, m1.ID(), 0, 0, 0, []goir.TypeID{ptrByteSliceT}, dstField.ID())
		dstCell := dstCellRes[0].ID()

		// Load src and dst headers before loop, plus `_ = dst[n-1]` hint.
		srcLoad0, m3 := fb.Block(b0).AddMemOp(goir.OpLoad, m2.ID(), 0, 0, 0, []goir.TypeID{byteSliceT}, srcCell)
		dstLoad0, m4 := fb.Block(b0).AddMemOp(goir.OpLoad, m3.ID(), 0, 0, 0, []goir.TypeID{byteSliceT}, dstCell)
		nVal := fb.Block(b0).AddOp(goir.OpSliceLen, intT, ssa.NoValue, 0, 0, 0, srcLoad0[0].ID())
		nm1 := fb.Block(b0).AddOp(goir.OpSub, intT, ssa.NoValue, 0, 0, 0, nVal.ID(), c1)
		dstLen0 := fb.Block(b0).AddOp(goir.OpSliceLen, intT, ssa.NoValue, 0, 0, 0, dstLoad0[0].ID())
		_, mPre := fb.Block(b0).AddMemOp(goir.OpBoundsCheck, m4.ID(), 0, 0, 0, nil, nm1.ID(), dstLen0.ID())

		entryMem := mPre.ID()
		if mode == "branch_mutate" {
			fb.SetBlock(b0, goir.If(fb.Param(0), bMut, bMerge))
			_, mMut := fb.Block(bMut).AddMemOp(goir.OpStore, mPre.ID(), 0, 0, 0, nil, dstCell, fb.Param(1))
			fb.SetBlock(bMut, goir.Plain(bMerge))
			entryMem = fb.AddPhi(bMerge, p.MemType(), mPre.ID(), mMut.ID())
			fb.SetBlock(bMerge, goir.Plain(bHdr))
		} else {
			fb.SetBlock(b0, goir.Plain(bHdr))
		}

		mPhi := fb.AddPhi(bHdr, p.MemType(), entryMem)
		iPhi := fb.AddPhi(bHdr, intT, c0)
		cond := fb.Block(bHdr).AddOp(goir.OpCmpLT, boolT, ssa.NoValue, 0, 0, 0, iPhi, nVal.ID())
		fb.SetBlock(bHdr, goir.If(cond.ID(), bBody, bExit))

		curM := mPhi
		if mode == "loop_call" {
			_, curM = fb.AddCall(bBody, curM, helperSym, nil)
		}
		if mode == "loop_hdr_store" {
			_, mSt := fb.Block(bBody).AddMemOp(goir.OpStore, curM, 0, 0, 0, nil, dstCell, srcLoad0[0].ID())
			curM = mSt.ID()
		}
		srcLoad1, mS1 := fb.Block(bBody).AddMemOp(goir.OpLoad, curM, 0, 0, 0, []goir.TypeID{byteSliceT}, srcCell)
		sLen1 := fb.Block(bBody).AddOp(goir.OpSliceLen, intT, ssa.NoValue, 0, 0, 0, srcLoad1[0].ID())
		_, mB1 := fb.Block(bBody).AddMemOp(goir.OpBoundsCheck, mS1.ID(), 0, 0, 0, nil, iPhi, sLen1.ID())
		sAddr := fb.Block(bBody).AddOp(goir.OpIndexAddr, ptrU8T, ssa.NoValue, 0, 0, 0, srcLoad1[0].ID(), iPhi)
		byteRes, mLd := fb.Block(bBody).AddMemOp(goir.OpLoad, mB1.ID(), 0, 0, 0, []goir.TypeID{u8T}, sAddr.ID())

		dstLoad1, mD1 := fb.Block(bBody).AddMemOp(goir.OpLoad, mLd.ID(), 0, 0, 0, []goir.TypeID{byteSliceT}, dstCell)
		dLen1 := fb.Block(bBody).AddOp(goir.OpSliceLen, intT, ssa.NoValue, 0, 0, 0, dstLoad1[0].ID())
		_, mB2 := fb.Block(bBody).AddMemOp(goir.OpBoundsCheck, mD1.ID(), 0, 0, 0, nil, iPhi, dLen1.ID())
		dAddr := fb.Block(bBody).AddOp(goir.OpIndexAddr, ptrU8T, ssa.NoValue, 0, 0, 0, dstLoad1[0].ID(), iPhi)
		_, mEnd := fb.Block(bBody).AddMemOp(goir.OpStore, mB2.ID(), 0, 0, 0, nil, dAddr.ID(), byteRes[0].ID())

		iNext := fb.Block(bBody).AddOp(goir.OpAdd, intT, ssa.NoValue, 0, 0, 0, iPhi, c1)
		fb.SetBlock(bBody, goir.Plain(bHdr,
			goir.PhiIncoming{Phi: mPhi, Value: mEnd.ID()},
			goir.PhiIncoming{Phi: iPhi, Value: iNext.ID()},
		))
		fb.SetBlock(bExit, goir.Ret(nVal.ID()))
		p.AddFunc(fb)
	}

	buildClosureLoop("example.com/clslice.Pure", "pure")
	buildClosureLoop("example.com/clslice.BranchMutate", "branch_mutate")
	buildClosureLoop("example.com/clslice.LoopCall", "loop_call")
	buildClosureLoop("example.com/clslice.LoopHdrStore", "loop_hdr_store")
	buildClosureLoop("example.com/clslice.UnsafeFunc", "unsafe")

	p.Freeze()
	work := p.Derive()
	if err := prove.Run(work, prove.Options{Cache: &ssa.Cache{}}); err != nil {
		t.Fatalf("prove.Run: %v", err)
	}
	if err := work.Verify(); err != nil {
		t.Fatalf("Verify: %v", err)
	}

	// Pure closure loop: both in-loop bounds checks eliminated (only the pre-loop hint check survives).
	if got := countOp(work.Func("example.com/clslice.Pure"), goir.OpBoundsCheck); got != 1 {
		t.Fatalf("Pure closure loop: expected 1 surviving pre-loop OpBoundsCheck, got %d:\n%s",
			got, work.Func("example.com/clslice.Pure"))
	}
	// Soundness rejections: every unsafe/mutating variant MUST keep all 3 OpBoundsCheck ops!
	for _, sym := range []string{
		"example.com/clslice.BranchMutate",
		"example.com/clslice.LoopCall",
		"example.com/clslice.LoopHdrStore",
		"example.com/clslice.UnsafeFunc",
	} {
		if got := countOp(work.Func(sym), goir.OpBoundsCheck); got != 3 {
			t.Fatalf("%s: expected 3 preserved OpBoundsCheck (soundness guard), got %d:\n%s",
				sym, got, work.Func(sym))
		}
	}
}

// TestProveRealFrontendClosureAutoVecBCE compiles real Go source matching
// closure-captured ASCII-uppercase and ReLU2-f32 loops through goir.BuildPackage
// and proves that all in-loop slice reloads and OpBoundsCheck ops are eliminated,
// leaving only the two pre-loop `_ = dst[n-1]; _ = src[n-1]` hint checks.
func TestProveRealFrontendClosureAutoVecBCE(t *testing.T) {
	src := `package main

func measure(fn func() int64) int64 { return fn() }

func RunASCII() int64 {
	const n = 4 << 20
	src, dst := make([]byte, n), make([]byte, n)
	return measure(func() int64 {
		var acc int64
		for it := 0; it < 30; it++ {
			_ = dst[n-1]
			_ = src[n-1]
			for i := 0; i < n; i++ {
				c := src[i]
				if c >= 'a' && c <= 'z' {
					c -= 'a' - 'A'
				}
				dst[i] = c
			}
			acc += int64(dst[it]) + int64(dst[n-1-it])
		}
		return acc
	})
}

func RunRelu2() int64 {
	const n = 4 << 20
	a, b := make([]float32, n), make([]float32, n)
	return measure(func() int64 {
		var sum float32
		for it := 0; it < 20; it++ {
			_ = b[n-1]
			_ = a[n-1]
			for i := 0; i < n; i++ {
				x := a[i]
				if x < 0 {
					x = 0
				}
				b[i] = x * x
			}
			sum += b[it] + b[n-1-it]
		}
		return int64(sum * 100)
	})
}
`
	spec, err := target.Resolve("darwin", "arm64", "")
	if err != nil {
		t.Fatalf("target.Resolve: %v", err)
	}
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "main.go", src, 0)
	if err != nil {
		t.Fatalf("ParseFile: %v", err)
	}
	fd := directive.ParseFile(fset, file, spec.GOOS, spec.GOARCH, directive.ScopeUser)
	info := &gotypes.Info{
		Types:      make(map[ast.Expr]gotypes.TypeAndValue),
		Defs:       make(map[*ast.Ident]gotypes.Object),
		Uses:       make(map[*ast.Ident]gotypes.Object),
		Implicits:  make(map[ast.Node]gotypes.Object),
		Selections: make(map[*ast.SelectorExpr]*gotypes.Selection),
		Scopes:     make(map[ast.Node]*gotypes.Scope),
		Instances:  make(map[*ast.Ident]gotypes.Instance),
	}
	tcfg := types.Config{Target: spec, GoVersion: "go1.24", Scope: directive.ScopeUser}
	tpkg, err := tcfg.Check(fset, "main", []*ast.File{file}, []*directive.FileDirectives{fd}, info)
	if err != nil {
		t.Fatalf("types.Check: %v", err)
	}
	bcfg := goir.BuildConfig{
		Dirs:         []*directive.FileDirectives{fd},
		GOOS:         spec.GOOS,
		GOARCH:       spec.GOARCH,
		Scope:        directive.ScopeUser,
		GoWordSize:   spec.WordSize(),
		PhysAddrSize: spec.PtrSize(),
	}
	pkg, err := goir.BuildPackage(bcfg, tpkg, fset, []*ast.File{file}, info)
	if err != nil {
		t.Fatalf("BuildPackage: %v", err)
	}
	work := pkg.Derive()
	if err := prove.Run(work, prove.Options{Cache: &ssa.Cache{}}); err != nil {
		t.Fatalf("prove.Run: %v", err)
	}
	if err := work.Verify(); err != nil {
		t.Fatalf("Verify: %v", err)
	}
	for _, sym := range []string{"main.RunASCII$func1", "main.RunRelu2$func1"} {
		fn := work.Func(sym)
		if got := countOp(fn, goir.OpBoundsCheck); got != 2 {
			t.Fatalf("%s: expected only 2 pre-loop hint OpBoundsCheck (0 in-loop), got %d:\n%s", sym, got, fn)
		}
	}
}

// TestProveSliceLoadInvalidatedAcrossIfaceAndIndirectCalls verifies that
// OpIfaceCall and OpCallIndirect strictly invalidate cached *[]byte loads so
// slice headers mutated by callbacks or interface methods are never forwarded.
func TestProveSliceLoadInvalidatedAcrossIfaceAndIndirectCalls(t *testing.T) {
	p := goir.NewPackage("example.com/slcbarrier", 8, 8)
	intT := p.AddBasicType(goir.TypeInt)
	byteT := p.AddBasicType(goir.TypeUint8)
	byteSliceT := p.AddSliceType(byteT)
	ptrByteSliceT := p.AddPointerType(byteSliceT)
	ifaceT := p.AddInterfaceType("io.Reader", nil)
	cbT := p.AddFuncType(nil, nil, 0, false)
	readSym := p.InternSymbol("Read")

	checkBarrier := func(name string, emitCall func(fb *goir.FuncBuilder, b0 ssa.BlockID, m ssa.ValueID) ssa.ValueID, param2 goir.TypeID) {
		t.Helper()
		fb := p.NewFuncBuilder("example.com/slcbarrier."+name, p.AddFuncType([]goir.TypeID{ptrByteSliceT, param2}, []goir.TypeID{intT}, 0, false))
		b0 := fb.AddBlock()
		m0 := fb.InitMem()
		ptrP := fb.Param(0)
		l1Res, m1 := fb.Block(b0).AddMemOp(goir.OpLoad, m0, 0, 0, 0, []goir.TypeID{byteSliceT}, ptrP)
		len1 := fb.Block(b0).AddOp(goir.OpSliceLen, intT, ssa.NoValue, 0, 0, 0, l1Res[0].ID())
		m2 := emitCall(fb, b0, m1.ID())
		l2Res, _ := fb.Block(b0).AddMemOp(goir.OpLoad, m2, 0, 0, 0, []goir.TypeID{byteSliceT}, ptrP)
		len2 := fb.Block(b0).AddOp(goir.OpSliceLen, intT, ssa.NoValue, 0, 0, 0, l2Res[0].ID())
		sum := fb.Block(b0).AddOp(goir.OpAdd, intT, ssa.NoValue, 0, 0, 0, len1.ID(), len2.ID())
		fb.SetBlock(b0, goir.Ret(sum.ID()))
		p.AddFunc(fb)
	}

	checkBarrier("AfterIfaceCall", func(fb *goir.FuncBuilder, b0 ssa.BlockID, m ssa.ValueID) ssa.ValueID {
		_, mOut := fb.Block(b0).AddMemOp(goir.OpIfaceCall, m, 0, readSym, 0, nil, fb.Param(1))
		return mOut.ID()
	}, ifaceT)
	checkBarrier("AfterIndirectCall", func(fb *goir.FuncBuilder, b0 ssa.BlockID, m ssa.ValueID) ssa.ValueID {
		_, mOut := fb.Block(b0).AddMemOp(goir.OpCallIndirect, m, 0, 0, 0, nil, fb.Param(1))
		return mOut.ID()
	}, cbT)

	// 3-arg OpSliceMake(ptr, len, cap) header packing must NOT confuse len (arg1) with cap (arg2).
	ptrByteT := p.AddPointerType(byteT)
	fb3 := p.NewFuncBuilder("example.com/slcbarrier.SliceMake3Arg", p.AddFuncType([]goir.TypeID{ptrByteT, intT, intT}, []goir.TypeID{byteSliceT}, 0, false))
	b3 := fb3.AddBlock()
	m3 := fb3.InitMem()
	mk3Res, m3a := fb3.Block(b3).AddMemOp(goir.OpSliceMake, m3, 0, 0, byteSliceT, []goir.TypeID{byteSliceT}, fb3.Param(0), fb3.Param(1), fb3.Param(2))
	cap3 := fb3.Block(b3).AddOp(goir.OpSliceCap, intT, ssa.NoValue, 0, 0, 0, mk3Res[0].ID())
	// Must keep OpSliceBoundsCheck(Param(2), cap3) because Param(1) != cap3 in 3-arg form.
	_, _ = fb3.Block(b3).AddMemOp(goir.OpSliceBoundsCheck, m3a.ID(), 0, 0, 0, nil, fb3.Param(2), cap3.ID())
	fb3.SetBlock(b3, goir.Ret(mk3Res[0].ID()))
	p.AddFunc(fb3)

	if err := p.VerifyAndFreeze(); err != nil {
		t.Fatalf("VerifyAndFreeze: %v", err)
	}
	work := p.Derive()
	if err := prove.Run(work, prove.Options{Cache: &ssa.Cache{}}); err != nil {
		t.Fatalf("prove.Run: %v", err)
	}
	if err := work.Verify(); err != nil {
		t.Fatalf("Verify: %v", err)
	}
	for _, sym := range []string{"example.com/slcbarrier.AfterIfaceCall", "example.com/slcbarrier.AfterIndirectCall"} {
		fn := work.Func(sym)
		if got := countOp(fn, goir.OpLoad); got != 2 {
			t.Fatalf("%s: expected 2 OpLoad (no forwarding across call barrier), got %d:\n%s", sym, got, fn)
		}
	}
	fn3 := work.Func("example.com/slcbarrier.SliceMake3Arg")
	if got := countOp(fn3, goir.OpSliceBoundsCheck); got != 1 {
		t.Fatalf("SliceMake3Arg: expected 1 surviving OpSliceBoundsCheck, got %d:\n%s", got, fn3)
	}
}
