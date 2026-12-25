// Formal Verification: Bit-for-bit equivalence proof between the
// SCC-DP / flat-arena / worklist liveness solver and the classic iterative
// bitvector fixpoint reference oracle across all adversarial CFG shapes,
// 5,000 randomized CFGs, and explicit negative mutants.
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

// buildRandomCFG synthesizes a diverse CFG with deterministic PRNG seed
// combining reducible loops, irreducible 2-entry loops, self-loops, BlockInvoke
// unwind edges + OpLandingPad, dead unreachable blocks/cycles, multi-hop BaseOf,
// KeepAlives, and both <=64 and >64 root counts.
func buildRandomCFG(seed int64) (*lir.Func, liveness.RootInput) {
	rng := rand.New(rand.NewSource(seed))
	cgu := lir.NewCGU("rand.cfg", 8)
	voidT := cgu.AddType(lir.PhysVoid, 0, 1)
	i1 := cgu.AddType(lir.PhysI1, 1, 1)
	ptrT := cgu.AddType(lir.PhysPtr, 8, 8)
	i64 := cgu.AddType(lir.PhysI64, 8, 8)

	// Mix small/medium (Engine A <=64 roots) and wide (Engine B >64 roots) cases.
	wide := seed%12 == 0
	nReach := 3 + rng.Intn(18)
	if wide {
		nReach = 8 + rng.Intn(12)
	}
	nDead := 0
	if rng.Intn(4) == 0 {
		nDead = 1 + rng.Intn(4)
	}
	hasUnwind := rng.Intn(3) == 0
	nTotal := nReach + nDead
	if hasUnwind {
		nTotal++
	}

	f := cgu.AddFunc(lir.FuncSpec{
		Sym: fmt.Sprintf("rand.F_%d", seed),
		Sig: lir.FuncSig{
			Params:  []lir.ParamSpec{{TypeID: i1}, {TypeID: ptrT}, {TypeID: ptrT}},
			Results: []lir.TypeID{i64},
		},
	})
	blks := make([]ssa.BlockID, nTotal)
	for i := range nTotal {
		blks[i] = f.AddBlock()
	}

	// Randomly permute non-entry block IDs to stress non-RPO / reverse ordering.
	perm := make([]ssa.BlockID, nReach)
	perm[0] = blks[0]
	for i := 1; i < nReach; i++ {
		perm[i] = blks[i]
	}
	if rng.Intn(2) == 0 && nReach > 2 {
		rng.Shuffle(nReach-1, func(i, j int) {
			perm[1+i], perm[1+j] = perm[1+j], perm[1+i]
		})
	}

	var lpadBlk ssa.BlockID
	if hasUnwind {
		lpadBlk = blks[nReach]
	}
	deadStart := nReach
	if hasUnwind {
		deadStart++
	}

	gcRoots := make(map[ssa.ValueID]bool)
	baseOf := make(map[ssa.ValueID]ssa.ValueID)
	safepoints := make(map[ssa.ValueID]bool)
	keepAlives := make(map[ssa.ValueID][]ssa.ValueID)

	b0 := perm[0]
	cond := f.AddValue(b0, lir.OpParam, i1, 0, "")
	ptr0 := f.AddValue(b0, lir.OpParam, ptrT, 1, "")
	ptr1 := f.AddValue(b0, lir.OpParam, ptrT, 2, "")
	gcRoots[ptr0], gcRoots[ptr1] = true, true
	globalPtrs := []ssa.ValueID{ptr0, ptr1}

	initAllocs := 1 + rng.Intn(5)
	if wide {
		initAllocs = 70 + rng.Intn(40)
	}
	for range initAllocs {
		a := f.AddValue(b0, lir.OpCall, ptrT, 0, "rt.alloc")
		gcRoots[a] = true
		globalPtrs = append(globalPtrs, a)
		if rng.Intn(5) == 0 {
			d1 := f.AddValue(b0, lir.OpFieldPtr, ptrT, 8, "", a)
			baseOf[d1] = a
			globalPtrs = append(globalPtrs, d1)
			if rng.Intn(2) == 0 {
				d2 := f.AddValue(b0, lir.OpFieldPtr, ptrT, 16, "", d1)
				baseOf[d2] = d1
				globalPtrs = append(globalPtrs, d2)
			}
		}
	}

	// Build arbitrary CFG edges among perm[0..nReach-1] (including back-edges,
	// self-loops, cross-edges creating irreducible 2-entry loops, and invokes).
	invokeCall := make([]ssa.ValueID, nReach)
	for i := range nReach {
		b := perm[i]
		if i == nReach-1 {
			// Exit block returns sum of random roots.
			acc := f.AddValue(b, lir.OpConstInt, i64, 0, "")
			nUse := 1 + rng.Intn(3)
			for range nUse {
				p := globalPtrs[rng.Intn(len(globalPtrs))]
				ld := f.AddValue(b, lir.OpLoad, i64, 0, "", p)
				acc = f.AddValue(b, lir.OpIAdd, i64, 0, "", acc, ld)
			}
			f.SetBlock(b, lir.BlockRet, []ssa.ValueID{acc}, nil)
			continue
		}

		// Local values, safepoints, and uses before terminator.
		localPtrs := make([]ssa.ValueID, 0, 3)
		nOps := 1 + rng.Intn(4)
		for range nOps {
			switch rng.Intn(4) {
			case 0:
				a := f.AddValue(b, lir.OpCall, ptrT, 0, "rt.alloc")
				gcRoots[a] = true
				localPtrs = append(localPtrs, a)
			case 1:
				sp := f.AddValue(b, lir.OpCall, voidT, 0, "rt.sp")
				safepoints[sp] = true
				if rng.Intn(4) == 0 {
					ka := globalPtrs[rng.Intn(len(globalPtrs))]
					keepAlives[sp] = append(keepAlives[sp], ka)
				}
			case 2:
				src := globalPtrs[rng.Intn(len(globalPtrs))]
				if len(localPtrs) > 0 && rng.Intn(2) == 0 {
					src = localPtrs[rng.Intn(len(localPtrs))]
				}
				_ = f.AddValue(b, lir.OpLoad, i64, 0, "", src)
			default:
				src := globalPtrs[rng.Intn(len(globalPtrs))]
				d := f.AddValue(b, lir.OpFieldPtr, ptrT, 8, "", src)
				baseOf[d] = src
				localPtrs = append(localPtrs, d)
			}
		}

		if hasUnwind && i > 0 && rng.Intn(4) == 0 {
			inv := f.AddValue(b, lir.OpCall, ptrT, 0, "rt.invoke")
			gcRoots[inv] = true
			safepoints[inv] = true
			invokeCall[i] = inv
			f.SetBlock(b, lir.BlockInvoke, []ssa.ValueID{inv}, []ssa.BlockID{perm[i+1], lpadBlk})
			continue
		}

		// Choose 1 or 2 successors (never targeting entry block perm[0]).
		pickTarget := func() ssa.BlockID {
			if nReach == 2 {
				return perm[1]
			}
			// Allow forward, back-edge, self-loop, or irreducible cross-edge.
			return perm[1+rng.Intn(nReach-1)]
		}
		if rng.Intn(3) == 0 {
			tgt := perm[i+1]
			if i > 0 && rng.Intn(3) == 0 {
				tgt = pickTarget()
			}
			f.SetBlock(b, lir.BlockPlain, nil, []ssa.BlockID{tgt})
		} else {
			t0 := perm[i+1]
			t1 := pickTarget()
			if i > 0 && rng.Intn(4) == 0 {
				t0 = pickTarget()
			}
			f.SetBlock(b, lir.BlockIf, []ssa.ValueID{cond}, []ssa.BlockID{t0, t1})
		}
	}

	// Populate landing pad (uses a global root so unwind-edge propagation matters!).
	if hasUnwind {
		lp := f.AddValue(lpadBlk, lir.OpLandingPad, ptrT, 0, "")
		uRoot := globalPtrs[rng.Intn(len(globalPtrs))]
		_ = f.AddValue(lpadBlk, lir.OpLoad, i64, 0, "", uRoot)
		spLP := f.AddValue(lpadBlk, lir.OpCall, voidT, 0, "rt.cleanup")
		safepoints[spLP] = true
		_ = f.AddValue(lpadBlk, lir.OpLoad, i64, 0, "", globalPtrs[rng.Intn(len(globalPtrs))])
		_ = f.AddValue(lpadBlk, lir.OpResume, voidT, 0, "", lp)
		f.SetBlock(lpadBlk, lir.BlockUnreachable, nil, nil)
	}

	// Populate dead unreachable blocks (including unreachable cycles and safepoints).
	for di := range nDead {
		db := blks[deadStart+di]
		spD := f.AddValue(db, lir.OpCall, voidT, 0, "rt.deadsp")
		safepoints[spD] = true
		_ = f.AddValue(db, lir.OpLoad, i64, 0, "", globalPtrs[rng.Intn(len(globalPtrs))])
		if di+1 < nDead {
			f.SetBlock(db, lir.BlockIf, []ssa.ValueID{cond}, []ssa.BlockID{blks[deadStart+di+1], blks[deadStart]})
		} else {
			f.SetBlock(db, lir.BlockPlain, nil, []ssa.BlockID{blks[deadStart]})
		}
	}

	// Attach OpPhis to select multi-pred reachable blocks (at block start by adding
	// before non-Phi? lir.Block appends values, so we place Phis in a dedicated
	// pre-wired block when testing exact Phi edge liveness -- here add Phi-heavy
	// shapes in dedicated subtests and edge cases).
	_ = invokeCall

	in := liveness.RootInput{
		GCRoots:    gcRoots,
		BaseOf:     baseOf,
		Safepoints: safepoints,
		KeepAlives: keepAlives,
	}
	return f, in
}

