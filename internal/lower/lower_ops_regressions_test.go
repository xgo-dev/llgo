package lower_test

import (
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/backend/llvm"
	"github.com/xgo-dev/llgo/internal/coro"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower"
	"github.com/xgo-dev/llgo/internal/opt/escape"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/internal/ssa"
	"github.com/xgo-dev/llgo/target"
)

func TestLowerAtomicRMWPacking(t *testing.T) {
	pkg := goir.NewPackage("example.com/atomicp0", 8, 8)
	i64T := pkg.AddBasicType(goir.TypeInt64)
	ptrI64 := pkg.AddPointerType(i64T)
	sig := pkg.AddFuncType([]goir.TypeID{ptrI64, i64T}, []goir.TypeID{i64T}, directive.CallConvGo, false)
	_ = pkg.AddSymbol("add") // Reserve SymID(0) to ensure auxSym==0 does not read SymID(0).
	symSub := pkg.AddSymbol("sub")

	fb := pkg.NewFuncBuilder("example.com/atomicp0.RMW", sig)
	b0, p, d := fb.NewBlock(), fb.Param(0), fb.Param(1)
	r1, m1 := b0.AddMemOp(goir.OpAtomic, fb.InitMem(), lir.PackAtomicRMW(lir.RMWAdd, lir.OrderAcqRel), 0, 0, []goir.TypeID{i64T}, p, d)
	r2, m2 := b0.AddMemOp(goir.OpAtomic, m1.ID(), lir.AtomicSeqCst, symSub, 0, []goir.TypeID{i64T}, p, r1[0].ID())
	r3, m3 := b0.AddMemOp(goir.OpAtomic, m2.ID(), lir.AtomicAcqRel, 0, 0, []goir.TypeID{i64T}, p, r2[0].ID())
	r4, m4 := b0.AddMemOp(goir.OpAtomic, m3.ID(), lir.PackAtomicRMW(lir.RMWAdd, lir.OrderUnordered), 0, 0, []goir.TypeID{i64T}, p, r3[0].ID())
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
			if v := fn.Value(b.ValueID(vi)); v.Op == lir.OpAtomicRMW {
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
			t.Fatalf("OpAtomicRMW[%d] = %v, want %v", i, got[i], want[i])
		}
	}
}

func TestLowerDirectCallFlagAndIndirectCallConv(t *testing.T) {
	pkg := goir.NewPackage("example.com/icall", 8, 8)
	i32T := pkg.AddBasicType(goir.TypeInt32)
	goFnT := pkg.AddFuncType([]goir.TypeID{i32T}, []goir.TypeID{i32T}, directive.CallConvGo, false)
	stdFnT := pkg.AddFuncType([]goir.TypeID{i32T}, []goir.TypeID{i32T}, directive.CallConvStdcall, false)
	cFnT := pkg.AddFuncType([]goir.TypeID{i32T}, []goir.TypeID{i32T}, directive.CallConvCdecl, false)

	addInd := func(name string, fnT goir.TypeID, direct bool) {
		fb := pkg.NewFuncBuilder(name, pkg.AddFuncType([]goir.TypeID{fnT, i32T}, []goir.TypeID{i32T}, directive.CallConvGo, false))
		b := fb.NewBlock()
		res, _ := b.AddMemOp(goir.OpCallIndirect, fb.InitMem(), 0, 0, 0, []goir.TypeID{i32T}, fb.Param(0), fb.Param(1))
		if direct {
			res[0].Arg(0).AddFlags(goir.FlagDirectCall)
		}
		b.Set(goir.Ret(res[0].ID()))
		pkg.AddFunc(fb)
	}
	addInd("example.com/icall.DirectResume", goFnT, true)
	addInd("example.com/icall.IndirectStdcall", stdFnT, false)
	addInd("example.com/icall.IndirectCdecl", cFnT, false)
	addInd("example.com/icall.ClosureCall", goFnT, false)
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
		t.Fatal("FlagDirectCall must skip setClosureCtx and *funcval load")
	}

	stdFn := cgu.Func("example.com/icall.IndirectStdcall")
	if countCallSym(stdFn, "runtime.setClosureCtx") != 0 {
		t.Fatal("native stdcall indirect must skip setClosureCtx")
	}
	var foundStd, foundInCSince bool
	var stdP0 ssa.ValueID
	for bi := range stdFn.NumBlocks() {
		b := stdFn.Block(ssa.BlockID(bi))
		for vi := range b.NumValues() {
			v := stdFn.Value(b.ValueID(vi))
			if v.Op == lir.OpParam && v.AuxInt == 0 {
				stdP0 = v.ID
			}
			if v.Op == lir.OpLoad && v.NumArgs() > 0 && v.Arg(0).ID == stdP0 {
				t.Fatal("native stdcall indirect must not dereference *funcval")
			}
			if v.Op == lir.OpAtomicStore && v.AuxSym == "inCSince" {
				foundInCSince = true
			}
			if v.Op == lir.OpCallIndirect {
				cs, ok := stdFn.CallSig(v.ID)
				if v.Arg(0).ID != stdP0 || lir.CallConv(v.AuxInt) != lir.CCStdcall || !ok || cs.CallConv != lir.CCStdcall {
					t.Fatalf("unexpected stdcall OpCallIndirect: aux=%d cs=%+v", v.AuxInt, cs)
				}
				foundStd = true
			}
		}
	}
	if !foundStd || !foundInCSince {
		t.Fatalf("stdcall indirect missing OpCallIndirect (%v) or inCSince (%v)", foundStd, foundInCSince)
	}

	cFn := cgu.Func("example.com/icall.IndirectCdecl")
	if countCallSym(cFn, "runtime.setClosureCtx") != 0 {
		t.Fatal("native cdecl indirect must skip setClosureCtx")
	}
	foundC := false
	for bi := range cFn.NumBlocks() {
		b := cFn.Block(ssa.BlockID(bi))
		for vi := range b.NumValues() {
			if v := cFn.Value(b.ValueID(vi)); v.Op == lir.OpCallIndirect && lir.CallConv(v.AuxInt) == lir.CCC {
				foundC = true
			}
		}
	}
	if !foundC {
		t.Fatal("missing OpCallIndirect with CCC")
	}

	cloFn := cgu.Func("example.com/icall.ClosureCall")
	if countCallSym(cloFn, "runtime.setClosureCtx") != 1 || countOp(cloFn, lir.OpLoad) != 1 {
		t.Fatal("Go closure call must emit 1 setClosureCtx and 1 *funcval load")
	}
}

