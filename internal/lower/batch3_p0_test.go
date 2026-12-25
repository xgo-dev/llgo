package lower_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	gotypes "go/types"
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

func TestLowerAtomicRMWPacking(t *testing.T) {
	pkg := goir.NewPackage("example.com/atomicp0", 8, 8)
	i64T := pkg.AddBasicType(goir.TypeInt64)
	ptrI64 := pkg.AddPointerType(i64T)
	sig := pkg.AddFuncType([]goir.TypeID{ptrI64, i64T}, []goir.TypeID{i64T}, directive.CallConvGo, false)

	// Reserve SymID(0) with "add" to verify auxSym==0 does not accidentally read SymID(0),
	// and intern a non-zero SymID for explicit "sub" sub-op testing.
	_ = pkg.AddSymbol("add")
	symSub := pkg.AddSymbol("sub")
	fb := pkg.NewFuncBuilder("example.com/atomicp0.RMW", sig)
	b0 := fb.NewBlock()
	m0 := fb.InitMem()
	p := fb.Param(0)
	d := fb.Param(1)

	// 1. Pre-packed lir.PackAtomicRMW(RMWAdd, OrderAcqRel).
	r1, m1 := b0.AddMemOp(goir.OpAtomic, m0, lir.PackAtomicRMW(lir.RMWAdd, lir.OrderAcqRel), 0, 0, []goir.TypeID{i64T}, p, d)
	// 2. Bare ordering AtomicSeqCst + non-zero AuxSym("sub").
	r2, m2 := b0.AddMemOp(goir.OpAtomic, m1.ID(), lir.AtomicSeqCst, symSub, 0, []goir.TypeID{i64T}, p, r1[0].ID())
	// 3. Bare ordering AtomicAcqRel with auxSym==0 -> defaults to RMWXchg + OrderAcqRel (never OrderUnordered or SymID(0)).
	r3, m3 := b0.AddMemOp(goir.OpAtomic, m2.ID(), lir.AtomicAcqRel, 0, 0, []goir.TypeID{i64T}, p, r2[0].ID())
	// 4. Pre-packed lir.PackAtomicRMW(RMWAdd, OrderUnordered) must NOT collide with bare AtomicMonotonic (== 1).
	r4, m4 := b0.AddMemOp(goir.OpAtomic, m3.ID(), lir.PackAtomicRMW(lir.RMWAdd, lir.OrderUnordered), 0, 0, []goir.TypeID{i64T}, p, r3[0].ID())
	// 5. Bare ordering AtomicMonotonic (== 1) with auxSym==0 -> RMWXchg + OrderMonotonic.
	r5, _ := b0.AddMemOp(goir.OpAtomic, m4.ID(), lir.AtomicMonotonic, 0, 0, []goir.TypeID{i64T}, p, r4[0].ID())
	b0.Set(goir.Ret(r5[0].ID()))
	pkg.AddFunc(fb)
	pkg.Freeze()

	cgu, err := lower.Run(pkg, nil, lower.Options{GCCaps: gc.ProfilePrecise.Caps()})
	if err != nil {
		t.Fatalf("lower.Run: %v", err)
	}
	if err := cgu.Verify(); err != nil {
		t.Fatalf("cgu.Verify: %v", err)
	}
	fn := cgu.Func("example.com/atomicp0.RMW")
	var got [][2]int64
	for bi := range fn.NumBlocks() {
		b := fn.Block(ssa.BlockID(bi))
		for vi := range b.NumValues() {
			v := fn.Value(b.ValueID(vi))
			if v.Op == lir.OpAtomicRMW {
				op, ord := lir.UnpackAtomicRMW(v.AuxInt)
				got = append(got, [2]int64{int64(op), int64(ord)})
			}
		}
	}
	want := [][2]int64{
		{int64(lir.RMWAdd), int64(lir.OrderAcqRel)},
		{int64(lir.RMWSub), int64(lir.OrderSeqCst)},
		{int64(lir.RMWXchg), int64(lir.OrderAcqRel)},
		{int64(lir.RMWAdd), int64(lir.OrderUnordered)},
		{int64(lir.RMWXchg), int64(lir.OrderMonotonic)},
	}
	if len(got) != len(want) {
		t.Fatalf("got %d OpAtomicRMW values (%v), want %d", len(got), got, len(want))
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("OpAtomicRMW[%d] = (op=%d, ord=%d), want (op=%d, ord=%d)",
				i, got[i][0], got[i][1], want[i][0], want[i][1])
		}
	}
}

