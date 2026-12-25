package lower_test

import (
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/backend/llvm"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower"
	"github.com/xgo-dev/llgo/internal/ssa"
	"github.com/xgo-dev/llgo/target"
)

func TestNoUnwindOmitsUWTableOnProvenNonPanickingFunc(t *testing.T) {
	pkg := goir.NewPackage("example.com/nounwind", 8, 8)
	i64T := pkg.AddBasicType(goir.TypeInt64)
	sig := pkg.AddFuncType([]goir.TypeID{i64T}, []goir.TypeID{i64T}, directive.CallConvGo, false)

	// Pure leaf: returns x + 1, cannot panic.
	fbLeaf := pkg.NewFuncBuilder("example.com/nounwind.PureAdd", sig)
	b0 := fbLeaf.NewBlock()
	x := fbLeaf.Param(0)
	c1 := b0.AddConstInt(i64T, 1)
	sum := b0.AddOp(goir.OpAdd, i64T, ssa.NoValue, 0, 0, 0, x, c1.ID())
	b0.Set(goir.Ret(sum.ID()))
	pkg.AddFunc(fbLeaf)

	// Panicking func: contains OpNilCheck without FlagNonNil.
	ptrI64 := pkg.AddPointerType(i64T)
	sigP := pkg.AddFuncType([]goir.TypeID{ptrI64}, []goir.TypeID{i64T}, directive.CallConvGo, false)
	fbPan := pkg.NewFuncBuilder("example.com/nounwind.MayTrap", sigP)
	pb0 := fbPan.NewBlock()
	pmem := fbPan.InitMem()
	pp := fbPan.Param(0)
	chk := pb0.AddOp(goir.OpNilCheck, pkg.MemType(), pmem, 0, 0, 0, pp)
	ld := pb0.AddOp(goir.OpLoad, i64T, chk.ID(), 0, 0, 0, pp)
	pb0.Set(goir.Ret(ld.ID()))
	pkg.AddFunc(fbPan)

	pkg.SetSummary(goir.ComputeSummary(pkg))
	pkg.Freeze()

	facts := ipa.Analyze([]*goir.RawSummary{pkg.Summary()}, ipa.PlanOptions{EntryID: "example.com/nounwind"})
	spec, err := target.Resolve("darwin", "arm64", "")
	if err != nil {
		t.Fatal(err)
	}
	cgu, err := lower.Run(pkg, facts, lower.Options{
		Target: spec,
	})
	if err != nil {
		t.Fatalf("lower.Run: %v", err)
	}

	leafFn := cgu.Func("example.com/nounwind.PureAdd")
	if leafFn == nil || leafFn.Spec.Attr&lir.AttrNoUnwind == 0 {
		t.Fatalf("PureAdd expected lir.AttrNoUnwind, got attr=%v", leafFn.Spec.Attr)
	}
	trapFn := cgu.Func("example.com/nounwind.MayTrap")
	if trapFn == nil || trapFn.Spec.Attr&lir.AttrNoUnwind != 0 {
		t.Fatalf("MayTrap must NOT have lir.AttrNoUnwind, got attr=%v", trapFn.Spec.Attr)
	}

	ir, err := llvm.EmitIR(cgu, backend.Options{Target: spec, OptLevel: backend.OptO2})
	if err != nil {
		t.Fatalf("EmitIR: %v", err)
	}
	attrGroups := make(map[string]string)
	funcAttrGroup := make(map[string]string)
	for _, line := range strings.Split(ir, "\n") {
		if strings.HasPrefix(line, "attributes #") {
			if eq := strings.Index(line, " = "); eq > 0 {
				attrGroups[line[len("attributes "):eq]] = line[eq+3:]
			}
		}
		if strings.HasPrefix(line, "define ") {
			for _, sym := range []string{"example.com/nounwind.PureAdd", "example.com/nounwind.MayTrap"} {
				if strings.Contains(line, `"`+sym+`"`) {
					if idx := strings.LastIndex(line, " #"); idx >= 0 {
						rest := line[idx+1:]
						if sp := strings.IndexByte(rest, ' '); sp > 0 {
							funcAttrGroup[sym] = rest[:sp]
						}
					}
				}
			}
		}
	}
	leafAttrs := attrGroups[funcAttrGroup["example.com/nounwind.PureAdd"]]
	if !strings.Contains(leafAttrs, "nounwind") || strings.Contains(leafAttrs, "uwtable") {
		t.Fatalf("PureAdd attrs = %q, want nounwind without uwtable", leafAttrs)
	}
	trapAttrs := attrGroups[funcAttrGroup["example.com/nounwind.MayTrap"]]
	if !strings.Contains(trapAttrs, "uwtable") || strings.Contains(trapAttrs, "nounwind") {
		t.Fatalf("MayTrap attrs = %q, want uwtable without nounwind", trapAttrs)
	}
}

