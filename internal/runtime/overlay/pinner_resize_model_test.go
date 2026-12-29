package overlay_test

import (
	"fmt"
	"strings"
	"testing"
)

// Exhaustive BFS formal model of concurrent runtime.Pinner table growth,
// shrinking, and lock-drop OS-page allocation in pinner.go.
//
// Two scaled configurations mirror pinner.go's exact mechanics:
//  1. Multi-tier OS geometry (hash 4 -> 8 (16B) -> 16 (32B), live 2 -> 4 (8B) -> 8 (16B),
//     5 objects, 2 concurrent threads): exercises Tier 1 -> Tier 2 grows, OS-to-OS hash
//     and live shrink lock-drop windows, post-alloc capacity retries, and zero-pin release.
//  2. Page-floor geometry (hash 4 -> 16 (16B), live 2 -> 8 (16B), matching pinner.go's
//     16 KiB gcAlignPage jump 128 -> 512 and 64 -> 2048): exercises boot-boundary
//     oscillation hysteresis and the unconditional newBytes < curOSB shrink guard.
//
// Invariants verified across every reachable state:
//   - INV-1: Every insert holds gcPinLock with (len+1)*2 <= hashCap && len < liveCap (zero OOB).
//   - INV-2: Exact liveArr[0:pinLen] <-> denseIdx[obj-1] bijection whenever gcPinLock is unlocked.
//   - INV-3: Swap-remove in pinnerUnpin always observes liveArr[denseIdx[obj-1]] == obj.
//   - INV-4: Zero boot<->OS grow/shrink thrashing while oscillating across len == bootLiveCap.
//   - INV-5: Every proposed OS shrink allocation strictly satisfies newBytes < curOSB.
//   - INV-6: Exact OS page accounting (zero leaks/double-frees) and quiescent len == 0
//     always releases both OS buffers back to boot capacities.

type pinMutant uint8

const (
	pinMutantNone pinMutant = iota
	pinMutantSingleRecheckHashOnly
	pinMutantSkipRecheckAfterReacquire
	pinMutantNoHysteresisBootShrink
	pinMutantSameBytesShrinkAlloc
	pinMutantSkipDenseIdxUpdate
	pinMutantSkipInteriorDenseIdxUpdate
)

const (
	pinBootHashCap = 4
	pinBootLiveCap = 2
	pinMaxObjs     = 5
	pinThreads     = 2
	pinUnsetIdx    = 0xFF
)

type pinTierConfig struct {
	maxObjs      uint8
	hashEntrySz  uint8
	hashPageSize uint8
	livePtrSz    uint8
	livePageSize uint8
	boundaryOnly bool
}

var (
	pinCfgMultiTier         = pinTierConfig{maxObjs: 5, hashEntrySz: 2, hashPageSize: 16, livePtrSz: 2, livePageSize: 8}
	pinCfgPageFloorBoundary = pinTierConfig{maxObjs: 4, hashEntrySz: 1, hashPageSize: 16, livePtrSz: 2, livePageSize: 16, boundaryOnly: true}
)

type pinModelStats struct {
	states               int
	postAllocRetries     int
	shrinkHashLockDrops  int
	shrinkLiveLockDrops  int
	quiescentZeroAfterOS int
	interiorUnpins       int
}

type pinThreadPC uint8

const (
	pinPCIdle pinThreadPC = iota
	pinPCPinLoop
	pinPCPinAllocUnlocked
	pinPCPinReacquire
	pinPCMut1NeedLiveUnlocked
	pinPCMut1ReacquireLive
	pinPCMut1NeedHash2Unlocked
	pinPCMut1ReacquireHash2
	pinPCUnpinShrinkHashUnlocked
	pinPCUnpinShrinkHashReacquire
	pinPCUnpinShrinkLiveUnlocked
	pinPCUnpinShrinkLiveReacquire
)

type pinThreadState struct {
	pc       pinThreadPC
	obj      uint8
	allocH   uint8
	allocL   uint8
	allocHB  uint8
	allocLB  uint8
	heldBufs uint8
}