func TestLowerMultiReturnSRetWithScalarBool(t *testing.T) {
	pkg := goir.NewPackage("example.com/frames", 8, 8)
	i64T, boolT := pkg.AddBasicType(goir.TypeInt64), pkg.AddBasicType(goir.TypeBool)
	frameT := pkg.AddArrayType(i64T, 10) // 80B > 64B

	fbNext := pkg.NewFuncBuilder("example.com/frames.Next", pkg.AddFuncType([]goir.TypeID{frameT}, []goir.TypeID{frameT, boolT}, directive.CallConvGo, false))
	nb0 := fbNext.NewBlock()
	nb0.Set(goir.Ret(fbNext.Param(0), nb0.AddConstInt(boolT, 1).ID()))
	pkg.AddFunc(fbNext)

	fbCaller := pkg.NewFuncBuilder("example.com/frames.Caller", pkg.AddFuncType([]goir.TypeID{frameT}, []goir.TypeID{boolT}, directive.CallConvGo, false))
	cb0 := fbCaller.NewBlock()
	outs, _ := cb0.AddCall(fbCaller.InitMem(), pkg.AddSymbol("example.com/frames.Next"), []goir.TypeID{frameT, boolT}, fbCaller.Param(0))
	cb0.Set(goir.Ret(outs[1].ID()))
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
		t.Fatalf("VerifyAggregateLimit: %v", err)
	}
	nextFn := cgu.Func("example.com/frames.Next")
	if len(nextFn.Spec.Sig.Results) != 0 || !nextFn.Spec.Sig.Params[0].IsSRet() || nextFn.Spec.Sig.Params[0].ByValSize != 88 ||
		!nextFn.Spec.Sig.Params[1].IsByVal() || nextFn.Spec.Sig.Params[1].ByValSize != 80 {
		t.Fatalf("unexpected Next SRet/ByVal signature: %+v", nextFn.Spec.Sig)
	}
	if countOp(nextFn, lir.OpStore) != 1 || countOp(nextFn, lir.OpMemmove) != 1 || countOp(cgu.Func("example.com/frames.Caller"), lir.OpLoad) != 1 {
		t.Fatal("unexpected SRet scalar bool store/memmove/load counts")
	}
}

