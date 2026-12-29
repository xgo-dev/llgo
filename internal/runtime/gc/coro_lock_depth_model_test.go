package gc_test

import (
	"fmt"
	"strings"
	"testing"
)

// Model E3: Exhaustive verification of intermediate producer LockOSThread /
// UnlockOSThread effective external lock tracking, O(1) dynamic coro.logicalRoot
// resolution across >64 nested pulls, and cross-G create(G1)->next(G2)->next(G3)->stop(G4).

type coroLockModelMutant uint8

const (
	coroLockMutantNone coroLockModelMutant = iota
	coroLockMutantIgnoreIntermediateLock
	coroLockMutantUseStaleRootCount
	coroLockMutantCapRootWalkAt64
	coroLockMutantStaticLogicalRootAtCreateOnly
)

type modelCoroObj struct {
	parentIdx   int // -1 = non-coro goroutine root (rootGid)
	logicalRoot int // cached O(1) logical root G ID (cleared to 0 when idle)
	lockThread  int32
	lockCB      int32
}

func runCoroLockScenario(scenario string, mut coroLockModelMutant) string {
	mpLockedThread := int32(0)
	rootLockedCount := int32(0)
	cbDepthByG := map[int]int32{}
	var coros []modelCoroObj

	resolveRoot := func(curCoro, curRootG int) int {
		if curCoro < 0 {
			return curRootG
		}
		if mut == coroLockMutantCapRootWalkAt64 {
			idx := curCoro
			for steps := 0; steps < 64 && idx >= 0; steps++ {
				idx = coros[idx].parentIdx
			}
			if idx >= 0 {
				return -999 // lost outer root after 64-step cap
			}
			return curRootG
		}
		return coros[curCoro].logicalRoot
	}

	stepEnter := func(coroIdx, callerCoro, callerRootG int) {
		if mut == coroLockMutantStaticLogicalRootAtCreateOnly {
			return // bug: never updates logicalRoot from actual caller
		}
		coros[coroIdx].parentIdx = callerCoro
		coros[coroIdx].logicalRoot = resolveRoot(callerCoro, callerRootG)
	}
	stepExit := func(coroIdx int) {
		if mut != coroLockMutantStaticLogicalRootAtCreateOnly {
			coros[coroIdx].logicalRoot = 0
		}
	}

	readLockState := func(curCoro, curRootG int, curLockedCount int32) (int32, int32) {
		root := resolveRoot(curCoro, curRootG)
		effCB := cbDepthByG[root]
		switch mut {
		case coroLockMutantIgnoreIntermediateLock:
			if rootLockedCount == 0 && curLockedCount == 0 && effCB == 0 {
				return 0, 0
			}
			return mpLockedThread, effCB
		case coroLockMutantUseStaleRootCount:
			if rootLockedCount == 0 && effCB == 0 {
				return 0, 0
			}
			return rootLockedCount, effCB
		default:
			if mpLockedThread == 0 && effCB == 0 {
				return 0, 0
			}
			return mpLockedThread, effCB
		}
	}

	switch scenario {
	case "Repro1_UnlockedConsumer_LockedOuter_InnerPull":
		outerExt, outerCB := readLockState(-1, 1, 0)
		coros = append(coros, modelCoroObj{parentIdx: -1, logicalRoot: 1, lockThread: outerExt, lockCB: outerCB})
		stepEnter(0, -1, 1)
		mpLockedThread++ // outer producer LockOSThread()
		innerExt, innerCB := readLockState(0, 1, 1)
		coros = append(coros, modelCoroObj{parentIdx: 0, logicalRoot: resolveRoot(0, 1), lockThread: innerExt, lockCB: innerCB})
		stepEnter(1, 0, 1)
		gotExt, gotCB := readLockState(1, 1, 0)
		if gotExt != coros[1].lockThread || gotCB != coros[1].lockCB {
			return fmt.Sprintf("LockMismatchOnInnerYield: got (%d,%d) want (%d,%d)", gotExt, gotCB, coros[1].lockThread, coros[1].lockCB)
		}
		stepExit(1)
		mpLockedThread-- // outer producer UnlockOSThread()
		gotExt, gotCB = readLockState(0, 1, 0)
		if gotExt != coros[0].lockThread || gotCB != coros[0].lockCB {
			return fmt.Sprintf("LockMismatchOnOuterYield: got (%d,%d) want (%d,%d)", gotExt, gotCB, coros[0].lockThread, coros[0].lockCB)
		}
		stepExit(0)

	case "Repro2_LockedConsumer_TempUnlockedOuter_UnlockedPull":
		uExt, uCB := readLockState(-1, 1, 0)
		coros = append(coros, modelCoroObj{parentIdx: -1, logicalRoot: 1, lockThread: uExt, lockCB: uCB})
		rootLockedCount++
		mpLockedThread++
		oExt, oCB := readLockState(-1, 1, rootLockedCount)
		coros = append(coros, modelCoroObj{parentIdx: -1, logicalRoot: 1, lockThread: oExt, lockCB: oCB})
		stepEnter(1, -1, 1)
		mpLockedThread--
		gotExt, gotCB := readLockState(1, 1, 0)
		if gotExt != coros[0].lockThread || gotCB != coros[0].lockCB {
			return fmt.Sprintf("LockMismatchOnPreCreatedUnlockedPull: got (%d,%d) want (%d,%d)", gotExt, gotCB, coros[0].lockThread, coros[0].lockCB)
		}
		mpLockedThread++
		gotExt, gotCB = readLockState(1, 1, 1)
		if gotExt != coros[1].lockThread || gotCB != coros[1].lockCB {
			return fmt.Sprintf("LockMismatchOnRelockedOuter: got (%d,%d) want (%d,%d)", gotExt, gotCB, coros[1].lockThread, coros[1].lockCB)
		}
		stepExit(1)

	case "Repro3_Deep70NestedPulls_O1LogicalRoot":
		cbDepthByG[1] = 1
		parent := -1
		for d := 0; d < 70; d++ {
			ext, cb := readLockState(parent, 1, 0)
			coros = append(coros, modelCoroObj{parentIdx: parent, logicalRoot: resolveRoot(parent, 1), lockThread: ext, lockCB: cb})
			stepEnter(d, parent, 1)
			gotExt, gotCB := readLockState(d, 1, 0)
			if gotExt != coros[d].lockThread || gotCB != coros[d].lockCB {
				return fmt.Sprintf("LockMismatchAtDepth%d: got (%d,%d) want (%d,%d)", d, gotExt, gotCB, coros[d].lockThread, coros[d].lockCB)
			}
			parent = d
		}

	case "Repro4_CrossGSequential_CreateG1_NextG2_NextG3_StopG4":
		ext, cb := readLockState(-1, 1, 0)
		coros = append(coros, modelCoroObj{parentIdx: -1, logicalRoot: 1, lockThread: ext, lockCB: cb})
		cbDepthByG[1] = 1
		for _, callerG := range []int{2, 3, 4} {
			stepEnter(0, -1, callerG)
			gotExt, gotCB := readLockState(0, callerG, 0)
			if gotExt != coros[0].lockThread || gotCB != coros[0].lockCB {
				return fmt.Sprintf("CrossGStaleRootMismatchOnG%d: got (%d,%d) want (%d,%d)", callerG, gotExt, gotCB, coros[0].lockThread, coros[0].lockCB)
			}
			stepExit(0)
			if coros[0].logicalRoot != 0 {
				return fmt.Sprintf("StaleLogicalRootRetainedAfterExitOnG%d: root=%d", callerG, coros[0].logicalRoot)
			}
		}
	}
	return ""
}

