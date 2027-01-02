package prove_test

import (
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/opt/prove"
	"github.com/xgo-dev/llgo/internal/ssa"
)

// TestProvePureLoadThroughReadOnlyNaturalLoop verifies that preheader-dominated
// loads (such as slice headers read from a struct field) survive strictly
// read-only natural loops to eliminate in-loop bounds checks, while loops with
// any store or call conservatively invalidate preheader loads.
func TestProvePureLoadThroughReadOnlyNaturalLoop(t *testing.T) {
	p := goir.NewPackage("example.com/pureloop", 8, 8)
	i64 := p.AddBasicType(goir.TypeInt64)
	boolT := p.AddBasicType(goir.TypeBool)
	sliceI64 := p.AddSliceType(i64)
	holderT := p.AddStructType("holder", []goir.FieldDesc{
		{Name: "s", TypeID: sliceI64},
	})
	ptrHolder := p.AddPointerType(holderT)
	ptrSlice := p.AddPointerType(sliceI64)
	ptrI64 := p.AddPointerType(i64)
	symMut := p.AddSymbol("example.com/pureloop.mayMutate")
	fbMut := p.NewFuncBuilder("example.com/pureloop.mayMutate", p.AddFuncType([]goir.TypeID{ptrHolder}, nil, directive.CallConvGo, false))
	_ = p.AddFunc(fbMut)

	buildLoopFn := func(name string, mutateMode int) {
		fb := p.NewFuncBuilder(name, p.AddFuncType([]goir.TypeID{ptrHolder}, []goir.TypeID{i64}, directive.CallConvGo, false))
		bEntry := fb.NewBlock()
		bHdr := fb.NewBlock()
		bBody := fb.NewBlock()
		bExit := fb.NewBlock()

		fAddr := bEntry.AddOp(goir.OpFieldAddr, ptrSlice, ssa.NoValue, 0, 0, 0, fb.Param(0))
		s0, m0 := bEntry.AddMemOp(goir.OpLoad, fb.InitMem(), 0, 0, 0, []goir.TypeID{sliceI64}, fAddr.ID())
		n0 := bEntry.AddOp(goir.OpSliceLen, i64, ssa.NoValue, 0, 0, 0, s0[0].ID())
		c0 := bEntry.AddConstInt(i64, 0)
		bEntry.Set(goir.Plain(bHdr.BlockID()))

		// Loop header: phi(i), phi(acc), phi(mem)
		iPhi := bHdr.AddPhi(i64, c0.ID())
		accPhi := bHdr.AddPhi(i64, c0.ID())
		mPhi := bHdr.AddPhi(p.MemType(), m0.ID())
		lt := bHdr.AddOp(goir.OpCmpLT, boolT, ssa.NoValue, 0, 0, 0, iPhi.ID(), n0.ID())
		bHdr.Set(goir.If(lt.ID(), bBody.BlockID(), bExit.BlockID()))

		// Loop body reloads h.s from the same fAddr and indexes h.s[i].
		sBody, mB1 := bBody.AddMemOp(goir.OpLoad, mPhi.ID(), 0, 0, 0, []goir.TypeID{sliceI64}, fAddr.ID())
		nBody := bBody.AddOp(goir.OpSliceLen, i64, ssa.NoValue, 0, 0, 0, sBody[0].ID())
		_, mB2 := bBody.AddMemOp(goir.OpBoundsCheck, mB1.ID(), 0, 0, 0, nil, iPhi.ID(), nBody.ID())
		elemP := bBody.AddOp(goir.OpIndexAddr, ptrI64, ssa.NoValue, 0, 0, 0, sBody[0].ID(), iPhi.ID())
		elemV, mB3 := bBody.AddMemOp(goir.OpLoad, mB2.ID(), 0, 0, 0, []goir.TypeID{i64}, elemP.ID())
		nextAcc := bBody.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, accPhi.ID(), elemV[0].ID())
		mEnd := mB3.ID()
		switch mutateMode {
		case 1: // Store inside loop must block preheader load forwarding.
			mS := bBody.AddOp(goir.OpStore, 0, mEnd, 0, 0, 0, elemP.ID(), nextAcc.ID())
			mEnd = mS.ID()
		case 2: // Call inside loop must block preheader load forwarding.
			_, mC := bBody.AddMemOp(goir.OpCall, mEnd, 0, symMut, 0, nil, fb.Param(0))
			mEnd = mC.ID()
		}
		c1 := bBody.AddConstInt(i64, 1)
		nextI := bBody.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, iPhi.ID(), c1.ID())
		bBody.Set(goir.Plain(bHdr.BlockID(),
			goir.PhiIncoming{Phi: iPhi.ID(), Value: nextI.ID()},
			goir.PhiIncoming{Phi: accPhi.ID(), Value: nextAcc.ID()},
			goir.PhiIncoming{Phi: mPhi.ID(), Value: mEnd},
		))

		bExit.Set(goir.Ret(accPhi.ID()))
		_ = p.AddFunc(fb)
	}

	buildLoopFn("example.com/pureloop.ReadOnlyLoop", 0)
	buildLoopFn("example.com/pureloop.GuardStoreLoop", 1)
	buildLoopFn("example.com/pureloop.GuardCallLoop", 2)

	if err := prove.Run(p, prove.Options{Cache: &ssa.Cache{}}); err != nil {
		t.Fatalf("prove.Run: %v", err)
	}
	if err := p.Verify(); err != nil {
		t.Fatalf("p.Verify: %v", err)
	}

	countBC := func(sym string) int {
		fn := p.Func(sym)
		n := 0
		for bi := range fn.NumBlocks() {
			b := fn.BlockAt(bi)
			for vi := range b.NumValues() {
				if b.Value(vi).Op() == goir.OpBoundsCheck {
					n++
				}
			}
		}
		return n
	}

	if got := countBC("example.com/pureloop.ReadOnlyLoop"); got != 0 {
		t.Fatalf("ReadOnlyLoop must eliminate in-loop OpBoundsCheck via preheader load forwarding, got %d:\n%s",
			got, p.Func("example.com/pureloop.ReadOnlyLoop").String())
	}
	if got := countBC("example.com/pureloop.GuardStoreLoop"); got != 1 {
		t.Fatalf("GuardStoreLoop MUST preserve OpBoundsCheck when loop contains OpStore, got %d", got)
	}
	if got := countBC("example.com/pureloop.GuardCallLoop"); got != 1 {
		t.Fatalf("GuardCallLoop MUST preserve OpBoundsCheck when loop contains OpCall, got %d", got)
	}
}