func TestLowerStringConvShiftDivGuardsAndFloatNE(t *testing.T) {
	pkg := goir.NewPackage("example.com/ops", 8, 8)
	strT, boolT := pkg.AddBasicType(goir.TypeString), pkg.AddBasicType(goir.TypeBool)
	i64T, u64T := pkg.AddBasicType(goir.TypeInt64), pkg.AddBasicType(goir.TypeUint64)
	i32T, u8T := pkg.AddBasicType(goir.TypeInt32), pkg.AddBasicType(goir.TypeUint8)
	f64T, f32T := pkg.AddBasicType(goir.TypeFloat64), pkg.AddBasicType(goir.TypeFloat32)
	bytesT, runesT := pkg.AddSliceType(u8T), pkg.AddSliceType(i32T)

	// 1. String <-> []rune / []byte conversions + string ordering.
	fbStr := pkg.NewFuncBuilder("example.com/ops.Strings", pkg.AddFuncType([]goir.TypeID{strT, strT}, []goir.TypeID{boolT}, directive.CallConvGo, false))
	sb := fbStr.NewBlock()
	s0 := sb.AddOp(goir.OpConvert, strT, ssa.NoValue, 0, 0, strT, sb.AddOp(goir.OpConvert, runesT, ssa.NoValue, 0, 0, runesT, fbStr.Param(0)).ID())
	s1 := sb.AddOp(goir.OpConvert, strT, ssa.NoValue, 0, 0, strT, sb.AddOp(goir.OpConvert, bytesT, ssa.NoValue, 0, 0, bytesT, s0.ID()).ID())
	lt := sb.AddOp(goir.OpCmpLT, boolT, ssa.NoValue, 0, 0, 0, s1.ID(), fbStr.Param(1))
	ge := sb.AddOp(goir.OpCmpGE, boolT, ssa.NoValue, 0, 0, 0, s1.ID(), fbStr.Param(1))
	sb.Set(goir.Ret(sb.AddOp(goir.OpOr, boolT, ssa.NoValue, 0, 0, 0, lt.ID(), ge.ID()).ID()))
	pkg.AddFunc(fbStr)

	// 2. Signed/unsigned shift & div/rem guards.
	fbSh := pkg.NewFuncBuilder("example.com/ops.ShiftDiv", pkg.AddFuncType([]goir.TypeID{i64T, i64T, u64T, u8T}, []goir.TypeID{i64T}, directive.CallConvGo, false))
	b := fbSh.NewBlock()
	x, y, ux, sh8 := fbSh.Param(0), fbSh.Param(1), fbSh.Param(2), fbSh.Param(3)
	sA := b.AddOp(goir.OpShl, i64T, ssa.NoValue, 0, 0, 0, x, sh8)
	sB := b.AddOp(goir.OpShr, i64T, ssa.NoValue, 0, 0, 0, sA.ID(), y)
	sC := b.AddOp(goir.OpShr, u64T, ssa.NoValue, 0, 0, 0, ux, sh8)
	d1 := b.AddOp(goir.OpDiv, i64T, ssa.NoValue, 0, 0, 0, sB.ID(), y)
	r1 := b.AddOp(goir.OpRem, i64T, ssa.NoValue, 0, 0, 0, sA.ID(), y)
	ud := b.AddOp(goir.OpConvert, i64T, ssa.NoValue, 0, 0, i64T, b.AddOp(goir.OpDiv, u64T, ssa.NoValue, 0, 0, 0, sC.ID(), ux).ID())
	b.Set(goir.Ret(b.AddOp(goir.OpAdd, i64T, ssa.NoValue, 0, 0, 0, b.AddOp(goir.OpAdd, i64T, ssa.NoValue, 0, 0, 0, d1.ID(), r1.ID()).ID(), ud.ID()).ID()))
	pkg.AddFunc(fbSh)

	// 3. Unsigned shifts never emit panicshift; float != lowers to FCmpUNE.
	fbU := pkg.NewFuncBuilder("example.com/ops.UnsignedAndFloatNE", pkg.AddFuncType([]goir.TypeID{u64T, u8T, f64T, f32T}, []goir.TypeID{boolT}, directive.CallConvGo, false))
	ub := fbU.NewBlock()
	_ = ub.AddOp(goir.OpShl, u64T, ssa.NoValue, 0, 0, 0, fbU.Param(0), fbU.Param(1))
	ne64 := ub.AddOp(goir.OpCmpNE, boolT, ssa.NoValue, 0, 0, 0, fbU.Param(2), fbU.Param(2))
	ne32 := ub.AddOp(goir.OpCmpNE, boolT, ssa.NoValue, 0, 0, 0, fbU.Param(3), fbU.Param(3))
	ub.Set(goir.Ret(ub.AddOp(goir.OpOr, boolT, ssa.NoValue, 0, 0, 0, ne64.ID(), ne32.ID()).ID()))
	pkg.AddFunc(fbU)
	pkg.Freeze()

	cgu, err := lower.Run(pkg, nil, lower.Options{})
	if err != nil {
		t.Fatalf("lower.Run: %v", err)
	}
	if err := cgu.Verify(); err != nil {
		t.Fatalf("cgu.Verify: %v", err)
	}
	fnStr := cgu.Func("example.com/ops.Strings")
	for sym, want := range map[string]int{
		"runtime.stringtoslicerune": 1, "runtime.slicerunetostring": 1,
		"runtime.stringtoslicebyte": 1, "runtime.slicebytetostring": 1, "runtime.cmpstring": 2,
	} {
		if countCallSym(fnStr, sym) != want {
			t.Fatalf("%s count = %d, want %d", sym, countCallSym(fnStr, sym), want)
		}
	}
	fnSh := cgu.Func("example.com/ops.ShiftDiv")
	if countCallSym(fnSh, "runtime.panicdivide") != 3 || countCallSym(fnSh, "runtime.panicshift") != 1 || countOp(fnSh, lir.OpSelect) < 5 {
		t.Fatalf("ShiftDiv unexpected guards: div=%d shift=%d select=%d",
			countCallSym(fnSh, "runtime.panicdivide"), countCallSym(fnSh, "runtime.panicshift"), countOp(fnSh, lir.OpSelect))
	}
	fnU := cgu.Func("example.com/ops.UnsignedAndFloatNE")
	if countCallSym(fnU, "runtime.panicshift") != 0 {
		t.Fatal("unsigned shift must not emit panicshift")
	}
	uneCount := 0
	for bi := range fnU.NumBlocks() {
		blk := fnU.Block(ssa.BlockID(bi))
		for vi := range blk.NumValues() {
			if v := fnU.Value(blk.ValueID(vi)); v.Op == lir.OpFCmp {
				if v.AuxInt != lir.FCmpUNE {
					t.Fatalf("float != predicate = %d, want FCmpUNE", v.AuxInt)
				}
				uneCount++
			}
		}
	}
	if uneCount != 2 {
		t.Fatalf("expected 2 FCmpUNE, got %d", uneCount)
	}
}

