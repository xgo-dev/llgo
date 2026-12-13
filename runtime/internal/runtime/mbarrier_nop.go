//go:build !hybridgc || !(darwin || linux) || !(amd64 || arm64) || baremetal || nogc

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
	"github.com/xgo-dev/llgo/runtime/abi"
	"unsafe"

	c "github.com/xgo-dev/llgo/runtime/internal/clite"
)

const channelHybridBarrier = false

func memmoveWithBarrier(dst, src unsafe.Pointer, size uintptr) {
	c.Memmove(dst, src, size)
}

func memclrWithBarrier(dst unsafe.Pointer, size uintptr) {
	c.Memset(dst, 0, size)
}

func memclrHasPointersImpl(ptr unsafe.Pointer, n uintptr) {
	MemclrNoHeapPointers(ptr, n)
}

func recoverWriteBarrierCrit() {}

func copyToFresh(dst, src unsafe.Pointer, size uintptr) {
	c.Memmove(dst, src, size)
}

func writeTyped(_ *abi.Type, dst, src unsafe.Pointer, size uintptr) {
	if src != nil {
		c.Memmove(dst, src, size)
	} else {
		c.Memset(dst, 0, size)
	}
}