func TestFormalLivenessDPEquivalence(t *testing.T) {
	t.Run("EdgeCaseCFGShapes", func(t *testing.T) {
		runEdgeCaseCFGShapes(t)
	})

	t.Run("Randomized5000CFGs", func(t *testing.T) {
		const totalCFGs = 5000
		for seed := int64(1); seed <= totalCFGs; seed++ {
			f, in := buildRandomCFG(seed)
			assertBitExactEquivalence(t, fmt.Sprintf("rand_seed_%d", seed), f, in)
		}
	})

	t.Run("NegativeMutants", func(t *testing.T) {
		runNegativeMutants(t)
	})
}

func runEdgeCaseCFGShapes(t *testing.T) {
	t.Helper()

	// 1. Irreducible 2-entry loop with OpPhis on both entries (both <=64 and >64 roots).
	for _, extraRoots := range []int{0, 72} {
		t.Run(fmt.Sprintf("Irreducible2EntryLoop_extra%d", extraRoots), func(t *testing.T) {
			cgu := lir.NewCGU("edge.irred", 8)
			voidT := cgu.AddType(lir.PhysVoid, 0, 1)
			i1 := cgu.AddType(lir.PhysI1, 1, 1)
			ptrT := cgu.AddType(lir.PhysPtr, 8, 8)
			i64 := cgu.AddType(lir.PhysI64, 8, 8)
			f := cgu.AddFunc(lir.FuncSpec{
				Sym: "edge.Irred",
				Sig: lir.FuncSig{
					Params:  []lir.ParamSpec{{TypeID: i1}, {TypeID: ptrT}, {TypeID: ptrT}, {TypeID: ptrT}},
					Results: []lir.TypeID{i64},
				},
			})
			b0, bA, bB, bExit := f.AddBlock(), f.AddBlock(), f.AddBlock(), f.AddBlock()
			cond := f.AddValue(b0, lir.OpParam, i1, 0, "")
			ptr0 := f.AddValue(b0, lir.OpParam, ptrT, 1, "")
			ptr1 := f.AddValue(b0, lir.OpParam, ptrT, 2, "")
			ptr2 := f.AddValue(b0, lir.OpParam, ptrT, 3, "")
			gcRoots := map[ssa.ValueID]bool{ptr0: true, ptr1: true, ptr2: true}
			for range extraRoots {
				r := f.AddValue(b0, lir.OpCall, ptrT, 0, "rt.alloc")
				gcRoots[r] = true
			}
			f.SetBlock(b0, lir.BlockIf, []ssa.ValueID{cond}, []ssa.BlockID{bA, bB})

			phiA := f.AddValue(bA, lir.OpPhi, ptrT, 0, "")
			gcRoots[phiA] = true
			spA := f.AddValue(bA, lir.OpCall, voidT, 0, "rt.spA")
			f.SetBlock(bA, lir.BlockIf, []ssa.ValueID{cond}, []ssa.BlockID{bB, bExit})

			phiB := f.AddValue(bB, lir.OpPhi, ptrT, 0, "")
			gcRoots[phiB] = true
			spB := f.AddValue(bB, lir.OpCall, voidT, 0, "rt.spB")
			_ = f.AddValue(bB, lir.OpLoad, i64, 0, "", ptr2)
			f.SetBlock(bB, lir.BlockIf, []ssa.ValueID{cond}, []ssa.BlockID{bA, bExit})

			f.SetValueArgs(phiA, ptr0, phiB)
			f.SetValueArgs(phiB, ptr1, phiA)

			outPhi := f.AddValue(bExit, lir.OpPhi, ptrT, 0, "", phiA, phiB)
			gcRoots[outPhi] = true
			res := f.AddValue(bExit, lir.OpLoad, i64, 0, "", outPhi)
			f.SetBlock(bExit, lir.BlockRet, []ssa.ValueID{res}, nil)

			if err := cgu.Verify(); err != nil {
				t.Fatalf("CGU.Verify: %v", err)
			}
			assertBitExactEquivalence(t, "irreducible", f, liveness.RootInput{
				GCRoots:    gcRoots,
				Safepoints: map[ssa.ValueID]bool{spA: true, spB: true},
			})
		})
	}

	// 2. Self-loop with self-referencing OpPhi and external exit (both <=64 and >64 roots).
	for _, extraRoots := range []int{0, 70} {
		t.Run(fmt.Sprintf("SelfLoop_extra%d", extraRoots), func(t *testing.T) {
			cgu := lir.NewCGU("edge.self", 8)
			voidT := cgu.AddType(lir.PhysVoid, 0, 1)
			i1 := cgu.AddType(lir.PhysI1, 1, 1)
			ptrT := cgu.AddType(lir.PhysPtr, 8, 8)
			i64 := cgu.AddType(lir.PhysI64, 8, 8)
			f := cgu.AddFunc(lir.FuncSpec{
				Sym: "edge.SelfLoop",
				Sig: lir.FuncSig{
					Params:  []lir.ParamSpec{{TypeID: i1}, {TypeID: ptrT}, {TypeID: ptrT}},
					Results: []lir.TypeID{i64},
				},
			})
			b0, bSelf, bExit := f.AddBlock(), f.AddBlock(), f.AddBlock()
			cond := f.AddValue(b0, lir.OpParam, i1, 0, "")
			ptr0 := f.AddValue(b0, lir.OpParam, ptrT, 1, "")
			ptr1 := f.AddValue(b0, lir.OpParam, ptrT, 2, "")
			gcRoots := map[ssa.ValueID]bool{ptr0: true, ptr1: true}
			for range extraRoots {
				r := f.AddValue(b0, lir.OpCall, ptrT, 0, "rt.alloc")
				gcRoots[r] = true
			}
			f.SetBlock(b0, lir.BlockPlain, nil, []ssa.BlockID{bSelf})

			phi := f.AddValue(bSelf, lir.OpPhi, ptrT, 0, "")
			gcRoots[phi] = true
			sp := f.AddValue(bSelf, lir.OpCall, voidT, 0, "rt.sp")
			nxt := f.AddValue(bSelf, lir.OpCall, ptrT, 0, "rt.next")
			gcRoots[nxt] = true
			_ = f.AddValue(bSelf, lir.OpLoad, i64, 0, "", ptr1)
			f.SetBlock(bSelf, lir.BlockIf, []ssa.ValueID{cond}, []ssa.BlockID{bSelf, bExit})
			f.SetValueArgs(phi, ptr0, nxt)

			res := f.AddValue(bExit, lir.OpLoad, i64, 0, "", phi)
			f.SetBlock(bExit, lir.BlockRet, []ssa.ValueID{res}, nil)

			if err := cgu.Verify(); err != nil {
				t.Fatalf("CGU.Verify: %v", err)
			}
			assertBitExactEquivalence(t, "selfloop", f, liveness.RootInput{
				GCRoots:    gcRoots,
				Safepoints: map[ssa.ValueID]bool{sp: true, nxt: true},
			})
		})
	}

	// 3. BlockInvoke with OpLandingPad (root live ONLY on unwind edge, invoke
	//    result live ONLY on normal edge).
	t.Run("BlockInvokeUnwindAndLandingPad", func(t *testing.T) {
		cgu := lir.NewCGU("edge.invoke", 8)
		voidT := cgu.AddType(lir.PhysVoid, 0, 1)
		ptrT := cgu.AddType(lir.PhysPtr, 8, 8)
		i64 := cgu.AddType(lir.PhysI64, 8, 8)
		f := cgu.AddFunc(lir.FuncSpec{
			Sym: "edge.Invoke",
			Sig: lir.FuncSig{
				Params:  []lir.ParamSpec{{TypeID: ptrT}, {TypeID: ptrT}},
				Results: []lir.TypeID{i64},
			},
		})
		b0, bNorm, bUnw := f.AddBlock(), f.AddBlock(), f.AddBlock()
		pNorm := f.AddValue(b0, lir.OpParam, ptrT, 0, "")
		pUnw := f.AddValue(b0, lir.OpParam, ptrT, 1, "")
		inv := f.AddValue(b0, lir.OpCall, ptrT, 0, "rt.mayPanic")
		f.SetBlock(b0, lir.BlockInvoke, []ssa.ValueID{inv}, []ssa.BlockID{bNorm, bUnw})

		spNorm := f.AddValue(bNorm, lir.OpCall, voidT, 0, "rt.spNorm")
		v1 := f.AddValue(bNorm, lir.OpLoad, i64, 0, "", pNorm)
		v2 := f.AddValue(bNorm, lir.OpLoad, i64, 0, "", inv)
		sum := f.AddValue(bNorm, lir.OpIAdd, i64, 0, "", v1, v2)
		f.SetBlock(bNorm, lir.BlockRet, []ssa.ValueID{sum}, nil)

		lp := f.AddValue(bUnw, lir.OpLandingPad, ptrT, 0, "")
		spUnw := f.AddValue(bUnw, lir.OpCall, voidT, 0, "rt.cleanup")
		_ = f.AddValue(bUnw, lir.OpLoad, i64, 0, "", pUnw)
		_ = f.AddValue(bUnw, lir.OpResume, voidT, 0, "", lp)
		f.SetBlock(bUnw, lir.BlockUnreachable, nil, nil)

		if err := cgu.Verify(); err != nil {
			t.Fatalf("CGU.Verify: %v", err)
		}
		assertBitExactEquivalence(t, "invoke", f, liveness.RootInput{
			GCRoots:    map[ssa.ValueID]bool{pNorm: true, pUnw: true, inv: true},
			Safepoints: map[ssa.ValueID]bool{inv: true, spNorm: true, spUnw: true},
		})
	})

	// 4. 64-way switch fanout with per-arm Phi merge.
	t.Run("Switch64WayFanout", func(t *testing.T) {
		f, in, _, _ := buildLargePhiFanIn(64, 2)
		assertBitExactEquivalence(t, "switch64", f, in)
	})

	// 5. 500-block deep chains (forward-numbered AND reverse-numbered) + nested loops + wide >1024 values.
	t.Run("DeepChainsAndWideSets", func(t *testing.T) {
		for _, fx := range []benchFixture{
			buildSmallBenchFixture(false),
			buildSmallBenchFixture(true),
			buildStructuredLoopCFG("NestedLoops_100B", 16, 5, 77),
			buildDeepChainFixture("Chain500_Fwd", 500, 32, 10, false),
			buildDeepChainFixture("Chain500_Rev", 500, 32, 10, true),
			buildDeepChainFixture("Chain500_Wide80_Rev", 500, 80, 25, true),
		} {
			assertBitExactEquivalence(t, fx.name, fx.fn, fx.in)
		}
	})

	// 6. Wide active-root coloring (>64 active roots, both <=8 and >8 live per SP,
	//    plus single-block fast path for <=64 and >64 roots, and >1024 SSA values).
	t.Run("WideActiveColoringAndSingleBlock", func(t *testing.T) {
		cgu := lir.NewCGU("edge.wide", 8)
		voidT := cgu.AddType(lir.PhysVoid, 0, 1)
		ptrT := cgu.AddType(lir.PhysPtr, 8, 8)
		i64 := cgu.AddType(lir.PhysI64, 8, 8)
		f := cgu.AddFunc(lir.FuncSpec{
			Sym: "edge.WideSingleBlock",
			Sig: lir.FuncSig{Results: []lir.TypeID{i64}},
		})
		b0 := f.AddBlock()
		gcRoots := make(map[ssa.ValueID]bool, 1100)
		safepoints := make(map[ssa.ValueID]bool, 16)
		keepAlives := make(map[ssa.ValueID][]ssa.ValueID, 4)
		var roots []ssa.ValueID
		for range 1050 {
			r := f.AddValue(b0, lir.OpCall, ptrT, 0, "rt.alloc")
			gcRoots[r] = true
			roots = append(roots, r)
		}
		// SP1: 20 simultaneously live roots (>8 triggers word-OR path in colorMultiRoots).
		sp1 := f.AddValue(b0, lir.OpCall, voidT, 0, "rt.sp1")
		safepoints[sp1] = true
		acc := f.AddValue(b0, lir.OpConstInt, i64, 0, "")
		for i := range 20 {
			ld := f.AddValue(b0, lir.OpLoad, i64, 0, "", roots[i])
			acc = f.AddValue(b0, lir.OpIAdd, i64, 0, "", acc, ld)
		}
		// SP2..SP15: 6 live roots each (<=8 triggers pairwise path) pushing active roots > 64.
		for g := range 14 {
			sp := f.AddValue(b0, lir.OpCall, voidT, 0, "rt.spSmall")
			safepoints[sp] = true
			if g == 0 {
				keepAlives[sp] = []ssa.ValueID{roots[900]}
			}
			for j := range 6 {
				idx := 20 + g*6 + j
				ld := f.AddValue(b0, lir.OpLoad, i64, 0, "", roots[idx])
				acc = f.AddValue(b0, lir.OpIAdd, i64, 0, "", acc, ld)
			}
		}
		f.SetBlock(b0, lir.BlockRet, []ssa.ValueID{acc}, nil)
		assertBitExactEquivalence(t, "wide_single_block", f, liveness.RootInput{
			GCRoots:    gcRoots,
			Safepoints: safepoints,
			KeepAlives: keepAlives,
		})
	})

	// 7. Dead unreachable blocks including unreachable cycle + unreachable safepoint.
	t.Run("DeadUnreachableBlocksAndCycle", func(t *testing.T) {
		cgu := lir.NewCGU("edge.dead", 8)
		voidT := cgu.AddType(lir.PhysVoid, 0, 1)
		i1 := cgu.AddType(lir.PhysI1, 1, 1)
		ptrT := cgu.AddType(lir.PhysPtr, 8, 8)
		i64 := cgu.AddType(lir.PhysI64, 8, 8)
		f := cgu.AddFunc(lir.FuncSpec{
			Sym: "edge.Dead",
			Sig: lir.FuncSig{
				Params:  []lir.ParamSpec{{TypeID: i1}, {TypeID: ptrT}, {TypeID: ptrT}},
				Results: []lir.TypeID{i64},
			},
		})
		b0, bD1, bD2 := f.AddBlock(), f.AddBlock(), f.AddBlock()
		cond := f.AddValue(b0, lir.OpParam, i1, 0, "")
		ptr0 := f.AddValue(b0, lir.OpParam, ptrT, 1, "")
		ptr1 := f.AddValue(b0, lir.OpParam, ptrT, 2, "")
		sp0 := f.AddValue(b0, lir.OpCall, voidT, 0, "rt.sp0")
		v0 := f.AddValue(b0, lir.OpLoad, i64, 0, "", ptr0)
		f.SetBlock(b0, lir.BlockRet, []ssa.ValueID{v0}, nil)

		spD1 := f.AddValue(bD1, lir.OpCall, voidT, 0, "rt.spD1")
		f.SetBlock(bD1, lir.BlockPlain, nil, []ssa.BlockID{bD2})

		_ = f.AddValue(bD2, lir.OpLoad, i64, 0, "", ptr1)
		f.SetBlock(bD2, lir.BlockIf, []ssa.ValueID{cond}, []ssa.BlockID{bD1, bD2})

		assertBitExactEquivalence(t, "dead_unreachable_cycle", f, liveness.RootInput{
			GCRoots:    map[ssa.ValueID]bool{ptr0: true, ptr1: true},
			Safepoints: map[ssa.ValueID]bool{sp0: true, spD1: true},
		})
	})
}

