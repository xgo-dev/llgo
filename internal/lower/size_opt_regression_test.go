package lower_test

import (
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/coro"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower"
	"github.com/xgo-dev/llgo/internal/lower/gcshadow"
	"github.com/xgo-dev/llgo/internal/opt"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/internal/ssa"
	"github.com/xgo-dev/llgo/target"
)

func TestFreshAllocAndMapLiteralWriteBarrierOpt(t *testing.T) {
	const src = `package wbsize

type Node struct {
	A, B *int
	S    string
}

var StaticMap = map[string]string{
	"alpha": "one",
	"beta":  "two",
	"gamma": "three",
}

//go:noinline
func NewStaticNode() *Node {
	return &Node{S: "literal"}
}

//go:noinline
func NewDynamicNode(a, b *int) *Node {
	return &Node{A: a, B: b, S: "tag"}
}
`
	_, cgu := buildLowerFromGoSrc(t, "example.com/wbsize", src, gc.ProfilePrecise)
	if err := cgu.Verify(); err != nil {
		t.Fatalf("cgu.Verify: %v", err)
	}

	initFn := cgu.Func("example.com/wbsize.init")
	if initFn == nil {
		t.Fatal("missing wbsize.init")
	}
	// Static string values inserted into fresh StaticMap must elide write barriers.
	if wb := countCallSym(initFn, "runtime.gcWriteBarrier") + countCallSym(initFn, "__llgo.inline.gcWriteBarrier"); wb > 1 {
		t.Fatalf("wbsize.init emitted %d single-ptr write barriers, want <= 1 (map literal stores should elide WBs)", wb)
	}

	staticNode := cgu.Func("example.com/wbsize.NewStaticNode")
	if staticNode == nil {
		t.Fatal("missing NewStaticNode")
	}
	if wb := countCallSym(staticNode, "runtime.gcWriteBarrier") + countCallSym(staticNode, "__llgo.inline.gcWriteBarrier") +
		countCallSym(staticNode, "runtime.gcWriteBarrierRange") + countCallSym(staticNode, "__llgo.inline.gcWriteBarrierRange"); wb != 0 {
		t.Fatalf("NewStaticNode emitted %d write barriers for static literal store into fresh heap object, want 0", wb)
	}

	dynNode := cgu.Func("example.com/wbsize.NewDynamicNode")
	if dynNode == nil {
		t.Fatal("missing NewDynamicNode")
	}
	// Two dynamic pointer fields in fresh *Node coalesce into ONE trailing gcWriteBarrierRange.
	singleWBs := countCallSym(dynNode, "runtime.gcWriteBarrier") + countCallSym(dynNode, "__llgo.inline.gcWriteBarrier")
	rangeWBs := countCallSym(dynNode, "runtime.gcWriteBarrierRange") + countCallSym(dynNode, "__llgo.inline.gcWriteBarrierRange")
	if singleWBs != 0 || rangeWBs != 1 {
		t.Fatalf("NewDynamicNode WBs = (single=%d, range=%d), want (0, 1)", singleWBs, rangeWBs)
	}
}

func TestPostCoroDominatorNilCheckEliminationAndSharedDeferLPad(t *testing.T) {
	const src = `package nilelim

type Box struct {
	X, Y int
}

//go:noinline
func sink(v int) int { return v + 1 }

//go:noinline
func MultiDeref(p *Box, cond bool) int {
	a := p.X
	if cond {
		a += p.Y
	}
	return a + p.X
}

//go:noinline
func MultiInvokeDefer(a, b, c int) int {
	defer func() { _ = sink(a) }()
	x := sink(a)
	y := sink(b)
	z := sink(c)
	return x + y + z
}
`
	_, cgu := buildLowerFromGoSrc(t, "example.com/nilelim", src, gc.ProfilePrecise)
	if err := cgu.Verify(); err != nil {
		t.Fatalf("cgu.Verify: %v", err)
	}

	fnNil := cgu.Func("example.com/nilelim.MultiDeref")
	if fnNil == nil {
		t.Fatal("missing MultiDeref")
	}
	if n := countCallSym(fnNil, "runtime.checkNil") + countCallSym(fnNil, "runtime.panicNil"); n > 1 {
		t.Fatalf("MultiDeref emitted %d nil checks, want <= 1", n)
	}
}

