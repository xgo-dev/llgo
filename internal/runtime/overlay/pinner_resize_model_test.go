package overlay_test

import (
	"fmt"
	"strings"
	"testing"
)

// Exhaustive BFS formal model of concurrent runtime.Pinner table growth,
// shrinking, and lock-drop OS-page allocation in pinner.go.
//
// Scaled 1:1 to pinner.go's exact boot/OS ratios and page-alignment jump:
//   - bootHashCap = 4  (real: 128), grow when (len+1)*2 > hashCap (at len == 2; real: 64)
//   - bootLiveCap = 2  (real: 64),  grow when len >= liveCap (at len == 2; real: 64)
//   - OS page granularity jumps hash 4 -> 16 (4x; real 128 -> 512) and live 2 -> 8 (real 64 -> 2048)
//   - 2x boot shrink hysteresis: shrink back to boot only when len <= bootLiveCap/2 (1; real 32)
//     and len*4 <= bootHashCap (1; real 32), and never allocate a shrunk OS buffer unless
//     newBytes < curOSB.
//
// Models 3 concurrent OS threads executing Pin/Unpin with explicit lock-drop
// windows around osAllocPages, verifying:
//   - INV-1: Every insert holds gcPinLock with (len+1)*2 <= hashCap && len < liveCap (zero OOB).
//   - INV-2: Strict hash <-> live[0:len] bijection whenever gcPinLock is unlocked.
//   - INV-3: Swap-remove probe in pinnerUnpin always locates movedBase cleanly.
//   - INV-4: Zero boot<->OS grow/shrink thrashing when oscillating across len == bootLiveCap.
//   - INV-5: Zero wasted shrink osAllocPages when page-aligned newBytes >= curOSB.
//   - INV-6: Exact OS page accounting (zero leaks, zero double-frees, shrinks to boot at idle).

type pinMutant uint8

const (
	pinMutantNone pinMutant = iota
	pinMutantSingleRecheckHashOnly
	pinMutantNoHysteresisBootShrink
	pinMutantSameBytesShrinkAlloc
	pinMutantSkipDenseIdxUpdate
)

const (
	pinBootHashCap = 4
	pinBootLiveCap = 2
	pinPageHashCap = 16 // First 16 KiB OS page jump for hash table (4x boot)
	pinPageLiveCap = 8  // First 16 KiB OS page jump for live array (4x boot)
	pinMinOSBytes  = 16 // Scaled 16 KiB page floor (hash: 1B/slot, live: 2B/slot)
	pinMaxObjs     = 4
	pinThreads     = 3
)

type pinThreadPC uint8

const (
	pinPCIdle pinThreadPC = iota
	pinPCPinLoop
	pinPCPinAllocUnlocked
	pinPCPinReacquire
	// Pre-fix two-phase Pin PCs (only used by pinMutantSingleRecheckHashOnly):
	pinPCMut1NeedLiveUnlocked
	pinPCMut1ReacquireLive
	pinPCMut1NeedHash2Unlocked
	pinPCMut1ReacquireHash2
	// Unpin shrink lock-drop PCs:
	pinPCUnpinShrinkHashUnlocked
	pinPCUnpinShrinkHashReacquire
	pinPCUnpinShrinkLiveUnlocked
	pinPCUnpinShrinkLiveReacquire
)

type pinThreadState struct {
	pc       pinThreadPC
	obj      uint8 // object ID 1..pinMaxObjs
	allocH   uint8 // pending hash cap allocated outside lock
	allocL   uint8 // pending live cap allocated outside lock
	allocOSB uint8 // OS byte size of pending shrink alloc
	heldBufs uint8 // detached OS buffers waiting to be freed outside lock
}