// runNegativeMutants proves our equivalence verifier catches:
//  1. Missed back-edge propagation (single-pass solver on a loop)
//  2. Missed BlockInvoke unwind-edge propagation
//  3. Missed unreachable-block propagation
func runNegativeMutants(t *testing.T) {
	t.Helper()

	t.Run("CatchesMissedBackEdgePropagation", func(t *testing.T) {
		fx := buildSmallBenchFixture(true) // loop with ptr0f used in b11 and back-edge to b4
		snap, err := liveness.ComputeBlockLivenessForTest(fx.fn, fx.in)
		if err != nil {
			t.Fatalf("ComputeBlockLivenessForTest: %v", err)
		}
		got, err := liveness.Analyze(fx.fn, fx.in, gc.ProfilePrecise.Caps())
		if err != nil {
			t.Fatalf("Analyze: %v", err)
		}
		mutWant := classicFixpointOracle(fx.fn, fx.in, oracleMutant{singlePassOnly: true})
		if err := compareBlockAndPlan("mutant_backedge", snap, got, mutWant); err == nil {
			t.Fatal("equivalence checker failed to detect missed back-edge propagation mutant")
		}
	})

	t.Run("CatchesMissedInvokeUnwindEdgePropagation", func(t *testing.T) {
		cgu := lir.NewCGU("mut.invoke", 8)
		voidT := cgu.AddType(lir.PhysVoid, 0, 1)
		ptrT := cgu.AddType(lir.PhysPtr, 8, 8)
		i64 := cgu.AddType(lir.PhysI64, 8, 8)
		f := cgu.AddFunc(lir.FuncSpec{
			Sym: "mut.Invoke",
			Sig: lir.FuncSig{
				Params:  []lir.ParamSpec{{TypeID: ptrT}},
				Results: []lir.TypeID{i64},
			},
		})
		b0, bNorm, bUnw := f.AddBlock(), f.AddBlock(), f.AddBlock()
		pUnw := f.AddValue(b0, lir.OpParam, ptrT, 0, "")
		inv := f.AddValue(b0, lir.OpCall, voidT, 0, "rt.mayPanic")
		f.SetBlock(b0, lir.BlockInvoke, []ssa.ValueID{inv}, []ssa.BlockID{bNorm, bUnw})

		c0 := f.AddValue(bNorm, lir.OpConstInt, i64, 0, "")
		f.SetBlock(bNorm, lir.BlockRet, []ssa.ValueID{c0}, nil)

		lp := f.AddValue(bUnw, lir.OpLandingPad, ptrT, 0, "")
		_ = f.AddValue(bUnw, lir.OpLoad, i64, 0, "", pUnw)
		_ = f.AddValue(bUnw, lir.OpResume, voidT, 0, "", lp)
		f.SetBlock(bUnw, lir.BlockUnreachable, nil, nil)

		in := liveness.RootInput{
			GCRoots:    map[ssa.ValueID]bool{pUnw: true},
			Safepoints: map[ssa.ValueID]bool{inv: true},
		}
		snap, err := liveness.ComputeBlockLivenessForTest(f, in)
		if err != nil {
			t.Fatalf("ComputeBlockLivenessForTest: %v", err)
		}
		got, err := liveness.Analyze(f, in, gc.ProfilePrecise.Caps())
		if err != nil {
			t.Fatalf("Analyze: %v", err)
		}
		mutWant := classicFixpointOracle(f, in, oracleMutant{dropInvokeUnwind: true})
		if err := compareBlockAndPlan("mutant_unwind", snap, got, mutWant); err == nil {
			t.Fatal("equivalence checker failed to detect missed BlockInvoke unwind-edge propagation mutant")
		}
	})

	t.Run("CatchesMissedUnreachableBlockPropagation", func(t *testing.T) {
		cgu := lir.NewCGU("mut.dead", 8)
		voidT := cgu.AddType(lir.PhysVoid, 0, 1)
		ptrT := cgu.AddType(lir.PhysPtr, 8, 8)
		i64 := cgu.AddType(lir.PhysI64, 8, 8)
		f := cgu.AddFunc(lir.FuncSpec{
			Sym: "mut.Dead",
			Sig: lir.FuncSig{
				Params:  []lir.ParamSpec{{TypeID: ptrT}},
				Results: []lir.TypeID{i64},
			},
		})
		b0, bD1, bD2 := f.AddBlock(), f.AddBlock(), f.AddBlock()
		ptr0 := f.AddValue(b0, lir.OpParam, ptrT, 0, "")
		c0 := f.AddValue(b0, lir.OpConstInt, i64, 0, "")
		f.SetBlock(b0, lir.BlockRet, []ssa.ValueID{c0}, nil)

		spD := f.AddValue(bD1, lir.OpCall, voidT, 0, "rt.deadSP")
		f.SetBlock(bD1, lir.BlockPlain, nil, []ssa.BlockID{bD2})
		rD := f.AddValue(bD2, lir.OpLoad, i64, 0, "", ptr0)
		f.SetBlock(bD2, lir.BlockRet, []ssa.ValueID{rD}, nil)

		in := liveness.RootInput{
			GCRoots:    map[ssa.ValueID]bool{ptr0: true},
			Safepoints: map[ssa.ValueID]bool{spD: true},
		}
		snap, err := liveness.ComputeBlockLivenessForTest(f, in)
		if err != nil {
			t.Fatalf("ComputeBlockLivenessForTest: %v", err)
		}
		got, err := liveness.Analyze(f, in, gc.ProfilePrecise.Caps())
		if err != nil {
			t.Fatalf("Analyze: %v", err)
		}
		mutWant := classicFixpointOracle(f, in, oracleMutant{skipUnreachable: true})
		if err := compareBlockAndPlan("mutant_unreachable", snap, got, mutWant); err == nil {
			t.Fatal("equivalence checker failed to detect missed unreachable-block propagation mutant")
		}
	})
}

