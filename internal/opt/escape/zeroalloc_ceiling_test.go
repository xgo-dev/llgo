package escape_test

import (
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/opt/escape"
	"github.com/xgo-dev/llgo/internal/ssa"
)

func countOpEscape(fn goir.Func, op goir.Op) int {
	n := 0
	for bi := range fn.NumBlocks() {
		b := fn.BlockAt(bi)
		for vi := range b.NumValues() {
			if b.Value(vi).Op() == op {
				n++
			}
		}
	}
	return n
}

func makeEscapeFacts(pkgPath string, funcs ...goir.FuncSummary) *ipa.ProgramFacts {
	var salt [32]byte
	return ipa.NewFactsFromSummaries([]*goir.RawSummary{{PkgPath: pkgPath, Funcs: funcs}}, salt)
}

func TestScalarizeReadOnlyLargeStructAlloc(t *testing.T) {
	pkg := goir.NewPackage("example.com/scalar", 8, 8)
	i64 := pkg.AddBasicType(goir.TypeInt64)
	// 12-field (96B) large struct like reflect.Method / reflect.StructField.
	fields := make([]goir.FieldDesc, 12)
	for i := range fields {
		fields[i] = goir.FieldDesc{Name: "F", TypeID: i64}
	}
	bigT := pkg.AddStructType("Big", fields)
	ptrBig := pkg.AddPointerType(bigT)
	ptrI64 := pkg.AddPointerType(i64)

	sig := pkg.AddFuncType([]goir.TypeID{bigT}, []goir.TypeID{i64}, directive.CallConvGo, false)
	fb := pkg.NewFuncBuilder("example.com/scalar.ReadChained", sig)
	b0 := fb.NewBlock()

	// Chained 2-round copy: a1 = alloc(Big); *a1 = param0; f0 = a1.F0; tmp = *a1; a2 = alloc(Big); *a2 = tmp; return f0 + a2.F3 + a2.F9
	a1, m1 := b0.AddMemOp(goir.OpAlloc, fb.InitMem(), 0, 0, bigT, []goir.TypeID{ptrBig})
	m2 := b0.AddOp(goir.OpStore, goir.TypeID(0), m1.ID(), 0, 0, 0, a1[0].ID(), fb.Param(0))
	fa0 := b0.AddOp(goir.OpFieldAddr, ptrI64, ssa.NoValue, 0, 0, 0, a1[0].ID())
	f0 := b0.AddOp(goir.OpLoad, i64, m2.ID(), 0, 0, 0, fa0.ID())
	vTmp := b0.AddOp(goir.OpLoad, bigT, m2.ID(), 0, 0, 0, a1[0].ID())
	a2, m3 := b0.AddMemOp(goir.OpAlloc, m2.ID(), 0, 0, bigT, []goir.TypeID{ptrBig})
	m4 := b0.AddOp(goir.OpStore, goir.TypeID(0), m3.ID(), 0, 0, 0, a2[0].ID(), vTmp.ID())
	fa3 := b0.AddOp(goir.OpFieldAddr, ptrI64, ssa.NoValue, 3, 0, 0, a2[0].ID())
	fa9 := b0.AddOp(goir.OpFieldAddr, ptrI64, ssa.NoValue, 9, 0, 0, a2[0].ID())
	f3 := b0.AddOp(goir.OpLoad, i64, m4.ID(), 0, 0, 0, fa3.ID())
	f9 := b0.AddOp(goir.OpLoad, i64, m4.ID(), 0, 0, 0, fa9.ID())
	s1 := b0.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, f0.ID(), f3.ID())
	sum := b0.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, s1.ID(), f9.ID())
	b0.Set(goir.Ret(sum.ID()))
	pkg.AddFunc(fb)

	if err := escape.Run(pkg, nil, escape.Options{}); err != nil {
		t.Fatalf("escape.Run failed: %v", err)
	}
	if err := pkg.Verify(); err != nil {
		t.Fatalf("Verify failed: %v", err)
	}
	fn := pkg.Func("example.com/scalar.ReadChained")
	if got := countOpEscape(fn, goir.OpAlloc) + countOpEscape(fn, goir.OpHeapAlloc); got != 0 {
		t.Fatalf("expected chained read-only 96B struct allocs fully scalarized, got %d allocs:\n%s", got, fn.String())
	}
}

