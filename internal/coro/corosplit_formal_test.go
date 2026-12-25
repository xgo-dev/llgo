// Formal Verification (Group 8 - CoroSplit with Real FrameLayout.PtrBitmap Scanner):
// Executable reference interpreter comparing unsplit vs Stage 5 stackless CoroSplit
// execution, where the GC scanner consumes ONLY the real `coro.FrameLayout` artifact
// (`ABI`, `PtrData`, `PtrBitmap`) and raw frame word arrays -- NEVER reading Go struct
// fields directly! Thus any missing spill pointer bit in `PtrBitmap` is immediately
// caught, ready to accept real Stage 5 `coro.Lower` outputs directly in Phase 0.
//
// Verified properties:
//  1. Non-suspending fast path: 0 heap frame allocations, exact trace & result.
//  2. Suspending path: lazy frame allocation, pointer-first `coro.FrameLayout`
//     packing, dead-slot zeroing before suspend, exact resume & trace equivalence.
//  3. Nested parent-suspends-while-child-runs: `PtrBitmap` bit 0 follows `Child @0`,
//     and spill bits enumerate every live cross-suspend root in both frames.
//  4. Six negative mutants:
//     - Mutant 1: Omit dead-slot zeroing before suspend -> stale pointer retained!
//     - Mutant 2: Wrong resume state ID -> trace/result diverges from unsplit reference!
//     - Mutant 3: Eager frame allocation on fast path -> frameAllocs > 0!
//     - Mutant 4: Clear a live spill pointer bit in `FrameLayout.PtrBitmap` -> real
//     bitmap scanner misses the live root!
//     - Mutant 5a: Zero `words[0]` (Child link) -> raw word-0 scanner drops child frame!
//     - Mutant 5b: Set `PtrData = 0` -> PtrData-bounded scanner drops word 0 & spills!
package coro_test

import (
	"fmt"
	"slices"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/coro"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/ssa"
)

type coroScenario struct {
	name          string
	childSuspends bool
	parentSusp2   bool
	valFromChild  int
	valFromParent int
}

type coroMutant uint8

const (
	coroMutantNone coroMutant = iota
	coroMutantSkipDeadSlotZero
	coroMutantWrongResumeState
	coroMutantEagerFrameAlloc
	coroMutantDropSpillBitmapBit
	coroMutantZeroWord0ChildLink
	coroMutantZeroPtrData
)

// rawCoroFrame represents a real allocated coroutine frame buffer laid out
// according to `layout *coro.FrameLayout`, with NO out-of-band child pointer:
//   - word 0 (offset 0 = ABI.ChildOffset): child frame heap ID (traversed ONLY
//     when `PtrData >= WordSize && HasPtrAtWord(0)`)
//   - word 1 (offset 8 = ABI.ResumeOffset): resume PC
//   - word 2 (offset 16 = ABI.StateOffset/FlagsOffset): packed state|flags
//   - word 3..N-1: pointer-first spill slots followed by scalar slots
type rawCoroFrame struct {
	layout *coro.FrameLayout
	words  []uint64 // raw frame storage words [0 .. Size/WordSize)
}

func buildParentFrameLayout(dropP2Bit, zeroPtrData bool) *coro.FrameLayout {
	fl := coro.NewFrameLayout(8, 8) // 24B header (words 0, 1, 2), bit 0 = Child
	// Pointer-first spill slots:
	//   word 3 (offset 24): p1 (GC pointer)
	//   word 4 (offset 32): p2 (GC pointer)
	//   word 5 (offset 40): savedC (non-pointer scalar)
	fl.Slots = []coro.FrameSlot{
		{Offset: 24, Size: 8, Align: 8, DWARFName: "p1"},
		{Offset: 32, Size: 8, Align: 8, DWARFName: "p2"},
		{Offset: 40, Size: 8, Align: 8, DWARFName: "savedC"},
	}
	fl.Size = 48
	fl.PtrData = 40 // covers words 0..4 (Child @0, p1 @24, p2 @32)
	if zeroPtrData {
		fl.PtrData = 0 // Mutant 5b: zero PtrData stops scanning word 0 AND spills!
	}
	// Bit 0 (Child @0) | Bit 3 (p1 @24) | Bit 4 (p2 @32) = 0b0001_1001 = 0x19
	bitmap := byte(0x01 | (1 << 3) | (1 << 4))
	if dropP2Bit {
		bitmap &^= 1 << 4 // Mutant 4: omit spill bit for live pointer p2!
	}
	fl.PtrBitmap = []byte{bitmap}
	return fl
}