func TestLivenessValidationAndBoundaryCoverage(t *testing.T) {
	caps := gc.ProfilePrecise.Caps()
	if _, err := liveness.Analyze(nil, liveness.RootInput{}, caps); err == nil {
		t.Fatal("expected error for nil lir.Func")
	}

	cgu := lir.NewCGU("val.err", 8)
	voidT := cgu.AddType(lir.PhysVoid, 0, 1)
	ptrT := cgu.AddType(lir.PhysPtr, 8, 8)
	f := cgu.AddFunc(lir.FuncSpec{
		Sym: "val.Err",
		Sig: lir.FuncSig{Params: []lir.ParamSpec{{TypeID: ptrT}}},
	})
	b0 := f.AddBlock()
	ptr0 := f.AddValue(b0, lir.OpParam, ptrT, 0, "")
	d1 := f.AddValue(b0, lir.OpFieldPtr, ptrT, 8, "", ptr0)
	d2 := f.AddValue(b0, lir.OpFieldPtr, ptrT, 16, "", d1)
	sp := f.AddValue(b0, lir.OpCall, voidT, 0, "rt.sp")
	f.SetBlock(b0, lir.BlockRet, nil, nil)

	badID := ssa.ValueID(9999)
	cases := []struct {
		name string
		in   liveness.RootInput
	}{
		{"invalid_gcroot", liveness.RootInput{GCRoots: map[ssa.ValueID]bool{badID: true}, Safepoints: map[ssa.ValueID]bool{sp: true}}},
		{"invalid_baseof_key", liveness.RootInput{BaseOf: map[ssa.ValueID]ssa.ValueID{badID: ptr0}, Safepoints: map[ssa.ValueID]bool{sp: true}}},
		{"invalid_baseof_val", liveness.RootInput{BaseOf: map[ssa.ValueID]ssa.ValueID{d1: badID}, Safepoints: map[ssa.ValueID]bool{sp: true}}},
		{"invalid_safepoint", liveness.RootInput{GCRoots: map[ssa.ValueID]bool{ptr0: true}, Safepoints: map[ssa.ValueID]bool{badID: true}}},
		{"invalid_keepalive_anchor", liveness.RootInput{GCRoots: map[ssa.ValueID]bool{ptr0: true}, Safepoints: map[ssa.ValueID]bool{sp: true}, KeepAlives: map[ssa.ValueID][]ssa.ValueID{badID: {ptr0}}}},
		{"invalid_keepalive_val", liveness.RootInput{GCRoots: map[ssa.ValueID]bool{ptr0: true}, Safepoints: map[ssa.ValueID]bool{sp: true}, KeepAlives: map[ssa.ValueID][]ssa.ValueID{sp: {badID}}}},
		{"baseof_cycle_gcroot", liveness.RootInput{GCRoots: map[ssa.ValueID]bool{d1: true}, BaseOf: map[ssa.ValueID]ssa.ValueID{d1: d2, d2: d1}, Safepoints: map[ssa.ValueID]bool{sp: true}}},
		{"baseof_cycle_derived", liveness.RootInput{GCRoots: map[ssa.ValueID]bool{ptr0: true}, BaseOf: map[ssa.ValueID]ssa.ValueID{d1: d2, d2: d1}, Safepoints: map[ssa.ValueID]bool{sp: true}}},
	}
	for _, tc := range cases {
		if _, err := liveness.Analyze(f, tc.in, caps); err == nil {
			t.Errorf("%s: expected error, got nil", tc.name)
		}
	}

	// False-only safepoints / zero roots / derived-only GCRoot (BaseOf[d1]=ptr0, GCRoots[d1]=true).
	if plan, err := liveness.Analyze(f, liveness.RootInput{
		GCRoots:    map[ssa.ValueID]bool{ptr0: false},
		Safepoints: map[ssa.ValueID]bool{sp: false},
	}, caps); err != nil || plan.ShadowSlots != 0 {
		t.Fatalf("false-only inputs: got slots=%d err=%v", plan.ShadowSlots, err)
	}
	if plan, err := liveness.Analyze(f, liveness.RootInput{
		BaseOf:     map[ssa.ValueID]ssa.ValueID{d1: ptr0},
		Safepoints: map[ssa.ValueID]bool{sp: true},
	}, caps); err != nil || plan.ShadowSlots != 0 {
		t.Fatalf("unrooted BaseOf: got slots=%d err=%v", plan.ShadowSlots, err)
	}
	// Multi-root zero-active safepoints (70 roots, none live across sp).
	cgu2 := lir.NewCGU("val.zeroactive", 8)
	v2 := cgu2.AddType(lir.PhysVoid, 0, 1)
	ptrT2 := cgu2.AddType(lir.PhysPtr, 8, 8)
	f2 := cgu2.AddFunc(lir.FuncSpec{Sym: "val.ZeroActive"})
	b := f2.AddBlock()
	roots2 := make(map[ssa.ValueID]bool, 70)
	for range 70 {
		roots2[f2.AddValue(b, lir.OpCall, ptrT2, 0, "rt.alloc")] = true
	}
	sp2 := f2.AddValue(b, lir.OpCall, v2, 0, "rt.sp")
	f2.SetBlock(b, lir.BlockRet, nil, nil)
	assertBitExactEquivalence(t, "multi_zero_active", f2, liveness.RootInput{
		GCRoots:    roots2,
		Safepoints: map[ssa.ValueID]bool{sp2: true},
	})
}
