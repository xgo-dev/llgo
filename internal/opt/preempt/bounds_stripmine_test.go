package preempt_test

import (
	"math"
	"testing"

	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/opt/preempt"
	"github.com/xgo-dev/llgo/internal/ssa"
)

// TestPreemptBoundsEdgeCases exercises signed/unsigned boundary, overflow,
// swapped-operand, inverted-branch, small-width, empty-trip, and child-budget
// paths in bounds.go so every soundness guard is directly verified.
func TestPreemptBoundsEdgeCases(t *testing.T) {
	type cfg struct {
		name         string
		kind         goir.TypeKind
		initVal      int64
		boundVal     int64
		step         int64
		op           goir.Op
		swapArgs     bool // bound <op> iv instead of iv <op> bound
		invertBranch bool // BlockIf(cond, exit, body) instead of (cond, body, exit)
		useSub       bool // OpSub(iv, -step) instead of OpAdd(iv, step)
		addCommuted  bool // OpAdd(step, iv) instead of OpAdd(iv, step)
		initFromOut  int  // 0=const, 1=outerIV, 2=const+outerIV
		midBound     int64
		wantPolls    int
	}

	build := func(c cfg) *goir.Package {
		p := goir.NewPackage("example.com/bnds", 8, 8)
		i64T := p.AddBasicType(goir.TypeInt64)
		inT := p.AddBasicType(c.kind)
		boolT := p.AddBasicType(goir.TypeBool)
		sig := p.AddFuncType([]goir.TypeID{i64T}, []goir.TypeID{i64T}, 0, false)

		fb := p.NewFuncBuilder("example.com/bnds.F", sig)
		b0 := fb.AddBlock()
		bOutHdr := fb.AddBlock()
		bMidHdr := fb.AddBlock()
		bInHdr := fb.AddBlock()
		bInBody := fb.AddBlock()
		bMidLatch := fb.AddBlock()
		bOutLatch := fb.AddBlock()
		bExit := fb.AddBlock()

		_ = fb.InitMem()
		nParam := fb.Param(0)
		c0 := fb.AddConstInt(b0, i64T, 0)
		cOne64 := fb.AddConstInt(b0, i64T, 1)
		midLim := c.midBound
		if midLim == 0 {
			midLim = 4
		}
		cMid0 := fb.AddConstInt(b0, inT, 0)
		cMidLim := fb.AddConstInt(b0, inT, midLim)
		cOneIn := fb.AddConstInt(b0, inT, 1)
		cInInit := fb.AddConstInt(b0, inT, c.initVal)
		cInBound := fb.AddConstInt(b0, inT, c.boundVal)
		cInStep := fb.AddConstInt(b0, inT, c.step)
		fb.SetBlock(b0, goir.Plain(bOutHdr))

		outI := fb.AddPhi(bOutHdr, i64T, c0)
		outAcc := fb.AddPhi(bOutHdr, i64T, c0)
		outCond := fb.Block(bOutHdr).AddOp(goir.OpCmpLT, boolT, ssa.NoValue, 0, 0, 0, outI, nParam)
		fb.SetBlock(bOutHdr, goir.If(outCond.ID(), bMidHdr, bExit))

		midI := fb.AddPhi(bMidHdr, inT, cMid0)
		midAcc := fb.AddPhi(bMidHdr, i64T, outAcc)
		midCond := fb.Block(bMidHdr).AddOp(goir.OpCmpLT, boolT, ssa.NoValue, 0, 0, 0, midI, cMidLim)
		initArg := cInInit
		switch c.initFromOut {
		case 1:
			initArg = midI
		case 2:
			initArg = fb.Block(bMidHdr).AddOp(goir.OpAdd, inT, ssa.NoValue, 0, 0, 0, cOneIn, midI).ID()
		}
		fb.SetBlock(bMidHdr, goir.If(midCond.ID(), bInHdr, bOutLatch))

		inJ := fb.AddPhi(bInHdr, inT, initArg)
		inAcc := fb.AddPhi(bInHdr, i64T, midAcc)
		lhs, rhs := inJ, cInBound
		if c.swapArgs {
			lhs, rhs = rhs, lhs
		}
		inCond := fb.Block(bInHdr).AddOp(c.op, boolT, ssa.NoValue, 0, 0, 0, lhs, rhs)
		if c.invertBranch {
			fb.SetBlock(bInHdr, goir.If(inCond.ID(), bMidLatch, bInBody))
		} else {
			fb.SetBlock(bInHdr, goir.If(inCond.ID(), bInBody, bMidLatch))
		}

		inAccNext := fb.Block(bInBody).AddOp(goir.OpAdd, i64T, ssa.NoValue, 0, 0, 0, inAcc, cOne64)
		var inJNext goir.Value
		switch {
		case c.useSub:
			cDec := fb.AddConstInt(bInBody, inT, -c.step)
			inJNext = fb.Block(bInBody).AddOp(goir.OpSub, inT, ssa.NoValue, 0, 0, 0, inJ, cDec)
		case c.addCommuted:
			inJNext = fb.Block(bInBody).AddOp(goir.OpAdd, inT, ssa.NoValue, 0, 0, 0, cInStep, inJ)
		default:
			inJNext = fb.Block(bInBody).AddOp(goir.OpAdd, inT, ssa.NoValue, 0, 0, 0, inJ, cInStep)
		}
		fb.SetBlock(bInBody, goir.Plain(bInHdr,
			goir.PhiIncoming{Phi: inJ, Value: inJNext.ID()},
			goir.PhiIncoming{Phi: inAcc, Value: inAccNext.ID()},
		))

		midINext := fb.Block(bMidLatch).AddOp(goir.OpAdd, inT, ssa.NoValue, 0, 0, 0, midI, cOneIn)
		fb.SetBlock(bMidLatch, goir.Plain(bMidHdr,
			goir.PhiIncoming{Phi: midI, Value: midINext.ID()},
			goir.PhiIncoming{Phi: midAcc, Value: inAcc},
		))

		outINext := fb.Block(bOutLatch).AddOp(goir.OpAdd, i64T, ssa.NoValue, 0, 0, 0, outI, cOne64)
		fb.SetBlock(bOutLatch, goir.Plain(bOutHdr,
			goir.PhiIncoming{Phi: outI, Value: outINext.ID()},
			goir.PhiIncoming{Phi: outAcc, Value: midAcc},
		))

		fb.SetBlock(bExit, goir.Ret(outAcc))
		p.AddFunc(fb)
		p.SetSummary(goir.ComputeSummary(p))
		p.Freeze()
		return p
	}

	cases := []cfg{
		// Small integer types & commuted/swapped/inverted forms (all elided -> 1 poll on outer).
		{name: "int8_swapped_gt", kind: goir.TypeInt8, initVal: 0, boundVal: 10, step: 1, op: goir.OpCmpGT, swapArgs: true, addCommuted: true, wantPolls: 1},
		{name: "int16_inverted_ge", kind: goir.TypeInt16, initVal: 0, boundVal: 10, step: 1, op: goir.OpCmpGE, invertBranch: true, wantPolls: 1},
		{name: "int32_inverted_lt_countdown", kind: goir.TypeInt32, initVal: 10, boundVal: 0, step: -1, op: goir.OpCmpLE, invertBranch: true, useSub: true, wantPolls: 1},
		{name: "int_outer_direct_init", kind: goir.TypeInt, initVal: 0, boundVal: 10, step: 1, op: goir.OpCmpLT, initFromOut: 1, wantPolls: 1},
		{name: "int64_commuted_outer_init", kind: goir.TypeInt64, initVal: 0, boundVal: 10, step: 1, op: goir.OpCmpLT, initFromOut: 2, wantPolls: 1},
		{name: "uint8_swapped_ge", kind: goir.TypeUint8, initVal: 0, boundVal: 10, step: 1, op: goir.OpCmpGE, swapArgs: true, wantPolls: 1},
		{name: "uint16_inverted_gt", kind: goir.TypeUint16, initVal: 0, boundVal: 10, step: 1, op: goir.OpCmpGT, invertBranch: true, wantPolls: 1},
		{name: "uint64_swapped_lt_down", kind: goir.TypeUint64, initVal: 10, boundVal: 0, step: -1, op: goir.OpCmpLT, swapArgs: true, useSub: true, wantPolls: 1},
		{name: "uint_swapped_le_down", kind: goir.TypeUint, initVal: 10, boundVal: 1, step: -1, op: goir.OpCmpLE, swapArgs: true, useSub: true, wantPolls: 1},
		{name: "uintptr_lt", kind: goir.TypeUintptr, initVal: 0, boundVal: 10, step: 1, op: goir.OpCmpLT, wantPolls: 1},
		// Already-satisfied / 0-trip cases (all elided -> 1 poll on outer).
		{name: "signed_lt_empty", kind: goir.TypeInt64, initVal: 10, boundVal: 5, step: 1, op: goir.OpCmpLT, wantPolls: 1},
		{name: "signed_le_empty", kind: goir.TypeInt64, initVal: 10, boundVal: 5, step: 1, op: goir.OpCmpLE, wantPolls: 1},
		{name: "signed_ne_empty_up", kind: goir.TypeInt64, initVal: 5, boundVal: 5, step: 1, op: goir.OpCmpNE, wantPolls: 1},
		{name: "signed_gt_empty", kind: goir.TypeInt64, initVal: 0, boundVal: 5, step: -1, op: goir.OpCmpGT, useSub: true, wantPolls: 1},
		{name: "signed_ge_empty", kind: goir.TypeInt64, initVal: 0, boundVal: 5, step: -1, op: goir.OpCmpGE, useSub: true, wantPolls: 1},
		{name: "signed_ne_empty_down", kind: goir.TypeInt64, initVal: 5, boundVal: 5, step: -1, op: goir.OpCmpNE, useSub: true, wantPolls: 1},
		{name: "unsigned_lt_empty", kind: goir.TypeUint32, initVal: 10, boundVal: 5, step: 1, op: goir.OpCmpLT, wantPolls: 1},
		{name: "unsigned_le_empty", kind: goir.TypeUint32, initVal: 10, boundVal: 5, step: 1, op: goir.OpCmpLE, wantPolls: 1},
		{name: "unsigned_gt_empty", kind: goir.TypeUint32, initVal: 0, boundVal: 5, step: -1, op: goir.OpCmpGT, useSub: true, wantPolls: 1},
		{name: "unsigned_ge_empty", kind: goir.TypeUint32, initVal: 0, boundVal: 5, step: -1, op: goir.OpCmpGE, useSub: true, wantPolls: 1},
		{name: "signed_eq_inverted_ne", kind: goir.TypeInt64, initVal: 0, boundVal: 10, step: 1, op: goir.OpCmpEQ, invertBranch: true, wantPolls: 1},
		// Wraparound / non-divisible / over-budget rejections (inner NOT elided -> 3 polls: outer, mid, inner).
		{name: "signed_le_max_wrap", kind: goir.TypeInt8, initVal: 120, boundVal: 127, step: 1, op: goir.OpCmpLE, wantPolls: 3},
		{name: "signed_lt_step_wrap", kind: goir.TypeInt8, initVal: 120, boundVal: 127, step: 2, op: goir.OpCmpLT, wantPolls: 3},
		{name: "signed_ne_nondiv", kind: goir.TypeInt64, initVal: 0, boundVal: 9, step: 2, op: goir.OpCmpNE, wantPolls: 3},
		{name: "signed_ne_over_budget", kind: goir.TypeInt64, initVal: 0, boundVal: 4000, step: 2, op: goir.OpCmpNE, wantPolls: 3},
		{name: "signed_gt_min_wrap", kind: goir.TypeInt8, initVal: -120, boundVal: -128, step: -2, op: goir.OpCmpGT, wantPolls: 3},
		{name: "signed_ge_min_wrap", kind: goir.TypeInt8, initVal: -120, boundVal: -128, step: -1, op: goir.OpCmpGE, wantPolls: 3},
		{name: "signed_down_ne_nondiv", kind: goir.TypeInt64, initVal: 9, boundVal: 0, step: -2, op: goir.OpCmpNE, useSub: true, wantPolls: 3},
		{name: "signed_down_gt_over", kind: goir.TypeInt64, initVal: 2000, boundVal: 0, step: -1, op: goir.OpCmpGT, useSub: true, wantPolls: 3},
		{name: "signed_down_ge_over", kind: goir.TypeInt64, initVal: 2000, boundVal: 0, step: -1, op: goir.OpCmpGE, useSub: true, wantPolls: 3},
		{name: "signed_down_ne_over", kind: goir.TypeInt64, initVal: 4000, boundVal: 0, step: -2, op: goir.OpCmpNE, useSub: true, wantPolls: 3},
		{name: "signed_le_over", kind: goir.TypeInt64, initVal: 0, boundVal: 2000, step: 1, op: goir.OpCmpLE, wantPolls: 3},
		{name: "signed_step_minint", kind: goir.TypeInt64, initVal: 0, boundVal: 10, step: math.MinInt64, op: goir.OpCmpGT, wantPolls: 3},
		{name: "unsigned_lt_wrap", kind: goir.TypeUint8, initVal: 250, boundVal: 255, step: 2, op: goir.OpCmpLT, wantPolls: 3},
		{name: "unsigned_le_wrap", kind: goir.TypeUint8, initVal: 250, boundVal: 255, step: 1, op: goir.OpCmpLE, wantPolls: 3},
		{name: "unsigned_lt_over", kind: goir.TypeUint32, initVal: 0, boundVal: 2000, step: 1, op: goir.OpCmpLT, wantPolls: 3},
		{name: "unsigned_le_over", kind: goir.TypeUint32, initVal: 0, boundVal: 2000, step: 1, op: goir.OpCmpLE, wantPolls: 3},
		{name: "unsigned_gt_wrap", kind: goir.TypeUint8, initVal: 5, boundVal: 0, step: -2, op: goir.OpCmpGT, wantPolls: 3},
		{name: "unsigned_ge_wrap", kind: goir.TypeUint8, initVal: 5, boundVal: 0, step: -1, op: goir.OpCmpGE, wantPolls: 3},
		{name: "unsigned_gt_over", kind: goir.TypeUint32, initVal: 2000, boundVal: 0, step: -1, op: goir.OpCmpGT, useSub: true, wantPolls: 3},
		{name: "unsigned_ge_over", kind: goir.TypeUint32, initVal: 2000, boundVal: 1, step: -1, op: goir.OpCmpGE, useSub: true, wantPolls: 3},
		{name: "child_product_over_1024", kind: goir.TypeInt64, initVal: 0, boundVal: 300, step: 1, op: goir.OpCmpLT, midBound: 10, wantPolls: 2},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pkg := build(tc)
			facts := buildActiveLoopPreemptFacts(pkg)
			w := pkg.Derive()
			if err := preempt.Run(w, facts, preempt.Options{}); err != nil {
				t.Fatalf("preempt.Run: %v", err)
			}
			if err := w.Verify(); err != nil {
				t.Fatalf("Verify: %v", err)
			}
			if got := countPreemptChecks(w.Func("example.com/bnds.F")); got != tc.wantPolls {
				t.Fatalf("got %d polls, want %d", got, tc.wantPolls)
			}
		})
	}
}

