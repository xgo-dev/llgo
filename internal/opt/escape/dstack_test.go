package escape_test

import (
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/opt/escape"
	"github.com/xgo-dev/llgo/internal/ssa"
)

func TestEscapeFlagCrossSuspendTagging(t *testing.T) {
	p := goir.NewPackage("example.com/dstackesc", 8, 8)
	i64 := p.AddBasicType(goir.TypeInt64)
	u8 := p.AddBasicType(goir.TypeUint8)
	strT := p.AddBasicType(goir.TypeString)
	ptrI64 := p.AddPointerType(i64)
	ptrPtrI64 := p.AddPointerType(ptrI64)
	sliceU8 := p.AddSliceType(u8)
	ifaceT := p.AddInterfaceType("any", nil)
	bigArr := p.AddArrayType(u8, 600)
	ptrBig := p.AddPointerType(bigArr)

	voidSig := p.AddFuncType(nil, nil, directive.CallConvGo, false)
	p.NewFunc("example.com/dstackesc.Yield", voidSig)
	symYield := p.AddSymbol("example.com/dstackesc.Yield")

	// (1) Non-escaping inner + outer allocs across suspend BOTH get FlagCrossSuspend,
	//     plus constant-cap OpSliceMake, OpMakeIface, and mutable OpConvert.
	fn1Sig := p.AddFuncType([]goir.TypeID{i64, strT}, []goir.TypeID{i64}, directive.CallConvGo, false)
	fb1 := p.NewFuncBuilder("example.com/dstackesc.NonEscCrossSuspend", fn1Sig)
	b1 := fb1.NewBlock()
	c16 := b1.AddConstInt(i64, 16)
	c0 := b1.AddConstInt(i64, 0)
	cOne8 := b1.AddConstInt(u8, 1)
	inner, m1 := b1.AddMemOp(goir.OpAlloc, fb1.InitMem(), 0, 0, i64, []goir.TypeID{ptrI64})
	outer, m2 := b1.AddMemOp(goir.OpAlloc, m1.ID(), 0, 0, ptrI64, []goir.TypeID{ptrPtrI64})
	big, m3 := b1.AddMemOp(goir.OpAlloc, m2.ID(), 0, 0, bigArr, []goir.TypeID{ptrBig})
	sl, m4 := b1.AddMemOp(goir.OpSliceMake, m3.ID(), 0, 0, sliceU8, []goir.TypeID{sliceU8}, c16.ID())
	box, m5 := b1.AddMemOp(goir.OpMakeIface, m4.ID(), 0, 0, i64, []goir.TypeID{ifaceT}, fb1.Param(0))
	conv, m6 := b1.AddMemOp(goir.OpConvert, m5.ID(), 0, 0, 0, []goir.TypeID{sliceU8}, fb1.Param(1))
	_, m7 := b1.AddMemOp(goir.OpStore, m6.ID(), 0, 0, 0, nil, inner[0].ID(), fb1.Param(0))
	_, m8 := b1.AddMemOp(goir.OpStore, m7.ID(), 0, 0, 0, nil, outer[0].ID(), inner[0].ID())
	cIdx := b1.AddOp(goir.OpIndexAddr, p.AddPointerType(u8), 0, 0, 0, 0, conv[0].ID(), c0.ID())
	_, m9 := b1.AddMemOp(goir.OpStore, m8.ID(), 0, 0, 0, nil, cIdx.ID(), cOne8.ID())
	_, m10 := b1.AddCall(m9.ID(), symYield, nil)
	// Keep all values live across Yield without escaping them.
	lp, m11 := b1.AddMemOp(goir.OpLoad, m10.ID(), 0, 0, 0, []goir.TypeID{ptrI64}, outer[0].ID())
	v1, m12 := b1.AddMemOp(goir.OpLoad, m11.ID(), 0, 0, 0, []goir.TypeID{i64}, lp[0].ID())
	bIdx := b1.AddOp(goir.OpIndexAddr, p.AddPointerType(u8), 0, 0, 0, 0, big[0].ID(), c0.ID())
	_, m13 := b1.AddMemOp(goir.OpLoad, m12.ID(), 0, 0, 0, []goir.TypeID{u8}, bIdx.ID())
	sLen := b1.AddOp(goir.OpSliceLen, i64, 0, 0, 0, 0, sl[0].ID())
	cLen := b1.AddOp(goir.OpSliceLen, i64, 0, 0, 0, 0, conv[0].ID())
	_, _ = b1.AddMemOp(goir.OpIfaceData, m13.ID(), 0, 0, 0, []goir.TypeID{p.AddBasicType(goir.TypeUnsafePtr)}, box[0].ID())
	sum1 := b1.AddOp(goir.OpAdd, i64, 0, 0, 0, 0, v1[0].ID(), sLen.ID())
	sum2 := b1.AddOp(goir.OpAdd, i64, 0, 0, 0, 0, sum1.ID(), cLen.ID())
	b1.Set(goir.Ret(sum2.ID()))
	_ = p.AddFunc(fb1)

	innerID := inner[0].Arg(0).ID()
	outerID := outer[0].Arg(0).ID()
	bigID := big[0].Arg(0).ID()
	slID := sl[0].Arg(0).ID()
	boxID := box[0].Arg(0).ID()
	convID := conv[0].Arg(0).ID()

	// (2) Truly escaping allocation returned across suspend MUST NOT get FlagCrossSuspend.
	fn2Sig := p.AddFuncType([]goir.TypeID{i64}, []goir.TypeID{ptrI64}, directive.CallConvGo, false)
	fb2 := p.NewFuncBuilder("example.com/dstackesc.EscapingCrossSuspend", fn2Sig)
	b2 := fb2.NewBlock()
	escA, m21 := b2.AddMemOp(goir.OpHeapAlloc, fb2.InitMem(), 0, 0, i64, []goir.TypeID{ptrI64})
	_, m22 := b2.AddMemOp(goir.OpStore, m21.ID(), 0, 0, 0, nil, escA[0].ID(), fb2.Param(0))
	_, _ = b2.AddCall(m22.ID(), symYield, nil)
	b2.Set(goir.Ret(escA[0].ID()))
	_ = p.AddFunc(fb2)
	escID := escA[0].Arg(0).ID()

	p.Freeze()

	var salt [32]byte
	facts := ipa.NewFactsFromSummaries([]*goir.RawSummary{
		{
			PkgPath: "example.com/dstackesc",
			Funcs: []goir.FuncSummary{
				{Sym: "example.com/dstackesc.Yield", LocalSuspend: true},
				{Sym: "example.com/dstackesc.NonEscCrossSuspend", DirectCalls: []string{"example.com/dstackesc.Yield"}},
				{Sym: "example.com/dstackesc.EscapingCrossSuspend", DirectCalls: []string{"example.com/dstackesc.Yield"}},
			},
		},
	}, salt)

	work := p.Derive()
	if err := escape.Run(work, facts, escape.Options{Cache: &ssa.Cache{}}); err != nil {
		t.Fatalf("escape.Run: %v", err)
	}
	if err := work.Verify(); err != nil {
		t.Fatalf("work.Verify: %v", err)
	}

	fn1 := work.Func("example.com/dstackesc.NonEscCrossSuspend")
	for _, tc := range []struct {
		name string
		id   ssa.ValueID
		want bool
	}{
		{"inner", innerID, true},
		{"outer", outerID, true},
		{"big(>512B)", bigID, false},
		{"slice16", slID, true},
		{"ifaceBox", boxID, true},
		{"mutConvert", convID, true},
	} {
		v := fn1.Value(tc.id)
		if got := v.HasFlag(goir.FlagCrossSuspend); got != tc.want {
			t.Fatalf("%s: FlagCrossSuspend=%v, want %v (op=%s flags=%#x)", tc.name, got, tc.want, v.Op(), v.Flags())
		}
		if v.HasFlag(goir.FlagDStack) || v.HasFlag(goir.FlagStackBuf) {
			t.Fatalf("%s: cross-suspend alloc must not set native stack flags (%#x)", tc.name, v.Flags())
		}
	}

	fn2 := work.Func("example.com/dstackesc.EscapingCrossSuspend")
	if v := fn2.Value(escID); v.HasFlag(goir.FlagCrossSuspend) {
		t.Fatalf("escaping alloc returned across suspend must NOT set FlagCrossSuspend (flags=%#x)", v.Flags())
	}
}
