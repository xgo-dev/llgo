//go:build (darwin || linux) && (amd64 || arm64) && !baremetal && !nogc && hybridgc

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

import (
	"unsafe"

	c "github.com/xgo-dev/llgo/runtime/internal/clite"
	"github.com/xgo-dev/llgo/runtime/internal/clite/hybridgc"
	psync "github.com/xgo-dev/llgo/runtime/internal/sync"
)

//go:linkname c_timerCondInit C.llgo_timer_cond_init
func c_timerCondInit(cond *psync.Cond) c.Int

//go:linkname c_timerCondTimedWait C.llgo_timer_cond_timedwait
func c_timerCondTimedWait(cond *psync.Cond, mutex *psync.Mutex, waitNanos int64) c.Int

func initTimerSchedulerCond() {
	if c_timerCondInit(&timerSchedulerCond) != 0 {
		panic("runtime: failed to initialize timer condition variable")
	}
}

type timerTimedWaitArgs struct {
	wait int64
}

func timerCondTimedWaitBlockingFn(raw c.Pointer) c.Pointer {
	args := (*timerTimedWaitArgs)(unsafe.Pointer(raw))
	c_timerCondTimedWait(&timerSchedulerCond, &timerSchedulerMu, args.wait)
	return nil
}

// timerSchedulerTimedWait transitions the timer thread into TH_BLOCKING before
// sleeping in pthread_cond_timedwait so STW pauses neither wait for nor signal it.
func timerSchedulerTimedWait(wait int64) {
	args := timerTimedWaitArgs{wait: wait}
	hybridgc.DoBlocking(timerCondTimedWaitBlockingFn, c.Pointer(&args))
}