// TestPreemptStripMineVariantsAndRejections verifies counted strip-mining for
// swapped/inverted unit-stride headers, trip-counter strip-mining for
// non-unit-stride and descending pure loops, and clean fallback to direct
// polling for narrow <32-bit, early-exit, and panic-exit loops.
func TestPreemptStripMineVariantsAndRejections(t *testing.T) {
	buildLoop := func(kind goir.TypeKind, op goir.Op, swap, invert bool, step int64, earlyBreak, bodyPanic bool) *goir.Package {
		p := goir.NewPackage("example.com/smvar", 8, 8)
		tInt := p.AddBasicType(kind)
		boolT := p.AddBasicType(goir.TypeBool)
		sig := p.AddFuncType([]goir.TypeID{tInt}, []goir.TypeID{tInt}, 0, false)

		fb := p.NewFuncBuilder("example.com/smvar.Run", sig)
		b0 := fb.AddBlock()
		bHdr := fb.AddBlock()
		bBody := fb.AddBlock()
		bLatch := fb.AddBlock()
		bExit := fb.AddBlock()
		var bPanic ssa.BlockID
		if bodyPanic {
			bPanic = fb.AddBlock()
		}

		_ = fb.InitMem()
		lim := fb.Param(0)
		c0 := fb.AddConstInt(b0, tInt, 0)
		cStep := fb.AddConstInt(b0, tInt, step)
		c42 := fb.AddConstInt(b0, tInt, 42)
		fb.SetBlock(b0, goir.Plain(bHdr))

		iPhi := fb.AddPhi(bHdr, tInt, c0)
		sPhi := fb.AddPhi(bHdr, tInt, c0)
		lhs, rhs := iPhi, lim
		if swap {
			lhs, rhs = rhs, lhs
		}
		cond := fb.Block(bHdr).AddOp(op, boolT, ssa.NoValue, 0, 0, 0, lhs, rhs)
		if invert {
			fb.SetBlock(bHdr, goir.If(cond.ID(), bExit, bBody))
		} else {
			fb.SetBlock(bHdr, goir.If(cond.ID(), bBody, bExit))
		}

		sNext := fb.Block(bBody).AddOp(goir.OpAdd, tInt, ssa.NoValue, 0, 0, 0, sPhi, iPhi)
		if earlyBreak {
			hit := fb.Block(bBody).AddOp(goir.OpCmpEQ, boolT, ssa.NoValue, 0, 0, 0, iPhi, c42)
			fb.SetBlock(bBody, goir.If(hit.ID(), bExit, bLatch))
		} else if bodyPanic {
			hit := fb.Block(bBody).AddOp(goir.OpCmpEQ, boolT, ssa.NoValue, 0, 0, 0, iPhi, c42)
			fb.SetBlock(bBody, goir.If(hit.ID(), bPanic, bLatch))
			fb.SetBlock(bPanic, goir.Exit(c42))
		} else {
			fb.SetBlock(bBody, goir.Plain(bLatch))
		}

		iNext := fb.Block(bLatch).AddOp(goir.OpAdd, tInt, ssa.NoValue, 0, 0, 0, iPhi, cStep)
		fb.SetBlock(bLatch, goir.Plain(bHdr,
			goir.PhiIncoming{Phi: iPhi, Value: iNext.ID()},
			goir.PhiIncoming{Phi: sPhi, Value: sNext.ID()},
		))
		fb.SetBlock(bExit, goir.Ret(sPhi))
		p.AddFunc(fb)
		p.SetSummary(goir.ComputeSummary(p))
		p.Freeze()
		return p
	}

	cases := []struct {
		name       string
		kind       goir.TypeKind
		op         goir.Op
		swap       bool
		invert     bool
		step       int64
		earlyBreak bool
		bodyPanic  bool
		wantLoops  int // 2 = strip-mined, 1 = direct header poll
	}{
		{"u32_le_swapped_inverted", goir.TypeUint32, goir.OpCmpLT, true, true, 1, false, false, 2},
		{"u64_lt_swapped", goir.TypeUint64, goir.OpCmpGT, true, false, 1, false, false, 2},
		{"i32_le_normal", goir.TypeInt32, goir.OpCmpLE, false, false, 1, false, false, 2},
		{"i8_rejected_too_narrow", goir.TypeInt8, goir.OpCmpLT, false, false, 1, false, false, 1},
		{"stride2_counter_stripmined", goir.TypeInt64, goir.OpCmpLT, false, false, 2, false, false, 2},
		{"countdown_counter_stripmined", goir.TypeInt64, goir.OpCmpGT, false, false, -1, false, false, 2},
		{"early_break_rejected", goir.TypeInt64, goir.OpCmpLT, false, false, 1, true, false, 1},
		{"body_panic_rejected", goir.TypeInt64, goir.OpCmpLT, false, false, 1, false, true, 1},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pkg := buildLoop(tc.kind, tc.op, tc.swap, tc.invert, tc.step, tc.earlyBreak, tc.bodyPanic)
			facts := buildActiveLoopPreemptFacts(pkg)
			w := pkg.Derive()
			if err := preempt.Run(w, facts, preempt.Options{}); err != nil {
				t.Fatalf("preempt.Run: %v", err)
			}
			if err := w.Verify(); err != nil {
				t.Fatalf("Verify: %v", err)
			}
			fn := w.Func("example.com/smvar.Run")
			if got := countPreemptChecks(fn); got != 1 {
				t.Fatalf("expected 1 OpPreemptCheck, got %d", got)
			}
			if got := len(fn.Loops()); got != tc.wantLoops {
				t.Fatalf("got %d loops, want %d", got, tc.wantLoops)
			}
		})
	}
}

