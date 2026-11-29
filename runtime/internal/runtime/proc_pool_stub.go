//go:build !llgo || wasm || baremetal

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

type mPoolSlot struct{}

func mPoolEnabled() bool { return false }

func MPoolIdleForTesting() int { return 0 }

func markTouchedLocal() {}

func MarkTouchedLocal() {}

func mPoolStart(fn goroutineFunc, arg unsafe.Pointer, stackSize uintptr, callergp *g) bool {
	return false
}

func mPoolPark(ctx *runtimeContext) bool { return false }

func mPoolScrubStack() {}

func ScrubStack() {}

func mPoolDestroySlot(slot *mPoolSlot) {}
