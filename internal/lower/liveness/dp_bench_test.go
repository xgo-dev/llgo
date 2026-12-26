package liveness_test

import (
	"fmt"
	"math/rand"
	"testing"

	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower/liveness"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/internal/ssa"
)

type benchFixture struct {
	name string
	fn   *lir.Func
	in   liveness.RootInput
}

func buildSmallBenchFixture(withLoop bool) benchFixture {
	cgu := lir.NewCGU("bench.small", 8)
	voidT := cgu.AddType(lir.PhysVoid, 0, 1)
	i1 := cgu.AddType(lir.PhysI1, 1, 1)
	ptrT := cgu.AddType(lir.PhysPtr, 8, 8)
	i64 := cgu.AddType(lir.PhysI64, 8, 8)

	f := cgu.AddFunc(lir.FuncSpec{
		Sym: "bench.Small",
		Sig: lir.FuncSig{
			Params:  []lir.ParamSpec{{TypeID: i1}, {TypeID: ptrT}, {TypeID: ptrT}, {TypeID: ptrT}},
			Results: []lir.TypeID{i64},
		},
	})
	gcRoots := make(map[ssa.ValueID]bool, 8)
	baseOf := make(map[ssa.ValueID]ssa.ValueID, 4)
	safepoints := make(map[ssa.ValueID]bool, 4)

	b0 := f.AddBlock()
	cond := f.AddValue(b0, lir.OpParam, i1, 0, "")
	ptr0 := f.AddValue(b0, lir.OpParam, ptrT, 1, "")
	ptr1 := f.AddValue(b0, lir.OpParam, ptrT, 2, "")
	ptr2 := f.AddValue(b0, lir.OpParam, ptrT, 3, "")
	gcRoots[ptr0], gcRoots[ptr1], gcRoots[ptr2] = true, true, true
	ptr0f := f.AddValue(b0, lir.OpFieldPtr, ptrT, 8, "", ptr0)
	baseOf[ptr0f] = ptr0

	b1 := f.AddBlock()
	b2 := f.AddBlock()
	b3 := f.AddBlock()
	b4 := f.AddBlock()
	b5 := f.AddBlock()
	b6 := f.AddBlock()
	b7 := f.AddBlock()
	b8 := f.AddBlock()
	b9 := f.AddBlock()

	f.SetBlock(b0, lir.BlockIf, []ssa.ValueID{cond}, []ssa.BlockID{b1, b2})

	a1 := f.AddValue(b1, lir.OpCall, ptrT, 0, "rt.alloc")
	gcRoots[a1] = true
	sp1 := f.AddValue(b1, lir.OpCall, voidT, 0, "rt.sp1")
	safepoints[sp1] = true
	f.SetBlock(b1, lir.BlockPlain, nil, []ssa.BlockID{b3})

	a2 := f.AddValue(b2, lir.OpCall, ptrT, 0, "rt.alloc")
	gcRoots[a2] = true
	f.SetBlock(b2, lir.BlockPlain, nil, []ssa.BlockID{b3})

	phi := f.AddValue(b3, lir.OpPhi, ptrT, 0, "", a1, a2)
	gcRoots[phi] = true
	f.SetBlock(b3, lir.BlockPlain, nil, []ssa.BlockID{b4})

	if withLoop {
		b10 := f.AddBlock()
		b11 := f.AddBlock()
		lphi := f.AddValue(b4, lir.OpPhi, ptrT, 0, "")
		gcRoots[lphi] = true
		f.SetBlock(b4, lir.BlockIf, []ssa.ValueID{cond}, []ssa.BlockID{b5, b8})

		sp2 := f.AddValue(b5, lir.OpCall, voidT, 0, "rt.sp2", lphi)
		safepoints[sp2] = true
		f.SetBlock(b5, lir.BlockIf, []ssa.ValueID{cond}, []ssa.BlockID{b6, b7})

		n1 := f.AddValue(b6, lir.OpCall, ptrT, 0, "rt.alloc")
		gcRoots[n1] = true
		f.SetBlock(b6, lir.BlockPlain, nil, []ssa.BlockID{b10})

		f.SetBlock(b7, lir.BlockPlain, nil, []ssa.BlockID{b10})

		nphi := f.AddValue(b10, lir.OpPhi, ptrT, 0, "", n1, ptr1)
		gcRoots[nphi] = true
		f.SetBlock(b10, lir.BlockPlain, nil, []ssa.BlockID{b11})

		_ = f.AddValue(b11, lir.OpLoad, i64, 0, "", ptr0f)
		f.SetBlock(b11, lir.BlockPlain, nil, []ssa.BlockID{b4})
		f.SetValueArgs(lphi, phi, nphi)

		sp3 := f.AddValue(b8, lir.OpCall, voidT, 0, "rt.sp3")
		safepoints[sp3] = true
		f.SetBlock(b8, lir.BlockPlain, nil, []ssa.BlockID{b9})

		v1 := f.AddValue(b9, lir.OpLoad, i64, 0, "", lphi)
		v2 := f.AddValue(b9, lir.OpLoad, i64, 0, "", ptr2)
		sum := f.AddValue(b9, lir.OpIAdd, i64, 0, "", v1, v2)
		f.SetBlock(b9, lir.BlockRet, []ssa.ValueID{sum}, nil)
		return benchFixture{
			name: "SmallLoop_12B_24V",
			fn:   f,
			in:   liveness.RootInput{GCRoots: gcRoots, BaseOf: baseOf, Safepoints: safepoints},
		}
	}

	sp2 := f.AddValue(b4, lir.OpCall, voidT, 0, "rt.sp2")
	safepoints[sp2] = true
	f.SetBlock(b4, lir.BlockIf, []ssa.ValueID{cond}, []ssa.BlockID{b5, b6})

	v5 := f.AddValue(b5, lir.OpLoad, i64, 0, "", ptr0f)
	f.SetBlock(b5, lir.BlockPlain, nil, []ssa.BlockID{b7})

	v6 := f.AddValue(b6, lir.OpLoad, i64, 0, "", ptr1)
	f.SetBlock(b6, lir.BlockPlain, nil, []ssa.BlockID{b7})

	vphi := f.AddValue(b7, lir.OpPhi, i64, 0, "", v5, v6)
	sp3 := f.AddValue(b7, lir.OpCall, voidT, 0, "rt.sp3")
	safepoints[sp3] = true
	f.SetBlock(b7, lir.BlockPlain, nil, []ssa.BlockID{b8})

	v8 := f.AddValue(b8, lir.OpLoad, i64, 0, "", phi)
	s8 := f.AddValue(b8, lir.OpIAdd, i64, 0, "", vphi, v8)
	f.SetBlock(b8, lir.BlockPlain, nil, []ssa.BlockID{b9})

	v9 := f.AddValue(b9, lir.OpLoad, i64, 0, "", ptr2)
	sum := f.AddValue(b9, lir.OpIAdd, i64, 0, "", s8, v9)
	f.SetBlock(b9, lir.BlockRet, []ssa.ValueID{sum}, nil)

	return benchFixture{
		name: "Small_10B_20V",
		fn:   f,
		in:   liveness.RootInput{GCRoots: gcRoots, BaseOf: baseOf, Safepoints: safepoints},
	}
}