type pinModelState struct {
	lockOwner   int8
	pinLen      uint8
	hashCap     uint8
	hashOSB     uint8
	liveCap     uint8
	liveOSB     uint8
	liveOSBufs  uint8
	shrinkCnt   uint8
	growCnt     uint8
	pinnedMask  uint8
	liveArr     [pinMaxObjs]uint8
	denseIdx    [pinMaxObjs]uint8
	threads     [pinThreads]pinThreadState
	oscSteps    uint8
	boundaryRun bool
}

func pinAlignPage(n, page uint8) uint8 {
	if n == 0 {
		return page
	}
	return ((n + page - 1) / page) * page
}

func pinHashPlan(cfg pinTierConfig, pinLen, curCap uint8) (capOut, bytesOut uint8) {
	newCap := curCap * 2
	for (pinLen+1)*2 > newCap {
		newCap *= 2
	}
	bytesOut = pinAlignPage(newCap*cfg.hashEntrySz, cfg.hashPageSize)
	maxEnt := bytesOut / cfg.hashEntrySz
	capOut = newCap
	for capOut*2 <= maxEnt {
		capOut *= 2
	}
	return capOut, bytesOut
}

func pinLivePlan(cfg pinTierConfig, pinLen, curCap uint8) (capOut, bytesOut uint8) {
	newCap := curCap * 2
	for pinLen >= newCap {
		newCap *= 2
	}
	bytesOut = pinAlignPage(newCap*cfg.livePtrSz, cfg.livePageSize)
	return bytesOut / cfg.livePtrSz, bytesOut
}

func pinAllThreadsIdle(s pinModelState) bool {
	return s.threads[0].pc == pinPCIdle && s.threads[1].pc == pinPCIdle
}

func pinCheckInvariants(s pinModelState, cfg pinTierConfig) string {
	var expectedBufs uint8
	if s.hashOSB > 0 {
		expectedBufs++
	}
	if s.liveOSB > 0 {
		expectedBufs++
	}
	for i := 0; i < pinThreads; i++ {
		th := s.threads[i]
		expectedBufs += th.heldBufs
		switch th.pc {
		case pinPCPinReacquire, pinPCMut1ReacquireLive, pinPCMut1ReacquireHash2,
			pinPCUnpinShrinkHashReacquire, pinPCUnpinShrinkLiveReacquire:
			if th.allocH > 0 {
				expectedBufs++
			}
			if th.allocL > 0 {
				expectedBufs++
			}
		}
	}
	if expectedBufs != s.liveOSBufs {
		return fmt.Sprintf("OS_PAGE_LEAK_OR_DOUBLE_FREE: liveOSBufs=%d expected=%d", s.liveOSBufs, expectedBufs)
	}
	if s.lockOwner < 0 {
		if s.pinLen > s.liveCap {
			return fmt.Sprintf("OOB_LIVE_LEN: pinLen=%d > liveCap=%d", s.pinLen, s.liveCap)
		}
		if s.pinLen*2 > s.hashCap {
			return fmt.Sprintf("HASH_LOAD_VIOLATION: pinLen=%d hashCap=%d", s.pinLen, s.hashCap)
		}
		var seenMask uint8
		for i := uint8(0); i < pinMaxObjs; i++ {
			obj := s.liveArr[i]
			if i >= s.pinLen {
				if obj != 0 {
					return fmt.Sprintf("BIJECTION_VIOLATION: stale liveArr[%d]=%d (pinLen=%d)", i, obj, s.pinLen)
				}
				continue
			}
			if obj == 0 || obj > cfg.maxObjs {
				return fmt.Sprintf("BIJECTION_VIOLATION: invalid liveArr[%d]=%d", i, obj)
			}
			bit := uint8(1) << (obj - 1)
			if (s.pinnedMask&bit) == 0 || (seenMask&bit) != 0 {
				return fmt.Sprintf("BIJECTION_VIOLATION: liveArr[%d]=%d pinned=%#x seen=%#x", i, obj, s.pinnedMask, seenMask)
			}
			if s.denseIdx[obj-1] != i {
				return fmt.Sprintf("BIJECTION_VIOLATION: obj=%d denseIdx=%d want=%d", obj, s.denseIdx[obj-1], i)
			}
			seenMask |= bit
		}
		if seenMask != s.pinnedMask {
			return fmt.Sprintf("BIJECTION_VIOLATION: seen=%#x != pinned=%#x", seenMask, s.pinnedMask)
		}
		for obj := uint8(1); obj <= cfg.maxObjs; obj++ {
			if (s.pinnedMask&(uint8(1)<<(obj-1))) == 0 && s.denseIdx[obj-1] != pinUnsetIdx {
				return fmt.Sprintf("BIJECTION_VIOLATION: unpinned obj=%d has denseIdx=%d", obj, s.denseIdx[obj-1])
			}
		}
		if s.pinLen == 0 && pinAllThreadsIdle(s) && (s.hashCap != pinBootHashCap ||
			s.liveCap != pinBootLiveCap || s.hashOSB != 0 || s.liveOSB != 0 || s.liveOSBufs != 0) {
			return fmt.Sprintf("IDLE_OS_NOT_RELEASED: hashCap=%d liveCap=%d hashOSB=%d liveOSB=%d liveOSBufs=%d",
				s.hashCap, s.liveCap, s.hashOSB, s.liveOSB, s.liveOSBufs)
		}
	}
	if s.boundaryRun && s.shrinkCnt > 0 && s.growCnt > 1 {
		return fmt.Sprintf("BOUNDARY_THRASH: repeated grow=%d shrink=%d around bootLiveCap=%d", s.growCnt, s.shrinkCnt, pinBootLiveCap)
	}
	return ""
}