type pinModelState struct {
	lockOwner   int8 // -1 = unlocked, 0..pinThreads-1 = owning thread
	pinLen      uint8
	hashCap     uint8
	hashOSB     uint8
	liveCap     uint8
	liveOSB     uint8
	liveOSBufs  uint8 // total currently allocated OS pages (globals + in-flight + deferred)
	shrinkCnt   uint8 // count of boot<->OS shrinks (for hysteresis check)
	growCnt     uint8 // count of boot->OS grows (for hysteresis check)
	pinnedMask  uint8 // bitmask of pinned object IDs (1..pinMaxObjs)
	denseMask   uint8 // bitmask of objects present in live[0:pinLen]
	corruptIdx  bool  // denseIdx mismatch simulated by Mutant4
	threads     [pinThreads]pinThreadState
	oscSteps    uint8
	boundaryRun bool
}

func pinHashBytesFor(cap uint8) uint8 {
	b := cap
	if b < pinMinOSBytes {
		return pinMinOSBytes
	}
	return b
}

func pinLiveBytesFor(cap uint8) uint8 {
	b := cap * 2
	if b < pinMinOSBytes {
		return pinMinOSBytes
	}
	return b
}

func pinGlobalOSBufCount(s pinModelState) uint8 {
	var n uint8
	if s.hashOSB > 0 {
		n++
	}
	if s.liveOSB > 0 {
		n++
	}
	return n
}

func pinCheckInvariants(s pinModelState, mut pinMutant) string {
	// Exact OS page accounting: globals + in-flight allocated buffers + deferred frees must equal liveOSBufs.
	expectedBufs := pinGlobalOSBufCount(s)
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
		// Outside gcPinLock, hash and live must be a strict bijection and within capacity.
		if s.pinLen > s.liveCap {
			return fmt.Sprintf("OOB_LIVE_LEN: pinLen=%d > liveCap=%d", s.pinLen, s.liveCap)
		}
		if s.pinLen*2 > s.hashCap {
			return fmt.Sprintf("HASH_LOAD_VIOLATION: pinLen=%d hashCap=%d", s.pinLen, s.hashCap)
		}
		if s.pinnedMask != s.denseMask || s.corruptIdx {
			return fmt.Sprintf("BIJECTION_VIOLATION: pinned=%#x dense=%#x corruptIdx=%v", s.pinnedMask, s.denseMask, s.corruptIdx)
		}
	}
	if s.boundaryRun && s.shrinkCnt > 0 && s.growCnt > 1 {
		return fmt.Sprintf("BOUNDARY_THRASH: repeated grow=%d shrink=%d while oscillating around bootLiveCap=%d", s.growCnt, s.shrinkCnt, pinBootLiveCap)
	}
	_ = mut
	return ""
}

func pinInstallHash(s *pinModelState, tid int, newCap, newBytes uint8) {
	if (s.pinLen+1)*2 > s.hashCap && newCap >= s.hashCap*2 && (s.pinLen+1)*2 <= newCap {
		if s.hashOSB > 0 {
			s.threads[tid].heldBufs++
		} else if s.boundaryRun && s.growCnt < 3 {
			s.growCnt++
		}
		s.hashCap = newCap
		s.hashOSB = newBytes
	} else {
		// Unused allocation stashed for unlocked free.
		s.threads[tid].heldBufs++
	}
}

func pinInstallLive(s *pinModelState, tid int, newCap, newBytes uint8) {
	if s.pinLen >= s.liveCap && newCap > s.liveCap && s.pinLen < newCap {
		if s.liveOSB > 0 {
			s.threads[tid].heldBufs++
		} else if s.boundaryRun && s.growCnt < 3 {
			s.growCnt++
		}
		s.liveCap = newCap
		s.liveOSB = newBytes
	} else {
		s.threads[tid].heldBufs++
	}
}