func buildChildFrameLayout() *coro.FrameLayout {
	fl := coro.NewFrameLayout(8, 8)
	// word 3 (offset 24): p1 (GC pointer)
	fl.Slots = []coro.FrameSlot{
		{Offset: 24, Size: 8, Align: 8, DWARFName: "p1"},
	}
	fl.Size = 32
	fl.PtrData = 32 // covers words 0..3
	fl.PtrBitmap = []byte{0x01 | (1 << 3)}
	return fl
}

// scanFrameChainByBitmap mirrors internal/runtime/gc's exact coroutine frame
// scanner: it inspects ONLY `f.layout.PtrData`, `f.layout.ABI.WordSize`,
// `f.layout.HasPtrAtWord(w)`, and raw `f.words[w]` (resolving child frame IDs
// strictly from `f.words[0]` when `PtrData >= WordSize && HasPtrAtWord(0)`!).
func scanFrameChainByBitmap(heap map[uint64]*rawCoroFrame, topID uint64) ([]uint64, error) {
	var roots []uint64
	seen := make(map[uint64]bool)
	for curID := topID; curID != 0; {
		if seen[curID] {
			return nil, fmt.Errorf("cycle in coroutine frame chain at id 0x%x", curID)
		}
		seen[curID] = true
		f := heap[curID]
		if f == nil {
			return nil, fmt.Errorf("dangling coroutine frame link 0x%x", curID)
		}
		fl := f.layout
		if fl == nil {
			return nil, fmt.Errorf("frame 0x%x has nil FrameLayout", curID)
		}
		if fl.ABI.ChildOffset != 0 {
			return nil, fmt.Errorf("unexpected ChildOffset %d", fl.ABI.ChildOffset)
		}
		ws := fl.ABI.WordSize
		nPtrWords := int(fl.PtrData / ws)
		if nPtrWords > len(f.words) {
			return nil, fmt.Errorf("PtrData %d exceeds frame backing words (%d * %d)", fl.PtrData, len(f.words), ws)
		}
		// Enumerate spill pointer words strictly via PtrBitmap bits [1 .. nPtrWords).
		for w := 1; w < nPtrWords; w++ {
			if fl.HasPtrAtWord(w) && f.words[w] != 0 {
				roots = append(roots, f.words[w])
			}
		}
		// Follow Child link strictly from raw `words[0]` ONLY when PtrData covers
		// word 0 AND PtrBitmap bit 0 is set!
		if nPtrWords >= 1 && fl.HasPtrAtWord(0) {
			curID = f.words[wordChild]
		} else {
			curID = 0
		}
	}
	return roots, nil
}

func runUnsplit(sc coroScenario) (trace []string, result int) {
	p1, p2 := 100, 200
	trace = append(trace, "parent:start")
	trace = append(trace, "child:start")
	if sc.childSuspends {
		trace = append(trace, "child:suspend")
		trace = append(trace, "child:resume")
	}
	c := sc.valFromChild + p1
	trace = append(trace, fmt.Sprintf("parent:afterChild(%d)", c))
	if sc.parentSusp2 {
		trace = append(trace, "parent:suspend2")
		trace = append(trace, "parent:resume2")
	}
	x := sc.valFromParent
	trace = append(trace, fmt.Sprintf("parent:useP2(%d)", p2))
	return trace, c + x + p2
}

const (
	wordChild  = 0
	wordState  = 2
	wordSlotP1 = 3
	wordSlotP2 = 4
	wordSavedC = 5
)

