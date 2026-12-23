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
//  4. Four negative mutants:
//     - Mutant 1: Omit dead-slot zeroing before suspend -> stale pointer retained!
//     - Mutant 2: Wrong resume state ID -> trace/result diverges from unsplit reference!
//     - Mutant 3: Eager frame allocation on fast path -> frameAllocs > 0!
//     - Mutant 4: Clear a live spill pointer bit in `FrameLayout.PtrBitmap` -> real
//     bitmap scanner misses the live root!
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
)

// rawCoroFrame represents a real allocated coroutine frame buffer laid out
// according to `layout *coro.FrameLayout`:
//   - word 0 (offset 0 = ABI.ChildOffset): child frame link (tracked via `child` + bit 0 in PtrBitmap)
//   - word 1 (offset 8 = ABI.ResumeOffset): resume PC
//   - word 2 (offset 16 = ABI.StateOffset/FlagsOffset): packed state|flags
//   - word 3..N-1: pointer-first spill slots followed by scalar slots
type rawCoroFrame struct {
	layout *coro.FrameLayout
	child  *rawCoroFrame // word 0 value (only traversed if PtrBitmap bit 0 is set!)
	words  []uint64      // raw frame storage words [0 .. Size/WordSize)
}

func buildParentFrameLayout(dropP2Bit bool) *coro.FrameLayout {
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
// scanner: it inspects ONLY `f.layout.PtrData`, `f.layout.ABI.WordSize`, and
// `f.layout.HasPtrAtWord(w)` to enumerate both the Child link (word 0) and every
// non-zero pointer spill word!
func scanFrameChainByBitmap(top *rawCoroFrame) ([]uint64, error) {
	var roots []uint64
	for f := top; f != nil; {
		fl := f.layout
		if fl == nil {
			return nil, fmt.Errorf("frame has nil FrameLayout")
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
		// Follow Child link ONLY if PtrBitmap bit 0 is set!
		if fl.HasPtrAtWord(0) {
			f = f.child
		} else {
			f = nil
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
	wordState  = 2
	wordSlotP1 = 3
	wordSlotP2 = 4
	wordSavedC = 5
)

func runSplitWithRealFrameLayout(sc coroScenario, mut coroMutant) (trace []string, result int, frameAllocs int, gcErr error) {
	parentLayout := buildParentFrameLayout(mut == coroMutantDropSpillBitmapBit)
	childLayout := buildChildFrameLayout()

	p1, p2 := uint64(100), uint64(200)
	var parentFrame *rawCoroFrame

	allocFrame := func(fl *coro.FrameLayout) *rawCoroFrame {
		frameAllocs++
		return &rawCoroFrame{
			layout: fl,
			words:  make([]uint64, fl.Size/fl.ABI.WordSize),
		}
	}

	if mut == coroMutantEagerFrameAlloc {
		parentFrame = allocFrame(parentLayout)
		parentFrame.words[wordSlotP1] = p1
		parentFrame.words[wordSlotP2] = p2
	}

	trace = append(trace, "parent:start")
	trace = append(trace, "child:start")

	var c int
	if sc.childSuspends {
		childFrame := allocFrame(childLayout)
		childFrame.words[wordState] = 1
		childFrame.words[wordSlotP1] = p1

		if parentFrame == nil {
			parentFrame = allocFrame(parentLayout)
		}
		parentFrame.child = childFrame
		parentFrame.words[wordState] = 1
		parentFrame.words[wordSlotP1] = 0 // dead in parent across child call!
		parentFrame.words[wordSlotP2] = p2
		trace = append(trace, "child:suspend")

		// Scan real frame chain strictly through FrameLayout.PtrBitmap!
		roots, err := scanFrameChainByBitmap(parentFrame)
		if err != nil {
			return trace, 0, frameAllocs, err
		}
		if !slices.Contains(roots, p1) || !slices.Contains(roots, p2) || len(roots) != 2 {
			return trace, 0, frameAllocs, fmt.Errorf("suspend1 bitmap-scanned roots = %v, want exact {100, 200}", roots)
		}

		trace = append(trace, "child:resume")
		c = sc.valFromChild + int(childFrame.words[wordSlotP1])
		parentFrame.child = nil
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
			parentFrame = allocFrame(parentLayout)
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

		// Scan real frame strictly through FrameLayout.PtrBitmap!
		roots, err := scanFrameChainByBitmap(parentFrame)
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
// equivalence using a REAL coro.FrameLayout.PtrBitmap scanner and rejects all 4 mutants
// (including clearing a live spill bit in PtrBitmap!).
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
}