func TestLowerFloatNEUsesFCmpUNEAndComplexCmp(t *testing.T) {
	pkg := goir.NewPackage("example.com/fpcmp", 8, 8)
	f64T := pkg.AddBasicType(goir.TypeFloat64)
	f32T := pkg.AddBasicType(goir.TypeFloat32)
	c128T := pkg.AddBasicType(goir.TypeComplex128)
	boolT := pkg.AddBasicType(goir.TypeBool)

	// Float64 != must lower to lir.FCmpUNE (so NaN != NaN is true).
	sigF := pkg.AddFuncType([]goir.TypeID{f64T, f64T, f32T, f32T}, []goir.TypeID{boolT}, directive.CallConvGo, false)
	fbF := pkg.NewFuncBuilder("example.com/fpcmp.FloatNE", sigF)
	b0 := fbF.NewBlock()
	ne64 := b0.AddOp(goir.OpCmpNE, boolT, ssa.NoValue, 0, 0, 0, fbF.Param(0), fbF.Param(1))
	ne32 := b0.AddOp(goir.OpCmpNE, boolT, ssa.NoValue, 0, 0, 0, fbF.Param(2), fbF.Param(3))
	both := b0.AddOp(goir.OpOr, boolT, ssa.NoValue, 0, 0, 0, ne64.ID(), ne32.ID())
	b0.Set(goir.Ret(both.ID()))
	pkg.AddFunc(fbF)

	// Complex128 == 0 and != 0 must lower via FCmpOEQ+And / FCmpUNE+Or, never OpICmp.
	sigC := pkg.AddFuncType([]goir.TypeID{c128T}, []goir.TypeID{boolT}, directive.CallConvGo, false)
	fbC := pkg.NewFuncBuilder("example.com/fpcmp.ComplexEqZero", sigC)
	cb0 := fbC.NewBlock()
	zeroC := cb0.AddOp(goir.OpConstZero, c128T, ssa.NoValue, 0, 0, 0)
	eqC := cb0.AddOp(goir.OpCmpEQ, boolT, ssa.NoValue, 0, 0, 0, fbC.Param(0), zeroC.ID())
	neC := cb0.AddOp(goir.OpCmpNE, boolT, ssa.NoValue, 0, 0, 0, fbC.Param(0), zeroC.ID())
	orC := cb0.AddOp(goir.OpOr, boolT, ssa.NoValue, 0, 0, 0, eqC.ID(), neC.ID())
	cb0.Set(goir.Ret(orC.ID()))
	pkg.AddFunc(fbC)
	pkg.Freeze()

	cgu, err := lower.Run(pkg, nil, lower.Options{})
	if err != nil {
		t.Fatalf("lower.Run: %v", err)
	}
	if err := cgu.Verify(); err != nil {
		t.Fatalf("cgu.Verify: %v", err)
	}

	fnF := cgu.Func("example.com/fpcmp.FloatNE")
	uneCount := 0
	for bi := range fnF.NumBlocks() {
		b := fnF.Block(ssa.BlockID(bi))
		for vi := range b.NumValues() {
			v := fnF.Value(b.ValueID(vi))
			if v.Op == lir.OpFCmp {
				if v.AuxInt != lir.FCmpUNE {
					t.Fatalf("float != lowered to predicate %d, want lir.FCmpUNE (%d)", v.AuxInt, lir.FCmpUNE)
				}
				uneCount++
			}
		}
	}
	if uneCount != 2 {
		t.Fatalf("expected 2 lir.FCmpUNE ops, got %d", uneCount)
	}

	fnC := cgu.Func("example.com/fpcmp.ComplexEqZero")
	if countOp(fnC, lir.OpICmp) != 0 {
		t.Fatalf("complex ==/!= must never emit OpICmp, got %d", countOp(fnC, lir.OpICmp))
	}
	oeq, une := 0, 0
	for bi := range fnC.NumBlocks() {
		b := fnC.Block(ssa.BlockID(bi))
		for vi := range b.NumValues() {
			v := fnC.Value(b.ValueID(vi))
			if v.Op == lir.OpFCmp {
				if v.AuxInt == lir.FCmpOEQ {
					oeq++
				} else if v.AuxInt == lir.FCmpUNE {
					une++
				}
			}
		}
	}
	if oeq != 2 || une != 2 {
		t.Fatalf("complex ==/!= expected 2 FCmpOEQ + 2 FCmpUNE, got oeq=%d une=%d", oeq, une)
	}
}