func runSplitWithRealFrameLayout(sc coroScenario, mut coroMutant) (trace []string, result int, frameAllocs int, gcErr error) {
	parentLayout := buildParentFrameLayout(mut == coroMutantDropSpillBitmapBit, mut == coroMutantZeroPtrData)
	childLayout := buildChildFrameLayout()

	p1, p2 := uint64(100), uint64(200)
	heap := make(map[uint64]*rawCoroFrame)
	nextAddr := uint64(0x1000)
	var parentID uint64
	var parentFrame *rawCoroFrame

	allocFrame := func(fl *coro.FrameLayout) (uint64, *rawCoroFrame) {
		frameAllocs++
		id := nextAddr
		nextAddr += 0x1000
		f := &rawCoroFrame{
			layout: fl,
			words:  make([]uint64, fl.Size/fl.ABI.WordSize),
		}
		heap[id] = f
		return id, f
	}

	if mut == coroMutantEagerFrameAlloc {
		parentID, parentFrame = allocFrame(parentLayout)
		parentFrame.words[wordSlotP1] = p1
		parentFrame.words[wordSlotP2] = p2
	}

	trace = append(trace, "parent:start")
	trace = append(trace, "child:start")

	var c int
	if sc.childSuspends {
		childID, childFrame := allocFrame(childLayout)
		childFrame.words[wordState] = 1
		childFrame.words[wordSlotP1] = p1

		if parentFrame == nil {
			parentID, parentFrame = allocFrame(parentLayout)
		}
		if mut != coroMutantZeroWord0ChildLink {
			parentFrame.words[wordChild] = childID
		} else {
			parentFrame.words[wordChild] = 0 // Mutant 5a: word 0 not populated!
		}
		parentFrame.words[wordState] = 1
		parentFrame.words[wordSlotP1] = 0 // dead in parent across child call!
		parentFrame.words[wordSlotP2] = p2
		trace = append(trace, "child:suspend")

		// Scan real frame chain strictly through FrameLayout.PtrData + PtrBitmap + raw words[0]!
		roots, err := scanFrameChainByBitmap(heap, parentID)
		if err != nil {
			return trace, 0, frameAllocs, err
		}
		if !slices.Contains(roots, p1) || !slices.Contains(roots, p2) || len(roots) != 2 {
			return trace, 0, frameAllocs, fmt.Errorf("suspend1 bitmap-scanned roots = %v, want exact {100, 200}", roots)
		}

		trace = append(trace, "child:resume")
		c = sc.valFromChild + int(childFrame.words[wordSlotP1])
		parentFrame.words[wordChild] = 0
		if mut == coroMutantSkipDeadSlotZero {
			parentFrame.words[wordSlotP1] = p1
		}
		parentFrame.words[wordSavedC] = uint64(c)
	} else {
		c = sc.valFromChild + int(p1)
	}

	trace = append(trace, fmt.Sprintf("parent:afterChild(%d)", c))

	var x int
	if sc.parentSusp2 {
		if parentFrame == nil {
			parentID, parentFrame = allocFrame(parentLayout)
			if mut == coroMutantSkipDeadSlotZero {
				parentFrame.words[wordSlotP1] = p1 // BUG: dead slot not zeroed!
			}
		} else if mut != coroMutantSkipDeadSlotZero {
			parentFrame.words[wordSlotP1] = 0 // dead-slot zeroing prior to suspend!
		}
		parentFrame.words[wordSlotP2] = p2
		parentFrame.words[wordSavedC] = uint64(c)
		parentFrame.words[wordState] = 2
		if mut == coroMutantWrongResumeState {
			parentFrame.words[wordState] = 1
		}
		trace = append(trace, "parent:suspend2")

		// Scan real frame strictly through FrameLayout.PtrData + PtrBitmap!
		roots, err := scanFrameChainByBitmap(heap, parentID)
		if err != nil {
			return trace, 0, frameAllocs, err
		}
		if !slices.Equal(roots, []uint64{p2}) {
			return trace, 0, frameAllocs, fmt.Errorf("suspend2 bitmap-scanned roots = %v, want exact [%d]", roots, p2)
		}

		if parentFrame.words[wordState] != 2 {
			trace = append(trace, fmt.Sprintf("parent:WRONG_RESUME_STATE(%d)", parentFrame.words[wordState]))
			return trace, -1, frameAllocs, nil
		}
		trace = append(trace, "parent:resume2")
		c = int(parentFrame.words[wordSavedC])
		p2 = parentFrame.words[wordSlotP2]
		x = sc.valFromParent
	} else {
		x = sc.valFromParent
	}

	trace = append(trace, fmt.Sprintf("parent:useP2(%d)", p2))
	return trace, c + x + int(p2), frameAllocs, nil
}

