//go:build llgo && baremetal && llgo.baremetal.fiber && !nogc && (esp32s31 || esp32s3)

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

import "github.com/xgo-dev/llgo/runtime/internal/runtime/tinygogc"

// core1Worker is the single goroutine whose code runs on HP core 1 and
// core1Busy reports whether a job is in flight on it. pkg/esp/core1 binds both
// with Core1Worker before releasing core 1 from reset.
//
// Core 1 is not a second scheduler: no runq, no swap, no state transition. The
// Go runtime is single-hart, so the heap has one owner at a time - core 0 while
// no job is in flight, core 1 from the post until the job is acknowledged (see
// core1AllocGuard and tinygogc.CollectBlocked).
var (
	core1Worker *g
	core1Busy   func() bool
)

// Core1Worker prepares the goroutine that executes Go jobs on HP core 1.
//
// stackLo/stackHi delimit the caller's static core-1 stack; the worker's fiber
// context adopts those bounds so the runtime's stack guards judge core-1
// allocations by the real stack. busy reports whether a posted job is in
// flight. It is consulted by the allocation guard and the collector: while a
// job runs, core 1 owns the Go heap (it may allocate, collection cycles are
// suppressed) and core 0 must not allocate.
//
// It must run on core 0, once, before core 1 is released from reset. It
// returns false when a worker is already bound or the arguments are unusable.
func Core1Worker(stackLo, stackHi uintptr, busy func() bool) bool {
	if hartID() != 0 || core1Worker != nil || busy == nil || stackLo == 0 || stackLo >= stackHi {
		return false
	}
	ctx := allocRuntimeContext()
	gp := initG(ctx, nil, _Grunnable)
	gp.atomicstatus = _Grunning
	fc := &ctx.platform.context
	fc.stackLo, fc.stackHi = stackLo, stackHi
	core1Worker = gp
	core1Busy = busy
	currentGByHart[1] = gp
	tinygogc.CollectBlocked = busy
	allocGuardHook = core1AllocGuard
	return true
}

// core1AllocGuard is the allocation hook installed with the worker G. The
// single-hart allocator belongs to exactly one hart at a time: core 0 while
// no job is in flight, core 1 while a job runs. An allocation by the other
// hart stops the program with the reason instead of corrupting the heap.
func core1AllocGuard() {
	busy := core1Busy != nil && core1Busy()
	if hartID() != 0 {
		if !busy {
			fatal("runtime: allocation on core 1 outside a core-1 job")
		}
		return
	}
	if busy {
		fatal("runtime: allocation on core 0 while a core-1 job is in flight")
	}
}

// baremetalRequireCore0 fatals when a scheduler transition is attempted on HP
// core 1. The fiber scheduler owns the run queue, the G state machine and the
// sleeper/timer lists as core-0-only state, so a core-1 job that spawns a
// goroutine, yields, blocks or exits stops here with the reason.
func baremetalRequireCore0(what string) {
	if hartID() != 0 {
		fatal(what)
	}
}