func TestLowerDirectCallFlagAndIndirectCallConv(t *testing.T) {
	pkg := goir.NewPackage("example.com/icall", 8, 8)
	i32T := pkg.AddBasicType(goir.TypeInt32)
	goFnT := pkg.AddFuncType([]goir.TypeID{i32T}, []goir.TypeID{i32T}, directive.CallConvGo, false)
	stdFnT := pkg.AddFuncType([]goir.TypeID{i32T}, []goir.TypeID{i32T}, directive.CallConvStdcall, false)
	cFnT := pkg.AddFuncType([]goir.TypeID{i32T}, []goir.TypeID{i32T}, directive.CallConvCdecl, false)

	// 1. FlagDirectCall on Go-sig function pointer: NO setClosureCtx, NO *funcval load.
	sigDir := pkg.AddFuncType([]goir.TypeID{goFnT, i32T}, []goir.TypeID{i32T}, directive.CallConvGo, false)
	fbDir := pkg.NewFuncBuilder("example.com/icall.DirectResume", sigDir)
	b0 := fbDir.NewBlock()
	m0 := fbDir.InitMem()
	callRes, _ := b0.AddMemOp(goir.OpCallIndirect, m0, 0, 0, 0, []goir.TypeID{i32T}, fbDir.Param(0), fbDir.Param(1))
	callRes[0].Arg(0).AddFlags(goir.FlagDirectCall)
	b0.Set(goir.Ret(callRes[0].ID()))
	pkg.AddFunc(fbDir)

	// 2. Native stdcall indirect function pointer: NO setClosureCtx, NO *funcval load, AuxInt=CCStdcall.
	sigStd := pkg.AddFuncType([]goir.TypeID{stdFnT, i32T}, []goir.TypeID{i32T}, directive.CallConvGo, false)
	fbStd := pkg.NewFuncBuilder("example.com/icall.IndirectStdcall", sigStd)
	sb0 := fbStd.NewBlock()
	sm0 := fbStd.InitMem()
	sRes, _ := sb0.AddMemOp(goir.OpCallIndirect, sm0, 0, 0, 0, []goir.TypeID{i32T}, fbStd.Param(0), fbStd.Param(1))
	sb0.Set(goir.Ret(sRes[0].ID()))
	pkg.AddFunc(fbStd)

	// 3. Native cdecl indirect function pointer: AuxInt=CCC, NO setClosureCtx.
	sigC := pkg.AddFuncType([]goir.TypeID{cFnT, i32T}, []goir.TypeID{i32T}, directive.CallConvGo, false)
	fbC := pkg.NewFuncBuilder("example.com/icall.IndirectCdecl", sigC)
	cb0 := fbC.NewBlock()
	cm0 := fbC.InitMem()
	cRes, _ := cb0.AddMemOp(goir.OpCallIndirect, cm0, 0, 0, 0, []goir.TypeID{i32T}, fbC.Param(0), fbC.Param(1))
	cb0.Set(goir.Ret(cRes[0].ID()))
	pkg.AddFunc(fbC)

	// 4. Normal Go closure indirect call: MUST load *funcval and call runtime.setClosureCtx.
	fbClo := pkg.NewFuncBuilder("example.com/icall.ClosureCall", sigDir)
	lb0 := fbClo.NewBlock()
	lm0 := fbClo.InitMem()
	lRes, _ := lb0.AddMemOp(goir.OpCallIndirect, lm0, 0, 0, 0, []goir.TypeID{i32T}, fbClo.Param(0), fbClo.Param(1))
	lb0.Set(goir.Ret(lRes[0].ID()))
	pkg.AddFunc(fbClo)

	pkg.Freeze()
	cgu, err := lower.Run(pkg, nil, lower.Options{})
	if err != nil {
		t.Fatalf("lower.Run: %v", err)
	}
	if err := cgu.Verify(); err != nil {
		t.Fatalf("cgu.Verify: %v", err)
	}

	dirFn := cgu.Func("example.com/icall.DirectResume")
	if countCallSym(dirFn, "runtime.setClosureCtx") != 0 || countOp(dirFn, lir.OpLoad) != 0 {
		t.Fatalf("FlagDirectCall must skip setClosureCtx and *funcval load: setCtx=%d loads=%d",
			countCallSym(dirFn, "runtime.setClosureCtx"), countOp(dirFn, lir.OpLoad))
	}

	stdFn := cgu.Func("example.com/icall.IndirectStdcall")
	if countCallSym(stdFn, "runtime.setClosureCtx") != 0 {
		t.Fatalf("native stdcall indirect must skip setClosureCtx")
	}
	foundStd := false
	foundInCSince := false
	var stdParam0 ssa.ValueID
	for bi := range stdFn.NumBlocks() {
		b := stdFn.Block(ssa.BlockID(bi))
		for vi := range b.NumValues() {
			v := stdFn.Value(b.ValueID(vi))
			if v.Op == lir.OpParam && v.AuxInt == 0 {
				stdParam0 = v.ID
			}
			if v.Op == lir.OpLoad && v.NumArgs() > 0 && v.Arg(0).ID == stdParam0 {
				t.Fatalf("native stdcall indirect must not dereference *funcval from p0")
			}
			if v.Op == lir.OpAtomicStore && v.AuxSym == "inCSince" {
				foundInCSince = true
			}
			if v.Op == lir.OpCallIndirect {
				if v.NumArgs() == 0 || v.Arg(0).ID != stdParam0 {
					t.Fatalf("native stdcall indirect must invoke p0 directly, got arg0=%v", v.Arg(0).ID)
				}
				if lir.CallConv(v.AuxInt) != lir.CCStdcall {
					t.Fatalf("stdcall OpCallIndirect AuxInt = %d, want CCStdcall (%d)", v.AuxInt, lir.CCStdcall)
				}
				cs, ok := stdFn.CallSig(v.ID)
				if !ok || cs.CallConv != lir.CCStdcall {
					t.Fatalf("stdcall OpCallIndirect missing CallSig CCStdcall: ok=%v cs=%+v", ok, cs)
				}
				foundStd = true
			}
		}
	}
	if !foundStd {
		t.Fatal("missing OpCallIndirect in IndirectStdcall")
	}
	if !foundInCSince {
		t.Fatal("blocking native stdcall indirect must emit inCSince C-call transition")
	}

	cFn := cgu.Func("example.com/icall.IndirectCdecl")
	if countCallSym(cFn, "runtime.setClosureCtx") != 0 {
		t.Fatal("native cdecl indirect must skip setClosureCtx")
	}
	foundC := false
	for bi := range cFn.NumBlocks() {
		b := cFn.Block(ssa.BlockID(bi))
		for vi := range b.NumValues() {
			v := cFn.Value(b.ValueID(vi))
			if v.Op == lir.OpCallIndirect && lir.CallConv(v.AuxInt) == lir.CCC {
				foundC = true
			}
		}
	}
	if !foundC {
		t.Fatal("missing OpCallIndirect with CCC in IndirectCdecl")
	}

	cloFn := cgu.Func("example.com/icall.ClosureCall")
	if countCallSym(cloFn, "runtime.setClosureCtx") != 1 || countOp(cloFn, lir.OpLoad) != 1 {
		t.Fatalf("Go closure call must emit 1 setClosureCtx and 1 *funcval load, got ctx=%d load=%d",
			countCallSym(cloFn, "runtime.setClosureCtx"), countOp(cloFn, lir.OpLoad))
	}
}