// buildStructuredLoopCFG constructs a realistic CFG of nRegions sequential
// regions (each containing a nested loop, diamond, and safepoints) totaling
// ~nRegions*5 blocks and ~nRegions*20 values.
func buildStructuredLoopCFG(name string, nRegions, rootsPerRegion int, seed int64) benchFixture {
	rng := rand.New(rand.NewSource(seed))
	cgu := lir.NewCGU("bench."+name, 8)
	voidT := cgu.AddType(lir.PhysVoid, 0, 1)
	i1 := cgu.AddType(lir.PhysI1, 1, 1)
	ptrT := cgu.AddType(lir.PhysPtr, 8, 8)
	i64 := cgu.AddType(lir.PhysI64, 8, 8)

	f := cgu.AddFunc(lir.FuncSpec{
		Sym: "bench." + name,
		Sig: lir.FuncSig{
			Params:  []lir.ParamSpec{{TypeID: i1}, {TypeID: ptrT}, {TypeID: ptrT}},
			Results: []lir.TypeID{i64},
		},
	})
	gcRoots := make(map[ssa.ValueID]bool, nRegions*rootsPerRegion+16)
	baseOf := make(map[ssa.ValueID]ssa.ValueID, nRegions*2)
	safepoints := make(map[ssa.ValueID]bool, nRegions*2)
	keepAlives := make(map[ssa.ValueID][]ssa.ValueID, nRegions/4+1)

	bEntry := f.AddBlock()
	cond := f.AddValue(bEntry, lir.OpParam, i1, 0, "")
	ptr0 := f.AddValue(bEntry, lir.OpParam, ptrT, 1, "")
	ptr1 := f.AddValue(bEntry, lir.OpParam, ptrT, 2, "")
	gcRoots[ptr0], gcRoots[ptr1] = true, true
	c0 := f.AddValue(bEntry, lir.OpConstInt, i64, 0, "")

	livePool := []ssa.ValueID{ptr0, ptr1}
	prevBlk := bEntry
	acc := c0

	for r := range nRegions {
		bHdr := f.AddBlock()
		bBody := f.AddBlock()
		bLeft := f.AddBlock()
		bRight := f.AddBlock()
		bLatch := f.AddBlock()
		bExit := f.AddBlock()

		f.SetBlock(prevBlk, lir.BlockPlain, nil, []ssa.BlockID{bHdr})

		hdrPtr := f.AddValue(bHdr, lir.OpPhi, ptrT, 0, "")
		hdrAcc := f.AddValue(bHdr, lir.OpPhi, i64, 0, "")
		gcRoots[hdrPtr] = true
		f.SetBlock(bHdr, lir.BlockIf, []ssa.ValueID{cond}, []ssa.BlockID{bBody, bExit})

		var lastAlloc ssa.ValueID = hdrPtr
		for k := range rootsPerRegion {
			a := f.AddValue(bBody, lir.OpCall, ptrT, 0, "rt.alloc")
			gcRoots[a] = true
			if k == 0 {
				fp := f.AddValue(bBody, lir.OpFieldPtr, ptrT, 16, "", a)
				baseOf[fp] = a
				lastAlloc = fp
			} else {
				lastAlloc = a
			}
		}
		spBody := f.AddValue(bBody, lir.OpCall, voidT, 0, "rt.spBody")
		safepoints[spBody] = true
		if r%4 == 0 {
			keepAlives[spBody] = []ssa.ValueID{livePool[rng.Intn(len(livePool))]}
		}
		f.SetBlock(bBody, lir.BlockIf, []ssa.ValueID{cond}, []ssa.BlockID{bLeft, bRight})

		vL := f.AddValue(bLeft, lir.OpLoad, i64, 0, "", lastAlloc)
		aL := f.AddValue(bLeft, lir.OpIAdd, i64, 0, "", hdrAcc, vL)
		f.SetBlock(bLeft, lir.BlockPlain, nil, []ssa.BlockID{bLatch})

		pick := livePool[rng.Intn(len(livePool))]
		vR := f.AddValue(bRight, lir.OpLoad, i64, 0, "", pick)
		aR := f.AddValue(bRight, lir.OpIAdd, i64, 0, "", hdrAcc, vR)
		f.SetBlock(bRight, lir.BlockPlain, nil, []ssa.BlockID{bLatch})

		mAcc := f.AddValue(bLatch, lir.OpPhi, i64, 0, "", aL, aR)
		spLatch := f.AddValue(bLatch, lir.OpCall, voidT, 0, "rt.spLatch")
		safepoints[spLatch] = true
		f.SetBlock(bLatch, lir.BlockIf, []ssa.ValueID{cond}, []ssa.BlockID{bHdr, bExit})

		f.SetValueArgs(hdrPtr, livePool[len(livePool)-1], lastAlloc)
		f.SetValueArgs(hdrAcc, acc, mAcc)

		exitAcc := f.AddValue(bExit, lir.OpPhi, i64, 0, "", hdrAcc, mAcc)
		// Keep a rolling window of live roots across neighboring regions.
		if len(livePool) > 12 {
			livePool = livePool[1:]
		}
		livePool = append(livePool, hdrPtr)
		acc = exitAcc
		prevBlk = bExit
	}

	// Consume final live pool entries so roots stay genuinely live.
	for _, p := range livePool {
		ld := f.AddValue(prevBlk, lir.OpLoad, i64, 0, "", p)
		acc = f.AddValue(prevBlk, lir.OpIAdd, i64, 0, "", acc, ld)
	}
	f.SetBlock(prevBlk, lir.BlockRet, []ssa.ValueID{acc}, nil)

	return benchFixture{
		name: name,
		fn:   f,
		in: liveness.RootInput{
			GCRoots:    gcRoots,
			BaseOf:     baseOf,
			Safepoints: safepoints,
			KeepAlives: keepAlives,
		},
	}
}