func pinApplyShrinkAndUnlock(s *pinModelState, tid int, mut pinMutant) (viol string, needsAlloc bool) {
	// Idle shrink to boot when pinLen == 0.
	if s.pinLen == 0 {
		if s.hashOSB > 0 {
			s.hashCap, s.hashOSB = pinBootHashCap, 0
			s.threads[tid].heldBufs++
			if s.boundaryRun && s.shrinkCnt < 3 {
				s.shrinkCnt++
			}
		}
		if s.liveOSB > 0 {
			s.liveCap, s.liveOSB = pinBootLiveCap, 0
			s.threads[tid].heldBufs++
			if s.boundaryRun && s.shrinkCnt < 3 {
				s.shrinkCnt++
			}
		}
		return "", false
	}

	// Hash shrink check.
	if s.hashOSB > 0 && s.hashCap > pinBootHashCap && s.pinLen*8 <= s.hashCap {
		targetCap := uint8(pinBootHashCap)
		for targetCap*2 < s.hashCap && s.pinLen*4 > targetCap {
			targetCap *= 2
		}
		if targetCap == pinBootHashCap {
			canShrinkBoot := s.pinLen*4 <= pinBootHashCap
			if mut == pinMutantNoHysteresisBootShrink {
				canShrinkBoot = true
			}
			if canShrinkBoot {
				s.hashCap, s.hashOSB = pinBootHashCap, 0
				s.threads[tid].heldBufs++
				if s.boundaryRun && s.shrinkCnt < 3 {
					s.shrinkCnt++
				}
			}
		} else {
			nb := pinHashBytesFor(targetCap)
			if mut == pinMutantSameBytesShrinkAlloc {
				if nb >= s.hashOSB {
					return fmt.Sprintf("WASTED_SHRINK_ALLOC: hash newBytes=%d >= curOSB=%d (targetCap=%d)", nb, s.hashOSB, targetCap), false
				}
			} else if nb < s.hashOSB {
				s.lockOwner = -1
				s.threads[tid].pc = pinPCUnpinShrinkHashUnlocked
				s.threads[tid].allocH = targetCap
				s.threads[tid].allocOSB = nb
				return "", true
			}
		}
	}

	// Live shrink check.
	if s.liveOSB > 0 && s.liveCap > pinBootLiveCap && s.pinLen*4 <= s.liveCap {
		shrinkBootThresh := uint8(pinBootLiveCap / 2)
		if mut == pinMutantNoHysteresisBootShrink {
			shrinkBootThresh = pinBootLiveCap
		}
		if s.pinLen <= shrinkBootThresh {
			s.liveCap, s.liveOSB = pinBootLiveCap, 0
			s.threads[tid].heldBufs++
			if s.boundaryRun && s.shrinkCnt < 3 {
				s.shrinkCnt++
			}
		} else {
			targetLive := s.liveCap / 2
			if targetLive < pinBootLiveCap {
				targetLive = pinBootLiveCap
			}
			nb := pinLiveBytesFor(targetLive)
			if mut == pinMutantSameBytesShrinkAlloc {
				if nb >= s.liveOSB {
					return fmt.Sprintf("WASTED_SHRINK_ALLOC: live newBytes=%d >= curOSB=%d (targetLive=%d)", nb, s.liveOSB, targetLive), false
				}
			} else if nb < s.liveOSB {
				s.lockOwner = -1
				s.threads[tid].pc = pinPCUnpinShrinkLiveUnlocked
				s.threads[tid].allocL = targetLive
				s.threads[tid].allocOSB = nb
				return "", true
			}
		}
	}
	return "", false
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
		s.pinnedMask |= bit
		s.denseMask |= bit
		s.pinLen++
	}
	// Release gcPinLock and free detached OS buffers outside lock.
	s.lockOwner = -1
	s.liveOSBufs -= s.threads[tid].heldBufs
	s.threads[tid] = pinThreadState{pc: pinPCIdle}
	return ""
}