func TestLowerMultiReturnSRetWithScalarBool(t *testing.T) {
	// Mirrors (*runtime.Frames).Next() -> (Frame, bool) where Frame > 64B and bool is scalar i1.
	pkg := goir.NewPackage("example.com/frames", 8, 8)
	i64T := pkg.AddBasicType(goir.TypeInt64)
	boolT := pkg.AddBasicType(goir.TypeBool)
	frameT := pkg.AddArrayType(i64T, 10) // 80 bytes > 64B

	nextSig := pkg.AddFuncType([]goir.TypeID{frameT}, []goir.TypeID{frameT, boolT}, directive.CallConvGo, false)
	fbNext := pkg.NewFuncBuilder("example.com/frames.Next", nextSig)
	nb0 := fbNext.NewBlock()
	cTrue := nb0.AddConstInt(boolT, 1)
	nb0.Set(goir.Ret(fbNext.Param(0), cTrue.ID()))
	pkg.AddFunc(fbNext)

	callerSig := pkg.AddFuncType([]goir.TypeID{frameT}, []goir.TypeID{boolT}, directive.CallConvGo, false)
	fbCaller := pkg.NewFuncBuilder("example.com/frames.Caller", callerSig)
	cb0 := fbCaller.NewBlock()
	cm0 := fbCaller.InitMem()
	symNext := pkg.AddSymbol("example.com/frames.Next")
	callOuts, _ := cb0.AddCall(cm0, symNext, []goir.TypeID{frameT, boolT}, fbCaller.Param(0))
	cb0.Set(goir.Ret(callOuts[1].ID()))
	pkg.AddFunc(fbCaller)
	pkg.Freeze()

	cgu, err := lower.Run(pkg, nil, lower.Options{})
	if err != nil {
		t.Fatalf("lower.Run: %v", err)
	}
	if err := cgu.Verify(); err != nil {
		t.Fatalf("cgu.Verify: %v", err)
	}
	if err := cgu.VerifyAggregateLimit(lower.MaxScalarAggregateBytes); err != nil {
		t.Fatalf("cgu.VerifyAggregateLimit: %v", err)
	}

	nextFn := cgu.Func("example.com/frames.Next")
	if len(nextFn.Spec.Sig.Results) != 0 {
		t.Fatalf("sret Next must return void, got %v", nextFn.Spec.Sig.Results)
	}
	if len(nextFn.Spec.Sig.Params) != 2 || !nextFn.Spec.Sig.Params[0].IsSRet() || nextFn.Spec.Sig.Params[0].ByValSize != 88 {
		t.Fatalf("Next param[0] must be SRet(88), got %+v", nextFn.Spec.Sig.Params)
	}
	if !nextFn.Spec.Sig.Params[1].IsByVal() || nextFn.Spec.Sig.Params[1].ByValSize != 80 {
		t.Fatalf("Next param[1] must be ByVal(80), got %+v", nextFn.Spec.Sig.Params)
	}
	// Scalar bool result must be stored via OpStore (NOT OpMemmove with i1!).
	if countOp(nextFn, lir.OpStore) != 1 || countOp(nextFn, lir.OpMemmove) != 1 {
		t.Fatalf("Next expected 1 OpMemmove (Frame) + 1 OpStore (bool), got memmove=%d store=%d",
			countOp(nextFn, lir.OpMemmove), countOp(nextFn, lir.OpStore))
	}
	// Caller must load bool from sret buffer at offset 80 via OpLoad.
	callerFn := cgu.Func("example.com/frames.Caller")
	if countOp(callerFn, lir.OpLoad) != 1 {
		t.Fatalf("Caller expected 1 OpLoad for bool result from sret buffer, got %d", countOp(callerFn, lir.OpLoad))
	}
}