func TestGCInlineHooks64BitSingleHeaderStoreAndLoopWB(t *testing.T) {
	cgu := lir.NewCGU("example.com/wbopt", 8)
	voidT := cgu.AddType(lir.PhysVoid, 0, 1)
	ptrT := cgu.AddType(lir.PhysPtr, 8, 8)
	i1T := cgu.AddType(lir.PhysI1, 1, 1)

	// AttrMinSize function with one straight-line WB in b0 and one loop WB in bLoop.
	fn := cgu.AddFunc(lir.FuncSpec{
		Sym:     "example.com/wbopt.MinSizeFunc",
		Linkage: lir.LinkExternal,
		Attr:    lir.AttrOptSize | lir.AttrMinSize,
		Sig: lir.FuncSig{
			Params: []lir.ParamSpec{{TypeID: ptrT}, {TypeID: ptrT}, {TypeID: ptrT}, {TypeID: i1T}},
		},
	})
	b0 := fn.AddBlock()
	bLoop := fn.AddBlock()
	bExit := fn.AddBlock()

	tls := fn.AddValue(b0, lir.OpParam, ptrT, 0, "tls")
	dst := fn.AddValue(b0, lir.OpParam, ptrT, 1, "dst")
	val := fn.AddValue(b0, lir.OpParam, ptrT, 2, "val")
	cond := fn.AddValue(b0, lir.OpParam, i1T, 3, "cond")
	frame := fn.AddValue(b0, lir.OpStackAlloc, ptrT, 24, "sf")

	_ = fn.AddValue(b0, lir.OpCall, voidT, 0, "runtime.gcPush1", tls, frame)
	straightWB := fn.AddValue(b0, lir.OpCall, voidT, 0, "runtime.gcWriteBarrier", tls, dst, val)
	fn.SetBlock(b0, lir.BlockPlain, nil, []ssa.BlockID{bLoop})

	loopWB := fn.AddValue(bLoop, lir.OpCall, voidT, 0, "runtime.gcWriteBarrier", tls, dst, val)
	fn.SetBlock(bLoop, lir.BlockIf, []ssa.ValueID{cond}, []ssa.BlockID{bLoop, bExit})

	_ = fn.AddValue(bExit, lir.OpCall, voidT, 0, "runtime.gcPop", tls, frame)
	fn.SetBlock(bExit, lir.BlockRet, nil, nil)

	if err := lower.AttachRuntimeInlineHooks(cgu, 8); err != nil {
		t.Fatalf("AttachRuntimeInlineHooks: %v", err)
	}

	// Straight-line WB in AttrMinSize func stays direct call; loop WB is inlined.
	if got := fn.Value(straightWB).AuxSym; got != "runtime.gcWriteBarrier" {
		t.Fatalf("straight-line WB in AttrMinSize func was rewritten to %q, want direct call", got)
	}
	if got := fn.Value(loopWB).AuxSym; got != "__llgo.inline.gcWriteBarrier" {
		t.Fatalf("loop WB in AttrMinSize func = %q, want inline wrapper", got)
	}

	// Verify runtime.gcPush1 uses a single 64-bit header store on wordSize==8.
	pushFn := cgu.Func("runtime.gcPush1")
	if pushFn == nil || pushFn.NumBlocks() != 1 {
		t.Fatal("missing inline body for runtime.gcPush1")
	}
	i64Stores := 0
	i32Stores := 0
	b := pushFn.Block(0)
	for vi := range b.NumValues() {
		v := pushFn.Value(b.ValueID(vi))
		if v.Op == lir.OpStore && v.NumArgs() == 2 {
			switch v.Arg(1).Type().Kind() {
			case lir.PhysI64:
				i64Stores++
			case lir.PhysI32:
				i32Stores++
			}
		}
	}
	if i64Stores != 1 || i32Stores != 0 {
		t.Fatalf("gcPush1 header stores on 64-bit: i64=%d i32=%d, want 1, 0", i64Stores, i32Stores)
	}
}