func pinReleaseToIdle(s *pinModelState, tid int) {
	s.lockOwner = -1
	s.liveOSBufs -= s.threads[tid].heldBufs
	s.threads[tid] = pinThreadState{pc: pinPCIdle}
}

func pinInstallTable(s *pinModelState, tid int, capPtr, osbPtr *uint8, ok bool, newCap, newBytes uint8) {
	if !ok {
		s.threads[tid].heldBufs++
		return
	}
	if *osbPtr > 0 {
		s.threads[tid].heldBufs++
	} else if s.boundaryRun && s.growCnt < 3 {
		s.growCnt++
	}
	*capPtr, *osbPtr = newCap, newBytes
}

func pinInstallHash(s *pinModelState, tid int, newCap, newBytes uint8) {
	ok := (s.pinLen+1)*2 > s.hashCap && newCap >= s.hashCap*2 && (s.pinLen+1)*2 <= newCap
	pinInstallTable(s, tid, &s.hashCap, &s.hashOSB, ok, newCap, newBytes)
}

func pinInstallLive(s *pinModelState, tid int, newCap, newBytes uint8) {
	ok := s.pinLen >= s.liveCap && newCap > s.liveCap && s.pinLen < newCap
	pinInstallTable(s, tid, &s.liveCap, &s.liveOSB, ok, newCap, newBytes)
}

func pinDropToBoot(s *pinModelState, tid int, capPtr, osbPtr *uint8, bootCap uint8) {
	*capPtr, *osbPtr = bootCap, 0
	s.threads[tid].heldBufs++
	if s.boundaryRun && s.shrinkCnt < 3 {
		s.shrinkCnt++
	}
}

func pinWantShrinkAlloc(kind string, nb, curOSB, target uint8, mut pinMutant) (bool, string) {
	want := nb < curOSB
	if mut == pinMutantSameBytesShrinkAlloc {
		want = nb <= curOSB
	}
	if want && nb >= curOSB {
		return false, fmt.Sprintf("WASTED_SHRINK_ALLOC: %s newBytes=%d >= curOSB=%d (target=%d)", kind, nb, curOSB, target)
	}
	return want, ""
}

// pinCheckShrinkLive models the live-array shrink phase of gcPinMaybeShrinkLocked.
func pinCheckShrinkLive(s *pinModelState, tid int, cfg pinTierConfig, mut pinMutant) (string, bool) {
	if s.liveOSB == 0 || s.liveCap <= pinBootLiveCap || s.pinLen*4 > s.liveCap {
		return "", false
	}
	bootThresh := uint8(pinBootLiveCap / 2)
	if mut == pinMutantNoHysteresisBootShrink {
		bootThresh = pinBootLiveCap
	}
	if s.pinLen <= bootThresh {
		pinDropToBoot(s, tid, &s.liveCap, &s.liveOSB, pinBootLiveCap)
		return "", false
	}
	targetLive := max(s.liveCap/2, uint8(pinBootLiveCap))
	nb := pinAlignPage(targetLive*cfg.livePtrSz, cfg.livePageSize)
	want, viol := pinWantShrinkAlloc("live", nb, s.liveOSB, targetLive, mut)
	if viol != "" || !want {
		return viol, false
	}
	s.lockOwner = -1
	s.threads[tid].pc = pinPCUnpinShrinkLiveUnlocked
	s.threads[tid].allocL, s.threads[tid].allocLB = nb/cfg.livePtrSz, nb
	return "", true
}