// TestPreemptStripMineRejectsMultiEntryGotoLoop verifies that a multi-entry
// loop (`if c { goto in }; for ; i < n; i++ { in: s++ }`) where the header does
// not dominate every block in L.Blocks is rejected by strip-mining and passes
// full SSA dominance verification via direct polling.
func TestPreemptStripMineRejectsMultiEntryGotoLoop(t *testing.T) {
	p := goir.NewPackage("example.com/multientry", 8, 8)
	boolT := p.AddBasicType(goir.TypeBool)
	i64T := p.AddBasicType(goir.TypeInt64)
	sig := p.AddFuncType([]goir.TypeID{boolT, i64T}, []goir.TypeID{i64T}, 0, false)

	fb := p.NewFuncBuilder("example.com/multientry.GotoIn", sig)
	b0 := fb.AddBlock()
	bPre := fb.AddBlock()
	bHdr := fb.AddBlock()
	bIn := fb.AddBlock()
	bExit := fb.AddBlock()

	_ = fb.InitMem()
	jumpIn := fb.Param(0)
	lim := fb.Param(1)
	c0 := fb.AddConstInt(b0, i64T, 0)
	c1 := fb.AddConstInt(b0, i64T, 1)
	fb.SetBlock(b0, goir.If(jumpIn, bIn, bPre))

	fb.SetBlock(bPre, goir.Plain(bHdr))

	// Natural loop header bHdr -> {bIn, bExit}, latch bIn -> bHdr, plus extra entry b0 -> bIn.
	iHdr := fb.AddPhi(bHdr, i64T, c0)
	sHdr := fb.AddPhi(bHdr, i64T, c0)
	cond := fb.Block(bHdr).AddOp(goir.OpCmpLT, boolT, ssa.NoValue, 0, 0, 0, iHdr, lim)
	fb.SetBlock(bHdr, goir.If(cond.ID(), bIn, bExit))

	iIn := fb.AddPhi(bIn, i64T, c0, iHdr)
	sIn := fb.AddPhi(bIn, i64T, c0, sHdr)
	sNext := fb.Block(bIn).AddOp(goir.OpAdd, i64T, ssa.NoValue, 0, 0, 0, sIn, c1)
	iNext := fb.Block(bIn).AddOp(goir.OpAdd, i64T, ssa.NoValue, 0, 0, 0, iIn, c1)
	fb.SetBlock(bIn, goir.Plain(bHdr,
		goir.PhiIncoming{Phi: iHdr, Value: iNext.ID()},
		goir.PhiIncoming{Phi: sHdr, Value: sNext.ID()},
	))
	fb.SetBlock(bExit, goir.Ret(sHdr))
	p.AddFunc(fb)
	p.SetSummary(goir.ComputeSummary(p))
	p.Freeze()

	facts := buildActiveLoopPreemptFacts(p)
	w := p.Derive()
	if err := preempt.Run(w, facts, preempt.Options{}); err != nil {
		t.Fatalf("preempt.Run(multientry): %v", err)
	}
	if err := w.Verify(); err != nil {
		t.Fatalf("Verify(multientry) failed (dominance violation?): %v\n%s", err, w.Func("example.com/multientry.GotoIn"))
	}
	fn := w.Func("example.com/multientry.GotoIn")
	if got := countPreemptChecks(fn); got < 1 {
		t.Fatalf("expected >= 1 direct OpPreemptCheck, got %d", got)
	}
	if got := len(fn.Loops()); got > 1 {
		t.Fatalf("multi-entry goto loop must NOT be strip-mined into nested loops, got %d loops:\n%s", got, fn)
	}
}