func TestBacktraceCallerPreservesUnwindTable(t *testing.T) {
	pkg := goir.NewPackage("runtime", 8, 8)
	ptrT := pkg.AddBasicType(goir.TypeUnsafePtr)
	i32T := pkg.AddBasicType(goir.TypeInt32)
	fnSig := pkg.AddFuncType([]goir.TypeID{ptrT, ptrT}, []goir.TypeID{i32T}, directive.CallConvGo, false)

	fb := pkg.NewFuncBuilder("runtime.ehBacktrace", fnSig)
	b0 := fb.NewBlock()
	res, _ := b0.AddMemOp(goir.OpForeignCall, fb.InitMem(), 0, pkg.InternSymbol("_Unwind_Backtrace"), 0, []goir.TypeID{i32T}, fb.Param(0), fb.Param(1))
	res[0].Arg(0).AddFlags(goir.FlagNonBlock)
	b0.Set(goir.Ret(res[0].ID()))
	pkg.AddFunc(fb)

	callerSig := pkg.AddFuncType([]goir.TypeID{ptrT, ptrT}, []goir.TypeID{i32T}, directive.CallConvGo, false)
	cfb := pkg.NewFuncBuilder("runtime.Callers", callerSig)
	cb0 := cfb.NewBlock()
	cres, _ := cb0.AddCall(cfb.InitMem(), pkg.InternSymbol("runtime.ehBacktrace"), []goir.TypeID{i32T}, cfb.Param(0), cfb.Param(1))
	cb0.Set(goir.Ret(cres[0].ID()))
	pkg.AddFunc(cfb)
	pkg.SetSummary(goir.ComputeSummary(pkg))
	pkg.Freeze()

	facts := ipa.Analyze([]*goir.RawSummary{pkg.Summary()}, ipa.PlanOptions{})
	if !facts.Func("runtime.ehBacktrace").MayPanic() || !facts.Func("runtime.Callers").MayPanic() {
		t.Fatal("ehBacktrace and Callers must remain MayPanic=true so unwind tables stay intact for _Unwind_Backtrace")
	}

	spec, err := target.Resolve("darwin", "arm64", "")
	if err != nil {
		t.Fatal(err)
	}
	cgu, err := lower.Run(pkg, facts, lower.Options{
		Target: spec,
	})
	if err != nil {
		t.Fatalf("lower.Run: %v", err)
	}
	for _, sym := range []string{"runtime.ehBacktrace", "runtime.Callers"} {
		fn := cgu.Func(sym)
		if fn == nil {
			t.Fatalf("missing %s in CGU", sym)
		}
		if fn.Spec.HasAttr(lir.AttrNoUnwind) {
			t.Fatalf("%s must NOT carry AttrNoUnwind (would strip uwtable(sync) needed by _Unwind_Backtrace)", sym)
		}
	}
}