func TestPromotedNilEmbeddedFieldRetainsSecondNilCheck(t *testing.T) {
	const src = `package promnil

type E int
func (E) value() int { return 11 }
type Outer struct { *E }

func Run() {
	var outer Outer
	f := func() { _ = (&outer).value() }
	f()
}
`
	spec, err := target.Resolve("darwin", "arm64", "")
	if err != nil {
		t.Fatal(err)
	}
	gpkg, _ := buildLowerFromGoSrc(t, "example.com/promnil", src, gc.ProfilePrecise)
	work, err := opt.Run(gpkg, nil, opt.Options{Target: spec})
	if err != nil {
		t.Fatalf("opt.Run: %v", err)
	}
	cgu, err := lower.Run(work, nil, lower.Options{Target: spec, GCCaps: gc.ProfilePrecise.Caps(), InlineRuntimeHooks: true})
	if err != nil {
		t.Fatalf("lower.Run: %v", err)
	}
	if err := cgu.Verify(); err != nil {
		t.Fatalf("cgu.Verify: %v", err)
	}
	fn := cgu.Func("example.com/promnil.Run$func1")
	if fn == nil {
		t.Fatal("missing Run$func1")
	}
	// On darwin/arm64, both outer's load of *E and the embedded *E dereference
	// (offset 0 < 4096) use FlagVolatile implicit HW nil-check loads (never DCE'd).
	volLoads := 0
	for bi := range fn.NumBlocks() {
		b := fn.BlockAt(bi)
		for vi := range b.NumValues() {
			if v := b.Value(vi); v.Op == lir.OpLoad && v.HasFlag(lir.FlagVolatile) {
				volLoads++
			}
		}
	}
	if volLoads < 2 {
		t.Fatalf("Run$func1 emitted %d volatile nil-guard loads on darwin/arm64, want >= 2 (receiver + embedded *E)", volLoads)
	}
	// Under Sanitizer (no implicit HW nil checks), BOTH checks remain explicit.
	cguSan, err := lower.Run(work, nil, lower.Options{Target: spec, GCCaps: gc.ProfilePrecise.Caps(), InlineRuntimeHooks: true, Sanitizer: true})
	if err != nil {
		t.Fatalf("lower.Run(Sanitizer): %v", err)
	}
	if got := countCallSym(cguSan.Func("example.com/promnil.Run$func1"), "runtime.panicNil"); got < 2 {
		t.Fatalf("Run$func1(Sanitizer) emitted %d runtime.panicNil calls, want >= 2 (receiver + embedded *E)", got)
	}
}

func TestSharedDeferLPadCheck(t *testing.T) {
	const src = `package sharedlp

//go:noinline
func sink(v int) int { return v + 1 }

//go:noinline
func MultiInvokeDefer(a, b, c int) int {
	defer func() { _ = sink(a) }()
	x := sink(a)
	y := sink(b)
	z := sink(c)
	return x + y + z
}
`
	_, cgu := buildLowerFromGoSrc(t, "example.com/sharedlp", src, gc.ProfilePrecise)
	if err := cgu.Verify(); err != nil {
		t.Fatalf("cgu.Verify: %v", err)
	}
	fnDef := cgu.Func("example.com/sharedlp.MultiInvokeDefer")
	if fnDef == nil {
		t.Fatal("missing MultiInvokeDefer")
	}
	// Multiple normal invokes share ONE defer landingpad entry.
	lpadCount := 0
	for bi := range fnDef.NumBlocks() {
		b := fnDef.Block(ssa.BlockID(bi))
		if b.NumValues() > 0 && b.Value(0).Op == lir.OpLandingPad {
			lpadCount++
		}
	}
	// 1 shared lpad for body invokes + 1 OpDeferRun lpad + 1 nested drain lpad
	// (3 calls in body do NOT create 3 separate body landingpads).
	if lpadCount > 3 {
		t.Fatalf("MultiInvokeDefer emitted %d landingpads, want <= 3 (shared body lpad)", lpadCount)
	}
}

