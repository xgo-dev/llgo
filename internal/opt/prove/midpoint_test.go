package prove_test

import (
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/opt/prove"
	"github.com/xgo-dev/llgo/internal/ssa"
)

func countBoundsChecks(fn goir.Func) int {
	n := 0
	for bi := range fn.NumBlocks() {
		b := fn.Block(ssa.BlockID(bi))
		for vi := range b.NumValues() {
			if fn.Value(b.ValueID(vi)).Op() == goir.OpBoundsCheck {
				n++
			}
		}
	}
	return n
}

func TestProveBinarySearchMidpointBCE(t *testing.T) {
	type midKind uint8
	const (
		midUintAddShr     midKind = iota // int(uint(i+j) >> 1)
		midUintConvertAdd                // int((uint(i) + uint(j)) >> 1)
		midSignedDiv                     // (i + j) / 2 (overflow hazard)
	)

	buildAndProve := func(t *testing.T, name string, mid midKind, initJFromParam bool) goir.Func {
		t.Helper()
		p := goir.NewPackage("example.com/bsearch", 8, 8)
		intT := p.AddBasicType(goir.TypeInt)
		uintT := p.AddBasicType(goir.TypeUint)
		boolT := p.AddBasicType(goir.TypeBool)
		ptrInt := p.AddPointerType(intT)
		sliceT := p.AddSliceType(intT)

		sig := p.AddFuncType([]goir.TypeID{sliceT, intT, intT}, []goir.TypeID{intT}, directive.CallConvGo, false)
		fb := p.NewFuncBuilder("example.com/bsearch.Search", sig)

		bEntry, bHdr, bBody := fb.AddBlock(), fb.AddBlock(), fb.AddBlock()
		bLt, bGe, bJoin, bExit := fb.AddBlock(), fb.AddBlock(), fb.AddBlock(), fb.AddBlock()

		m0 := fb.InitMem()
		xParam, targetParam, initJParam := fb.Param(0), fb.Param(1), fb.Param(2)
		c0 := fb.AddConstInt(bEntry, intT, 0)
		c1 := fb.AddConstInt(bEntry, intT, 1)
		c2 := fb.AddConstInt(bEntry, intT, 2)
		c1u := fb.AddConstInt(bEntry, uintT, 1)
		nVal := fb.Block(bEntry).AddOp(goir.OpSliceLen, intT, ssa.NoValue, 0, 0, 0, xParam).ID()
		jInit := nVal
		if initJFromParam {
			jInit = initJParam
		}
		fb.SetBlock(bEntry, goir.Plain(bHdr))

		mPhi := fb.AddPhi(bHdr, p.MemType(), m0)
		iPhi := fb.AddPhi(bHdr, intT, c0)
		jPhi := fb.AddPhi(bHdr, intT, jInit)
		cond := fb.Block(bHdr).AddOp(goir.OpCmpLT, boolT, ssa.NoValue, 0, 0, 0, iPhi, jPhi)
		fb.SetBlock(bHdr, goir.If(cond.ID(), bBody, bExit))

		var hVal ssa.ValueID
		switch mid {
		case midUintAddShr:
			s := fb.Block(bBody).AddOp(goir.OpAdd, intT, ssa.NoValue, 0, 0, 0, iPhi, jPhi)
			u := fb.Block(bBody).AddOp(goir.OpConvert, uintT, ssa.NoValue, 0, 0, 0, s.ID())
			sh := fb.Block(bBody).AddOp(goir.OpShr, uintT, ssa.NoValue, 0, 0, 0, u.ID(), c1u)
			hVal = fb.Block(bBody).AddOp(goir.OpConvert, intT, ssa.NoValue, 0, 0, 0, sh.ID()).ID()
		case midUintConvertAdd:
			ui := fb.Block(bBody).AddOp(goir.OpConvert, uintT, ssa.NoValue, 0, 0, 0, iPhi)
			uj := fb.Block(bBody).AddOp(goir.OpConvert, uintT, ssa.NoValue, 0, 0, 0, jPhi)
			su := fb.Block(bBody).AddOp(goir.OpAdd, uintT, ssa.NoValue, 0, 0, 0, ui.ID(), uj.ID())
			sh := fb.Block(bBody).AddOp(goir.OpShr, uintT, ssa.NoValue, 0, 0, 0, su.ID(), c1u)
			hVal = fb.Block(bBody).AddOp(goir.OpConvert, intT, ssa.NoValue, 0, 0, 0, sh.ID()).ID()
		case midSignedDiv:
			s := fb.Block(bBody).AddOp(goir.OpAdd, intT, ssa.NoValue, 0, 0, 0, iPhi, jPhi)
			hVal = fb.Block(bBody).AddOp(goir.OpDiv, intT, ssa.NoValue, 0, 0, 0, s.ID(), c2).ID()
		}

		_, mBC := fb.Block(bBody).AddMemOp(goir.OpBoundsCheck, mPhi, 0, 0, 0, nil, hVal, nVal)
		pElem := fb.Block(bBody).AddOp(goir.OpIndexAddr, ptrInt, ssa.NoValue, 0, 0, 0, xParam, hVal)
		val := fb.Block(bBody).AddOp(goir.OpLoad, intT, mBC.ID(), 0, 0, 0, pElem.ID())
		ltTarget := fb.Block(bBody).AddOp(goir.OpCmpLT, boolT, ssa.NoValue, 0, 0, 0, val.ID(), targetParam)
		fb.SetBlock(bBody, goir.If(ltTarget.ID(), bLt, bGe))

		hPlus1 := fb.Block(bLt).AddOp(goir.OpAdd, intT, ssa.NoValue, 0, 0, 0, hVal, c1)
		fb.SetBlock(bLt, goir.Plain(bJoin))
		fb.SetBlock(bGe, goir.Plain(bJoin))
		iNext := fb.AddPhi(bJoin, intT, hPlus1.ID(), iPhi)
		jNext := fb.AddPhi(bJoin, intT, jPhi, hVal)
		fb.SetBlock(bJoin, goir.Plain(bHdr,
			goir.PhiIncoming{Phi: mPhi, Value: mBC.ID()},
			goir.PhiIncoming{Phi: iPhi, Value: iNext},
			goir.PhiIncoming{Phi: jPhi, Value: jNext},
		))
		fb.SetBlock(bExit, goir.Ret(iPhi))

		p.AddFunc(fb)
		p.Freeze()
		work := p.Derive()
		if err := prove.Run(work, prove.Options{}); err != nil {
			t.Fatalf("prove.Run(%s): %v", name, err)
		}
		if err := work.VerifyAndFreeze(); err != nil {
			t.Fatalf("VerifyAndFreeze(%s): %v", name, err)
		}
		return work.Func("example.com/bsearch.Search")
	}

	cases := []struct {
		name           string
		mid            midKind
		initJFromParam bool
		wantBC         int
	}{
		{"uint_add_shr", midUintAddShr, false, 0},
		{"uint_convert_add_shr", midUintConvertAdd, false, 0},
		{"signed_div2_overflow", midSignedDiv, false, 1},
		{"unbounded_j_param", midUintAddShr, true, 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fn := buildAndProve(t, tc.name, tc.mid, tc.initJFromParam)
			if got := countBoundsChecks(fn); got != tc.wantBC {
				t.Fatalf("%s: OpBoundsCheck count = %d, want %d\n%s", tc.name, got, tc.wantBC, fn)
			}
		})
	}
}