func TestSinkColdClosureToColdBranch(t *testing.T) {
	pkg := goir.NewPackage("example.com/coldclo", 8, 8)
	boolT := pkg.AddBasicType(goir.TypeBool)
	i64 := pkg.AddBasicType(goir.TypeInt64)
	cloSig := pkg.AddFuncType(nil, nil, directive.CallConvGo, false)

	sinkSig := pkg.AddFuncType([]goir.TypeID{cloSig}, nil, directive.CallConvGo, false)
	pkg.NewFunc("example.com/coldclo.DoSlow", sinkSig)
	symSlow := pkg.AddSymbol("example.com/coldclo.DoSlow")

	thunkSig := pkg.AddFuncType(nil, nil, directive.CallConvGo, false)
	tfb := pkg.NewFuncBuilder("example.com/coldclo.Work", thunkSig)
	tb0 := tfb.NewBlock()
	tb0.Set(goir.Ret())
	pkg.AddFunc(tfb)
	symWork := pkg.AddSymbol("example.com/coldclo.Work")

	fnSig := pkg.AddFuncType([]goir.TypeID{boolT, i64}, nil, directive.CallConvGo, false)
	fb := pkg.NewFuncBuilder("example.com/coldclo.OnceFast", fnSig)
	b0 := fb.NewBlock()
	bSlow := fb.NewBlock()
	bExit := fb.NewBlock()

	// OpMakeClosure placed in entry b0 but only used inside cold bSlow.
	cloRes, m1 := b0.AddMemOp(goir.OpMakeClosure, fb.InitMem(), 0, symWork, 0, []goir.TypeID{cloSig}, fb.Param(1))
	b0.Set(goir.If(fb.Param(0), bSlow.BlockID(), bExit.BlockID()))

	_, _ = bSlow.AddCall(m1.ID(), symSlow, nil, cloRes[0].ID())
	bSlow.Set(goir.Plain(bExit.BlockID()))
	bExit.Set(goir.Ret())
	pkg.AddFunc(fb)

	facts := makeEscapeFacts("example.com/coldclo",
		goir.FuncSummary{Sym: "example.com/coldclo.Work"},
		goir.FuncSummary{Sym: "example.com/coldclo.DoSlow"},
		goir.FuncSummary{Sym: "example.com/coldclo.OnceFast", DirectCalls: []string{"example.com/coldclo.DoSlow"}},
	)
	if err := escape.Run(pkg, facts, escape.Options{}); err != nil {
		t.Fatalf("escape.Run failed: %v", err)
	}
	if err := pkg.Verify(); err != nil {
		t.Fatalf("Verify failed: %v", err)
	}
	fn := pkg.Func("example.com/coldclo.OnceFast")
	entry := fn.Block(0)
	for vi := range entry.NumValues() {
		if entry.Value(vi).Op() == goir.OpMakeClosure {
			t.Fatalf("OpMakeClosure should have been sunk out of entry block b0 into bSlow:\n%s", fn.String())
		}
	}
	if got := countOpEscape(fn, goir.OpMakeClosure); got != 1 {
		t.Fatalf("expected exactly 1 OpMakeClosure in cold branch, got %d:\n%s", got, fn.String())
	}
}