func pinApplyShrinkAndUnlock(s *pinModelState, tid int, cfg pinTierConfig, mut pinMutant) (string, bool) {
	if s.pinLen == 0 {
		if s.hashOSB > 0 {
			pinDropToBoot(s, tid, &s.hashCap, &s.hashOSB, pinBootHashCap)
		}
		if s.liveOSB > 0 {
			pinDropToBoot(s, tid, &s.liveCap, &s.liveOSB, pinBootLiveCap)
		}
		return "", false
	}
	if s.hashOSB > 0 && s.hashCap > pinBootHashCap && s.pinLen*8 <= s.hashCap {
		targetCap := uint8(pinBootHashCap)
		for targetCap*2 < s.hashCap && s.pinLen*4 > targetCap {
			targetCap *= 2
		}
		if targetCap == pinBootHashCap {
			if s.pinLen*4 <= pinBootHashCap || mut == pinMutantNoHysteresisBootShrink {
				pinDropToBoot(s, tid, &s.hashCap, &s.hashOSB, pinBootHashCap)
			}
		} else {
			nb := pinAlignPage(targetCap*cfg.hashEntrySz, cfg.hashPageSize)
			want, viol := pinWantShrinkAlloc("hash", nb, s.hashOSB, targetCap, mut)
			if viol != "" {
				return viol, false
			}
			if want {
				s.lockOwner = -1
				s.threads[tid].pc = pinPCUnpinShrinkHashUnlocked
				s.threads[tid].allocH, s.threads[tid].allocHB = targetCap, nb
				return "", true
			}
		}
	}
	return pinCheckShrinkLive(s, tid, cfg, mut)
}

func pinDoInsert(s *pinModelState, tid int) string {
	obj := s.threads[tid].obj
	bit := uint8(1) << (obj - 1)
	if (s.pinnedMask & bit) == 0 {
		if (s.pinLen+1)*2 > s.hashCap {
			return fmt.Sprintf("OOB_HASH_INSERT: pinLen=%d hashCap=%d", s.pinLen, s.hashCap)
		}
		if s.pinLen >= s.liveCap {
			return fmt.Sprintf("OOB_LIVE_WRITE: idx=%d >= liveCap=%d (overwrites gcPinLivePtr!)", s.pinLen, s.liveCap)
		}
		idx := s.pinLen
		s.liveArr[idx] = obj
		s.denseIdx[obj-1] = idx
		s.pinnedMask |= bit
		s.pinLen++
	}
	pinReleaseToIdle(s, tid)
	return ""
}

func pinDoUnpinSwapRemove(s *pinModelState, obj uint8, mut pinMutant) string {
	deadIdx := s.denseIdx[obj-1]
	lastIdx := s.pinLen - 1
	if deadIdx >= s.pinLen || s.liveArr[deadIdx] != obj {
		return fmt.Sprintf("PROBE_OR_DENSE_CORRUPT: obj=%d deadIdx=%d live=%d", obj, deadIdx, s.liveArr[deadIdx])
	}
	if deadIdx != lastIdx {
		moved := s.liveArr[lastIdx]
		s.liveArr[deadIdx] = moved
		skipUpdate := mut == pinMutantSkipDenseIdxUpdate || (mut == pinMutantSkipInteriorDenseIdxUpdate && deadIdx == 1)
		if !skipUpdate {
			s.denseIdx[moved-1] = deadIdx
		}
	}
	s.liveArr[lastIdx] = 0
	s.denseIdx[obj-1] = pinUnsetIdx
	s.pinnedMask &^= uint8(1) << (obj - 1)
	s.pinLen--
	return ""
}