func TestLowerStringRuneVsByteConversions(t *testing.T) {
	pkg := goir.NewPackage("example.com/strconv", 8, 8)
	strT := pkg.AddBasicType(goir.TypeString)
	u8T := pkg.AddBasicType(goir.TypeUint8)
	i32T := pkg.AddBasicType(goir.TypeInt32)
	bytesT := pkg.AddSliceType(u8T)
	runesT := pkg.AddSliceType(i32T)

	sig := pkg.AddFuncType([]goir.TypeID{strT, runesT, bytesT}, []goir.TypeID{strT}, directive.CallConvGo, false)
	fb := pkg.NewFuncBuilder("example.com/strconv.ConvertAll", sig)
	b0 := fb.NewBlock()
	toRunes := b0.AddOp(goir.OpConvert, runesT, ssa.NoValue, 0, 0, runesT, fb.Param(0))
	fromRunes := b0.AddOp(goir.OpConvert, strT, ssa.NoValue, 0, 0, strT, toRunes.ID())
	toBytes := b0.AddOp(goir.OpConvert, bytesT, ssa.NoValue, 0, 0, bytesT, fromRunes.ID())
	fromBytes := b0.AddOp(goir.OpConvert, strT, ssa.NoValue, 0, 0, strT, toBytes.ID())
	_ = b0.AddOp(goir.OpConvert, strT, ssa.NoValue, 0, 0, strT, fb.Param(1))
	_ = b0.AddOp(goir.OpConvert, strT, ssa.NoValue, 0, 0, strT, fb.Param(2))
	b0.Set(goir.Ret(fromBytes.ID()))
	pkg.AddFunc(fb)
	pkg.Freeze()

	cgu, err := lower.Run(pkg, nil, lower.Options{})
	if err != nil {
		t.Fatalf("lower.Run: %v", err)
	}
	if err := cgu.Verify(); err != nil {
		t.Fatalf("cgu.Verify: %v", err)
	}
	fn := cgu.Func("example.com/strconv.ConvertAll")
	for sym, want := range map[string]int{
		"runtime.stringtoslicerune": 1,
		"runtime.slicerunetostring": 2,
		"runtime.stringtoslicebyte": 1,
		"runtime.slicebytetostring": 2,
	} {
		if got := countCallSym(fn, sym); got != want {
			t.Fatalf("expected %d call(s) to %s, got %d", want, sym, got)
		}
	}
}