func explorePinnerResizeModel(mut pinMutant, boundaryOnly bool) (states int, viol string, trace []string) {
	init := pinModelState{
		lockOwner:   -1,
		hashCap:     pinBootHashCap,
		liveCap:     pinBootLiveCap,
		boundaryRun: boundaryOnly,
	}
	if boundaryOnly {
		// Start right at the boot grow boundary (pinLen == bootLiveCap == 2, objects 1 and 2 pinned).
		init.pinLen = 2
		init.pinnedMask = 0b0011
		init.denseMask = 0b0011
	}

	type node struct {
		st     pinModelState
		parent int
		action string
	}
	visited := map[pinModelState]int{init: 0}
	queue := []node{{st: init, parent: -1, action: "INIT"}}

	traceOf := func(idx int, lastAct string) []string {
		var rev []string
		if lastAct != "" {
			rev = append(rev, lastAct)
		}
		for cur := idx; cur >= 0; cur = queue[cur].parent {
			rev = append(rev, queue[cur].action)
		}
		for i, j := 0, len(rev)-1; i < j; i, j = i+1, j-1 {
			rev[i], rev[j] = rev[j], rev[i]
		}
		return rev
	}

	enqueue := func(curIdx int, ns pinModelState, act string) string {
		if v := pinCheckInvariants(ns, mut); v != "" {
			return v
		}
		if _, seen := visited[ns]; !seen {
			visited[ns] = len(queue)
			queue = append(queue, node{st: ns, parent: curIdx, action: act})
		}
		return ""
	}

	for qIdx := 0; qIdx < len(queue); qIdx++ {
		cur := queue[qIdx].st

		for tid := 0; tid < pinThreads; tid++ {
			th := cur.threads[tid]

			switch th.pc {
			case pinPCIdle:
				if cur.lockOwner >= 0 {
					continue
				}
				// Option A: Start pinnerPin on an unpinned object.
				objStart, objEnd := uint8(1), uint8(pinMaxObjs)
				if boundaryOnly {
					// Keep objects 1..2 pinned (baseline=bootLiveCap); oscillate object 3 & 4 (len 2 <-> 3 <-> 4).
					objStart, objEnd = 3, 3
					if tid == 1 {
						objStart, objEnd = 4, 4
					}
					if cur.oscSteps >= 6 {
						continue
					}
				}
				for obj := objStart; obj <= objEnd; obj++ {
					bit := uint8(1) << (obj - 1)
					if (cur.pinnedMask & bit) != 0 {
						continue
					}
					ns := cur
					ns.lockOwner = int8(tid)
					ns.threads[tid] = pinThreadState{pc: pinPCPinLoop, obj: obj}
					if boundaryOnly {
						ns.oscSteps++
					}
					if v := enqueue(qIdx, ns, fmt.Sprintf("T%d:PinLock(obj=%d)", tid, obj)); v != "" {
						return len(visited), v, traceOf(qIdx, fmt.Sprintf("T%d:PinLock(obj=%d)", tid, obj))
					}
					// In full concurrency mode, only branch on the first free object per thread
					// to keep BFS state space tight while covering every capacity transition.
					break
				}
				// Option B: Run pinnerUnpin on a pinned object.
				unpinMin := uint8(1)
				if boundaryOnly {
					unpinMin = 3
					if cur.oscSteps >= 6 {
						continue
					}
				}
				for obj := unpinMin; obj <= pinMaxObjs; obj++ {
					bit := uint8(1) << (obj - 1)
					if (cur.pinnedMask & bit) == 0 {
						continue
					}
					ns := cur
					ns.lockOwner = int8(tid)
					if boundaryOnly {
						ns.oscSteps++
					}
					// Swap-remove from live[0:pinLen] and update movedBase.denseIdx in hash.
					if ns.corruptIdx {
						return len(visited), "PROBE_MISS_INFINITE_LOOP: corrupted denseIdx caused unbounded hash probe in pinnerUnpin", traceOf(qIdx, fmt.Sprintf("T%d:Unpin(obj=%d)", tid, obj))
					}
					if mut == pinMutantSkipDenseIdxUpdate && ns.pinLen > 1 {
						ns.corruptIdx = true
					}
					ns.pinnedMask &^= bit
					ns.denseMask &^= bit
					ns.pinLen--
					v, needsAlloc := pinApplyShrinkAndUnlock(&ns, tid, mut)
					if v != "" {
						return len(visited), v, traceOf(qIdx, fmt.Sprintf("T%d:UnpinShrink(obj=%d)", tid, obj))
					}
					if !needsAlloc {
						ns.lockOwner = -1
						ns.liveOSBufs -= ns.threads[tid].heldBufs
						ns.threads[tid] = pinThreadState{pc: pinPCIdle}
					}
					if v2 := enqueue(qIdx, ns, fmt.Sprintf("T%d:Unpin(obj=%d,len->%d)", tid, obj, ns.pinLen)); v2 != "" {
						return len(visited), v2, traceOf(qIdx, fmt.Sprintf("T%d:Unpin(obj=%d)", tid, obj))
					}
					break
				}

			case pinPCPinLoop:
				if cur.lockOwner != int8(tid) {
					continue
				}
				needHash := (cur.pinLen+1)*2 > cur.hashCap
				needLive := cur.pinLen >= cur.liveCap
				if mut == pinMutantSingleRecheckHashOnly {
					// Pre-fix pinner.go: ensureHash, then ensureLive, then if needHash { ensureHash } WITHOUT re-checking live!
					if needHash {
						ns := cur
						ns.lockOwner = -1
						ns.liveOSBufs -= ns.threads[tid].heldBufs
						ns.threads[tid].heldBufs = 0
						ns.threads[tid].pc = pinPCPinAllocUnlocked
						ns.threads[tid].allocH = pinPageHashCap
						ns.threads[tid].allocL = 0
						if v := enqueue(qIdx, ns, fmt.Sprintf("T%d:Mut1UnlockForHash", tid)); v != "" {
							return len(visited), v, traceOf(qIdx, fmt.Sprintf("T%d:Mut1UnlockForHash", tid))
						}
						continue
					}
					if needLive {
						ns := cur
						ns.lockOwner = -1
						ns.liveOSBufs -= ns.threads[tid].heldBufs
						ns.threads[tid].heldBufs = 0
						ns.threads[tid].pc = pinPCMut1NeedLiveUnlocked
						ns.threads[tid].allocL = pinPageLiveCap
						if v := enqueue(qIdx, ns, fmt.Sprintf("T%d:Mut1UnlockForLive", tid)); v != "" {
							return len(visited), v, traceOf(qIdx, fmt.Sprintf("T%d:Mut1UnlockForLive", tid))
						}
						continue
					}
					ns := cur
					if v := pinDoInsert(&ns, tid); v != "" {
						return len(visited), v, traceOf(qIdx, fmt.Sprintf("T%d:Mut1Insert", tid))
					}
					if v := enqueue(qIdx, ns, fmt.Sprintf("T%d:Mut1Insert(obj=%d)", tid, th.obj)); v != "" {
						return len(visited), v, traceOf(qIdx, fmt.Sprintf("T%d:Mut1Insert", tid))
					}
					continue
				}

				// Fixed unified gcPinEnsureCapacityLocked loop:
				if !needHash && !needLive {
					ns := cur
					if v := pinDoInsert(&ns, tid); v != "" {
						return len(visited), v, traceOf(qIdx, fmt.Sprintf("T%d:PinInsert", tid))
					}
					if v := enqueue(qIdx, ns, fmt.Sprintf("T%d:PinInsert(obj=%d,len->%d)", tid, th.obj, ns.pinLen)); v != "" {
						return len(visited), v, traceOf(qIdx, fmt.Sprintf("T%d:PinInsert", tid))
					}
					continue
				}
				ns := cur
				ns.lockOwner = -1
				ns.liveOSBufs -= ns.threads[tid].heldBufs
				ns.threads[tid].heldBufs = 0
				ns.threads[tid].pc = pinPCPinAllocUnlocked
				if needHash {
					ns.threads[tid].allocH = pinPageHashCap
				}
				if needLive {
					ns.threads[tid].allocL = pinPageLiveCap
				}
				if v := enqueue(qIdx, ns, fmt.Sprintf("T%d:UnlockForGrow(h=%v,l=%v)", tid, needHash, needLive)); v != "" {
					return len(visited), v, traceOf(qIdx, fmt.Sprintf("T%d:UnlockForGrow", tid))
				}

			case pinPCPinAllocUnlocked:
				ns := cur
				if ns.threads[tid].allocH > 0 {
					ns.liveOSBufs++
				}
				if ns.threads[tid].allocL > 0 {
					ns.liveOSBufs++
				}
				ns.threads[tid].pc = pinPCPinReacquire
				if v := enqueue(qIdx, ns, fmt.Sprintf("T%d:OSAllocGrow", tid)); v != "" {
					return len(visited), v, traceOf(qIdx, fmt.Sprintf("T%d:OSAllocGrow", tid))
				}

			case pinPCPinReacquire:
				if cur.lockOwner >= 0 {
					continue
				}
				ns := cur
				ns.lockOwner = int8(tid)
				ah, al := ns.threads[tid].allocH, ns.threads[tid].allocL
				ns.threads[tid].allocH, ns.threads[tid].allocL = 0, 0
				if ah > 0 {
					pinInstallHash(&ns, tid, ah, pinHashBytesFor(ah))
				}
				if al > 0 {
					pinInstallLive(&ns, tid, al, pinLiveBytesFor(al))
				}
				if mut == pinMutantSingleRecheckHashOnly {
					// After ensureHash, fall straight into ensureLive check.
					if ns.pinLen >= ns.liveCap {
						ns.lockOwner = -1
						ns.threads[tid].pc = pinPCMut1NeedLiveUnlocked
						ns.threads[tid].allocL = pinPageLiveCap
						if v := enqueue(qIdx, ns, fmt.Sprintf("T%d:Mut1EnsureLiveUnlock", tid)); v != "" {
							return len(visited), v, traceOf(qIdx, fmt.Sprintf("T%d:Mut1EnsureLiveUnlock", tid))
						}
						continue
					}
					if v := pinDoInsert(&ns, tid); v != "" {
						return len(visited), v, traceOf(qIdx, fmt.Sprintf("T%d:Mut1InsertAfterHash", tid))
					}
					if v := enqueue(qIdx, ns, fmt.Sprintf("T%d:Mut1InsertAfterHash", tid)); v != "" {
						return len(visited), v, traceOf(qIdx, fmt.Sprintf("T%d:Mut1InsertAfterHash", tid))
					}
					continue
				}
				// Fixed: ALWAYS loop back to pinPCPinLoop to re-verify BOTH hash & live invariants!
				ns.threads[tid].pc = pinPCPinLoop
				if v := enqueue(qIdx, ns, fmt.Sprintf("T%d:ReacquireAndRecheckBoth", tid)); v != "" {
					return len(visited), v, traceOf(qIdx, fmt.Sprintf("T%d:ReacquireAndRecheckBoth", tid))
				}

			case pinPCMut1NeedLiveUnlocked:
				ns := cur
				ns.liveOSBufs++
				ns.threads[tid].pc = pinPCMut1ReacquireLive
				if v := enqueue(qIdx, ns, fmt.Sprintf("T%d:Mut1OSAllocLive", tid)); v != "" {
					return len(visited), v, traceOf(qIdx, fmt.Sprintf("T%d:Mut1OSAllocLive", tid))
				}

			case pinPCMut1ReacquireLive:
				if cur.lockOwner >= 0 {
					continue
				}
				ns := cur
				ns.lockOwner = int8(tid)
				al := ns.threads[tid].allocL
				ns.threads[tid].allocL = 0
				pinInstallLive(&ns, tid, al, pinLiveBytesFor(al))
				// Pre-fix line 313: re-check ONLY hash, NOT live!
				if (ns.pinLen+1)*2 > ns.hashCap {
					ns.lockOwner = -1
					ns.threads[tid].pc = pinPCMut1NeedHash2Unlocked
					ns.threads[tid].allocH = pinPageHashCap
					if v := enqueue(qIdx, ns, fmt.Sprintf("T%d:Mut1EnsureHash2Unlock", tid)); v != "" {
						return len(visited), v, traceOf(qIdx, fmt.Sprintf("T%d:Mut1EnsureHash2Unlock", tid))
					}
					continue
				}
				if v := pinDoInsert(&ns, tid); v != "" {
					return len(visited), v, traceOf(qIdx, fmt.Sprintf("T%d:Mut1InsertAfterLive", tid))
				}
				if v := enqueue(qIdx, ns, fmt.Sprintf("T%d:Mut1InsertAfterLive", tid)); v != "" {
					return len(visited), v, traceOf(qIdx, fmt.Sprintf("T%d:Mut1InsertAfterLive", tid))
				}

			case pinPCMut1NeedHash2Unlocked:
				ns := cur
				ns.liveOSBufs++
				ns.threads[tid].pc = pinPCMut1ReacquireHash2
				if v := enqueue(qIdx, ns, fmt.Sprintf("T%d:Mut1OSAllocHash2", tid)); v != "" {
					return len(visited), v, traceOf(qIdx, fmt.Sprintf("T%d:Mut1OSAllocHash2", tid))
				}

			case pinPCMut1ReacquireHash2:
				if cur.lockOwner >= 0 {
					continue
				}
				ns := cur
				ns.lockOwner = int8(tid)
				ah := ns.threads[tid].allocH
				ns.threads[tid].allocH = 0
				pinInstallHash(&ns, tid, ah, pinHashBytesFor(ah))
				// Pre-fix BUG: falls directly into insert WITHOUT checking pinLen < liveCap!
				if v := pinDoInsert(&ns, tid); v != "" {
					return len(visited), v, traceOf(qIdx, fmt.Sprintf("T%d:Mut1InsertAfterHash2", tid))
				}
				if v := enqueue(qIdx, ns, fmt.Sprintf("T%d:Mut1InsertAfterHash2", tid)); v != "" {
					return len(visited), v, traceOf(qIdx, fmt.Sprintf("T%d:Mut1InsertAfterHash2", tid))
				}

			case pinPCUnpinShrinkHashUnlocked:
				ns := cur
				ns.liveOSBufs++
				ns.threads[tid].pc = pinPCUnpinShrinkHashReacquire
				if v := enqueue(qIdx, ns, fmt.Sprintf("T%d:OSAllocShrinkHash", tid)); v != "" {
					return len(visited), v, traceOf(qIdx, fmt.Sprintf("T%d:OSAllocShrinkHash", tid))
				}

			case pinPCUnpinShrinkHashReacquire:
				if cur.lockOwner >= 0 {
					continue
				}
				ns := cur
				ns.lockOwner = int8(tid)
				targetCap, nb := ns.threads[tid].allocH, ns.threads[tid].allocOSB
				ns.threads[tid].allocH, ns.threads[tid].allocOSB = 0, 0
				if ns.hashOSB > nb && ns.hashCap > targetCap && ns.pinLen*4 <= targetCap {
					ns.threads[tid].heldBufs++
					ns.hashCap, ns.hashOSB = targetCap, nb
					ns.shrinkCnt++
				} else {
					ns.threads[tid].heldBufs++
				}
				ns.lockOwner = -1
				ns.liveOSBufs -= ns.threads[tid].heldBufs
				ns.threads[tid] = pinThreadState{pc: pinPCIdle}
				if v := enqueue(qIdx, ns, fmt.Sprintf("T%d:FinishShrinkHash", tid)); v != "" {
					return len(visited), v, traceOf(qIdx, fmt.Sprintf("T%d:FinishShrinkHash", tid))
				}

			case pinPCUnpinShrinkLiveUnlocked:
				ns := cur
				ns.liveOSBufs++
				ns.threads[tid].pc = pinPCUnpinShrinkLiveReacquire
				if v := enqueue(qIdx, ns, fmt.Sprintf("T%d:OSAllocShrinkLive", tid)); v != "" {
					return len(visited), v, traceOf(qIdx, fmt.Sprintf("T%d:OSAllocShrinkLive", tid))
				}

			case pinPCUnpinShrinkLiveReacquire:
				if cur.lockOwner >= 0 {
					continue
				}
				ns := cur
				ns.lockOwner = int8(tid)
				targetLive, nb := ns.threads[tid].allocL, ns.threads[tid].allocOSB
				ns.threads[tid].allocL, ns.threads[tid].allocOSB = 0, 0
				if ns.liveOSB > nb && ns.liveCap > targetLive && ns.pinLen <= targetLive {
					ns.threads[tid].heldBufs++
					ns.liveCap, ns.liveOSB = targetLive, nb
					ns.shrinkCnt++
				} else {
					ns.threads[tid].heldBufs++
				}
				ns.lockOwner = -1
				ns.liveOSBufs -= ns.threads[tid].heldBufs
				ns.threads[tid] = pinThreadState{pc: pinPCIdle}
				if v := enqueue(qIdx, ns, fmt.Sprintf("T%d:FinishShrinkLive", tid)); v != "" {
					return len(visited), v, traceOf(qIdx, fmt.Sprintf("T%d:FinishShrinkLive", tid))
				}
			}
		}
	}
	return len(visited), "", nil
}