func TestFormalCoroLockDepthAndEffectiveExtModel(t *testing.T) {
	scenarios := []string{
		"Repro1_UnlockedConsumer_LockedOuter_InnerPull",
		"Repro2_LockedConsumer_TempUnlockedOuter_UnlockedPull",
		"Repro3_Deep70NestedPulls_O1LogicalRoot",
		"Repro4_CrossGSequential_CreateG1_NextG2_NextG3_StopG4",
	}
	for _, sc := range scenarios {
		if err := runCoroLockScenario(sc, coroLockMutantNone); err != "" {
			t.Fatalf("%s failed: %s", sc, err)
		}
	}
	t.Logf("Model E3 (CoroLockDepthAndEffectiveExt): 4/4 clean scenarios passed")

	for _, tc := range []struct {
		name      string
		scenario  string
		mut       coroLockModelMutant
		wantMatch string
	}{
		{"Mutant_IgnoreIntermediateLock", "Repro1_UnlockedConsumer_LockedOuter_InnerPull", coroLockMutantIgnoreIntermediateLock, "LockMismatchOnInnerYield"},
		{"Mutant_UseStaleRootCount", "Repro2_LockedConsumer_TempUnlockedOuter_UnlockedPull", coroLockMutantUseStaleRootCount, "LockMismatchOnPreCreatedUnlockedPull"},
		{"Mutant_CapRootWalkAt64", "Repro3_Deep70NestedPulls_O1LogicalRoot", coroLockMutantCapRootWalkAt64, "LockMismatchAtDepth64"},
		{"Mutant_StaticLogicalRootAtCreateOnly", "Repro4_CrossGSequential_CreateG1_NextG2_NextG3_StopG4", coroLockMutantStaticLogicalRootAtCreateOnly, "CrossGStaleRootMismatchOnG2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := runCoroLockScenario(tc.scenario, tc.mut)
			if !strings.Contains(err, tc.wantMatch) {
				t.Fatalf("%s not caught: want %q, got %q", tc.name, tc.wantMatch, err)
			}
			t.Logf("%s caught cleanly: %s", tc.name, err)
		})
	}
}
