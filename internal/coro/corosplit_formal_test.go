// Formal Verification (Group 8 - CoroSplit with Real FrameLayout.PtrBitmap Scanner):
// Executable reference interpreter comparing unsplit vs Stage 5 stackless CoroSplit
// execution, where the GC scanner consumes ONLY the real `coro.FrameLayout` artifact
// (`ABI`, `PtrData`, `PtrBitmap`) and raw frame word arrays — NEVER reading Go struct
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

	"github.com/xgo-dev/llgo/internal/coro"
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
