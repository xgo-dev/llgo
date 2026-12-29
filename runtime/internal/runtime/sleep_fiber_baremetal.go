//go:build llgo && baremetal && llgo.baremetal.fiber && !nogc

/*
 * Copyright (c) 2026 The XGo Authors (xgo.dev). All rights reserved.
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

package runtime

// Scheduler sleeper list for time.Sleep on the fiber-scheduler baremetal
// targets. Sleep records the goroutine with a cycle-domain
// deadline on its own stack (parked stacks are collector roots through the
// StackRootsHook), parks, and the scheduler loop wakes expired sleepers
// whenever it picks work. Deadlines live in the clock file's tick domain -
// the same counter BaremetalNanoTime converts, at its calibrated rate - and
// compare wrap-safely: int32(deadline-now) <= 0 reads as "due", exact for
// deadlines up
// to half a wrap window (maxSleepCycles) late. Each duration saturates at
// maxSleepCycles, but the comparison never relies on pairwise deadline
// spread — a sleeper that sat expired through a scheduler stall can share
// the list with a deadline still far ahead — so waking scans the whole
// list and reclaims every due node. Lateness beyond half a window is only
// reachable when no clock read runs anywhere for that long; it aliases
// into the future once and self-heals after a further full wrap.

// One parked Sleep. Records live on the sleeping goroutine's own frame.
type baremetalSleeper struct {
	gp       *g
	deadline uint32
	next     *baremetalSleeper
}

// Deadlines ordered by wrap-safe comparison; the earliest one heads the
// list. Single hart: the running G inserts, the bootstrap scheduler context
// removes — the two never interleave.
var baremetalSleepers *baremetalSleeper

// maxSleepCycles caps one Sleep at half a 32-bit wrap window: a deadline
// further out would alias an already-due one under the int32 comparison.
const maxSleepCycles = 1<<31 - 1

// BaremetalSleep parks the current G for at least ns. A duration beyond
// half a wrap window cannot be expressed in the 32-bit deadline domain, so
// it is slept in segments of at most maxSleepNsAt each - one segment per
// wrap-safe deadline - and the request is never truncated. The final
// stretch is a scheduler busy-poll: the single hart has no timer interrupt
// to sleep on, so RunMain spins between deadline checks. With other
// goroutines runnable they interleave normally; a lone sleeping G genuinely
// burns cycles until its deadline.
func BaremetalSleep(ns int64) {
	for ns > 0 {
		step := ns
		if lim := maxSleepNsAt(baremetalClockRate()); step > lim {
			step = lim
		}
		baremetalSleepSegment(step)
		ns -= step
	}
}

// baremetalSleepSegment parks the current G for one deadline-sized
// stretch (ns <= maxSleepNsAt at the clock's rate).
func baremetalSleepSegment(ns int64) {
	s := sleepNodeGet()
	if s == nil {
		// Pool exhausted: busy-wait out the deadline instead of allocating
		// (same burn profile as the scheduler's own baremetalSleepWait).
		deadline := baremetalSleepDeadline(ns)
		for int32(deadline-baremetalRawCycle()) > 0 {
		}
		return
	}
	s.gp = getg()
	s.deadline = baremetalSleepDeadline(ns)
	baremetalInsertSleeper(s)
	gopark()
	// Resumed by baremetalWakeSleepers, which has already unlinked the
	// expired record and recycled it; the local copy is dead from here on.
}

// sleepNodes: a fixed record pool. BaremetalSleep must not allocate - the
// linked record escapes into the global list, so a frame-local one
// heap-allocates on every Sleep, and a Sleep from a parked library fiber
// (the BT OSAL bridges) then allocates inside the collector's world-stop
// windows and tears heap metadata. Insert and unlink never interleave on
// this single-hart scheduler, so a plain free list is safe.
const sleepNodeCount = 16

var (
	sleepNodes    [sleepNodeCount]baremetalSleeper
	sleepNodeFree *baremetalSleeper
	sleepNodeNew  int = sleepNodeCount // unlinked nodes, taken from the tail
)

func sleepNodeGet() *baremetalSleeper {
	if sleepNodeFree != nil {
		n := sleepNodeFree
		sleepNodeFree = n.next
		n.next = nil
		return n
	}
	if sleepNodeNew > 0 {
		sleepNodeNew--
		return &sleepNodes[sleepNodeNew]
	}
	return nil
}

func sleepNodePut(s *baremetalSleeper) {
	s.gp = nil
	s.next = sleepNodeFree
	sleepNodeFree = s
}

// baremetalSleepDeadline converts ns into a tick-domain deadline at the
// clock's calibrated rate, saturating at maxSleepCycles (half a 32-bit wrap
// window - ~8.9 s at a 240 MHz cycle CSR, ~134 s at a 16 MHz SYSTIMER).
func baremetalSleepDeadline(ns int64) uint32 {
	rate := baremetalClockRate()
	if ns > maxSleepNsAt(rate) {
		ns = maxSleepNsAt(rate)
	}
	// ticks = ns * rate / 1000, the inverse of BaremetalNanoTime's
	// ticks * 1000 / rate. The product fits: ns is at most
	// maxSleepNsAt(rate), defined so this conversion saturates exactly at
	// maxSleepCycles.
	return baremetalRawCycle() + uint32(uint64(ns)*rate/1000)
}

// maxSleepNsAt expresses maxSleepCycles in nanoseconds at the given tick
// rate - the inverse of the nanotime conversion ticks*1000/rate.
func maxSleepNsAt(rate uint64) int64 {
	return int64(maxSleepCycles) * 1000 / int64(rate)
}

// baremetalInsertSleeper links s into the deadline-ordered list. The order
// has no readers: baremetalSleepWait is a plain spin that never inspects
// the head, and waking scans the whole list instead of trusting pairwise
// deadline spread (see baremetalWakeSleepers). The ordered insert is kept
// because it costs one comparison loop and leaves the earliest deadline at
// the head for a future min-deadline wait.
func baremetalInsertSleeper(s *baremetalSleeper) {
	var prev *baremetalSleeper
	for cur := baremetalSleepers; cur != nil && int32(s.deadline-cur.deadline) > 0; cur = cur.next {
		prev = cur
	}
	if prev == nil {
		s.next = baremetalSleepers
		baremetalSleepers = s
		return
	}
	s.next = prev.next
	prev.next = s
}

// baremetalWakeSleepers unlinks and readies every due sleeper, reporting
// whether it woke any. The scan covers the whole list because the int32 due
// comparison only bounds how late a deadline can read as such, not how far
// two deadlines on the list may have drifted apart while the scheduler was
// busy elsewhere; a nil list answers without touching the CSR so targets
// whose clock never runs still schedule normally. The raw reading also
// feeds the 64-bit extension, keeping it fresh across long sleeps.
func baremetalWakeSleepers() bool {
	if baremetalSleepers == nil {
		return false
	}
	now := baremetalRawCycle()
	baremetalExtend(now)
	woken := false
	var prev *baremetalSleeper
	for s := baremetalSleepers; s != nil; {
		next := s.next
		if int32(s.deadline-now) <= 0 {
			if prev == nil {
				baremetalSleepers = next
			} else {
				prev.next = next
			}
			s.next = nil
			gp := s.gp
			sleepNodePut(s)
			goready(gp)
			woken = true
		} else {
			prev = s
		}
		s = next
	}
	return woken
}

// baremetalIdleMaxTicks caps one idle park. Sleeper deadlines live in the
// 32-bit wrap-safe tick domain, and every wake recomputes the next deadline,
// so a far timer deadline simply sleeps in capped chunks (~13 s at 40 MHz).
const baremetalIdleMaxTicks = uint64(1) << 29

// baremetalNextIdleTicks returns the ticks from now until the earliest
// pending sleeper or timer deadline (capped at baremetalIdleMaxTicks), or 0
// when something is already due.
func baremetalNextIdleTicks(now uint32) uint32 {
	best := baremetalIdleMaxTicks
	for s := baremetalSleepers; s != nil; s = s.next {
		d := int32(s.deadline - now)
		if d <= 0 {
			return 0
		}
		if uint64(d) < best {
			best = uint64(d)
		}
	}
	if baremetalTimers != nil {
		nowNs := BaremetalNanoTime()
		rate := baremetalClockRate()
		for t := baremetalTimers; t != nil; t = t.next {
			dns := t.when - nowNs
			if dns <= 0 {
				return 0
			}
			if uint64(dns) > baremetalIdleMaxTicks*1000/rate {
				continue // further out than the cap; best stays capped
			}
			tk := uint64(dns) * rate / 1000
			if tk == 0 {
				tk = 1
			}
			if tk < best {
				best = tk
			}
		}
	}
	if best == 0 {
		return 0
	}
	if best > baremetalIdleMaxTicks {
		best = baremetalIdleMaxTicks
	}
	return uint32(best)
}

// baremetalSleepWait holds the scheduler until the earliest sleeper comes
// due or a due timer can be dispatched, reporting whether either happened.
// It returns false with neither sleepers nor timers so the caller keeps its
// deadlock diagnosis — a pending timer counts as live work and must not
// fatal. Where a target backend exists (baremetalIdleSleepEnabled, the
// esp32c3flash SYSTIMER-target wake path), each pass parks the hart in WFI
// until the earliest deadline; elsewhere the wait stays a plain spin.
func baremetalSleepWait() bool {
	for {
		if baremetalWakeSleepers() {
			return true
		}
		if baremetalWakeTimers() {
			return true
		}
		if baremetalSleepers == nil && baremetalTimers == nil {
			return false
		}
		if baremetalIdleSleepEnabled {
			if d := baremetalNextIdleTicks(baremetalRawCycle()); d > 0 {
				baremetalIdleSleep(d)
			}
		}
	}
}
