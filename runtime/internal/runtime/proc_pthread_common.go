//go:build !llgo || !wasm || (wasip1 && llgo.wasi_threads)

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

import "unsafe"

// Native ABIs agree with Go's runtimeContext layout, so do not add the wasm
// allocator padding to every native goroutine.
func runtimeContextAllocSize() uintptr {
	return unsafe.Sizeof(runtimeContext{})
}

// MarkSystemGoroutine excludes a persistent runtime service from the user
// goroutine count, so an idle service cannot suppress the main Goexit check.
func MarkSystemGoroutine() {
	gp := getg()
	if gp.context.platform.systemG {
		return
	}
	gp.context.platform.systemG = true
	releaseGAndCheckDeadlock()
}

// MarkUserGoroutine counts a runtime worker while it calls user code. Such a
// callback can still make progress after the main goroutine calls Goexit.
func MarkUserGoroutine() {
	gp := getg()
	if !gp.context.platform.systemG {
		return
	}
	retainG()
	gp.context.platform.systemG = false
}