func TestLowerWasmImportExportAndLLVMIntrinsicMemTuple(t *testing.T) {
	spec, err := target.Resolve("wasip1", "wasm", "")
	if err != nil {
		t.Fatalf("target.Resolve: %v", err)
	}
	pkg := goir.NewPackage("example.com/wmod", 8, 4)
	i32T := pkg.AddBasicType(goir.TypeInt32)
	impSig := pkg.AddFuncType([]goir.TypeID{i32T}, []goir.TypeID{i32T}, directive.CallConvGo, false)
	impFB := pkg.NewFuncBuilder("my.dotted.mod.host_log", impSig)
	impFB.SetWasmImport("my.dotted.mod", "host_log")
	pkg.AddFunc(impFB)
	pkg.NewFunc("syscall.fd_fdstat_get_type", impSig)

	fb := pkg.NewFuncBuilder("ExportedGrow", impSig)
	fb.AddPolicy(goir.PolicyExported)
	fb.SetWasmExport("ExportedGrow")
	b0 := fb.NewBlock()
	cZero := b0.AddConstInt(i32T, 0)
	growRes, m1 := b0.AddMemOp(goir.OpLLVMIntrinsic, fb.InitMem(), 0, pkg.AddSymbol("llvm.wasm.memory.grow.i32"), 0, []goir.TypeID{i32T}, cZero.ID(), fb.Param(0))
	_, _ = b0.AddMemOp(goir.OpLLVMIntrinsic, m1.ID(), 0, pkg.AddSymbol("llvm.wasm.memory.size.i32"), 0, nil, cZero.ID())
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
	if f := cgu.Func("my.dotted.mod.host_log"); f == nil || f.Spec.Platform.WasmImportMod != "my.dotted.mod" || f.Spec.Platform.WasmImportName != "host_log" {
		t.Fatalf("unexpected Wasm import attrs: %+v", f)
	}
	if f := cgu.Func("syscall.fd_fdstat_get_type"); f == nil || f.Spec.Platform.WasmImportMod != "" || f.Spec.Platform.WasmImportName != "" {
		t.Fatalf("bodyless //go:linkname wrongly marked as Wasm import: %+v", f)
	}
	if f := cgu.Func("ExportedGrow"); f == nil || f.Spec.Platform.WasmExportName != "ExportedGrow" || countOp(f, lir.OpLLVMIntrinsic) != 2 {
		t.Fatalf("unexpected ExportedGrow attrs/intrinsics: %+v", f)
	}

	// End-to-end provenance check through types.Check -> goir.BuildPackage -> lower.Run.
	src := `package wend

import _ "unsafe"

//go:wasmimport acme.host.v1 host_log
func hostLog(x int32) int32

//go:linkname fdStat syscall.fd_fdstat_get_type
func fdStat(fd int32) int32

//export c_callback
func CCallback(x int32) int32 { return x + 1 }

//go:wasmexport exported_entry
func Entry(x int32) int32 { return hostLog(x) + fdStat(x) + CCallback(x) }
`
	srcCGU, err := lower.Run(buildGoIRFromSource(t, "example.com/wend", src, spec, directive.ScopeRuntime), nil, lower.Options{Target: spec})
	if err != nil {
		t.Fatalf("lower.Run(src wasm): %v", err)
	}
	if f := srcCGU.Func("acme.host.v1.host_log"); f == nil || f.Spec.Platform.WasmImportMod != "acme.host.v1" || f.Spec.Platform.WasmImportName != "host_log" {
		t.Fatalf("dotted //go:wasmimport lost provenance: %+v", f)
	}
	if f := srcCGU.Func("syscall.fd_fdstat_get_type"); f == nil || f.Spec.Platform.WasmImportMod != "" {
		t.Fatalf("//go:linkname wrongly marked as wasm import: %+v", f)
	}
	if f := srcCGU.Func("c_callback"); f == nil || f.Spec.Platform.WasmExportName != "" {
		t.Fatalf("//export must not receive wasm-export-name: %+v", f)
	}
	if f := srcCGU.Func("exported_entry"); f == nil || f.Spec.Platform.WasmExportName != "exported_entry" {
		t.Fatalf("//go:wasmexport missing wasm-export-name: %+v", f)
	}
}

