// Formal Verification (Group 7): Exhaustive explicit-state BFS model for
// the Unified Per-M Lock-Free cframe Pool (per-M cache + central free list +
// cross-M free + idempotent cframeMagicFree guard + M retirement flush).
package coro_test

import (
	"fmt"
	"strings"
	"testing"
)

const (
	cfUnalloc uint8 = iota
	cfLiveM0
	cfLiveM1
	cfCachedM0
	cfCachedM1
	cfCentralFree
)

const (
	cfMagicNone uint8 = iota
	cfMagicPool
	cfMagicFree
)

type poolMutant uint8

const (
	poolMutNone poolMutant = iota
	poolMutSkipRetireFlush
	poolMutNoMagicFreeGuard
)

type poolModelState struct {
	loc          [3]uint8
	magic        [3]uint8
	cacheCnt     [2]uint8
	centralCnt   uint8
	carved       uint8
	inUseCnt     int8 // Mirrors cframeInUseCount (live + all per-M cached).
	m1Retired    bool
	doubleFreed  bool
	dupCacheSlot bool
}

func checkPoolInvariants(st poolModelState) string {
	if st.dupCacheSlot {
		return "double-free corrupted per-M cache with duplicate slot"
	}
	var live, c0, c1, cent uint8
	for i := range 3 {
		switch st.loc[i] {
		case cfUnalloc:
			if i < int(st.carved) {
				return fmt.Sprintf("carved frame %d reverted to unalloc", i)
			}
		case cfLiveM0, cfLiveM1:
			live++
			if st.magic[i] != cfMagicPool {
				return fmt.Sprintf("live frame %d has magic=%d want pool", i, st.magic[i])
			}
		case cfCachedM0:
			c0++
			if st.magic[i] != cfMagicFree {
				return fmt.Sprintf("cached-M0 frame %d has magic=%d want free", i, st.magic[i])
			}
		case cfCachedM1:
			c1++
			if st.magic[i] != cfMagicFree {
				return fmt.Sprintf("cached-M1 frame %d has magic=%d want free", i, st.magic[i])
			}
		case cfCentralFree:
			cent++
			if st.magic[i] != cfMagicFree {
				return fmt.Sprintf("central frame %d has magic=%d want free", i, st.magic[i])
			}
		}
	}
	if c0 != st.cacheCnt[0] || c1 != st.cacheCnt[1] || cent != st.centralCnt {
		return fmt.Sprintf("counter mismatch: c0=%d/%d c1=%d/%d cent=%d/%d",
			c0, st.cacheCnt[0], c1, st.cacheCnt[1], cent, st.centralCnt)
	}
	if live+c0+c1+cent != st.carved {
		return fmt.Sprintf("conservation violated: live=%d c0=%d c1=%d cent=%d carved=%d",
			live, c0, c1, cent, st.carved)
	}
	if int(st.inUseCnt)-int(c0+c1) != int(live) {
		return fmt.Sprintf("rtReadCFrameStats inUse mismatch: inUseCnt=%d cached=%d live=%d",
			st.inUseCnt, c0+c1, live)
	}
	if st.m1Retired && st.cacheCnt[1] != 0 {
		return fmt.Sprintf("retired M1 leaked %d frames in per-M cache", st.cacheCnt[1])
	}
	return ""
}