// TestFormalGroup8_CoroSplitReferenceInterpreter verifies unsplit-vs-split
// equivalence using a REAL coro.FrameLayout.PtrBitmap + raw words[0] scanner
// and rejects all mutants (including zeroed words[0] and zeroed PtrData!).
func TestFormalGroup8_CoroSplitReferenceInterpreter(t *testing.T) {
	scenarios := []coroScenario{
		{"NoSuspend_FastPath", false, false, 7, 5},
		{"ChildOnlySuspends_ParentChain", true, false, 7, 5},
		{"ParentOnlySuspends", false, true, 7, 5},
		{"BothChildAndParentSuspend", true, true, 7, 5},
	}

	for _, sc := range scenarios {
		t.Run(sc.name, func(t *testing.T) {
			uTrace, uRes := runUnsplit(sc)
			sTrace, sRes, allocs, gcErr := runSplitWithRealFrameLayout(sc, coroMutantNone)
			if gcErr != nil {
				t.Fatalf("CoroSplit bitmap-scanner error: %v", gcErr)
			}
			if !slices.Equal(uTrace, sTrace) || uRes != sRes {
				t.Fatalf("CoroSplit diverged from unsplit reference:\n  unsplit: res=%d trace=%v\n  split:   res=%d trace=%v",
					uRes, uTrace, sRes, sTrace)
			}
			if !sc.childSuspends && !sc.parentSusp2 && allocs != 0 {
				t.Fatalf("non-suspending fast path allocated %d frames, want 0", allocs)
			}
		})
	}

	t.Run("Mutant1_SkipDeadSlotZeroing", func(t *testing.T) {
		if _, _, _, err := runSplitWithRealFrameLayout(scenarios[3], coroMutantSkipDeadSlotZero); err == nil {
			t.Fatal("Mutant 1 (skip dead-slot zeroing) was not caught by PtrBitmap scanner")
		}
	})

	t.Run("Mutant2_WrongResumeState", func(t *testing.T) {
		sc := scenarios[2]
		uTrace, uRes := runUnsplit(sc)
		sTrace, sRes, _, _ := runSplitWithRealFrameLayout(sc, coroMutantWrongResumeState)
		if slices.Equal(uTrace, sTrace) && uRes == sRes {
			t.Fatal("Mutant 2 (wrong resume state) unexpectedly matched unsplit reference")
		}
	})

	t.Run("Mutant3_EagerFrameAllocOnFastPath", func(t *testing.T) {
		if _, _, allocs, _ := runSplitWithRealFrameLayout(scenarios[0], coroMutantEagerFrameAlloc); allocs == 0 {
			t.Fatal("Mutant 3 (eager alloc on fast path) unexpectedly reported 0 allocs")
		}
	})

	t.Run("Mutant4_DropLiveSpillBitInPtrBitmap", func(t *testing.T) {
		if _, _, _, err := runSplitWithRealFrameLayout(scenarios[2], coroMutantDropSpillBitmapBit); err == nil {
			t.Fatal("Mutant 4 (cleared live spill bit in real FrameLayout.PtrBitmap) was not caught!")
		}
	})

	t.Run("Mutant5a_ZeroWord0DropsChildFrame", func(t *testing.T) {
		if _, _, _, err := runSplitWithRealFrameLayout(scenarios[1], coroMutantZeroWord0ChildLink); err == nil {
			t.Fatal("Mutant 5a (words[0]=0) was not caught by raw word0 scanner!")
		}
	})

	t.Run("Mutant5b_ZeroPtrDataStopsAllScanning", func(t *testing.T) {
		if _, _, _, err := runSplitWithRealFrameLayout(scenarios[1], coroMutantZeroPtrData); err == nil {
			t.Fatal("Mutant 5b (PtrData=0) was not caught by PtrData-bounded scanner!")
		}
	})
}