func TestLowerClearSliceAndUnsafeSliceStringChecks(t *testing.T) {
	spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatal(err)
	}
	src := `package clearsl
import "unsafe"
func ClearUint32(s []uint32) { clear(s) }
func ClearStrings(s []string) { clear(s) }
func ClearZero(s []struct{}) { clear(s) }
func StrSigned(p *byte, n int) string { return unsafe.String(p, n) }
func SliceI64(p *int64, n uint32) []int64 { return unsafe.Slice(p, n) }
func SliceZero(p *struct{}, n int) []struct{} { return unsafe.Slice(p, n) }
`
	cgu, err := lower.Run(buildMapPkg(t, spec, "example.com/clearsl", src), nil, lower.Options{Target: spec, GCCaps: gc.ProfilePrecise.Caps()})
	if err != nil {
		t.Fatalf("lower.Run: %v", err)
	}
	if err := cgu.Verify(); err != nil {
		t.Fatalf("cgu.Verify: %v", err)
	}
	if fn := cgu.Func("example.com/clearsl.ClearUint32"); countOp(fn, lir.OpMemset) != 1 || countCallSym(fn, "runtime.gcWriteBarrierRange") != 0 {
		t.Fatal("ClearUint32 expected 1 OpMemset and 0 WB")
	}
	fnStr := cgu.Func("example.com/clearsl.ClearStrings")
	if countOp(fnStr, lir.OpMemset) != 1 || countCallSym(fnStr, "runtime.gcWriteBarrierRange") != 1 {
		t.Fatal("ClearStrings expected 1 OpMemset and 1 gcWriteBarrierRange")
	}
	orderedWB := false
	for bi := range fnStr.NumBlocks() {
		b := fnStr.Block(ssa.BlockID(bi))
		wbPos, msPos := -1, -1
		for vi := range b.NumValues() {
			v := fnStr.Value(b.ValueID(vi))
			if v.Op == lir.OpCall && v.AuxSym == "runtime.gcWriteBarrierRange" {
				wbPos = vi
			}
			if v.Op == lir.OpMemset {
				msPos = vi
			}
		}
		if wbPos >= 0 && msPos > wbPos {
			orderedWB = true
		}
	}
	if !orderedWB {
		t.Fatal("ClearStrings must emit gcWriteBarrierRange strictly before OpMemset")
	}
	if countOp(cgu.Func("example.com/clearsl.ClearZero"), lir.OpMemset) != 0 {
		t.Fatal("ClearZero must emit 0 OpMemset")
	}
	for _, want := range []struct {
		sym, pLen, pNil string
		wantUDiv        bool
	}{
		{"example.com/clearsl.StrSigned", "runtime.panicunsafestringlen", "runtime.panicunsafestringnilptr", false},
		{"example.com/clearsl.SliceI64", "runtime.panicunsafeslicelen", "runtime.panicunsafeslicenilptr", true},
		{"example.com/clearsl.SliceZero", "runtime.panicunsafeslicelen", "runtime.panicunsafeslicenilptr", false},
	} {
		fn := cgu.Func(want.sym)
		if countCallSym(fn, want.pLen) == 0 || countCallSym(fn, want.pNil) == 0 || (countOp(fn, lir.OpUDiv) > 0) != want.wantUDiv {
			t.Fatalf("%s unexpected unsafe.String/Slice checks", want.sym)
		}
	}
	if _, err := llvm.EmitIR(cgu, backend.Options{Target: spec}); err != nil {
		t.Fatalf("llvm.EmitIR: %v", err)
	}
}

