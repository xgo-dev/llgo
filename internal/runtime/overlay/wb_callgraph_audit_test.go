package overlay_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/ssa"
)

// TestRuntimeWriteBarrierCallGraphAudit enforces Stock Go's write-barrier
// separation inside package runtime across 64-bit, 32-bit, Windows, and Wasm:
//  1. Every function reachable from GC, write-barrier, STW, allocator, cframe,
//     sysmon, and netpoll-backend roots MUST emit zero write barriers (catching
//     any recursive barrier or STW mutation bug at test time).
//  2. Every mutator-side runtime function that mutates GC-managed heap objects
//     during concurrent tri-color marking (sudog pools, channel wait queues,
//     select spill arrays, per-P timer heaps, semaphores, runqueues) MUST emit
//     hybrid write barriers (with the inline gcPhase == 1 fast-path guard).
func TestRuntimeWriteBarrierCallGraphAudit(t *testing.T) {
	t.Parallel()

	isWB := func(sym string) bool {
		return sym == "runtime.gcWriteBarrier" ||
			sym == "runtime.gcWriteBarrierRange" ||
			sym == "__llgo.inline.gcWriteBarrier" ||
			sym == "__llgo.inline.gcWriteBarrierRange" ||
			sym == "__llgo.pm.gcWriteBarrier" ||
			sym == "__llgo.pm.gcWriteBarrierRange" ||
			sym == "runtime.rtAtomicStorePtrWB" ||
			sym == "runtime.rtAtomicStoreRelaxedPtrWB" ||
			sym == "runtime.rtMemclrHasPointers"
	}

	noWBRoots := []string{
		"runtime.gcWriteBarrier",
		"runtime.gcWriteBarrierRange",
		"runtime.gcAlloc",
		"runtime.gcAllocNoScan",
		"runtime.gcAllocObject",
		"runtime.gcAllocObjectNoTrigger",
		"runtime.gcAllocSmall",
		"runtime.gcAllocSmallRefill",
		"runtime.gcAllocLarge",
		"runtime.gcCollect",
		"runtime.gcFinishConcurrentMarkSTW",
		"runtime.gcConcSetupMarkSTW",
		"runtime.gcConcScanSlice",
		"runtime.gcWorkerRunDedicatedMark",
		"runtime.gcWorkerRunIdleMark",
		"runtime.gcAccountAssist",
		"runtime.gcMutatorAssist",
		"runtime.gcStopTheWorld",
		"runtime.gcStartTheWorld",
		"runtime.gcScanAllRoots",
		"runtime.gcDrainMarkStack",
		"runtime.gcStartSweepSTW",
		"runtime.gcSweepOneSmallUnlocked",
		"runtime.gcSweepAllRemaining",
		"runtime.gcWorkerRunBgSweep",
		"runtime.coroAllocFrameDesc",
		"runtime.coroAttachWideDesc",
		"runtime.gcShade",
		"runtime.gcShadeRangeWords",
		"runtime.gcWBBufferPtr",
		"runtime.gcWBBufferPair",
		"runtime.gcWBBufferRange",
		"runtime.gcWBFlushM",
		"runtime.coroAllocFrame",
		"runtime.coroFreeFrame",
		"runtime.rtSysmonLoop",
		"runtime.netpollPollDispatch",
		"runtime.rtTimersCleanZombiesSTW",
		"runtime.rtTimersCleanZombiesSTWImpl",
		"runtime.rtTrimGPoolSTW",
		"runtime.weakSweepClear",
		"runtime.weakSweepClearImpl",
		"runtime.gcSynctestSweep",
		"runtime.gcSynctestSweepImpl",
		"runtime.gcWeakRegister",
		"runtime.pRunqPut",
		"runtime.pRunqPutSlow",
		"runtime.pRunqSteal",
		"runtime.globRunqPush",
		"runtime.globRunqPushBatch",
		"runtime.globRunqPop",
		"__llgo_eh_enter_lpad",
		"__llgo_eh_end_catch",
	}

	mustHaveWB := []string{
		"runtime.acquireSudog",
		"runtime.releaseSudogPool",
		"runtime.selectgoLarge",
		"(*runtime.waitq).enqueue",
		"(*runtime.waitq).remove",
		"(*runtime.waitq).dequeueSlow",
		"runtime.claimSudog",
		"(*runtime.pTimers).addHeapLocked",
		"(*runtime.pTimers).siftUpLocked",
		"(*runtime.pTimers).deleteMinLocked",
		"(*runtime.pTimers).adjustLocked",
		"runtime.rtSemaAcquire",
		"runtime.rtSemaRelease",
	}

	for _, tc := range []struct{ goos, goarch string }{
		{"darwin", "arm64"},
		{"linux", "amd64"},
		{"windows", "amd64"},
		{"linux", "386"},
		{"wasip1", "wasm"},
	} {
		t.Run(tc.goos+"_"+tc.goarch, func(t *testing.T) {
			t.Parallel()
			spec := resolveSpec(t, tc.goos, tc.goarch)
			cgu := compileRuntimeOverlayCGU(t, spec)

			callees := make(map[string][]string, len(cgu.Funcs))
			directWB := make(map[string][]string)
			for _, fn := range cgu.Funcs {
				if fn.NumBlocks() == 0 {
					continue
				}
				sym := fn.Spec.Sym
				seenCallee := make(map[string]bool)
				for bi := range fn.NumBlocks() {
					blk := fn.Block(ssa.BlockID(bi))
					for vi := range blk.NumValues() {
						v := blk.Value(vi)
						if v.Op != lir.OpCall || v.AuxSym == "" {
							continue
						}
						if isWB(v.AuxSym) {
							if !slices.Contains(directWB[sym], v.AuxSym) {
								directWB[sym] = append(directWB[sym], v.AuxSym)
							}
							continue
						}
						if !seenCallee[v.AuxSym] {
							seenCallee[v.AuxSym] = true
							callees[sym] = append(callees[sym], v.AuxSym)
						}
					}
				}
			}

			visited := make(map[string]string)
			var queue []struct{ sym, root string }
			for _, r := range noWBRoots {
				if cgu.Func(r) != nil {
					visited[r] = r
					queue = append(queue, struct{ sym, root string }{r, r})
				}
			}
			for len(queue) > 0 {
				cur := queue[0]
				queue = queue[1:]
				for _, nxt := range callees[cur.sym] {
					// Stop at deliberate post-STW / cold-panic / wakeup dispatch boundaries.
					if strings.HasPrefix(nxt, "runtime.gcScheduleFinalizers") ||
						strings.HasPrefix(nxt, "runtime.rtCall") ||
						strings.HasPrefix(nxt, "runtime.ehRaise") ||
						strings.HasPrefix(nxt, "runtime.gopanic") ||
						nxt == "runtime.rtOOM" ||
						nxt == "runtime.goready" || nxt == "runtime.goreadyNoWake" || nxt == "runtime.goreadyPair" ||
						nxt == "runtime.rtPollDispatchBatchStep" || nxt == "runtime.rtPollFlushGlobBatch" ||
						nxt == "runtime.globRunqPush" || nxt == "runtime.globRunqPushBatch" || nxt == "runtime.pRunqPut" ||
						// siftDownLocked is shared by live timer mutators (which need WB) and STW zombie cleanup (where it only permutes live timers).
						nxt == "(*runtime.pTimers).siftDownLocked" {
						continue
					}
					if _, ok := visited[nxt]; !ok && cgu.Func(nxt) != nil {
						visited[nxt] = cur.root
						queue = append(queue, struct{ sym, root string }{nxt, cur.root})
					}
				}
			}

			var forbiddenHits []string
			for sym, root := range visited {
				if wbs := directWB[sym]; len(wbs) > 0 {
					forbiddenHits = append(forbiddenHits, sym+" (from "+root+": "+strings.Join(wbs, ",")+")")
				}
			}
			slices.Sort(forbiddenHits)
			if len(forbiddenHits) > 0 {
				t.Errorf("%s/%s: forbidden write barriers reachable from GC/allocator/STW roots (%d):\n  %s",
					tc.goos, tc.goarch, len(forbiddenHits), strings.Join(forbiddenHits, "\n  "))
			}

			for _, sym := range mustHaveWB {
				if cgu.Func(sym) == nil {
					t.Errorf("%s/%s: expected runtime function %s not found in CGU", tc.goos, tc.goarch, sym)
					continue
				}
				if len(directWB[sym]) == 0 {
					t.Errorf("%s/%s: runtime function %s mutates GC-managed heap objects during concurrent marking but emitted ZERO write barriers", tc.goos, tc.goarch, sym)
				}
			}
		})
	}
}