func formalCheckInitialEntryInvariants(t *testing.T, origSig goir.Type, lowered goir.Func, wantSites int) {
	t.Helper()
	if !lowered.Sig().Identical(origSig) {
		t.Fatalf("%s signature changed: got %s, want %s", lowered.Sym(), lowered.Sig(), origSig)
	}
	coldBlocks := 0
	for bi := range lowered.NumBlocks() {
		b := lowered.Block(ssa.BlockID(bi))
		allocPos, childStorePos, pubPos, suspPos := -1, -1, -1, -1
		var framePtr ssa.ValueID
		for pos := range b.NumValues() {
			vid := b.ValueID(pos)
			v := lowered.Value(vid)
			switch v.Op() {
			case goir.OpCoroAllocFrame:
				allocPos = pos
				if v.Type().IsTuple() && pos+1 < b.NumValues() {
					if p0 := lowered.Value(b.ValueID(pos + 1)); p0.Op() == goir.OpSelectN && p0.ArgID(0) == vid && !p0.IsMemory() {
						framePtr = p0.ID()
					}
				}
			case goir.OpStore:
				if v.NumArgs() < 2 {
					continue
				}
				addr, val := v.Arg(0), v.Arg(1)
				if addr.Op() == goir.OpFieldAddr && addr.AuxInt() == 0 && addr.NumArgs() == 1 && addr.ArgID(0) == framePtr && childStorePos < 0 {
					childStorePos = pos
				}
				if addr.Op() == goir.OpFieldAddr && addr.AuxInt() == 1 && val.Op() == goir.OpConvert && val.NumArgs() == 1 && val.ArgID(0) == framePtr {
					pubPos = pos
				}
			case goir.OpCoroSuspend:
				suspPos = pos
			}
		}
		if allocPos >= 0 || suspPos >= 0 {
			coldBlocks++
			if !(allocPos >= 0 && allocPos < childStorePos && childStorePos < pubPos && pubPos < suspPos) {
				t.Fatalf("%s b%d violated cold suspend ordering (alloc=%d child=%d pub=%d susp=%d):\n%s",
					lowered.Sym(), bi, allocPos, childStorePos, pubPos, suspPos, lowered.String())
			}
		}
	}
	if coldBlocks != wantSites {
		t.Fatalf("%s cold suspend blocks = %d, want %d", lowered.Sym(), coldBlocks, wantSites)
	}
}

func formalCheckResumeUnlinkBeforeFree(t *testing.T, resFn goir.Func, wantSites int) {
	t.Helper()
	freeBlocks := 0
	for bi := range resFn.NumBlocks() {
		b := resFn.Block(ssa.BlockID(bi))
		unlinkPos, freePos := -1, -1
		for pos := range b.NumValues() {
			v := resFn.Value(b.ValueID(pos))
			if v.Op() == goir.OpStore && v.NumArgs() >= 2 &&
				v.Arg(0).Op() == goir.OpFieldAddr && v.Arg(0).AuxInt() == 0 && v.Arg(1).Op() == goir.OpConstNil {
				unlinkPos = pos
			}
			if v.Op() == goir.OpCall && v.SymName() == coro.SymRuntimeCoroFreeFrame {
				freePos = pos
			}
		}
		if freePos >= 0 {
			freeBlocks++
			if unlinkPos < 0 || unlinkPos >= freePos {
				t.Fatalf("%s b%d violated Holder-Unlinks-Before-Free (unlink=%d free=%d):\n%s",
					resFn.Sym(), bi, unlinkPos, freePos, resFn.String())
			}
		}
	}
	wantFree := 1
	if wantSites == 0 {
		wantFree = 0
	}
	if freeBlocks != wantFree {
		t.Fatalf("%s coroFreeFrame blocks = %d, want %d (hoisted across %d sites)", resFn.Sym(), freeBlocks, wantFree, wantSites)
	}
}

