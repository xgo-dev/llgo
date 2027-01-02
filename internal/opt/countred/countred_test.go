package countred_test

import (
	"testing"

	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/opt/countred"
	"github.com/xgo-dev/llgo/internal/ssa"
)

func countU8Phis(fn goir.Func) int {
	n := 0
	for bi := range fn.NumBlocks() {
		b := fn.BlockAt(bi)
		for vi := range b.NumValues() {
			v := b.Value(vi)
			if v.Op() == goir.OpPhi && v.Type().Kind() == goir.TypeUint8 {
				n++
			}
		}
	}
	return n
}

func buildByteCountLoopPkg(wordSize int64, useWideMem bool, useBoolDelta bool, escapeMid bool, step int64) *goir.Package {
	p := goir.NewPackage("example.com/cnt", wordSize, wordSize)
	i64T := p.AddBasicType(goir.TypeInt64)
	u8T := p.AddBasicType(goir.TypeUint8)
	boolT := p.AddBasicType(goir.TypeBool)
	elemT := u8T
	if useWideMem {
		elemT = i64T
	}
	ptrElemT := p.AddPointerType(elemT)
	memT := p.MemType()
	sig := p.AddFuncType([]goir.TypeID{ptrElemT, i64T}, []goir.TypeID{i64T}, 0, false)

	fb := p.NewFuncBuilder("example.com/cnt.Scan", sig)
	b0 := fb.AddBlock()
	bHdr := fb.AddBlock()
	bBody := fb.AddBlock()
	bThen := fb.AddBlock()
	bLatch := fb.AddBlock()
	bExit := fb.AddBlock()

	initMem := fb.InitMem()
	base := fb.Param(0)
	n := fb.Param(1)
	c0 := fb.AddConstInt(b0, i64T, 0)
	c1 := fb.AddConstInt(b0, i64T, 1)
	cStep := fb.AddConstInt(b0, i64T, step)
	cA := fb.AddConstInt(b0, elemT, 'a')
	cDiff := fb.AddConstInt(b0, elemT, 32)
	fb.SetBlock(b0, goir.Plain(bHdr))

	iv := fb.AddPhi(bHdr, i64T, c0)
	cnt := fb.AddPhi(bHdr, i64T, c0)
	memHdr := fb.AddPhi(bHdr, memT, initMem)
	hdrCond := fb.Block(bHdr).AddOp(goir.OpCmpLT, boolT, ssa.NoValue, 0, 0, 0, iv, n)
	fb.SetBlock(bHdr, goir.If(hdrCond.ID(), bBody, bExit))

	elemPtr := fb.Block(bBody).AddOp(goir.OpIndexAddr, ptrElemT, ssa.NoValue, 0, 0, 0, base, iv)
	val := fb.Block(bBody).AddOp(goir.OpLoad, elemT, memHdr, 0, 0, 0, elemPtr.ID())
	isMatch := fb.Block(bBody).AddOp(goir.OpCmpGE, boolT, ssa.NoValue, 0, 0, 0, val.ID(), cA)

	if useBoolDelta {
		delta := fb.Block(bBody).AddOp(goir.OpConvert, i64T, ssa.NoValue, 0, 0, 0, isMatch.ID())
		cntNext := fb.Block(bBody).AddOp(goir.OpAdd, i64T, ssa.NoValue, 0, 0, 0, cnt, delta.ID())
		ivNext := fb.Block(bBody).AddOp(goir.OpAdd, i64T, ssa.NoValue, 0, 0, 0, iv, cStep)
		fb.SetBlock(bBody, goir.Plain(bHdr).WithEdgePhis(0,
			goir.PhiIncoming{Phi: iv, Value: ivNext.ID()},
			goir.PhiIncoming{Phi: cnt, Value: cntNext.ID()},
			goir.PhiIncoming{Phi: memHdr, Value: memHdr},
		))
		fb.SetBlock(bThen, goir.Plain(bLatch))
		fb.SetBlock(bLatch, goir.Ret(c0))
		fb.SetBlock(bExit, goir.Ret(cnt))
		p.AddFunc(fb)
		return p
	}

	fb.SetBlock(bBody, goir.If(isMatch.ID(), bThen, bLatch))

	upper := fb.Block(bThen).AddOp(goir.OpSub, elemT, ssa.NoValue, 0, 0, 0, val.ID(), cDiff)
	mem2 := fb.Block(bThen).AddOp(goir.OpStore, memT, memHdr, 0, 0, 0, elemPtr.ID(), upper.ID())
	cntInc := fb.Block(bThen).AddOp(goir.OpAdd, i64T, ssa.NoValue, 0, 0, 0, cnt, c1)
	if escapeMid {
		// Force a non-reduction use of cntInc inside the loop.
		chk := fb.Block(bThen).AddOp(goir.OpConvert, elemT, ssa.NoValue, 0, 0, 0, cntInc.ID())
		mem2 = fb.Block(bThen).AddOp(goir.OpStore, memT, mem2.ID(), 0, 0, 0, elemPtr.ID(), chk.ID())
	}
	fb.SetBlock(bThen, goir.Plain(bLatch))

	cntJoin := fb.AddPhi(bLatch, i64T, cnt, cntInc.ID())
	memJoin := fb.AddPhi(bLatch, memT, memHdr, mem2.ID())
	ivNext := fb.Block(bLatch).AddOp(goir.OpAdd, i64T, ssa.NoValue, 0, 0, 0, iv, cStep)
	fb.SetBlock(bLatch, goir.Plain(bHdr).WithEdgePhis(0,
		goir.PhiIncoming{Phi: iv, Value: ivNext.ID()},
		goir.PhiIncoming{Phi: cnt, Value: cntJoin},
		goir.PhiIncoming{Phi: memHdr, Value: memJoin},
	))
	fb.SetBlock(bExit, goir.Ret(cnt))
	p.AddFunc(fb)
	return p
}