func TestLowerMapRangeCrossSuspendUsesHeapIter(t *testing.T) {
	src := `package mapcoro
func RangeSuspend(m map[int]int, ch <-chan int) int {
	sum := 0
	for k, v := range m { sum += k + v + <-ch }
	return sum
}
func RangeNoSuspend(m map[int]int) int {
	sum := 0
	for k, v := range m { sum += k + v }
	return sum
}
`
	for _, tc := range []struct {
		goos, goarch string
		wantFlagOff  int64
	}{
		{"linux", "amd64", 96},
		{"linux", "386", 64},
	} {
		spec, err := target.Resolve(tc.goos, tc.goarch, "")
		if err != nil {
			t.Fatal(err)
		}
		pkg := buildMapPkg(t, spec, "example.com/mapcoro", src)
		facts := ipa.Analyze([]*goir.RawSummary{pkg.Summary()}, ipa.PlanOptions{EntryID: "example.com/mapcoro"})
		work := pkg.Derive()
		if err := escape.Run(work, facts, escape.Options{}); err != nil {
			t.Fatal(err)
		}
		if err := coro.LowerInto(work, facts, coro.Options{Mode: coro.ModeStackless}); err != nil {
			t.Fatal(err)
		}
		if err := work.VerifyAndFreeze(); err != nil {
			t.Fatal(err)
		}
		cgu, err := lower.Run(work, facts, lower.Options{Target: spec, GCCaps: gc.ProfilePrecise.Caps()})
		if err != nil {
			t.Fatalf("lower.Run: %v", err)
		}
		fnSusp := cgu.Func("example.com/mapcoro.RangeSuspend")
		inits := findCallsBySym(fnSusp, "runtime.mapiterinit")
		if tc.goarch == "amd64" {
			if len(inits) != 1 || countCallSym(fnSusp, "runtime.dstackPush") != 1 || countCallSym(fnSusp, "runtime.gcAlloc") != 0 {
				t.Fatalf("%s/%s RangeSuspend should allocate maps.Iter via dstackPush with 0 gcAlloc", tc.goos, tc.goarch)
			}
		} else {
			if len(inits) != 1 || fnSusp.Value(inits[0].ArgID(2)).AuxSym != "runtime.gcAlloc" {
				t.Fatalf("%s/%s RangeSuspend must heap-allocate maps.Iter via gcAlloc on 32-bit", tc.goos, tc.goarch)
			}
		}
		fnRes := cgu.Func("example.com/mapcoro.RangeSuspend$resume")
		foundOff := false
		for bi := range fnRes.NumBlocks() {
			b := fnRes.Block(ssa.BlockID(bi))
			for vi := range b.NumValues() {
				if v := fnRes.Value(b.ValueID(vi)); v.Op == lir.OpFieldPtr && v.AuxSym == "iter.started" && v.AuxInt == tc.wantFlagOff {
					foundOff = true
				}
			}
		}
		if !foundOff {
			t.Fatalf("%s/%s RangeSuspend$resume missing iter.started offset %d", tc.goos, tc.goarch, tc.wantFlagOff)
		}
		fnNoSusp := cgu.Func("example.com/mapcoro.RangeNoSuspend")
		nsInits := findCallsBySym(fnNoSusp, "runtime.mapiterinit")
		if countCallSym(fnNoSusp, "runtime.gcAlloc") != 0 || len(nsInits) != 1 || fnNoSusp.Value(nsInits[0].ArgID(2)).Op != lir.OpStackAlloc {
			t.Fatalf("%s/%s RangeNoSuspend must keep maps.Iter on stack", tc.goos, tc.goarch)
		}
	}
}