func explorePinnerResizeModel(cfg pinTierConfig, mut pinMutant) (stats pinModelStats, viol string, trace []string) {
	init := pinModelState{
		lockOwner:   -1,
		hashCap:     pinBootHashCap,
		liveCap:     pinBootLiveCap,
		boundaryRun: cfg.boundaryOnly,
	}
	for i := range init.denseIdx {
		init.denseIdx[i] = pinUnsetIdx
	}
	if cfg.boundaryOnly {
		init.pinLen, init.pinnedMask = 2, 0b0011
		init.liveArr[0], init.liveArr[1] = 1, 2
		init.denseIdx[0], init.denseIdx[1] = 0, 1
	}

	type node struct {
		st     pinModelState
		seenOS bool
		parent int
		action string
	}
	visited := map[pinModelState]int{init: 0}
	queue := []node{{st: init, parent: -1, action: "INIT"}}

	fail := func(curIdx int, v, act string) (pinModelStats, string, []string) {
		stats.states = len(visited)
		rev := []string{act}
		for c := curIdx; c >= 0; c = queue[c].parent {
			rev = append(rev, queue[c].action)
		}
		for i, j := 0, len(rev)-1; i < j; i, j = i+1, j-1 {
			rev[i], rev[j] = rev[j], rev[i]
		}
		return stats, v, rev
	}

	var lastAct string
	push := func(curIdx int, ns pinModelState, act string) string {
		lastAct = act
		if v := pinCheckInvariants(ns, cfg); v != "" {
			return v
		}
		seenOS := queue[curIdx].seenOS || ns.hashOSB > 0 || ns.liveOSB > 0
		if seenOS && ns.pinLen == 0 && ns.lockOwner < 0 && pinAllThreadsIdle(ns) {
			stats.quiescentZeroAfterOS++
		}
		if _, seen := visited[ns]; !seen {
			visited[ns] = len(queue)
			queue = append(queue, node{st: ns, seenOS: seenOS, parent: curIdx, action: act})
		}
		return ""
	}
	tryInsert := func(curIdx int, ns pinModelState, tid int, act string) string {
		lastAct = act
		if v := pinDoInsert(&ns, tid); v != "" {
			return v
		}
		return push(curIdx, ns, act)
	}

	for qIdx := 0; qIdx < len(queue); qIdx++ {
		cur := queue[qIdx].st

		for tid := 0; tid < pinThreads; tid++ {
			th := cur.threads[tid]

			switch th.pc {
			case pinPCIdle:
				if cur.lockOwner >= 0 || (cfg.boundaryOnly && cur.oscSteps >= 6) {
					continue
				}
				objStart, objEnd := uint8(1), cfg.maxObjs
				if cfg.boundaryOnly {
					objStart, objEnd = uint8(3+tid), uint8(3+tid)
				}
				for obj := objStart; obj <= objEnd; obj++ {
					if (cur.pinnedMask & (uint8(1) << (obj - 1))) != 0 {
						continue
					}
					ns := cur
					ns.lockOwner = int8(tid)
					ns.threads[tid] = pinThreadState{pc: pinPCPinLoop, obj: obj}
					if cfg.boundaryOnly {
						ns.oscSteps++
					}
					if v := push(qIdx, ns, fmt.Sprintf("T%d:PinLock(obj=%d)", tid, obj)); v != "" {
						return fail(qIdx, v, lastAct)
					}
					break
				}
				if cur.pinLen == 0 {
					continue
				}
				var targets [2]uint8
				nTargets := 0
				if cfg.boundaryOnly {
					for i := uint8(0); i < cur.pinLen && nTargets == 0; i++ {
						if cur.liveArr[i] >= 3 {
							targets[0], nTargets = cur.liveArr[i], 1
						}
					}
				} else {
					targets[0], nTargets = cur.liveArr[0], 1
					if cur.pinLen >= 3 {
						targets[1], nTargets = cur.liveArr[1], 2
					}
				}
				for ti := 0; ti < nTargets; ti++ {
					targetObj := targets[ti]
					deadIdx := cur.denseIdx[targetObj-1]
					if deadIdx > 0 && deadIdx < cur.pinLen-1 {
						stats.interiorUnpins++
					}
					ns := cur
					ns.lockOwner = int8(tid)
					if cfg.boundaryOnly {
						ns.oscSteps++
					}
					if v := pinDoUnpinSwapRemove(&ns, targetObj, mut); v != "" {
						return fail(qIdx, v, fmt.Sprintf("T%d:Unpin(obj=%d)", tid, targetObj))
					}
					v, needsAlloc := pinApplyShrinkAndUnlock(&ns, tid, cfg, mut)
					if v != "" {
						return fail(qIdx, v, fmt.Sprintf("T%d:Unpin(obj=%d)", tid, targetObj))
					}
					if !needsAlloc {
						pinReleaseToIdle(&ns, tid)
					} else if ns.threads[tid].pc == pinPCUnpinShrinkHashUnlocked {
						stats.shrinkHashLockDrops++
					} else if ns.threads[tid].pc == pinPCUnpinShrinkLiveUnlocked {
						stats.shrinkLiveLockDrops++
					}
					if v := push(qIdx, ns, fmt.Sprintf("T%d:Unpin(obj=%d,len->%d)", tid, targetObj, ns.pinLen)); v != "" {
						return fail(qIdx, v, lastAct)
					}
				}

			case pinPCPinLoop:
				if cur.lockOwner != int8(tid) {
					continue
				}
				needHash := (cur.pinLen+1)*2 > cur.hashCap
				needLive := cur.pinLen >= cur.liveCap
				if !needHash && !needLive {
					if v := tryInsert(qIdx, cur, tid, fmt.Sprintf("T%d:PinInsert(obj=%d,len->%d)", tid, th.obj, cur.pinLen+1)); v != "" {
						return fail(qIdx, v, lastAct)
					}
					continue
				}
				if mut != pinMutantSingleRecheckHashOnly && th.heldBufs > 0 {
					stats.postAllocRetries++
				}
				ns := cur
				ns.lockOwner = -1
				ns.liveOSBufs -= ns.threads[tid].heldBufs
				ns.threads[tid].heldBufs = 0
				if mut == pinMutantSingleRecheckHashOnly {
					if needHash {
						ns.threads[tid].pc = pinPCPinAllocUnlocked
						ns.threads[tid].allocH, ns.threads[tid].allocHB = pinHashPlan(cfg, cur.pinLen, cur.hashCap)
					} else {
						ns.threads[tid].pc = pinPCMut1NeedLiveUnlocked
						ns.threads[tid].allocL, ns.threads[tid].allocLB = pinLivePlan(cfg, cur.pinLen, cur.liveCap)
					}
				} else {
					ns.threads[tid].pc = pinPCPinAllocUnlocked
					if needHash {
						ns.threads[tid].allocH, ns.threads[tid].allocHB = pinHashPlan(cfg, cur.pinLen, cur.hashCap)
					}
					if needLive {
						ns.threads[tid].allocL, ns.threads[tid].allocLB = pinLivePlan(cfg, cur.pinLen, cur.liveCap)
					}
				}
				if v := push(qIdx, ns, fmt.Sprintf("T%d:UnlockGrow(h=%d,l=%d)", tid, ns.threads[tid].allocH, ns.threads[tid].allocL)); v != "" {
					return fail(qIdx, v, lastAct)
				}

			case pinPCPinAllocUnlocked, pinPCMut1NeedLiveUnlocked, pinPCMut1NeedHash2Unlocked,
				pinPCUnpinShrinkHashUnlocked, pinPCUnpinShrinkLiveUnlocked:
				ns := cur
				if th.pc == pinPCPinAllocUnlocked {
					if th.allocH > 0 {
						ns.liveOSBufs++
					}
					if th.allocL > 0 {
						ns.liveOSBufs++
					}
				} else {
					ns.liveOSBufs++
				}
				ns.threads[tid].pc = th.pc + 1
				if v := push(qIdx, ns, fmt.Sprintf("T%d:OSAllocStep(%d)", tid, th.pc)); v != "" {
					return fail(qIdx, v, lastAct)
				}

			case pinPCPinReacquire:
				if cur.lockOwner >= 0 {
					continue
				}
				ns := cur
				ns.lockOwner = int8(tid)
				ns.threads[tid].allocH, ns.threads[tid].allocHB = 0, 0
				ns.threads[tid].allocL, ns.threads[tid].allocLB = 0, 0
				if th.allocH > 0 {
					pinInstallHash(&ns, tid, th.allocH, th.allocHB)
				}
				if th.allocL > 0 {
					pinInstallLive(&ns, tid, th.allocL, th.allocLB)
				}
				if mut == pinMutantSingleRecheckHashOnly {
					if ns.pinLen >= ns.liveCap {
						ns.lockOwner = -1
						ns.threads[tid].pc = pinPCMut1NeedLiveUnlocked
						ns.threads[tid].allocL, ns.threads[tid].allocLB = pinLivePlan(cfg, ns.pinLen, ns.liveCap)
						if v := push(qIdx, ns, fmt.Sprintf("T%d:Mut1EnsureLive(%d)", tid, ns.threads[tid].allocL)); v != "" {
							return fail(qIdx, v, lastAct)
						}
						continue
					}
					if v := tryInsert(qIdx, ns, tid, fmt.Sprintf("T%d:Mut1InsertAfterHash", tid)); v != "" {
						return fail(qIdx, v, lastAct)
					}
					continue
				}
				if mut == pinMutantSkipRecheckAfterReacquire {
					if v := tryInsert(qIdx, ns, tid, fmt.Sprintf("T%d:MutSkipRecheckInsert", tid)); v != "" {
						return fail(qIdx, v, lastAct)
					}
					continue
				}
				ns.threads[tid].pc = pinPCPinLoop
				if v := push(qIdx, ns, fmt.Sprintf("T%d:ReacquireAndRecheckBoth", tid)); v != "" {
					return fail(qIdx, v, lastAct)
				}

			case pinPCMut1ReacquireLive:
				if cur.lockOwner >= 0 {
					continue
				}
				ns := cur
				ns.lockOwner = int8(tid)
				ns.threads[tid].allocL, ns.threads[tid].allocLB = 0, 0
				pinInstallLive(&ns, tid, th.allocL, th.allocLB)
				if (ns.pinLen+1)*2 > ns.hashCap {
					ns.lockOwner = -1
					ns.threads[tid].pc = pinPCMut1NeedHash2Unlocked
					ns.threads[tid].allocH, ns.threads[tid].allocHB = pinHashPlan(cfg, ns.pinLen, ns.hashCap)
					if v := push(qIdx, ns, fmt.Sprintf("T%d:Mut1EnsureHash2(%d)", tid, ns.threads[tid].allocH)); v != "" {
						return fail(qIdx, v, lastAct)
					}
					continue
				}
				if v := tryInsert(qIdx, ns, tid, fmt.Sprintf("T%d:Mut1InsertAfterLive", tid)); v != "" {
					return fail(qIdx, v, lastAct)
				}

			case pinPCMut1ReacquireHash2:
				if cur.lockOwner >= 0 {
					continue
				}
				ns := cur
				ns.lockOwner = int8(tid)
				ns.threads[tid].allocH, ns.threads[tid].allocHB = 0, 0
				pinInstallHash(&ns, tid, th.allocH, th.allocHB)
				if v := tryInsert(qIdx, ns, tid, fmt.Sprintf("T%d:Mut1InsertAfterHash2", tid)); v != "" {
					return fail(qIdx, v, lastAct)
				}

			case pinPCUnpinShrinkHashReacquire:
				if cur.lockOwner >= 0 {
					continue
				}
				ns := cur
				ns.lockOwner = int8(tid)
				ns.threads[tid].allocH, ns.threads[tid].allocHB = 0, 0
				ns.threads[tid].heldBufs++
				if ns.hashOSB > th.allocHB && ns.hashCap > th.allocH && ns.pinLen*4 <= th.allocH {
					ns.hashCap, ns.hashOSB = th.allocH, th.allocHB
					if ns.boundaryRun && ns.shrinkCnt < 3 {
						ns.shrinkCnt++
					}
				}
				v, needsLive := pinCheckShrinkLive(&ns, tid, cfg, mut)
				if v != "" {
					return fail(qIdx, v, fmt.Sprintf("T%d:FinishShrinkHash", tid))
				}
				if needsLive {
					stats.shrinkLiveLockDrops++
				} else {
					pinReleaseToIdle(&ns, tid)
				}
				if v := push(qIdx, ns, fmt.Sprintf("T%d:FinishShrinkHash", tid)); v != "" {
					return fail(qIdx, v, lastAct)
				}

			case pinPCUnpinShrinkLiveReacquire:
				if cur.lockOwner >= 0 {
					continue
				}
				ns := cur
				ns.lockOwner = int8(tid)
				ns.threads[tid].allocL, ns.threads[tid].allocLB = 0, 0
				ns.threads[tid].heldBufs++
				if ns.liveOSB > th.allocLB && ns.liveCap > th.allocL && ns.pinLen <= th.allocL {
					ns.liveCap, ns.liveOSB = th.allocL, th.allocLB
					if ns.boundaryRun && ns.shrinkCnt < 3 {
						ns.shrinkCnt++
					}
				}
				pinReleaseToIdle(&ns, tid)
				if v := push(qIdx, ns, fmt.Sprintf("T%d:FinishShrinkLive", tid)); v != "" {
					return fail(qIdx, v, lastAct)
				}
			}
		}
	}
	stats.states = len(visited)
	return stats, "", nil
}