func buildDeepChainFixture(name string, nBlocks, nRoots, spStride int, reverseOrder bool) benchFixture {
	cgu := lir.NewCGU("bench."+name, 8)
	voidT := cgu.AddType(lir.PhysVoid, 0, 1)
	ptrT := cgu.AddType(lir.PhysPtr, 8, 8)
	i64 := cgu.AddType(lir.PhysI64, 8, 8)

	f := cgu.AddFunc(lir.FuncSpec{
		Sym: "bench." + name,
		Sig: lir.FuncSig{
			Params:  []lir.ParamSpec{{TypeID: ptrT}},
			Results: []lir.TypeID{i64},
		},
	})
	gcRoots := make(map[ssa.ValueID]bool, nRoots)
	safepoints := make(map[ssa.ValueID]bool, nBlocks/spStride+2)

	blks := make([]ssa.BlockID, nBlocks)
	for i := range nBlocks {
		blks[i] = f.AddBlock()
	}
	order := make([]ssa.BlockID, nBlocks)
	order[0] = blks[0]
	if reverseOrder {
		for i := 1; i < nBlocks; i++ {
			order[i] = blks[nBlocks-i]
		}
	} else {
		copy(order, blks)
	}

	b0 := order[0]
	roots := make([]ssa.ValueID, 0, nRoots)
	ptr0 := f.AddValue(b0, lir.OpParam, ptrT, 0, "")
	gcRoots[ptr0] = true
	roots = append(roots, ptr0)
	for i := 1; i < nRoots; i++ {
		r := f.AddValue(b0, lir.OpCall, ptrT, 0, "rt.alloc")
		gcRoots[r] = true
		roots = append(roots, r)
	}

	for i := 0; i < nBlocks-1; i++ {
		cur := order[i]
		if i%spStride == 0 {
			sp := f.AddValue(cur, lir.OpCall, voidT, 0, "rt.sp")
			safepoints[sp] = true
		} else {
			c1 := f.AddValue(cur, lir.OpConstInt, i64, int64(i), "")
			_ = f.AddValue(cur, lir.OpIAdd, i64, 0, "", c1, c1)
		}
		f.SetBlock(cur, lir.BlockPlain, nil, []ssa.BlockID{order[i+1]})
	}

	tail := order[nBlocks-1]
	acc := f.AddValue(tail, lir.OpConstInt, i64, 0, "")
	for _, r := range roots {
		ld := f.AddValue(tail, lir.OpLoad, i64, 0, "", r)
		acc = f.AddValue(tail, lir.OpIAdd, i64, 0, "", acc, ld)
	}
	f.SetBlock(tail, lir.BlockRet, []ssa.ValueID{acc}, nil)

	return benchFixture{
		name: name,
		fn:   f,
		in:   liveness.RootInput{GCRoots: gcRoots, Safepoints: safepoints},
	}
}

