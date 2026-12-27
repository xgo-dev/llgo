package lower_test

import (
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/internal/ssa"
	"github.com/xgo-dev/llgo/target"
)

func TestSyncAtomicCallersGetNoUnwindWithoutBlockInvoke(t *testing.T) {
	spec, err := target.Resolve("darwin", "arm64", "")
	if err != nil {
		t.Fatal(err)
	}

	// Synthetic sync/atomic package mirroring GOROOT bodyless assembly decls.
	atomicPkg := goir.NewPackage("sync/atomic", spec.WordSize(), spec.PtrSize())
	i32T := atomicPkg.AddBasicType(goir.TypeInt32)
	i64T := atomicPkg.AddBasicType(goir.TypeInt64)
	boolT := atomicPkg.AddBasicType(goir.TypeBool)
	pI32T := atomicPkg.AddPointerType(i32T)
	pI64T := atomicPkg.AddPointerType(i64T)
	atomicPkg.AddFunc(atomicPkg.NewFuncBuilder("sync/atomic.AddInt32",
		atomicPkg.AddFuncType([]goir.TypeID{pI32T, i32T}, []goir.TypeID{i32T}, directive.CallConvGo, false)))
	atomicPkg.AddFunc(atomicPkg.NewFuncBuilder("sync/atomic.CompareAndSwapInt32",
		atomicPkg.AddFuncType([]goir.TypeID{pI32T, i32T, i32T}, []goir.TypeID{boolT}, directive.CallConvGo, false)))
	atomicPkg.AddFunc(atomicPkg.NewFuncBuilder("sync/atomic.LoadInt64",
		atomicPkg.AddFuncType([]goir.TypeID{pI64T}, []goir.TypeID{i64T}, directive.CallConvGo, false)))
	atomicPkg.Freeze()
	atomicSum := goir.ComputeSummary(atomicPkg)

	// Caller package: BumpAtomic calls sync/atomic.*, and DeferCaller calls BumpAtomic under a defer.
	callerPkg := goir.NewPackage("example.com/atcaller", spec.WordSize(), spec.PtrSize())
	ci32 := callerPkg.AddBasicType(goir.TypeInt32)
	ci64 := callerPkg.AddBasicType(goir.TypeInt64)
	cbool := callerPkg.AddBasicType(goir.TypeBool)
	cp32 := callerPkg.AddPointerType(ci32)
	cp64 := callerPkg.AddPointerType(ci64)

	bumpSig := callerPkg.AddFuncType([]goir.TypeID{cp32, cp64}, []goir.TypeID{ci64}, directive.CallConvGo, false)
	fbBump := callerPkg.NewFuncBuilder("example.com/atcaller.BumpAtomic", bumpSig)
	fbBump.SetPolicy(goir.PolicyNoInline)
	bb0 := fbBump.NewBlock()
	mem := fbBump.InitMem()
	one := bb0.AddConstInt(ci32, 1)
	zero := bb0.AddConstInt(ci32, 0)
	_, m1 := bb0.AddCall(mem, callerPkg.AddSymbol("sync/atomic.AddInt32"), []goir.TypeID{ci32}, fbBump.Param(0), one.ID())
	_, m2 := bb0.AddCall(m1.ID(), callerPkg.AddSymbol("sync/atomic.CompareAndSwapInt32"), []goir.TypeID{cbool}, fbBump.Param(0), zero.ID(), one.ID())
	res64, _ := bb0.AddCall(m2.ID(), callerPkg.AddSymbol("sync/atomic.LoadInt64"), []goir.TypeID{ci64}, fbBump.Param(1))
	bb0.Set(goir.Ret(res64[0].ID()))
	callerPkg.AddFunc(fbBump)

	noopSig := callerPkg.AddFuncType(nil, nil, directive.CallConvGo, false)
	fbNoop := callerPkg.NewFuncBuilder("example.com/atcaller.noop", noopSig)
	fbNoop.NewBlock().Set(goir.Ret())
	callerPkg.AddFunc(fbNoop)

	fbDefer := callerPkg.NewFuncBuilder("example.com/atcaller.DeferCaller", bumpSig)
	db0 := fbDefer.NewBlock()
	_, dm1 := db0.AddMemOp(goir.OpDeferPush, fbDefer.InitMem(), 0, callerPkg.AddSymbol("example.com/atcaller.noop"), 0, nil)
	got, dm2 := db0.AddCall(dm1.ID(), callerPkg.AddSymbol("example.com/atcaller.BumpAtomic"), []goir.TypeID{ci64}, fbDefer.Param(0), fbDefer.Param(1))
	_, _ = db0.AddMemOp(goir.OpDeferRun, dm2.ID(), 0, 0, 0, nil)
	db0.Set(goir.Ret(got[0].ID()))
	callerPkg.AddFunc(fbDefer)
	callerPkg.Freeze()

	callerSum := goir.ComputeSummary(callerPkg)
	facts := ipa.Analyze([]*goir.RawSummary{callerSum, atomicSum}, ipa.PlanOptions{
		EntryID: "example.com/atcaller",
	})
	for _, sym := range []string{
		"sync/atomic.AddInt32",
		"sync/atomic.CompareAndSwapInt32",
		"sync/atomic.LoadInt64",
		"example.com/atcaller.BumpAtomic",
	} {
		if facts.Func(sym).MayPanic() {
			t.Fatalf("%s unexpectedly marked MayPanic=true in IPA", sym)
		}
	}

	cgu, err := lower.Run(callerPkg, facts, lower.Options{
		Target: spec,
		GCCaps: gc.ProfilePrecise.Caps(),
	})
	if err != nil {
		t.Fatalf("lower.Run: %v", err)
	}
	if err := cgu.Verify(); err != nil {
		t.Fatalf("cgu.Verify: %v", err)
	}

	bumpFn := cgu.Func("example.com/atcaller.BumpAtomic")
	if bumpFn == nil {
		t.Fatal("missing lowered BumpAtomic")
	}
	if !bumpFn.Spec.HasAttr(lir.AttrNoUnwind) {
		t.Fatalf("BumpAtomic must carry AttrNoUnwind, got attr=%v", bumpFn.Spec.Attr)
	}

	deferFn := cgu.Func("example.com/atcaller.DeferCaller")
	if deferFn == nil {
		t.Fatal("missing lowered DeferCaller")
	}
	foundCall := false
	for bi := range deferFn.NumBlocks() {
		b := deferFn.Block(ssa.BlockID(bi))
		if b.Kind() == lir.BlockInvoke && b.NumControls() > 0 {
			cv := deferFn.Value(b.Control(0))
			if cv.Op == lir.OpCall && cv.AuxSym == "example.com/atcaller.BumpAtomic" {
				t.Fatal("DeferCaller must not wrap non-panicking atomic wrapper BumpAtomic in BlockInvoke")
			}
		}
		for vi := range b.NumValues() {
			v := deferFn.Value(b.ValueID(vi))
			if v.Op == lir.OpCall && v.AuxSym == "example.com/atcaller.BumpAtomic" {
				foundCall = true
				if !v.HasFlag(lir.FlagNoUnwind) {
					t.Fatal("call to BumpAtomic inside DeferCaller missing FlagNoUnwind")
				}
			}
		}
	}
	if !foundCall {
		t.Fatal("missing call to BumpAtomic inside DeferCaller")
	}
}