// TestFormalGroup8_RealCoroLowerArtifacts bridges real Stage 5 coro.Lower +
// Braun SSA planner artifacts directly into the Group 8 PtrBitmap scanner and
// independently verifies 2-symbol ABI, trivial-Phi absence, and root safety.
func TestFormalGroup8_RealCoroLowerArtifacts(t *testing.T) {
	src := goir.NewPackage("demo", 8, 8)
	i64 := src.AddBasicType(goir.TypeInt64)
	boolT := src.AddBasicType(goir.TypeBool)
	ptrI64 := src.AddPointerType(i64)
	uptr := src.AddBasicType(goir.TypeUnsafePtr)
	addI64 := func(b goir.Block, x, y ssa.ValueID) ssa.ValueID {
		return b.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, x, y).ID()
	}

	// Function 1: multi-site suspending function with live pointers p1, p2 and
	// scalar s across site 1; p1 dies before site 2 while p2 and s stay live.
	sig1 := src.AddFuncType([]goir.TypeID{uptr, ptrI64, ptrI64, i64}, []goir.TypeID{i64}, directive.CallConvGo, false)
	fb1 := src.NewFuncBuilder("demo.FormalMultiSite", sig1)
	b0 := fb1.NewBlock()
	ch1, p1, p2, s1 := fb1.Param(0), fb1.Param(1), fb1.Param(2), fb1.Param(3)
	r1, m1 := b0.AddMemOp(goir.OpChanRecv, fb1.InitMem(), 0, 0, 0, []goir.TypeID{i64}, ch1)
	v1, m2 := b0.AddMemOp(goir.OpLoad, m1.ID(), 0, 0, 0, []goir.TypeID{i64}, p1) // last use of p1!
	t1 := addI64(b0, r1[0].ID(), v1[0].ID())
	r2, m3 := b0.AddMemOp(goir.OpChanRecv, m2.ID(), 0, 0, 0, []goir.TypeID{i64}, ch1)
	v2, _ := b0.AddMemOp(goir.OpLoad, m3.ID(), 0, 0, 0, []goir.TypeID{i64}, p2)
	b0.Set(goir.Ret(addI64(b0, addI64(b0, addI64(b0, t1, r2[0].ID()), v2[0].ID()), s1)))
	src.AddFunc(fb1)

	// Function 2: post-suspend diamond merge followed by a loop containing a
	// second suspend site (exercises both diamond and loop Braun SSA planning).
	sig2 := src.AddFuncType([]goir.TypeID{uptr, boolT, i64, ptrI64, i64}, []goir.TypeID{i64}, directive.CallConvGo, false)
	fb2 := src.NewFuncBuilder("demo.FormalLoopDiamond", sig2)
	lb0, lbThen, lbElse, lbJoin := fb2.NewBlock(), fb2.NewBlock(), fb2.NewBlock(), fb2.NewBlock()
	lbHdr, lbBody, lbExit := fb2.NewBlock(), fb2.NewBlock(), fb2.NewBlock()
	ch2, cond2, n2, p2b, k2 := fb2.Param(0), fb2.Param(1), fb2.Param(2), fb2.Param(3), fb2.Param(4)
	c0, c1, c7 := lb0.AddConstInt(i64, 0), lb0.AddConstInt(i64, 1), lb0.AddConstInt(i64, 7)
	lr0, lm1 := lb0.AddMemOp(goir.OpChanRecv, fb2.InitMem(), 0, 0, 0, []goir.TypeID{i64}, ch2)
	lb0.Set(goir.If(cond2, lbThen.BlockID(), lbElse.BlockID()))

	ba := addI64(lbThen, lr0[0].ID(), k2)
	lbThen.Set(goir.Plain(lbJoin.BlockID()))
	bb := addI64(lbElse, lr0[0].ID(), c7.ID())
	lbElse.Set(goir.Plain(lbJoin.BlockID()))
	seedPhi := lbJoin.AddPhi(i64, ba, bb)
	lbJoin.Set(goir.Plain(lbHdr.BlockID()))

	lmPhi := lbHdr.AddPhi(src.MemType(), lm1.ID())
	liPhi := lbHdr.AddPhi(i64, c0.ID())
	laccPhi := lbHdr.AddPhi(i64, seedPhi.ID())
	lcmp := lbHdr.AddOp(goir.OpCmpLT, boolT, ssa.NoValue, 0, 0, 0, liPhi.ID(), n2)
	lbHdr.Set(goir.If(lcmp.ID(), lbBody.BlockID(), lbExit.BlockID()))

	lrv, lm2 := lbBody.AddMemOp(goir.OpChanRecv, lmPhi.ID(), 0, 0, 0, []goir.TypeID{i64}, ch2)
	lpv, lm3 := lbBody.AddMemOp(goir.OpLoad, lm2.ID(), 0, 0, 0, []goir.TypeID{i64}, p2b)
	laccNext := addI64(lbBody, addI64(lbBody, addI64(lbBody, laccPhi.ID(), lrv[0].ID()), lpv[0].ID()), k2)
	liNext := addI64(lbBody, liPhi.ID(), c1.ID())
	lbBody.Set(goir.Plain(lbHdr.BlockID(),
		goir.PhiIncoming{Phi: lmPhi.ID(), Value: lm3.ID()},
		goir.PhiIncoming{Phi: liPhi.ID(), Value: liNext},
		goir.PhiIncoming{Phi: laccPhi.ID(), Value: laccNext},
	))
	lbExit.Set(goir.Ret(addI64(lbExit, laccPhi.ID(), k2)))
	src.AddFunc(fb2)

	facts := ipa.NewFactsFromSummaries([]*goir.RawSummary{{
		PkgPath: "demo",
		Funcs: []goir.FuncSummary{
			{Sym: "demo.FormalMultiSite", LocalSuspend: true},
			{Sym: "demo.FormalLoopDiamond", LocalSuspend: true},
		},
	}}, [32]byte{8})

	layouts := make(map[string]*coro.FrameLayout)
	out, err := coro.Lower(src, facts, coro.Options{Mode: coro.ModeStackless, Layouts: layouts})
	if err != nil {
		t.Fatalf("real coro.Lower failed: %v", err)
	}
	if err := out.Verify(); err != nil {
		t.Fatalf("lowered package Verify failed: %v", err)
	}

	// Verify 2-symbol ABI, root-safety, and zero-trivial-Phi invariants on both pairs.
	for _, tc := range []struct {
		sym       string
		origSig   goir.Type
		wantSites int
	}{
		{"demo.FormalMultiSite", src.Type(sig1), 2},
		{"demo.FormalLoopDiamond", src.Type(sig2), 2},
	} {
		fl := layouts[tc.sym]
		if fl == nil || len(fl.Sites) != tc.wantSites {
			t.Fatalf("%s FrameLayout sites = %v, want %d", tc.sym, fl, tc.wantSites)
		}
		fInit := out.Func(tc.sym)
		fRes := out.Func(tc.sym + coro.ResumeSymSuffix)
		formalCheckInitialEntryInvariants(t, tc.origSig, fInit, tc.wantSites)
		formalCheckResumeUnlinkBeforeFree(t, fRes, tc.wantSites)
		assertAllResumeIndirectCallsHaveDirectFlag(t, fRes, 1)
		assertNoTrivialPhis(t, fRes)
	}

	// Feed the REAL FrameLayout of demo.FormalMultiSite directly into
	// scanFrameChainByBitmap at Site 1 (all ptrs live) and Site 2 (p1 dead).
	fl := layouts["demo.FormalMultiSite"]
	ws := fl.ABI.WordSize
	if len(fl.PtrSlots()) < 2 || len(fl.Sites[1].DeadPtrSlot) == 0 {
		t.Fatalf("expected >=2 ptr slots and >=1 dead ptr slot at site 2, got ptrs=%d dead=%v",
			len(fl.PtrSlots()), fl.Sites[1].DeadPtrSlot)
	}

	const childID, parentID, childRoot = uint64(0x2000), uint64(0x1000), uint64(0xC001)
	childFL := buildChildFrameLayout()
	childWords := make([]uint64, childFL.Size/childFL.ABI.WordSize)
	childWords[wordSlotP1] = childRoot
	parentWords := make([]uint64, fl.Size/ws)
	parentWords[wordChild] = childID

	slotTag := make([]uint64, len(fl.Slots))
	wantSite1 := []uint64{childRoot}
	for i, sl := range fl.Slots {
		w := sl.Offset / ws
		if sl.HasPointers() {
			tag := uint64(0xA000 + i + 1)
			slotTag[i], parentWords[w] = tag, tag
			wantSite1 = append(wantSite1, tag)
		} else {
			parentWords[w] = 0xDEADBEEF // scalar canary: MUST NOT be scanned!
		}
	}
	heap := map[uint64]*rawCoroFrame{
		parentID: {layout: fl, words: parentWords},
		childID:  {layout: childFL, words: childWords},
	}

	gotSite1, err := scanFrameChainByBitmap(heap, parentID)
	if err != nil {
		t.Fatalf("Site 1 scanFrameChainByBitmap failed: %v", err)
	}
	slices.Sort(gotSite1)
	slices.Sort(wantSite1)
	if !slices.Equal(gotSite1, wantSite1) {
		t.Fatalf("Site 1 scanned roots = %#x, want exact %#x", gotSite1, wantSite1)
	}

	// Site 2: zero fl.Sites[1].DeadPtrSlot; verify ONLY live Site 2 roots remain.
	deadSet := make(map[int]bool, len(fl.Sites[1].DeadPtrSlot))
	for _, deadIdx := range fl.Sites[1].DeadPtrSlot {
		deadSet[int(deadIdx)] = true
		parentWords[fl.Slots[deadIdx].Offset/ws] = 0
	}
	wantSite2 := []uint64{childRoot}
	liveWordSite2, liveTagSite2 := -1, uint64(0)
	for i, sl := range fl.Slots {
		if sl.HasPointers() && !deadSet[i] {
			wantSite2 = append(wantSite2, slotTag[i])
			if liveWordSite2 < 0 {
				liveWordSite2, liveTagSite2 = int(sl.Offset/ws), slotTag[i]
			}
		}
	}
	gotSite2, err := scanFrameChainByBitmap(heap, parentID)
	if err != nil {
		t.Fatalf("Site 2 scanFrameChainByBitmap failed: %v", err)
	}
	slices.Sort(gotSite2)
	slices.Sort(wantSite2)
	if !slices.Equal(gotSite2, wantSite2) {
		t.Fatalf("Site 2 scanned roots = %#x, want exact %#x", gotSite2, wantSite2)
	}

	// Negative mutant on REAL FrameLayout: clearing one live spill bit in
	// fl.PtrBitmap must immediately drop that live root from scanFrameChainByBitmap.
	mutFL := *fl
	mutFL.PtrBitmap = slices.Clone(fl.PtrBitmap)
	mutFL.PtrBitmap[liveWordSite2/8] &^= 1 << (uint(liveWordSite2) % 8)
	heap[parentID] = &rawCoroFrame{layout: &mutFL, words: parentWords}
	mutRoots, err := scanFrameChainByBitmap(heap, parentID)
	if err != nil {
		t.Fatalf("mutant scan error: %v", err)
	}
	if slices.Contains(mutRoots, liveTagSite2) {
		t.Fatalf("mutant failed: cleared PtrBitmap word %d still enumerated %#x (%#x)",
			liveWordSite2, liveTagSite2, mutRoots)
	}
}
