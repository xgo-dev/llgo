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
	return Post(fn) && rawWait(waitSpins)
}

// rawPost/rawWait/rawIdle use direct C accessors instead of slot's injected
// func values. Calling a func value writes gTLS.closureCtx, which is a single
// global shared by both harts; a core-0 poll loop doing that would clobber
// the closure context core 1 needs while it runs the posted closure.
func rawPost(fn func()) bool {
	if fn == nil {
		return false
	}
	seq := cLoad32(&jobSlot.seq)
	if seq != cLoad32(&jobSlot.done) {
		return false
	}
	jobSlot.job = fn
	cFence()
	cStore32(&jobSlot.seq, seq+1)
	return true
}

func rawIdle() bool {
	return cLoad32(&jobSlot.seq) == cLoad32(&jobSlot.done)
}

func rawWait(spins uint32) bool {
	for {
		if rawIdle() {
			cFence()
			return true
		}
		if spins == 0 {
			return false
		}
		spins--
	}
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
	if !rawPost(fn) {
		return false
	}
	cWake()
	return true
}

// Idle reports whether the job last handed to HP core 1 has finished. It is
// true before any job is posted.
func Idle() bool {
	return rawIdle()
}

// Wait blocks until the posted job has finished, with the same wait bound as
// Run. It returns true when the slot is idle (including when nothing was
// posted) and false when the bound expires.
func Wait() bool {
	return rawWait(waitSpins)
}

// llgoCore1Pending and llgoCore1RunOnce are the only Go entries the C core-1
// loop calls.  The loop itself parks in C (WFI) so core 1 does not leave a
// compiler-emitted Go shadow frame in the shared gTLS.gcFrame chain while it
// is idle.  llgoCore1Pending is a leaf with no live pointers; llgoCore1RunOnce
// runs a posted job and returns before the next idle park.
//
//export llgoCore1Pending
func core1Pending() int32 {
	if rawIdle() {
		return 0
	}
	return 1
}

//export llgoCore1RunOnce
func core1RunOnce() {
	done := cLoad32(&jobSlot.done)
	if cLoad32(&jobSlot.seq) == done {
		return
	}
	cFence()
	fn := jobSlot.job
	if fn != nil {
		fn()
	}
}

// llgoCore1Ack advances done after llgoCore1RunOnce has returned and its Go
// shadow frame has been popped.  The C loop calls it only after the job frame
// is gone, so core 0 cannot observe completion while core 1 still has a frame
// on the shared TLS chain.
//
//export llgoCore1Ack
func core1Ack() {
	cFence()
	done := cLoad32(&jobSlot.done)
	cStore32(&jobSlot.done, done+1)
}