func TestLowerIntShiftDivGuardsAndStringOrdering(t *testing.T) {
	pkg := goir.NewPackage("example.com/guards", 8, 8)
	i64T := pkg.AddBasicType(goir.TypeInt64)
	u64T := pkg.AddBasicType(goir.TypeUint64)
	u8T := pkg.AddBasicType(goir.TypeUint8)
	strT := pkg.AddBasicType(goir.TypeString)
	boolT := pkg.AddBasicType(goir.TypeBool)

	// Dynamic shifts (including mixed widths) + constant overshift + signed/unsigned div/rem.
	sig := pkg.AddFuncType([]goir.TypeID{i64T, i64T, u64T, u8T}, []goir.TypeID{i64T}, directive.CallConvGo, false)
	fb := pkg.NewFuncBuilder("example.com/guards.ShiftAndDiv", sig)
	b0 := fb.NewBlock()
	x, y, ux, sh8 := fb.Param(0), fb.Param(1), fb.Param(2), fb.Param(3)
	c99 := b0.AddConstInt(u8T, 99)
	s1 := b0.AddOp(goir.OpShl, i64T, ssa.NoValue, 0, 0, 0, x, sh8)       // dynamic shl (mixed width i64 << u8)
	s2 := b0.AddOp(goir.OpShr, i64T, ssa.NoValue, 0, 0, 0, s1.ID(), y)   // dynamic signed ashr
	s3 := b0.AddOp(goir.OpShr, u64T, ssa.NoValue, 0, 0, 0, ux, sh8)      // dynamic unsigned lshr
	s4 := b0.AddOp(goir.OpShr, i64T, ssa.NoValue, 0, 0, 0, x, c99.ID())  // constant signed overshift -> x >> 63
	s5 := b0.AddOp(goir.OpShl, u64T, ssa.NoValue, 0, 0, 0, ux, c99.ID()) // constant unsigned overshift -> 0
	d1 := b0.AddOp(goir.OpDiv, i64T, ssa.NoValue, 0, 0, 0, s2.ID(), y)   // signed div (zero + MinInt/-1 guards)
	r1 := b0.AddOp(goir.OpRem, i64T, ssa.NoValue, 0, 0, 0, s4.ID(), y)   // signed rem (zero + MinInt/-1 guards)
	ud := b0.AddOp(goir.OpDiv, u64T, ssa.NoValue, 0, 0, 0, s3.ID(), s5.ID())
	udI := b0.AddOp(goir.OpConvert, i64T, ssa.NoValue, 0, 0, i64T, ud.ID())
	sum1 := b0.AddOp(goir.OpAdd, i64T, ssa.NoValue, 0, 0, 0, d1.ID(), r1.ID())
	sum2 := b0.AddOp(goir.OpAdd, i64T, ssa.NoValue, 0, 0, 0, sum1.ID(), udI.ID())
	b0.Set(goir.Ret(sum2.ID()))
	pkg.AddFunc(fb)

	// String <, <=, >, >= via runtime.cmpstring.
	sigS := pkg.AddFuncType([]goir.TypeID{strT, strT}, []goir.TypeID{boolT}, directive.CallConvGo, false)
	fbS := pkg.NewFuncBuilder("example.com/guards.StrCmp", sigS)
	sb0 := fbS.NewBlock()
	lt := sb0.AddOp(goir.OpCmpLT, boolT, ssa.NoValue, 0, 0, 0, fbS.Param(0), fbS.Param(1))
	le := sb0.AddOp(goir.OpCmpLE, boolT, ssa.NoValue, 0, 0, 0, fbS.Param(0), fbS.Param(1))
	gt := sb0.AddOp(goir.OpCmpGT, boolT, ssa.NoValue, 0, 0, 0, fbS.Param(0), fbS.Param(1))
	ge := sb0.AddOp(goir.OpCmpGE, boolT, ssa.NoValue, 0, 0, 0, fbS.Param(0), fbS.Param(1))
	o1 := sb0.AddOp(goir.OpOr, boolT, ssa.NoValue, 0, 0, 0, lt.ID(), le.ID())
	o2 := sb0.AddOp(goir.OpOr, boolT, ssa.NoValue, 0, 0, 0, gt.ID(), ge.ID())
	o3 := sb0.AddOp(goir.OpOr, boolT, ssa.NoValue, 0, 0, 0, o1.ID(), o2.ID())
	sb0.Set(goir.Ret(o3.ID()))
	pkg.AddFunc(fbS)
	pkg.Freeze()

	cgu, err := lower.Run(pkg, nil, lower.Options{})
	if err != nil {
		t.Fatalf("lower.Run: %v", err)
	}
	if err := cgu.Verify(); err != nil {
		t.Fatalf("cgu.Verify: %v", err)
	}
	fn := cgu.Func("example.com/guards.ShiftAndDiv")
	if got := countCallSym(fn, "runtime.panicdivide"); got != 3 {
		t.Fatalf("expected 3 runtime.panicdivide guards (sdiv, srem, udiv), got %d", got)
	}
	if got := countCallSym(fn, "runtime.panicshift"); got != 1 {
		t.Fatalf("expected 1 runtime.panicshift guard (dynamic signed s2 := s1 >> y), got %d", got)
	}
	if countOp(fn, lir.OpSelect) < 5 {
		t.Fatalf("expected >= 5 OpSelect guards for dynamic shifts and signed MinInt/-1 div/rem, got %d", countOp(fn, lir.OpSelect))
	}

	fnS := cgu.Func("example.com/guards.StrCmp")
	if got := countCallSym(fnS, "runtime.cmpstring"); got != 4 {
		t.Fatalf("expected 4 runtime.cmpstring calls for <,<=,>,>=, got %d", got)
	}
}