func TestProveNonNilAllocHelperCall(t *testing.T) {
	p := goir.NewPackage("example.com/allocret", 8, 8)
	i64T := p.AddBasicType(goir.TypeInt64)
	boolT := p.AddBasicType(goir.TypeBool)
	ptrI64 := p.AddPointerType(i64T)
	allocSig := p.AddFuncType(nil, []goir.TypeID{ptrI64}, directive.CallConvGo, false)
	maybeSig := p.AddFuncType([]goir.TypeID{boolT}, []goir.TypeID{ptrI64}, directive.CallConvGo, false)
	useSig := p.AddFuncType([]goir.TypeID{boolT}, []goir.TypeID{i64T}, directive.CallConvGo, false)

	fa := p.NewFuncBuilder("example.com/allocret.allocBox", allocSig)
	ab := fa.AddBlock()
	ar, _ := fa.Block(ab).AddMemOp(goir.OpHeapAlloc, fa.InitMem(), 0, 0, i64T, []goir.TypeID{ptrI64})
	fa.SetBlock(ab, goir.Ret(ar[0].ID()))
	p.AddFunc(fa)

	fm := p.NewFuncBuilder("example.com/allocret.maybeBox", maybeSig)
	mb0, mbNil, mbNew := fm.AddBlock(), fm.AddBlock(), fm.AddBlock()
	fm.SetBlock(mb0, goir.If(fm.Param(0), mbNew, mbNil))
	nilVal := fm.Block(mbNil).AddOp(goir.OpConstNil, ptrI64, ssa.NoValue, 0, 0, 0)
	fm.SetBlock(mbNil, goir.Ret(nilVal.ID()))
	mr, _ := fm.Block(mbNew).AddMemOp(goir.OpHeapAlloc, fm.InitMem(), 0, 0, i64T, []goir.TypeID{ptrI64})
	fm.SetBlock(mbNew, goir.Ret(mr[0].ID()))
	p.AddFunc(fm)

	fu := p.NewFuncBuilder("example.com/allocret.UseBoth", useSig)
	ub := fu.AddBlock()
	rAlloc, mA := fu.Block(ub).AddMemOp(goir.OpCall, fu.InitMem(), 0, p.InternSymbol("example.com/allocret.allocBox"), 0, []goir.TypeID{ptrI64})
	_, mA2 := fu.Block(ub).AddMemOp(goir.OpNilCheck, mA.ID(), 0, 0, 0, nil, rAlloc[0].ID())
	vA := fu.Block(ub).AddOp(goir.OpLoad, i64T, mA2.ID(), 0, 0, 0, rAlloc[0].ID())
	rMaybe, mM := fu.Block(ub).AddMemOp(goir.OpCall, mA2.ID(), 0, p.InternSymbol("example.com/allocret.maybeBox"), 0, []goir.TypeID{ptrI64}, fu.Param(0))
	_, mM2 := fu.Block(ub).AddMemOp(goir.OpNilCheck, mM.ID(), 0, 0, 0, nil, rMaybe[0].ID())
	vM := fu.Block(ub).AddOp(goir.OpLoad, i64T, mM2.ID(), 0, 0, 0, rMaybe[0].ID())
	sum := fu.Block(ub).AddOp(goir.OpAdd, i64T, ssa.NoValue, 0, 0, 0, vA.ID(), vM.ID())
	fu.SetBlock(ub, goir.Ret(sum.ID()))
	p.AddFunc(fu)
	p.Freeze()

	work := p.Derive()
	if err := prove.Run(work, prove.Options{}); err != nil {
		t.Fatalf("prove.Run: %v", err)
	}
	if err := work.VerifyAndFreeze(); err != nil {
		t.Fatalf("VerifyAndFreeze: %v", err)
	}
	gotFn := work.Func("example.com/allocret.UseBoth")
	nilChecks := 0
	for bi := range gotFn.NumBlocks() {
		b := gotFn.Block(ssa.BlockID(bi))
		for vi := range b.NumValues() {
			if gotFn.Value(b.ValueID(vi)).Op() == goir.OpNilCheck {
				nilChecks++
			}
		}
	}
	if nilChecks != 1 {
		t.Fatalf("UseBoth OpNilCheck count = %d, want 1 (allocBox elided, maybeBox retained)\n%s", nilChecks, gotFn)
	}
}