func TestSingleBodyEnsureFrameAndNamedResultDeferLowering(t *testing.T) {
	spec, err := target.Resolve("darwin", "arm64", "")
	if err != nil {
		t.Fatal(err)
	}
	pkg := goir.NewPackage("example.com/sblower", 8, 8)
	i64T := pkg.AddBasicType(goir.TypeInt64)
	ptrI64T := pkg.AddPointerType(i64T)
	sigVoid := pkg.AddFuncType(nil, nil, directive.CallConvGo, false)

	yieldSym := pkg.AddSymbol("example.com/sblower.yield")
	pkg.AddFunc(pkg.NewFuncBuilder("example.com/sblower.yield", sigVoid))

	extDefSym := pkg.AddSymbol("example.com/ext.Recoverable")
	pkg.AddFunc(pkg.NewFuncBuilder("example.com/ext.Recoverable", sigVoid))

	// Wide multi-site named-result defer function exercises BOTH
	// __llgo.coro.ensureFrame helper synthesis AND single-body named-result recover.
	params := make([]goir.TypeID, 20)
	for i := range params {
		params[i] = i64T
	}
	sigWide := pkg.AddFuncType(params, []goir.TypeID{i64T}, directive.CallConvGo, false)
	fb := pkg.NewFuncBuilder("example.com/sblower.WideDefer", sigWide)
	b0 := fb.NewBlock()
	resAlloc, m := b0.AddMemOp(goir.OpAlloc, fb.InitMem(), 0, 0, i64T, []goir.TypeID{ptrI64T})
	fb.SetResultSlots([]ssa.ValueID{resAlloc[0].ID()})
	_, m = b0.AddMemOp(goir.OpDeferPush, m.ID(), 0, extDefSym, 0, nil)
	vals := make([]ssa.ValueID, len(params))
	for i := range vals {
		vals[i] = fb.Param(i)
	}
	for s := range 3 {
		for i := range vals {
			c := b0.AddConstInt(i64T, int64(s+i+1))
			vals[i] = b0.AddOp(goir.OpAdd, i64T, ssa.NoValue, 0, 0, 0, vals[i], c.ID()).ID()
		}
		_, m = b0.AddCall(m.ID(), yieldSym, nil)
	}
	sum := vals[0]
	for i := 1; i < len(vals); i++ {
		sum = b0.AddOp(goir.OpAdd, i64T, ssa.NoValue, 0, 0, 0, sum, vals[i]).ID()
	}
	_, m = b0.AddMemOp(goir.OpStore, m.ID(), 0, 0, 0, nil, resAlloc[0].ID(), sum)
	_, m = b0.AddMemOp(goir.OpDeferRun, m.ID(), 0, 0, 0, nil)
	loaded, _ := b0.AddMemOp(goir.OpLoad, m.ID(), 0, 0, 0, []goir.TypeID{i64T}, resAlloc[0].ID())
	b0.Set(goir.Ret(loaded[0].ID()))
	pkg.AddFunc(fb)
	pkg.Freeze()

	facts := ipa.NewFactsFromSummaries([]*goir.RawSummary{{
		PkgPath: "example.com/sblower",
		Funcs: []goir.FuncSummary{
			{Sym: "example.com/sblower.yield", LocalSuspend: true},
			{Sym: "example.com/sblower.WideDefer", LocalSuspend: true},
		},
	}}, [32]byte{1})
	coroPkg, err := coro.Lower(pkg, facts, coro.Options{Mode: coro.ModeStackless})
	if err != nil {
		t.Fatalf("coro.Lower: %v", err)
	}

	cgu, err := lower.Run(coroPkg, facts, lower.Options{
		Target:             spec,
		GCCaps:             gc.ProfilePrecise.Caps(),
		InlineRuntimeHooks: true,
	})
	if err != nil {
		t.Fatalf("lower.Run: %v", err)
	}
	if err := cgu.Verify(); err != nil {
		t.Fatalf("cgu.Verify: %v", err)
	}

	helper := cgu.Func("__llgo.coro.ensureFrame")
	if helper == nil || helper.NumBlocks() == 0 {
		t.Fatal("missing synthesized __llgo.coro.ensureFrame helper")
	}
	if helper.Spec.Linkage != lir.LinkOnceODR || helper.Spec.Vis != lir.VisHidden {
		t.Fatalf("__llgo.coro.ensureFrame linkage/vis = (%v,%v), want (LinkOnceODR,VisHidden)", helper.Spec.Linkage, helper.Spec.Vis)
	}
	wd := cgu.Func("example.com/sblower.WideDefer")
	if wd == nil {
		t.Fatal("missing lowered WideDefer")
	}
	// 3 yield calls + 1 desugared $deferUnwind call = 4 suspend sites routed
	// through 1 shared O(S+V) saveBuf hub (__llgo.coro.ensureFrame called once).
	if got := countCallSym(wd, "__llgo.coro.ensureFrame"); got != 1 {
		t.Fatalf("WideDefer __llgo.coro.ensureFrame calls = %d, want 1", got)
	}
	if got := countCallSym(wd, "runtime.rtWrapAddNamedResult"); got != 1 {
		t.Fatalf("WideDefer runtime.rtWrapAddNamedResult calls = %d, want 1", got)
	}
}