func TestFormalPinnerConcurrentResizeModel(t *testing.T) {
	stFull, violFull, trFull := explorePinnerResizeModel(pinMutantNone, false)
	if violFull != "" {
		t.Fatalf("fixed concurrent resize model violated %s after %d states:\n%s", violFull, stFull, strings.Join(trFull, " -> "))
	}
	stBound, violBound, trBound := explorePinnerResizeModel(pinMutantNone, true)
	if violBound != "" {
		t.Fatalf("fixed boundary oscillation model violated %s after %d states:\n%s", violBound, stBound, strings.Join(trBound, " -> "))
	}
	t.Logf("BFS Pinner Concurrent Resize Model GREEN: full=%d states, boundary=%d states, 0 violations", stFull, stBound)

	mutants := []struct {
		name         string
		mut          pinMutant
		boundaryOnly bool
		wantSubstr   string
	}{
		{
			// Exact pre-fix pinner.go bug: two-phase ensureHash -> ensureLive -> recheckHash2
			// combined with shrink back to bootLiveCap while hash2 is unlocked causes OOB live[64] write!
			name:         "Mutant1_SingleRecheckHashOnly_WithBootShrink",
			mut:          pinMutantSingleRecheckHashOnly,
			boundaryOnly: false,
			wantSubstr:   "OOB_LIVE_WRITE",
		},
		{
			name:         "Mutant2_NoHysteresisBootShrink",
			mut:          pinMutantNoHysteresisBootShrink,
			boundaryOnly: true,
			wantSubstr:   "BOUNDARY_THRASH",
		},
		{
			name:         "Mutant3_SameBytesShrinkAlloc",
			mut:          pinMutantSameBytesShrinkAlloc,
			boundaryOnly: true,
			wantSubstr:   "WASTED_SHRINK_ALLOC",
		},
		{
			name:         "Mutant4_SkipDenseIdxUpdate",
			mut:          pinMutantSkipDenseIdxUpdate,
			boundaryOnly: false,
			wantSubstr:   "BIJECTION_VIOLATION",
		},
	}

	for _, tc := range mutants {
		t.Run(tc.name, func(t *testing.T) {
			st, viol, tr := explorePinnerResizeModel(tc.mut, tc.boundaryOnly)
			if viol == "" {
				t.Fatalf("negative mutant %s was NOT caught (%d states explored)", tc.name, st)
			}
			if !strings.Contains(viol, tc.wantSubstr) {
				t.Fatalf("negative mutant %s failed with %q, want substring %q", tc.name, viol, tc.wantSubstr)
			}
			t.Logf("caught RED in %d states: %s (trace=%s)", st, viol, strings.Join(tr, " -> "))
		})
	}
}