// TestPreemptCounterStripMineVariableStrideSieve verifies that a variable-stride
// inner sieve loop (`for j := start; j <= limit; j += step { buf[j] = 1 }`)
// receives trip-counter strip-mining into a 2-level loop nest with 1 outer
// OpPreemptCheck and passes full SSA verification.
func TestPreemptCounterStripMineVariableStrideSieve(t *testing.T) {
	p := goir.NewPackage("example.com/sieve", 8, 8)
	i64T := p.AddBasicType(goir.TypeInt64)
	u8T := p.AddBasicType(goir.TypeUint8)
	u8PtrT := p.AddPointerType(u8T)
	sliceT := p.AddSliceType(u8T)
	boolT := p.AddBasicType(goir.TypeBool)
	sig := p.AddFuncType([]goir.TypeID{sliceT, i64T, i64T, i64T}, []goir.TypeID{i64T}, 0, false)

	fb := p.NewFuncBuilder("example.com/sieve.Mark", sig)
	b0, bHdr, bBody, bExit := fb.AddBlock(), fb.AddBlock(), fb.AddBlock(), fb.AddBlock()
	m0 := fb.InitMem()
	buf := fb.Param(0)
	start := fb.Param(1)
	limit := fb.Param(2)
	step := fb.Param(3)
	cOne := fb.AddConstInt(b0, u8T, 1)
	fb.SetBlock(b0, goir.Plain(bHdr))

	mPhi := fb.AddPhi(bHdr, p.MemType(), m0)
	jPhi := fb.AddPhi(bHdr, i64T, start)
	cond := fb.Block(bHdr).AddOp(goir.OpCmpLE, boolT, ssa.NoValue, 0, 0, 0, jPhi, limit)
	fb.SetBlock(bHdr, goir.If(cond.ID(), bBody, bExit))

	elemPtr := fb.Block(bBody).AddOp(goir.OpIndexAddr, u8PtrT, ssa.NoValue, 0, 0, 0, buf, jPhi)
	_, m1 := fb.Block(bBody).AddMemOp(goir.OpStore, mPhi, 0, 0, 0, nil, elemPtr.ID(), cOne)
	jNext := fb.Block(bBody).AddOp(goir.OpAdd, i64T, ssa.NoValue, 0, 0, 0, jPhi, step)
	fb.SetBlock(bBody, goir.Plain(bHdr,
		goir.PhiIncoming{Phi: mPhi, Value: m1.ID()},
		goir.PhiIncoming{Phi: jPhi, Value: jNext.ID()},
	))
	fb.SetBlock(bExit, goir.Ret(jPhi))
	p.AddFunc(fb)
	p.SetSummary(goir.ComputeSummary(p))
	p.Freeze()

	facts := buildActiveLoopPreemptFacts(p)
	w := p.Derive()
	if err := preempt.Run(w, facts, preempt.Options{}); err != nil {
		t.Fatalf("preempt.Run(sieve): %v", err)
	}
	if err := w.Verify(); err != nil {
		t.Fatalf("Verify(sieve): %v\n%s", err, w.Func("example.com/sieve.Mark"))
	}
	fn := w.Func("example.com/sieve.Mark")
	if got := countPreemptChecks(fn); got != 1 {
		t.Fatalf("expected 1 outer OpPreemptCheck, got %d", got)
	}
	if got := len(fn.Loops()); got != 2 {
		t.Fatalf("expected variable-stride sieve loop to be counter-strip-mined into 2 loops, got %d:\n%s", got, fn)
	}
}
