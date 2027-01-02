//go:build llgo && baremetal && (esp32s3 || esp32s31)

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

import _ "unsafe" // for go:linkname

// The C glue (core1_esp32s3.c / core1_esp32s31.c) holds the core-1 entry,
// its boot sequence, its static stack and the volatile word accessors the
// work-slot protocol is built from.

//go:linkname cBoot C.llgo_core1_boot
func cBoot() int32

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

// jobSlot is the one-in-flight-job handshake. Its words live in this Go
// object: the C accessors only read and write them as volatile words, so the
// compiler cannot hoist the runner's poll loop or reorder the handover.
var jobSlot = newSlot(cLoad32, cStore32, cFence)

// waitSpins bounds how long a poster polls for completion before giving up:
// the belt-and-braces wedge detector the wakenet work slot carried (seconds
// at the target CPU clock). A timeout leaves the job in flight and the slot busy.
const waitSpins = 100_000_000

var core1Up bool

// Ensure brings HP core 1 up, once: it runs the boot sequence that points
// core 1 at the shared entry (stack, PMA window, FPU state, trap vector,
// interrupts) and lets it enter its runner loop, where it parks in WFI until
// a job is posted.
//
// # Runtime integration
//
// The old branch's Ensure first bound a worker goroutine into the runtime
// (runtime.Core1Worker): it published core 1's current G, gave the collector
// its stack bounds and handed the allocator guard the "a job is in flight"
// probe. This tree's bare-metal runtime is single-hart and has none of that,
// so Ensure only boots the hardware. Until the runtime gains the hook, a
// core-1 job must not allocate or enter the scheduler (see Run).
//
// It is idempotent and must be called on core 0.
func Ensure() bool {
	if core1Up {
		return true
	}
	if cBoot() != 0 {
		return false
	}
	core1Up = true
	return true
}

// core1Ensure is the C-callable entry (exported as llgo_core1_ensure) for
// packages whose bring-up runs in C: it is Ensure with a status code.
//
//export llgo_core1_ensure
func core1Ensure() int32 {
	if Ensure() {
		return 0
	}
	return -1
}