func TestLowerOversizedHeapTempDeferNilAndIfaceNilCheck(t *testing.T) {
	pkg := goir.NewPackage("example.com/bigtemp", 8, 8)
	i64, u8, boolT := pkg.AddBasicType(goir.TypeInt64), pkg.AddBasicType(goir.TypeUint8), pkg.AddBasicType(goir.TypeBool)
	ptrI64, sliceU8 := pkg.AddPointerType(i64), pkg.AddSliceType(u8)
	fnT := pkg.AddFuncType(nil, nil, directive.CallConvGo, false)
	bigArrT := pkg.AddArrayType(u8, 128<<10)
	bigPtrT := pkg.AddPointerType(bigArrT)
	bigStructT := pkg.AddStructType("example.com/bigtemp.BigPtr", []goir.FieldDesc{
		{Name: "P", PkgPath: "example.com/bigtemp", TypeID: ptrI64},
		{Name: "Pad", PkgPath: "example.com/bigtemp", TypeID: bigArrT},
	})
	anyT := pkg.AddInterfaceType("", nil)
	ifaceT := pkg.AddInterfaceType("example.com/bigtemp.I", []goir.MethodDesc{{Name: "M", SigID: fnT}})
	bigChT, bigMapT := pkg.AddChanType(bigArrT, 3), pkg.AddMapType(bigArrT, bigStructT)

	pkg.AddFunc(pkg.NewFuncBuilder("example.com/bigtemp.RetBig", pkg.AddFuncType(nil, []goir.TypeID{bigArrT, ptrI64}, directive.CallConvGo, false)))
	pkg.AddFunc(pkg.NewFuncBuilder("example.com/bigtemp.ConsumeBig", pkg.AddFuncType([]goir.TypeID{bigStructT}, nil, directive.CallConvGo, false)))

	// 1. DeferNilFunc: deferred nil-able func value must emit BlockInvoke runtime.checkNil.
	dfb := pkg.NewFuncBuilder("example.com/bigtemp.DeferNilFunc", pkg.AddFuncType([]goir.TypeID{fnT}, nil, directive.CallConvGo, false))
	db0 := dfb.NewBlock()
	_, dm1 := db0.AddMemOp(goir.OpDeferPush, dfb.InitMem(), 0, pkg.AddSymbol(""), 0, nil, dfb.Param(0))
	_, _ = db0.AddMemOp(goir.OpDeferRun, dm1.ID(), 0, 0, 0, nil)
	db0.Set(goir.Ret())
	pkg.AddFunc(dfb)

	// 2. CallIndirectNonNil: FlagNonNil elides runtime.checkNil.
	cfb := pkg.NewFuncBuilder("example.com/bigtemp.CallIndirectNonNil", pkg.AddFuncType([]goir.TypeID{fnT}, nil, directive.CallConvGo, false))
	cb0 := cfb.NewBlock()
	_, cm := cb0.AddMemOp(goir.OpCallIndirect, cfb.InitMem(), 0, 0, 0, nil, cfb.Param(0))
	cfb.Value(cm.ID()).AddFlags(goir.FlagNonNil)
	cb0.Set(goir.Ret())
	pkg.AddFunc(cfb)

	// 3. Oversized >64KiB ops + OpNilCheck(iface) + FlagNonNil OpIfaceCall.
	efb := pkg.NewFuncBuilder("example.com/bigtemp.Exercise", pkg.AddFuncType(
		[]goir.TypeID{bigPtrT, anyT, bigChT, bigMapT, bigArrT, sliceU8, bigStructT, ifaceT}, nil, directive.CallConvGo, false,
	))
	b0 := efb.NewBlock()
	loaded, m1 := b0.AddMemOp(goir.OpLoad, efb.InitMem(), 0, 0, 0, []goir.TypeID{bigArrT}, efb.Param(0))
	_ = b0.AddOp(goir.OpMakeIface, anyT, ssa.NoValue, 0, 0, bigArrT, loaded[0].ID())
	_, m2 := b0.AddMemOp(goir.OpTypeAssert, m1.ID(), 0, 0, bigStructT, []goir.TypeID{bigStructT, boolT}, efb.Param(1))
	_, m3 := b0.AddMemOp(goir.OpChanRecv, m2.ID(), 0, 0, 0, []goir.TypeID{bigArrT, boolT}, efb.Param(2))
	_, m4 := b0.AddMemOp(goir.OpMapLookup, m3.ID(), 0, 0, bigMapT, []goir.TypeID{bigStructT, boolT}, efb.Param(3), efb.Param(4))
	_, m5 := b0.AddMemOp(goir.OpConvert, m4.ID(), 0, 0, 0, []goir.TypeID{bigArrT}, efb.Param(5))
	_, m6 := b0.AddMemOp(goir.OpCall, m5.ID(), 0, pkg.AddSymbol("example.com/bigtemp.RetBig"), 0, []goir.TypeID{bigArrT, ptrI64})
	_, m7 := b0.AddMemOp(goir.OpNilCheck, m6.ID(), 0, 0, 0, nil, efb.Param(7))
	_, m8 := b0.AddMemOp(goir.OpIfaceCall, m7.ID(), 0, pkg.AddSymbol("M()()"), 0, nil, efb.Param(7))
	efb.Value(m8.ID()).AddFlags(goir.FlagNonNil)
	_, m9 := b0.AddMemOp(goir.OpDeferPush, m8.ID(), 0, pkg.AddSymbol("example.com/bigtemp.ConsumeBig"), 0, nil, efb.Param(6))
	_, _ = b0.AddMemOp(goir.OpDeferRun, m9.ID(), 0, 0, 0, nil)
	b0.Set(goir.Ret())
	pkg.AddFunc(efb)
	pkg.Freeze()

	if !lower.HasTypelinks(pkg) || lower.TypelinkRegisterSym("example.com/bigtemp") != "example.com/bigtemp.$registerTypelinks" {
		t.Fatal("unexpected HasTypelinks / TypelinkRegisterSym")
	}
	cgu, err := lower.Run(pkg, nil, lower.Options{})
	if err != nil {
		t.Fatalf("lower.Run: %v", err)
	}
	if err := cgu.Verify(); err != nil {
		t.Fatalf("cgu.Verify: %v", err)
	}

	var sawCheckNilInvoke bool
	df := cgu.Func("example.com/bigtemp.DeferNilFunc")
	for bi := range df.NumBlocks() {
		blk := df.BlockAt(bi)
		if blk.Kind() != lir.BlockInvoke {
			continue
		}
		for vi := range blk.NumValues() {
			if v := blk.Value(vi); v.Op == lir.OpCall && v.AuxSym == "runtime.panicNil" {
				sawCheckNilInvoke = true
			}
		}
	}
	if !sawCheckNilInvoke {
		t.Fatal("DeferNilFunc missing BlockInvoke runtime.panicNil")
	}
	if countCallSym(cgu.Func("example.com/bigtemp.CallIndirectNonNil"), "runtime.panicNil") != 0 {
		t.Fatal("CallIndirectNonNil unexpectedly emitted runtime.panicNil")
	}

	ef := cgu.Func("example.com/bigtemp.Exercise")
	var sawNoScan, sawScan bool
	for bi := range ef.NumBlocks() {
		blk := ef.BlockAt(bi)
		for vi := range blk.NumValues() {
			v := blk.Value(vi)
			if v.Op == lir.OpStackAlloc && v.AuxInt > 64<<10 {
				t.Fatalf("Exercise emitted oversized OpStackAlloc of %d bytes", v.AuxInt)
			}
			if v.Op == lir.OpCall && v.AuxSym == "runtime.gcAllocNoScan" {
				sawNoScan = true
			}
			if v.Op == lir.OpCall && v.AuxSym == "runtime.gcAlloc" {
				sawScan = true
			}
		}
	}
	if !sawNoScan || !sawScan || countCallSym(ef, "runtime.itabType") != 0 || countCallSym(ef, "runtime.panicNil") != 1 {
		t.Fatalf("Exercise unexpected counts: noScan=%v scan=%v itabType=%d panicNil=%d",
			sawNoScan, sawScan, countCallSym(ef, "runtime.itabType"), countCallSym(ef, "runtime.panicNil"))
	}
}