func TestTrimNoEscapeAllocLoadsBeforeLoopPreempt(t *testing.T) {
	pkg := goir.NewPackage("example.com/trimne", 8, 8)
	i64 := pkg.AddBasicType(goir.TypeInt64)
	boolT := pkg.AddBasicType(goir.TypeBool)
	ptrI64 := pkg.AddPointerType(i64)
	uptr := pkg.AddBasicType(goir.TypeUnsafePtr)

	noEscSig := pkg.AddFuncType([]goir.TypeID{uptr}, []goir.TypeID{uptr}, directive.CallConvGo, false)
	pkg.NewFunc("internal/abi.NoEscape", noEscSig)
	symNoEsc := pkg.AddSymbol("internal/abi.NoEscape")

	hashSig := pkg.AddFuncType([]goir.TypeID{uptr}, []goir.TypeID{i64}, directive.CallConvGo, false)
	pkg.NewFunc("example.com/trimne.KeyHash", hashSig)
	symHash := pkg.AddSymbol("example.com/trimne.KeyHash")

	fnSig := pkg.AddFuncType([]goir.TypeID{i64, i64}, []goir.TypeID{i64}, directive.CallConvGo, false)
	fb := pkg.NewFuncBuilder("example.com/trimne.Lookup", fnSig)
	b0 := fb.NewBlock()
	bLoop := fb.NewBlock()
	bDone := fb.NewBlock()

	// b0: k = alloc(int64); *k = param0; h = KeyHash(abi.NoEscape(k))
	al, m1 := b0.AddMemOp(goir.OpAlloc, fb.InitMem(), 0, 0, i64, []goir.TypeID{ptrI64})
	m2 := b0.AddOp(goir.OpStore, goir.TypeID(0), m1.ID(), 0, 0, 0, al[0].ID(), fb.Param(0))
	raw := b0.AddOp(goir.OpConvert, uptr, ssa.NoValue, 0, 0, 0, al[0].ID())
	ne, m3 := b0.AddCall(m2.ID(), symNoEsc, []goir.TypeID{uptr}, raw.ID())
	h, m4 := b0.AddCall(m3.ID(), symHash, []goir.TypeID{i64}, ne[0].ID())
	c0 := b0.AddConstInt(i64, 0)
	c1 := b0.AddConstInt(i64, 1)
	b0.Set(goir.Plain(bLoop.BlockID()))

	// Loop with OpPreemptCheck; post-loop bDone loads *k.
	phiN := bLoop.AddPhi(i64, fb.Param(1))
	phiM := bLoop.AddPhi(goir.TypeID(0), m4.ID())
	_, mPoll := bLoop.AddMemOp(goir.OpPreemptCheck, phiM.ID(), 0, 0, 0, nil)
	nextN := bLoop.AddOp(goir.OpSub, i64, ssa.NoValue, 0, 0, 0, phiN.ID(), c1.ID())
	keepGoing := bLoop.AddOp(goir.OpCmpGT, boolT, ssa.NoValue, 0, 0, 0, nextN.ID(), c0.ID())
	bLoop.Set(goir.If(keepGoing.ID(), bLoop.BlockID(), bDone.BlockID()).WithEdgePhis(0,
		goir.PhiIncoming{Phi: phiN.ID(), Value: nextN.ID()},
		goir.PhiIncoming{Phi: phiM.ID(), Value: mPoll.ID()},
	))

	// bDone loads *k after the loop; without trimming, k is live across OpPreemptCheck!
	kPost := bDone.AddOp(goir.OpLoad, i64, mPoll.ID(), 0, 0, 0, al[0].ID())
	retVal := bDone.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, h[0].ID(), kPost.ID())
	bDone.Set(goir.Ret(retVal.ID()))
	pkg.AddFunc(fb)

	facts := makeEscapeFacts("example.com/trimne",
		goir.FuncSummary{Sym: "internal/abi.NoEscape", Escape: goir.LocalEscape{NoEscapeParamMask: 1, ReadOnlyParamMask: 1}},
		goir.FuncSummary{Sym: "example.com/trimne.KeyHash"},
		goir.FuncSummary{Sym: "example.com/trimne.Lookup", LocalSuspend: true, DirectCalls: []string{"internal/abi.NoEscape", "example.com/trimne.KeyHash"}},
	)
	if err := escape.Run(pkg, facts, escape.Options{}); err != nil {
		t.Fatalf("escape.Run failed: %v", err)
	}
	if err := pkg.Verify(); err != nil {
		t.Fatalf("Verify failed: %v", err)
	}
	fn := pkg.Func("example.com/trimne.Lookup")
	if got := countOpEscape(fn, goir.OpHeapAlloc); got != 0 {
		t.Fatalf("trimmed abi.NoEscape OpAlloc must remain on stack (0 OpHeapAlloc), got %d:\n%s", got, fn.String())
	}
}