func TestCountRedStripMineAndDisqualification(t *testing.T) {
	t.Run("narrow_branch_count", func(t *testing.T) {
		p := buildByteCountLoopPkg(8, false, false, false, 1)
		if err := p.Verify(); err != nil {
			t.Fatalf("input Verify: %v", err)
		}
		if err := countred.Run(p, countred.Options{}); err != nil {
			t.Fatalf("countred.Run: %v", err)
		}
		if err := p.Verify(); err != nil {
			t.Fatalf("output Verify: %v", err)
		}
		fn := p.Func("example.com/cnt.Scan")
		if got := countU8Phis(fn); got < 2 {
			t.Fatalf("expected strip-mined uint8 inner accumulator + merge phis (>=2), got %d", got)
		}
		if len(fn.Loops()) < 2 {
			t.Fatalf("expected nested outer+inner strip-mined loops (>=2), got %d", len(fn.Loops()))
		}
	})

	t.Run("narrow_bool_delta", func(t *testing.T) {
		p := buildByteCountLoopPkg(8, false, true, false, 1)
		if err := p.Verify(); err != nil {
			t.Fatalf("input Verify: %v", err)
		}
		if err := countred.Run(p, countred.Options{}); err != nil {
			t.Fatalf("countred.Run: %v", err)
		}
		if err := p.Verify(); err != nil {
			t.Fatalf("output Verify: %v", err)
		}
		fn := p.Func("example.com/cnt.Scan")
		if got := countU8Phis(fn); got < 1 {
			t.Fatalf("expected strip-mined uint8 accumulator phi, got %d", got)
		}
	})

	disqual := []struct {
		name      string
		wordSize  int64
		wideMem   bool
		escapeMid bool
		step      int64
	}{
		{"wide_mem_only", 8, true, false, 1},
		{"escaped_intermediate_count", 8, false, true, 1},
		{"non_unit_step", 8, false, false, 2},
		{"32bit_target", 4, false, false, 1},
	}
	for _, tc := range disqual {
		t.Run(tc.name, func(t *testing.T) {
			p := buildByteCountLoopPkg(tc.wordSize, tc.wideMem, false, tc.escapeMid, tc.step)
			if err := p.Verify(); err != nil {
				t.Fatalf("input Verify: %v", err)
			}
			if err := countred.Run(p, countred.Options{}); err != nil {
				t.Fatalf("countred.Run: %v", err)
			}
			if err := p.Verify(); err != nil {
				t.Fatalf("output Verify: %v", err)
			}
			if got := countU8Phis(p.Func("example.com/cnt.Scan")); got != 0 {
				t.Fatalf("expected no strip-mining (%s), got %d uint8 phis", tc.name, got)
			}
		})
	}
}
