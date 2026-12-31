//go:build llgo && baremetal && esp32s31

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

package core1

import (
	_ "unsafe" // for go:linkname

	"github.com/xgo-dev/llgo/pkg/esp/pm"
)

// LLGoFiles compiles the core-1 entry, its boot sequence, its static stack
// and the volatile word accessors into every binary that imports this package.
const LLGoFiles = "glue/core1_esp32s31.c"

//go:linkname cBoot C.llgo_core1_boot
func cBoot() int32

//go:linkname cStackLo C.llgo_core1_stack_lo
func cStackLo() uintptr

//go:linkname cStackHi C.llgo_core1_stack_hi
func cStackHi() uintptr

//go:linkname cLoad32 C.llgo_core1_load32
func cLoad32(p *uint32) uint32

//go:linkname cStore32 C.llgo_core1_store32
func cStore32(p *uint32, v uint32)

//go:linkname cFence C.llgo_core1_fence
func cFence()

// The cross-core wakeup (IPI) primitives the runner's park path uses.
//
//go:linkname cWake C.llgo_core1_wake
func cWake()

//go:linkname cClearWake C.llgo_core1_clear_wake
func cClearWake()

//go:linkname cIntrOff C.llgo_core1_intr_off
func cIntrOff()

//go:linkname cIntrOn C.llgo_core1_intr_on
func cIntrOn()

//go:linkname cWFI C.llgo_core1_wfi
func cWFI()

// bindWorker binds HP core 1's worker goroutine to the static stack, publishes
// it as that core's current G, and hands the runtime the "a job is in flight"
// probe the heap-ownership guard uses (runtime.Core1Worker).
//
//go:linkname bindWorker github.com/xgo-dev/llgo/runtime/internal/runtime.Core1Worker
func bindWorker(stackLo, stackHi uintptr, busy func() bool) bool

// jobSlot is the one-in-flight-job handshake. Its words live in this Go
// object: the C accessors only read and write them as volatile words, so the
// compiler cannot hoist the runner's poll loop or reorder the handover.
var jobSlot = newSlot(cLoad32, cStore32, cFence)

// core1Runner is the runner's idle loop: it runs a posted job when one is
// waiting and otherwise parks core 1 in WFI until the poster's IPI wakes it.
var core1Runner = runner{
	slot:      jobSlot,
	disable:   cIntrOff,
	clearWake: cClearWake,
	enable:    cIntrOn,
	wait:      cWFI,
}

// waitSpins bounds how long a poster polls for completion before giving up:
// the belt-and-braces wedge detector the wakenet work slot carried (seconds
// at 320 MHz). A timeout leaves the job in flight and the slot busy.
const waitSpins = 100_000_000

var (
	workerBound bool
	core1Up     bool
)

// jobBusy reports whether a posted job is still in flight. The runtime
// consults it from the allocation guard and the collector: while it is true,
// HP core 1 owns the Go heap and core 0 must not allocate.
func jobBusy() bool {
	return !jobSlot.idle()
}

// Ensure brings HP core 1 up, once. It binds the runtime side first (core 1's
// worker goroutine and stack bounds) and then runs the boot sequence that
// points core 1 at the shared entry.
//
// It also registers the work slot as an automatic light-sleep veto: while a
// job is in flight the scheduler's idle park must stay on the WFI path, since
// the job owns the Go heap and the light-sleep clock park changes the clock
// tree it runs on.
//
// It is idempotent and must be called on core 0.
func Ensure() bool {
	if core1Up {
		return true
	}
	if !workerBound {
		if !bindWorker(cStackLo(), cStackHi(), jobBusy) {
			return false
		}
		workerBound = true
		pm.SetLightSleepBusyProbe(jobBusy)
	}
	if cBoot() != 0 {
		return false
	}
	core1Up = true
	return true
}

// Run hands fn to HP core 1 and blocks until it returns. It reports false
// when core 1 cannot be brought up, another job is still in flight, or the
// wait bound expires. A wait timeout leaves the job running: core 1 still
// owns the Go heap and the slot stays busy until the job finishes.
//
// What a core-1 job may and may not do:
//   - It may compute (floating point included), read and write Go memory, and
//     call C functions that do not block in Go.
//   - It may allocate Go heap memory: while a job is in flight HP core 1 owns
//     the Go heap and collection cycles are suppressed. Core 0 must not
//     allocate in the same window - the runtime traps any allocation made on
//     the other hart than the one that owns the heap.
//   - It must not enter the goroutine scheduler: no go statements,
//     runtime.Gosched, channel or semaphore waits, time.Sleep or
//     runtime.Goexit (each traps with the reason).
//   - It must not panic or recover, and must not read the runtime clock
//     (time.Now shares single-hart state with core 0).
//   - Console output from the job is only safe while core 0 is parked in the
//     wait loop (Run); the console has no cross-core lock.
//
// The slot handover orders memory: writes the job makes before it returns are
// visible to core 0 once Run returns (or Idle/Wait reports completion), and
// core 0's writes before the post are visible to the job at entry.
func Run(fn func()) bool {
	return Post(fn) && jobSlot.wait(waitSpins)
}

// Post hands fn to HP core 1 and returns immediately, so core 0 can do other
// work while fn runs. It reports false when core 1 cannot be brought up or a
// job is still in flight. Pair it with Idle or Wait.
//
// While the job is in flight core 0 must not allocate Go memory (and must not
// touch the console): the heap belongs to core 1 for that window. See Run for
// what the job itself may do.
func Post(fn func()) bool {
	if !Ensure() {
		return false
	}
	if !jobSlot.post(fn) {
		return false
	}
	cWake()
	return true
}

// Idle reports whether the job last handed to HP core 1 has finished. It is
// true before any job is posted.
func Idle() bool {
	return jobSlot.idle()
}

// Wait blocks until the posted job has finished, with the same wait bound as
// Run. It returns true when the slot is idle (including when nothing was
// posted) and false when the bound expires.
func Wait() bool {
	return jobSlot.wait(waitSpins)
}

// core1Ensure is the C-callable entry (exported as llgo_core1_ensure) for
// packages whose bring-up runs in C, such as bluedroid's controller start: it
// is Ensure with a status code.
//
//export llgo_core1_ensure
func core1Ensure() int32 {
	if Ensure() {
		return 0
	}
	return -1
}

// llgoCore1Main is the Go runner loop core 1 calls after its entry has set up
// gp, the PMA window, the stack, the FPU state, the trap vector and
// interrupts. It runs forever: one runner step per parked wakeup or posted
// job.
//
//export llgoCore1Main
func core1Loop() {
	for {
		core1Runner.step()
	}
}