func TestPromoteReadOnlyClosureCapturesByValueAndSoundness(t *testing.T) {
	t.Run("ReadOnlyCellPromotedToByValue", func(t *testing.T) {
		pkg := goir.NewPackage("example.com/byval", 8, 8)
		i64 := pkg.AddBasicType(goir.TypeInt64)
		ptrI64 := pkg.AddPointerType(i64)
		envSt := pkg.AddStructType("", []goir.FieldDesc{{Name: "x", TypeID: ptrI64}})
		envPtr := pkg.AddPointerType(envSt)
		cloSig := pkg.AddFuncType(nil, []goir.TypeID{i64}, directive.CallConvGo, false)

		cfb := pkg.NewFuncBuilder("example.com/byval.Make$func1", cloSig)
		cb0 := cfb.NewBlock()
		env := cb0.AddOp(goir.OpClosureEnv, envPtr, ssa.NoValue, 0, 0, 0)
		fa := cb0.AddOp(goir.OpFieldAddr, pkg.AddPointerType(ptrI64), ssa.NoValue, 0, 0, 0, env.ID())
		cellPtr := cb0.AddOp(goir.OpLoad, ptrI64, cfb.InitMem(), 0, 0, 0, fa.ID())
		val := cb0.AddOp(goir.OpLoad, i64, cfb.InitMem(), 0, 0, 0, cellPtr.ID())
		cb0.Set(goir.Ret(val.ID()))
		pkg.AddFunc(cfb)
		symClo := pkg.AddSymbol("example.com/byval.Make$func1")

		fnSig := pkg.AddFuncType([]goir.TypeID{i64}, []goir.TypeID{cloSig}, directive.CallConvGo, false)
		fb := pkg.NewFuncBuilder("example.com/byval.Make", fnSig)
		b0 := fb.NewBlock()
		cell, m1 := b0.AddMemOp(goir.OpHeapAlloc, fb.InitMem(), 0, 0, i64, []goir.TypeID{ptrI64})
		m2 := b0.AddOp(goir.OpStore, goir.TypeID(0), m1.ID(), 0, 0, 0, cell[0].ID(), fb.Param(0))
		clo, _ := b0.AddMemOp(goir.OpMakeClosure, m2.ID(), 0, symClo, 0, []goir.TypeID{cloSig}, cell[0].ID())
		b0.Set(goir.Ret(clo[0].ID()))
		pkg.AddFunc(fb)

		if err := escape.Run(pkg, nil, escape.Options{}); err != nil {
			t.Fatalf("escape.Run failed: %v", err)
		}
		if err := pkg.Verify(); err != nil {
			t.Fatalf("Verify failed: %v", err)
		}
		caller := pkg.Func("example.com/byval.Make")
		if got := countOpEscape(caller, goir.OpHeapAlloc) + countOpEscape(caller, goir.OpAlloc); got != 0 {
			t.Fatalf("read-only capture cell must be eliminated, got %d allocs:\n%s", got, caller.String())
		}
		// Scalar capture should also make OpMakeClosure FlagNoScan!
		var sawClo bool
		for bi := range caller.NumBlocks() {
			b := caller.BlockAt(bi)
			for vi := range b.NumValues() {
				v := b.Value(vi)
				if v.Op() == goir.OpMakeClosure {
					sawClo = true
					if !v.Arg(0).Type().Identical(pkg.Type(i64)) {
						t.Fatalf("expected OpMakeClosure arg0 promoted to int64, got %s", v.Arg(0).Type())
					}
					if !v.IsNoScan() {
						t.Fatalf("expected scalar-only OpMakeClosure to have FlagNoScan: %s", v.LongString())
					}
				}
			}
		}
		if !sawClo {
			t.Fatal("missing OpMakeClosure")
		}
	})

	t.Run("StoreAfterClosureMustNotPromote", func(t *testing.T) {
		pkg := goir.NewPackage("example.com/byvalmut", 8, 8)
		i64 := pkg.AddBasicType(goir.TypeInt64)
		ptrI64 := pkg.AddPointerType(i64)
		envSt := pkg.AddStructType("", []goir.FieldDesc{{Name: "x", TypeID: ptrI64}})
		envPtr := pkg.AddPointerType(envSt)
		cloSig := pkg.AddFuncType(nil, []goir.TypeID{i64}, directive.CallConvGo, false)

		cfb := pkg.NewFuncBuilder("example.com/byvalmut.Make$func1", cloSig)
		cb0 := cfb.NewBlock()
		env := cb0.AddOp(goir.OpClosureEnv, envPtr, ssa.NoValue, 0, 0, 0)
		fa := cb0.AddOp(goir.OpFieldAddr, pkg.AddPointerType(ptrI64), ssa.NoValue, 0, 0, 0, env.ID())
		cellPtr := cb0.AddOp(goir.OpLoad, ptrI64, cfb.InitMem(), 0, 0, 0, fa.ID())
		val := cb0.AddOp(goir.OpLoad, i64, cfb.InitMem(), 0, 0, 0, cellPtr.ID())
		cb0.Set(goir.Ret(val.ID()))
		pkg.AddFunc(cfb)
		symClo := pkg.AddSymbol("example.com/byvalmut.Make$func1")

		// var x int64; fn := func() int64 { return x }; x = param0; return fn
		fnSig := pkg.AddFuncType([]goir.TypeID{i64}, []goir.TypeID{cloSig}, directive.CallConvGo, false)
		fb := pkg.NewFuncBuilder("example.com/byvalmut.Make", fnSig)
		b0 := fb.NewBlock()
		cell, m1 := b0.AddMemOp(goir.OpHeapAlloc, fb.InitMem(), 0, 0, i64, []goir.TypeID{ptrI64})
		clo, m2 := b0.AddMemOp(goir.OpMakeClosure, m1.ID(), 0, symClo, 0, []goir.TypeID{cloSig}, cell[0].ID())
		_ = b0.AddOp(goir.OpStore, goir.TypeID(0), m2.ID(), 0, 0, 0, cell[0].ID(), fb.Param(0))
		b0.Set(goir.Ret(clo[0].ID()))
		pkg.AddFunc(fb)

		if err := escape.Run(pkg, nil, escape.Options{}); err != nil {
			t.Fatalf("escape.Run failed: %v", err)
		}
		if err := pkg.Verify(); err != nil {
			t.Fatalf("Verify failed: %v", err)
		}
		caller := pkg.Func("example.com/byvalmut.Make")
		if got := countOpEscape(caller, goir.OpHeapAlloc); got != 1 {
			t.Fatalf("cell written AFTER OpMakeClosure MUST keep OpHeapAlloc, got %d:\n%s", got, caller.String())
		}
	})

	t.Run("LoopStoreOnOuterCellMustNotPromote", func(t *testing.T) {
		pkg := goir.NewPackage("example.com/byvalloop", 8, 8)
		i64 := pkg.AddBasicType(goir.TypeInt64)
		boolT := pkg.AddBasicType(goir.TypeBool)
		ptrI64 := pkg.AddPointerType(i64)
		envSt := pkg.AddStructType("", []goir.FieldDesc{{Name: "x", TypeID: ptrI64}})
		envPtr := pkg.AddPointerType(envSt)
		cloSig := pkg.AddFuncType(nil, []goir.TypeID{i64}, directive.CallConvGo, false)

		cfb := pkg.NewFuncBuilder("example.com/byvalloop.Make$func1", cloSig)
		cb0 := cfb.NewBlock()
		env := cb0.AddOp(goir.OpClosureEnv, envPtr, ssa.NoValue, 0, 0, 0)
		fa := cb0.AddOp(goir.OpFieldAddr, pkg.AddPointerType(ptrI64), ssa.NoValue, 0, 0, 0, env.ID())
		cellPtr := cb0.AddOp(goir.OpLoad, ptrI64, cfb.InitMem(), 0, 0, 0, fa.ID())
		val := cb0.AddOp(goir.OpLoad, i64, cfb.InitMem(), 0, 0, 0, cellPtr.ID())
		cb0.Set(goir.Ret(val.ID()))
		pkg.AddFunc(cfb)
		symClo := pkg.AddSymbol("example.com/byvalloop.Make$func1")

		sinkSig := pkg.AddFuncType([]goir.TypeID{cloSig}, nil, directive.CallConvGo, false)
		pkg.NewFunc("example.com/byvalloop.Record", sinkSig)
		symRecord := pkg.AddSymbol("example.com/byvalloop.Record")

		// var x int64 (b0); for i := 0; i < n; i++ { x = i; Record(func() int64 { return x }) }
		fnSig := pkg.AddFuncType([]goir.TypeID{i64}, nil, directive.CallConvGo, false)
		fb := pkg.NewFuncBuilder("example.com/byvalloop.Make", fnSig)
		b0 := fb.NewBlock()
		bLoop := fb.NewBlock()
		bExit := fb.NewBlock()

		cell, m1 := b0.AddMemOp(goir.OpHeapAlloc, fb.InitMem(), 0, 0, i64, []goir.TypeID{ptrI64})
		c0 := b0.AddConstInt(i64, 0)
		c1 := b0.AddConstInt(i64, 1)
		b0.Set(goir.Plain(bLoop.BlockID()))

		phiI := bLoop.AddPhi(i64, c0.ID())
		phiM := bLoop.AddPhi(goir.TypeID(0), m1.ID())
		mStore := bLoop.AddOp(goir.OpStore, goir.TypeID(0), phiM.ID(), 0, 0, 0, cell[0].ID(), phiI.ID())
		clo, mClo := bLoop.AddMemOp(goir.OpMakeClosure, mStore.ID(), 0, symClo, 0, []goir.TypeID{cloSig}, cell[0].ID())
		_, mRec := bLoop.AddCall(mClo.ID(), symRecord, nil, clo[0].ID())
		nextI := bLoop.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, phiI.ID(), c1.ID())
		cond := bLoop.AddOp(goir.OpCmpLT, boolT, ssa.NoValue, 0, 0, 0, nextI.ID(), fb.Param(0))
		bLoop.Set(goir.If(cond.ID(), bLoop.BlockID(), bExit.BlockID()).WithEdgePhis(0,
			goir.PhiIncoming{Phi: phiI.ID(), Value: nextI.ID()},
			goir.PhiIncoming{Phi: phiM.ID(), Value: mRec.ID()},
		))
		bExit.Set(goir.Ret())
		pkg.AddFunc(fb)

		if err := escape.Run(pkg, nil, escape.Options{}); err != nil {
			t.Fatalf("escape.Run failed: %v", err)
		}
		if err := pkg.Verify(); err != nil {
			t.Fatalf("Verify failed: %v", err)
		}
		caller := pkg.Func("example.com/byvalloop.Make")
		if got := countOpEscape(caller, goir.OpHeapAlloc); got != 1 {
			t.Fatalf("outer cell overwritten inside loop MUST keep OpHeapAlloc, got %d:\n%s", got, caller.String())
		}
	})
}