func TestLowerNegativeSignedShiftPanics(t *testing.T) {
	pkg := goir.NewPackage("example.com/negshift", 8, 8)
	i64T := pkg.AddBasicType(goir.TypeInt64)
	i8T := pkg.AddBasicType(goir.TypeInt8)
	u8T := pkg.AddBasicType(goir.TypeUint8)
	voidSig := pkg.AddFuncType(nil, nil, directive.CallConvGo, false)
	pkg.NewFunc("example.com/negshift.onDefer", voidSig)
	symDefer := pkg.AddSymbol("example.com/negshift.onDefer")

	// 1. Dynamic signed shift (with defer -> BlockInvoke unwind) + constant negative signed shifts.
	sig := pkg.AddFuncType([]goir.TypeID{i64T, i8T}, []goir.TypeID{i64T}, directive.CallConvGo, false)
	fb := pkg.NewFuncBuilder("example.com/negshift.SignedShifts", sig)
	b0 := fb.NewBlock()
	m0 := fb.InitMem()
	x, s8 := fb.Param(0), fb.Param(1)
	_, m1 := b0.AddMemOp(goir.OpDeferPush, m0, 0, symDefer, 0, nil)
	cNeg1 := b0.AddConstInt(i8T, -1)
	cPos3 := b0.AddConstInt(i8T, 3)
	d1 := b0.AddOp(goir.OpShl, i64T, ssa.NoValue, 0, 0, 0, x, s8)
	d2 := b0.AddOp(goir.OpShr, i64T, ssa.NoValue, 0, 0, 0, d1.ID(), cNeg1.ID())
	d3 := b0.AddOp(goir.OpShl, i64T, ssa.NoValue, 0, 0, 0, d2.ID(), cPos3.ID())
	_, _ = b0.AddMemOp(goir.OpDeferRun, m1.ID(), 0, 0, 0, nil)
	b0.Set(goir.Ret(d3.ID()))
	pkg.AddFunc(fb)

	// 2. Unsigned shifts (dynamic + constant) must NEVER emit runtime.panicshift.
	sigU := pkg.AddFuncType([]goir.TypeID{i64T, u8T}, []goir.TypeID{i64T}, directive.CallConvGo, false)
	fbU := pkg.NewFuncBuilder("example.com/negshift.UnsignedShifts", sigU)
	ub0 := fbU.NewBlock()
	uConst := ub0.AddConstInt(u8T, 255)
	u1 := ub0.AddOp(goir.OpShl, i64T, ssa.NoValue, 0, 0, 0, fbU.Param(0), fbU.Param(1))
	u2 := ub0.AddOp(goir.OpShr, i64T, ssa.NoValue, 0, 0, 0, u1.ID(), uConst.ID())
	ub0.Set(goir.Ret(u2.ID()))
	pkg.AddFunc(fbU)
	pkg.Freeze()

	cgu, err := lower.Run(pkg, nil, lower.Options{GCCaps: gc.ProfilePrecise.Caps()})
	if err != nil {
		t.Fatalf("lower.Run: %v", err)
	}
	if err := cgu.Verify(); err != nil {
		t.Fatalf("cgu.Verify: %v", err)
	}

	fnS := cgu.Func("example.com/negshift.SignedShifts")
	if got := countCallSym(fnS, "runtime.panicshift"); got != 2 {
		t.Fatalf("expected 2 runtime.panicshift calls (dynamic s8 + const -1; const +3 skipped), got %d", got)
	}
	if err := verifyLIRShadowFrameBalance(fnS, nil); err != nil {
		t.Fatalf("SignedShifts shadow balance failed: %v", err)
	}
	// Verify both panicshift calls inside defer-bearing function are BlockInvoke.
	panicInvokes := 0
	for bi := range fnS.NumBlocks() {
		b := fnS.Block(ssa.BlockID(bi))
		if b.Kind() == lir.BlockInvoke && b.NumControls() == 1 && fnS.Value(b.Control(0)).AuxSym == "runtime.panicshift" {
			panicInvokes++
		}
	}
	if panicInvokes != 2 {
		t.Fatalf("expected both runtime.panicshift calls in defer function to use BlockInvoke, got %d", panicInvokes)
	}

	fnU := cgu.Func("example.com/negshift.UnsignedShifts")
	if got := countCallSym(fnU, "runtime.panicshift"); got != 0 {
		t.Fatalf("unsigned shifts must never emit runtime.panicshift, got %d", got)
	}
}