func TestFormalPinnerConcurrentResizeModel(t *testing.T) {
	stMulti, violMulti, trMulti := explorePinnerResizeModel(pinCfgMultiTier, pinMutantNone)
	if violMulti != "" {
		t.Fatalf("fixed multi-tier model violated %s after %d states:\n%s", violMulti, stMulti.states, strings.Join(trMulti, " -> "))
	}
	if stMulti.postAllocRetries == 0 || stMulti.shrinkHashLockDrops == 0 ||
		stMulti.shrinkLiveLockDrops == 0 || stMulti.quiescentZeroAfterOS == 0 || stMulti.interiorUnpins == 0 {
		t.Fatalf("multi-tier reachability gap: retries=%d shrinkHash=%d shrinkLive=%d zeroAfterOS=%d interiorUnpins=%d",
			stMulti.postAllocRetries, stMulti.shrinkHashLockDrops, stMulti.shrinkLiveLockDrops, stMulti.quiescentZeroAfterOS, stMulti.interiorUnpins)
	}
	stBound, violBound, trBound := explorePinnerResizeModel(pinCfgPageFloorBoundary, pinMutantNone)
	if violBound != "" {
		t.Fatalf("fixed boundary oscillation model violated %s after %d states:\n%s", violBound, stBound.states, strings.Join(trBound, " -> "))
	}
	t.Logf("BFS Pinner Model GREEN: multiTier=%d states (retries=%d shrinkHash=%d shrinkLive=%d zeroAfterOS=%d interiorUnpins=%d), boundary=%d states, 0 violations",
		stMulti.states, stMulti.postAllocRetries, stMulti.shrinkHashLockDrops, stMulti.shrinkLiveLockDrops, stMulti.quiescentZeroAfterOS, stMulti.interiorUnpins, stBound.states)

	mutants := []struct {
		name       string
		cfg        pinTierConfig
		mut        pinMutant
		wantSubstr string
	}{
		{"Mutant1_SingleRecheckHashOnly", pinCfgMultiTier, pinMutantSingleRecheckHashOnly, "OOB_LIVE_WRITE"},
		{"Mutant2_SkipRecheckAfterReacquire", pinCfgMultiTier, pinMutantSkipRecheckAfterReacquire, "OOB_LIVE_WRITE"},
		{"Mutant3_NoHysteresisBootShrink", pinCfgPageFloorBoundary, pinMutantNoHysteresisBootShrink, "BOUNDARY_THRASH"},
		{"Mutant4_SameBytesShrinkAlloc", pinCfgPageFloorBoundary, pinMutantSameBytesShrinkAlloc, "WASTED_SHRINK_ALLOC"},
		{"Mutant5_SkipDenseIdxUpdate", pinCfgMultiTier, pinMutantSkipDenseIdxUpdate, "BIJECTION_VIOLATION"},
		{"Mutant6_SkipInteriorDenseIdxUpdate", pinCfgMultiTier, pinMutantSkipInteriorDenseIdxUpdate, "BIJECTION_VIOLATION"},
	}
	for _, tc := range mutants {
		t.Run(tc.name, func(t *testing.T) {
			st, viol, tr := explorePinnerResizeModel(tc.cfg, tc.mut)
			if viol == "" {
				t.Fatalf("negative mutant %s was NOT caught (%d states explored)", tc.name, st.states)
			}
			if !strings.Contains(viol, tc.wantSubstr) {
				t.Fatalf("negative mutant %s failed with %q, want substring %q", tc.name, viol, tc.wantSubstr)
			}
			t.Logf("caught RED in %d states: %s (trace=%s)", st.states, viol, strings.Join(tr, " -> "))
		})
	}
}
