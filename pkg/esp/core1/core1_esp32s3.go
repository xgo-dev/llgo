//go:build llgo && baremetal && esp32s3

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

// core1Runner is the runner's idle loop: it runs a posted job when one is
// waiting and otherwise parks core 1 in WFI until the poster's IPI wakes it.
var core1Runner = runner{
	slot:      jobSlot,
	disable:   cIntrOff,
	clearWake: cClearWake,
	enable:    cIntrOn,
	wait:      cWFI,
}

// Run hands fn to HP core 1 and blocks until it returns. It reports false
// when core 1 cannot be brought up, another job is still in flight, or the
// wait bound expires. A wait timeout leaves the job running and the slot busy.
//
// What a core-1 job may and may not do:
//   - It may compute (floating point included), read and write Go memory, and
//     call C functions that do not block in Go.
//   - It must not allocate or trigger the collector: the runtime is
//     single-hart, so the allocator, the collector and the scheduler state
//     belong to core 0 (the old branch's heap-ownership handoff landed with
//     runtime.Core1Worker, which this tree does not have yet).
//   - It must not enter the goroutine scheduler: no go statements,
//     runtime.Gosched, channel or semaphore waits, time.Sleep or
//     runtime.Goexit.
//   - It must not panic or recover.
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
// touch the console). See Run for what the job itself may do.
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