func TestLowerWasmImportExportAndLLVMIntrinsicMemTuple(t *testing.T) {
	spec, err := target.Resolve("wasip1", "wasm", "")
	if err != nil {
		t.Fatalf("target.Resolve(wasip1/wasm): %v", err)
	}
	pkg := goir.NewPackage("example.com/wmod", 8, 4)
	i32T := pkg.AddBasicType(goir.TypeInt32)

	// Explicit //go:wasmimport provenance (including dotted module name).
	impSig := pkg.AddFuncType([]goir.TypeID{i32T}, []goir.TypeID{i32T}, directive.CallConvGo, false)
	impFB := pkg.NewFuncBuilder("my.dotted.mod.host_log", impSig)
	impFB.SetWasmImport("my.dotted.mod", "host_log")
	pkg.AddFunc(impFB)

	// Bodyless //go:linkname without wasm provenance must NOT become a wasm import.
	pkg.NewFunc("syscall.fd_fdstat_get_type", impSig)

	// Defined //go:wasmexport function calling an OpLLVMIntrinsic returning (i32, mem).
	expSig := pkg.AddFuncType([]goir.TypeID{i32T}, []goir.TypeID{i32T}, directive.CallConvGo, false)
	fb := pkg.NewFuncBuilder("ExportedGrow", expSig)
	fb.AddPolicy(goir.PolicyExported)
	fb.SetWasmExport("ExportedGrow")
	b0 := fb.NewBlock()
	m0 := fb.InitMem()
	cZero := b0.AddConstInt(i32T, 0)
	symGrow := pkg.AddSymbol("llvm.wasm.memory.grow.i32")
	growRes, m1 := b0.AddMemOp(goir.OpLLVMIntrinsic, m0, 0, symGrow, 0, []goir.TypeID{i32T}, cZero.ID(), fb.Param(0))
	symTrap := pkg.AddSymbol("llvm.wasm.memory.size.i32")
	_, _ = b0.AddMemOp(goir.OpLLVMIntrinsic, m1.ID(), 0, symTrap, 0, nil, cZero.ID())
	b0.Set(goir.Ret(growRes[0].ID()))
	pkg.AddFunc(fb)
	pkg.Freeze()

	cgu, err := lower.Run(pkg, nil, lower.Options{Target: spec})
	if err != nil {
		t.Fatalf("lower.Run(wasm): %v", err)
	}
	if err := cgu.Verify(); err != nil {
		t.Fatalf("cgu.Verify(wasm): %v", err)
	}

	impFn := cgu.Func("my.dotted.mod.host_log")
	if impFn == nil || impFn.Spec.Platform.WasmImportMod != "my.dotted.mod" || impFn.Spec.Platform.WasmImportName != "host_log" {
		t.Fatalf("unexpected Wasm import attrs: %+v", impFn.Spec.Platform)
	}
	linkFn := cgu.Func("syscall.fd_fdstat_get_type")
	if linkFn == nil || linkFn.Spec.Platform.WasmImportMod != "" || linkFn.Spec.Platform.WasmImportName != "" {
		t.Fatalf("bodyless //go:linkname must not become a Wasm import: %+v", linkFn.Spec.Platform)
	}
	expFn := cgu.Func("ExportedGrow")
	if expFn == nil || expFn.Spec.Platform.WasmExportName != "ExportedGrow" {
		t.Fatalf("unexpected Wasm export attr: %+v", expFn.Spec.Platform)
	}
	if countOp(expFn, lir.OpLLVMIntrinsic) != 2 {
		t.Fatalf("expected 2 OpLLVMIntrinsic ops with TypeMem stripped, got %d", countOp(expFn, lir.OpLLVMIntrinsic))
	}

	// End-to-end provenance check from Go source through types.Check -> goir.BuildPackage -> lower.Run.
	src := `package wend

import _ "unsafe"

//go:wasmimport acme.host.v1 host_log
func hostLog(x int32) int32

//go:linkname fdStat syscall.fd_fdstat_get_type
func fdStat(fd int32) int32

//export c_callback
func CCallback(x int32) int32 {
	return x + 1
}

//go:wasmexport exported_entry
func Entry(x int32) int32 {
	return hostLog(x) + fdStat(x) + CCallback(x)
}
`
	srcPkg := buildGoIRFromSource(t, "example.com/wend", src, spec, directive.ScopeRuntime)
	srcCGU, err := lower.Run(srcPkg, nil, lower.Options{Target: spec})
	if err != nil {
		t.Fatalf("lower.Run(src wasm): %v", err)
	}
	if err := srcCGU.Verify(); err != nil {
		t.Fatalf("srcCGU.Verify(wasm): %v", err)
	}
	if f := srcCGU.Func("acme.host.v1.host_log"); f == nil || f.Spec.Platform.WasmImportMod != "acme.host.v1" || f.Spec.Platform.WasmImportName != "host_log" {
		t.Fatalf("dotted //go:wasmimport lost module/name provenance: %+v", f)
	}
	if f := srcCGU.Func("syscall.fd_fdstat_get_type"); f == nil || f.Spec.Platform.WasmImportMod != "" || f.Spec.Platform.WasmImportName != "" {
		t.Fatalf("bodyless //go:linkname syscall.fd_fdstat_get_type was wrongly turned into wasm import: %+v", f.Spec.Platform)
	}
	if f := srcCGU.Func("c_callback"); f == nil || f.Spec.Platform.WasmExportName != "" {
		t.Fatalf("//export C callback must not receive wasm-export-name: %+v", f.Spec.Platform)
	}
	if f := srcCGU.Func("exported_entry"); f == nil || f.Spec.Platform.WasmExportName != "exported_entry" {
		t.Fatalf("//go:wasmexport missing wasm-export-name: %+v", f.Spec.Platform)
	}
}