func TestSizeAwareWBOutliningAndStartupSection(t *testing.T) {
	const src = `package wbopt

type Pair struct {
	A, B *int
}

var Sink Pair

//go:noinline
func LinearStore(dst *Pair, v *int) {
	dst.A = v
}

//go:noinline
func LoopStore(dst []*int, v *int) {
	for i := range dst {
		dst[i] = v
	}
}

func init() {
	var x int
	Sink.A = &x
}
`
	spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatal(err)
	}
	gpkg, _ := buildLowerFromGoSrc(t, "example.com/wbopt", src, gc.ProfilePrecise)

	// -Os (OptimizeSize): non-loop WBs outlined, loop WBs stay inlined, init in Startup section.
	cguOs, err := lower.Run(gpkg, nil, lower.Options{
		Target:             spec,
		GCCaps:             gc.ProfilePrecise.Caps(),
		InlineRuntimeHooks: true,
		OptimizeSize:       true,
	})
	if err != nil {
		t.Fatalf("lower.Run(-Os): %v", err)
	}
	linFn := cguOs.Func("example.com/wbopt.LinearStore")
	linOutlined := countCallSym(linFn, "runtime.gcWriteBarrier") + countCallSym(linFn, "__llgo.pm.gcWriteBarrierCheck")
	if countCallSym(linFn, "__llgo.inline.gcWriteBarrier") != 0 || linOutlined == 0 {
		t.Fatalf("LinearStore(-Os) expected outlined WB call, got inline=%d outlined=%d",
			countCallSym(linFn, "__llgo.inline.gcWriteBarrier"), linOutlined)
	}
	loopFn := cguOs.Func("example.com/wbopt.LoopStore")
	if countCallSym(loopFn, "__llgo.inline.gcWriteBarrier") == 0 {
		t.Fatalf("LoopStore(-Os) expected loop WB to stay inlined")
	}
	initFn := cguOs.Func("example.com/wbopt.init")
	if initFn == nil || initFn.Spec.Section.Kind != 1 {
		t.Fatalf("expected wbopt.init in Startup section (Kind=1), got %+v", initFn)
	}
	gcRootsFn := cguOs.Func("example.com/wbopt.$registerGCRoots")
	if gcRootsFn == nil || gcRootsFn.Spec.Section.Kind != 1 || !gcRootsFn.Spec.HasAttr(lir.AttrNoUnwind) {
		t.Fatalf("expected $registerGCRoots in Startup section with AttrNoUnwind")
	}

	// -Oz (MinSize): ALL WBs outlined, even inside loops.
	cguOz, err := lower.Run(gpkg, nil, lower.Options{
		Target:             spec,
		GCCaps:             gc.ProfilePrecise.Caps(),
		InlineRuntimeHooks: true,
		OptimizeSize:       true,
		MinSize:            true,
	})
	if err != nil {
		t.Fatalf("lower.Run(-Oz): %v", err)
	}
	loopOz := cguOz.Func("example.com/wbopt.LoopStore")
	loopOzOutlined := countCallSym(loopOz, "runtime.gcWriteBarrier") + countCallSym(loopOz, "__llgo.pm.gcWriteBarrierCheck")
	if countCallSym(loopOz, "__llgo.inline.gcWriteBarrier") != 0 || loopOzOutlined == 0 {
		t.Fatalf("LoopStore(-Oz) expected all WBs outlined, got inline=%d outlined=%d",
			countCallSym(loopOz, "__llgo.inline.gcWriteBarrier"), loopOzOutlined)
	}

	// Normal Go functions receive AttrPreserveFPNonLeaf (not AttrPreserveFP).
	if !linFn.Spec.HasAttr(lir.AttrPreserveFPNonLeaf) || linFn.Spec.HasAttr(lir.AttrPreserveFP) {
		t.Fatalf("LinearStore FP attrs = %v, want AttrPreserveFPNonLeaf without AttrPreserveFP", linFn.Spec.Attr)
	}
}