func exploreUnifiedPoolModel(mut poolMutant) (states int, viol string, trace []string) {
	init := poolModelState{}
	type pinfo struct {
		prev  poolModelState
		label string
		has   bool
	}
	seen := map[poolModelState]pinfo{init: {}}
	queue := []poolModelState{init}
	buildTrace := func(end poolModelState, last string) []string {
		rev := []string{last}
		for cur := end; seen[cur].has; cur = seen[cur].prev {
			rev = append(rev, seen[cur].label)
		}
		for i, j := 0, len(rev)-1; i < j; i, j = i+1, j-1 {
			rev[i], rev[j] = rev[j], rev[i]
		}
		return rev
	}
	enqueue := func(cur, nxt poolModelState, label string) bool {
		if v := checkPoolInvariants(nxt); v != "" {
			viol, trace = v, buildTrace(cur, label)
			return false
		}
		if _, ok := seen[nxt]; !ok {
			seen[nxt] = pinfo{prev: cur, label: label, has: true}
			queue = append(queue, nxt)
		}
		return true
	}

	for head := 0; head < len(queue) && viol == ""; head++ {
		cur := queue[head]
		states++
		// Per-M allocate (cache hit -> central refill -> slab carve).
		for m := range 2 {
			if m == 1 && cur.m1Retired {
				continue
			}
			liveTag, cacheTag := cfLiveM0, cfCachedM0
			if m == 1 {
				liveTag, cacheTag = cfLiveM1, cfCachedM1
			}
			popped := -1
			for i := range 3 {
				if cur.loc[i] == cacheTag {
					popped = i
					break
				}
			}
			if popped >= 0 {
				nxt := cur
				nxt.loc[popped], nxt.magic[popped] = liveTag, cfMagicPool
				nxt.cacheCnt[m]--
				if !enqueue(cur, nxt, fmt.Sprintf("M%d:alloc_cache(f%d)", m, popped)) {
					return
				}
				continue
			}
			centIdx := -1
			for i := range 3 {
				if cur.loc[i] == cfCentralFree {
					centIdx = i
					break
				}
			}
			if centIdx >= 0 {
				nxt := cur
				nxt.loc[centIdx], nxt.magic[centIdx] = liveTag, cfMagicPool
				nxt.centralCnt--
				nxt.inUseCnt++
				for j := centIdx + 1; j < 3; j++ {
					if nxt.loc[j] == cfCentralFree && nxt.cacheCnt[m] < 1 {
						nxt.loc[j] = cacheTag
						nxt.centralCnt--
						nxt.cacheCnt[m]++
						nxt.inUseCnt++
						break
					}
				}
				if !enqueue(cur, nxt, fmt.Sprintf("M%d:alloc_central(f%d)", m, centIdx)) {
					return
				}
				continue
			}
			if cur.carved < 3 {
				id := int(cur.carved)
				nxt := cur
				nxt.loc[id], nxt.magic[id] = liveTag, cfMagicPool
				nxt.carved++
				nxt.inUseCnt++
				if !enqueue(cur, nxt, fmt.Sprintf("M%d:alloc_carve(f%d)", m, id)) {
					return
				}
			}
		}
		// Per-M free (including cross-M free).
		for m := range 2 {
			if m == 1 && cur.m1Retired {
				continue
			}
			cacheTag := cfCachedM0
			if m == 1 {
				cacheTag = cfCachedM1
			}
			for id := range 3 {
				if cur.loc[id] != cfLiveM0 && cur.loc[id] != cfLiveM1 {
					continue
				}
				nxt := cur
				nxt.magic[id], nxt.loc[id] = cfMagicFree, cacheTag
				nxt.cacheCnt[m]++
				if nxt.cacheCnt[m] >= 2 {
					for s := range 3 {
						if nxt.loc[s] == cacheTag {
							nxt.loc[s] = cfCentralFree
							nxt.cacheCnt[m]--
							nxt.centralCnt++
							nxt.inUseCnt--
							break
						}
					}
				}
				if !enqueue(cur, nxt, fmt.Sprintf("M%d:free(f%d)", m, id)) {
					return
				}
			}
		}
		// Idempotent double-free attempt.
		if !cur.doubleFreed {
			for id := range 3 {
				if cur.loc[id] == cfCachedM0 || cur.loc[id] == cfCentralFree {
					nxt := cur
					nxt.doubleFreed = true
					if mut == poolMutNoMagicFreeGuard {
						nxt.cacheCnt[0]++
						nxt.dupCacheSlot = true
					}
					if !enqueue(cur, nxt, fmt.Sprintf("M0:double_free(f%d)", id)) {
						return
					}
					break
				}
			}
		}
		// M1 retirement flush.
		if !cur.m1Retired && cur.loc[0] != cfLiveM1 && cur.loc[1] != cfLiveM1 && cur.loc[2] != cfLiveM1 {
			nxt := cur
			nxt.m1Retired = true
			if mut != poolMutSkipRetireFlush {
				for i := range 3 {
					if nxt.loc[i] == cfCachedM1 {
						nxt.loc[i] = cfCentralFree
						nxt.cacheCnt[1]--
						nxt.centralCnt++
						nxt.inUseCnt--
					}
				}
			}
			if !enqueue(cur, nxt, "M1:retire_flush") {
				return
			}
		}
	}
	return states, viol, trace
}

func TestFormalModelGroup7_UnifiedCFramePool(t *testing.T) {
	states, viol, trace := exploreUnifiedPoolModel(poolMutNone)
	if viol != "" {
		t.Fatalf("UnifiedCFramePool violated after %d states: %s\ntrace: %s",
			states, viol, strings.Join(trace, " -> "))
	}
	t.Logf("UnifiedCFramePool: %d reachable states verified GREEN", states)
	for _, tc := range []struct {
		name string
		mut  poolMutant
	}{
		{"poolMutSkipRetireFlush", poolMutSkipRetireFlush},
		{"poolMutNoMagicFreeGuard", poolMutNoMagicFreeGuard},
	} {
		if _, v, tr := exploreUnifiedPoolModel(tc.mut); v == "" {
			t.Fatalf("negative mutant %s unexpectedly passed!", tc.name)
		} else {
			t.Logf("Negative mutant %s caught RED: %s (trace: %s)", tc.name, v, strings.Join(tr, " -> "))
		}
	}
}