// buildGiantRangeGenFixture constructs a 2048-block state-machine CFG modeled
// after Go range-over-func / generated switch dispatchers (one outer loop with
// a 512-way switch of 4-block case arms, plus 1024+ roots).
func buildGiantRangeGenFixture() benchFixture {
	const numArms = 512
	cgu := lir.NewCGU("bench.rangegen", 8)
	voidT := cgu.AddType(lir.PhysVoid, 0, 1)
	i1 := cgu.AddType(lir.PhysI1, 1, 1)
	ptrT := cgu.AddType(lir.PhysPtr, 8, 8)
	i64 := cgu.AddType(lir.PhysI64, 8, 8)

	f := cgu.AddFunc(lir.FuncSpec{
		Sym: "bench.GiantRangeGen",
		Sig: lir.FuncSig{
			Params:  []lir.ParamSpec{{TypeID: i64}, {TypeID: i1}, {TypeID: ptrT}, {TypeID: ptrT}},
			Results: []lir.TypeID{i64},
		},
	})
	gcRoots := make(map[ssa.ValueID]bool, numArms*2+16)
	safepoints := make(map[ssa.ValueID]bool, numArms/2+16)

	bEntry := f.AddBlock()
	tag := f.AddValue(bEntry, lir.OpParam, i64, 0, "")
	cond := f.AddValue(bEntry, lir.OpParam, i1, 1, "")
	ptr0 := f.AddValue(bEntry, lir.OpParam, ptrT, 2, "")
	ptr1 := f.AddValue(bEntry, lir.OpParam, ptrT, 3, "")
	gcRoots[ptr0], gcRoots[ptr1] = true, true
	c0 := f.AddValue(bEntry, lir.OpConstInt, i64, 0, "")

	bLoop := f.AddBlock()
	bLatch := f.AddBlock()
	bExit := f.AddBlock()
	f.SetBlock(bEntry, lir.BlockPlain, nil, []ssa.BlockID{bLoop})

	accPhi := f.AddValue(bLoop, lir.OpPhi, i64, 0, "")
	ptrPhi := f.AddValue(bLoop, lir.OpPhi, ptrT, 0, "")
	gcRoots[ptrPhi] = true

	armEntries := make([]ssa.BlockID, numArms)
	cases := make([]int64, numArms)
	latchAccs := make([]ssa.ValueID, numArms)
	latchPtrs := make([]ssa.ValueID, numArms)

	for i := range numArms {
		bA := f.AddBlock()
		bB := f.AddBlock()
		bC := f.AddBlock()
		bD := f.AddBlock()
		armEntries[i] = bA
		cases[i] = int64(i)

		r1 := f.AddValue(bA, lir.OpCall, ptrT, 0, "rt.alloc")
		r2 := f.AddValue(bA, lir.OpCall, ptrT, 0, "rt.alloc")
		gcRoots[r1], gcRoots[r2] = true, true
		f.SetBlock(bA, lir.BlockIf, []ssa.ValueID{cond}, []ssa.BlockID{bB, bC})

		if i%2 == 0 {
			sp := f.AddValue(bB, lir.OpCall, voidT, 0, "rt.sp")
			safepoints[sp] = true
		}
		vB := f.AddValue(bB, lir.OpLoad, i64, 0, "", r1)
		f.SetBlock(bB, lir.BlockPlain, nil, []ssa.BlockID{bD})

		vC := f.AddValue(bC, lir.OpLoad, i64, 0, "", r2)
		f.SetBlock(bC, lir.BlockPlain, nil, []ssa.BlockID{bD})

		vD := f.AddValue(bD, lir.OpPhi, i64, 0, "", vB, vC)
		sum := f.AddValue(bD, lir.OpIAdd, i64, 0, "", accPhi, vD)
		f.SetBlock(bD, lir.BlockPlain, nil, []ssa.BlockID{bLatch})
		latchAccs[i] = sum
		latchPtrs[i] = r1
	}

	switchSuccs := make([]ssa.BlockID, numArms+1)
	copy(switchSuccs, armEntries)
	switchSuccs[numArms] = bExit
	f.SetBlock(bLoop, lir.BlockSwitch, []ssa.ValueID{tag}, switchSuccs, cases...)

	mAcc := f.AddValue(bLatch, lir.OpPhi, i64, 0, "", latchAccs...)
	mPtr := f.AddValue(bLatch, lir.OpPhi, ptrT, 0, "", latchPtrs...)
	gcRoots[mPtr] = true
	f.SetBlock(bLatch, lir.BlockIf, []ssa.ValueID{cond}, []ssa.BlockID{bLoop, bExit})

	f.SetValueArgs(accPhi, c0, mAcc)
	f.SetValueArgs(ptrPhi, ptr0, mPtr)

	outAcc := f.AddValue(bExit, lir.OpPhi, i64, 0, "", accPhi, mAcc)
	ld0 := f.AddValue(bExit, lir.OpLoad, i64, 0, "", ptr0)
	ld1 := f.AddValue(bExit, lir.OpLoad, i64, 0, "", ptr1)
	ld2 := f.AddValue(bExit, lir.OpLoad, i64, 0, "", ptrPhi)
	s1 := f.AddValue(bExit, lir.OpIAdd, i64, 0, "", outAcc, ld0)
	s2 := f.AddValue(bExit, lir.OpIAdd, i64, 0, "", ld1, ld2)
	res := f.AddValue(bExit, lir.OpIAdd, i64, 0, "", s1, s2)
	f.SetBlock(bExit, lir.BlockRet, []ssa.ValueID{res}, nil)

	return benchFixture{
		name: fmt.Sprintf("GiantRangeGen_%dB", f.NumBlocks()),
		fn:   f,
		in:   liveness.RootInput{GCRoots: gcRoots, Safepoints: safepoints},
	}
}

func BenchmarkAnalyzeMatrix(b *testing.B) {
	fixtures := []benchFixture{
		buildSmallBenchFixture(false),
		buildSmallBenchFixture(true),
		buildStructuredLoopCFG("Medium_80B_200V", 13, 2, 101),
		buildStructuredLoopCFG("Large_500B_2000V_Loops", 83, 4, 202),
		buildDeepChainFixture("DeepChain_1000B_Fwd", 1000, 40, 20, false),
		buildDeepChainFixture("DeepChain_1000B_Rev", 1000, 40, 20, true),
		buildGiantRangeGenFixture(),
	}
	caps := gc.ProfilePrecise.Caps()
	for _, fx := range fixtures {
		b.Run(fx.name, func(b *testing.B) {
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				if _, err := liveness.Analyze(fx.fn, fx.in, caps); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