func TestOptimizeSizeOutlinesHeavyCoroAndDStackRuntimeHooks(t *testing.T) {
	spec, err := target.Resolve("darwin", "arm64", "")
	if err != nil {
		t.Fatal(err)
	}
	buildCGU := func(optSize bool) *lir.CGU {
		cgu := lir.NewCGU("example.com/hooksz", 8)
		voidT := cgu.AddType(lir.PhysVoid, 0, 1)
		i32T := cgu.AddType(lir.PhysI32, 4, 4)
		i64T := cgu.AddType(lir.PhysI64, 8, 8)
		ptrT := cgu.AddType(lir.PhysPtr, 8, 8)
		fn := cgu.AddFunc(lir.FuncSpec{
			Sym:     "example.com/hooksz.F",
			Linkage: lir.LinkExternal,
			Sig:     lir.FuncSig{Params: []lir.ParamSpec{{TypeID: ptrT}, {TypeID: ptrT}}},
		})
		b0 := fn.AddBlock()
		tlsArg := fn.AddValue(b0, lir.OpParam, ptrT, 0, "tls")
		frmArg := fn.AddValue(b0, lir.OpParam, ptrT, 1, "frm")
		_ = fn.AddValue(b0, lir.OpCall, voidT, 0, "runtime.gcPush1", tlsArg, frmArg)
		sz := fn.AddValue(b0, lir.OpConstInt, i64T, 16, "")
		bm := fn.AddValue(b0, lir.OpConstInt, i64T, 1, "")
		df := fn.AddValue(b0, lir.OpCall, ptrT, 0, "runtime.dstackPush", sz, bm)
		st := fn.AddValue(b0, lir.OpConstInt, i32T, 1, "")
		_ = fn.AddValue(b0, lir.OpCall, voidT, 0, "runtime.coroSuspend", st, frmArg)
		_ = fn.AddValue(b0, lir.OpCall, voidT, 0, "runtime.dstackPop", df)
		_ = fn.AddValue(b0, lir.OpCall, voidT, 0, "runtime.gcPop", tlsArg, frmArg)
		fn.SetBlock(b0, lir.BlockRet, nil, nil)
		if err := gcshadow.AttachRuntimeInlineHooksWithOptions(cgu, 8, gcshadow.InlineHookOptions{
			UseNativeTLS: true,
			OptimizeSize: optSize,
		}); err != nil {
			t.Fatalf("AttachRuntimeInlineHooksWithOptions(optSize=%v): %v", optSize, err)
		}
		_ = spec
		return cgu
	}

	cguO2 := buildCGU(false)
	for _, sym := range []string{"runtime.gcPush1", "runtime.gcPop", "runtime.dstackPush", "runtime.dstackPop", "runtime.coroSuspend"} {
		if h := cguO2.Func(sym); h == nil || h.NumBlocks() == 0 {
			t.Fatalf("-O2 missing inline hook body for %s", sym)
		}
	}

	cguOs := buildCGU(true)
	for _, sym := range []string{"runtime.gcPush1", "runtime.gcPop"} {
		if h := cguOs.Func(sym); h == nil || h.NumBlocks() == 0 {
			t.Fatalf("-Os expected compact gcPush/gcPop hook %s to remain inlined", sym)
		}
	}
	for _, sym := range []string{"runtime.dstackPush", "runtime.dstackPop", "runtime.coroSuspend"} {
		if h := cguOs.Func(sym); h != nil && h.NumBlocks() > 0 {
			t.Fatalf("-Os must outline heavy hook %s instead of emitting alwaysinline body", sym)
		}
	}
}
