//go:build llgo && baremetal && (esp32s31 || esp32s3)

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

import _ "unsafe" // for go:linkname

// HP core 0 and core 1 each carry their own current-G slot. Core 0's slot
// belongs to the fiber scheduler exactly as on any other baremetal target;
// slot 1 is the worker goroutine that runs Go jobs posted by pkg/esp/core1
// (see Core1Worker in core1_esp32s31.go). Reading the hart id in getg makes
// the same runtime code answer "the G running here" on either core, while
// every piece of scheduler state (runq, G state bookkeeping, sleepers, timers)
// stays a core-0-only singleton.
var currentGByHart = [2]*g{}

//go:linkname hartID C.llgo_core1_hart
func hartID() uint32

func getg() *g {
	if EmbeddedStartupProof {
		RequireEmbeddedStartup()
	}
	hart := hartID()
	if hart >= uint32(len(currentGByHart)) {
		fatal("runtime: getg on a hart without a current-G slot")
	}
	gp := currentGByHart[hart]
	if gp == nil {
		if hart != 0 {
			fatal("runtime: Go code on core 1 without a core-1 goroutine")
		}
		gp = initRuntimeContext(new(runtimeContext), nil, _Grunning)
		currentGByHart[0] = gp
	}
	return gp
}

func setg(gp *g) {
	hart := hartID()
	if hart >= uint32(len(currentGByHart)) {
		fatal("runtime: setg on a hart without a current-G slot")
	}
	currentGByHart[hart] = gp
}

func currentGUsesLifecycle() bool {
	return false
}

// currentGRaw returns the G published on this hart without getg's bootstrap
// allocation. The collector's stack scan and the early panic reporter read it
// directly: they run in contexts where the lazy bootstrap allocation is not
// allowed.
func currentGRaw() *g {
	hart := hartID()
	if hart >= uint32(len(currentGByHart)) {
		return nil
	}
	return currentGByHart[hart]
}
