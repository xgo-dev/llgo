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
	"github.com/xgo-dev/llgo/runtime/abi"
	"unsafe"

	"github.com/xgo-dev/llgo/runtime/internal/clite/hybridgc"
)

const channelHybridBarrier = true

func memmoveWithBarrier(dst, src unsafe.Pointer, size uintptr) {
	hybridgc.MemmovePtr(dst, src, size)
}

func memclrWithBarrier(dst unsafe.Pointer, size uintptr) {
	hybridgc.MemclrPtr(dst, size)
}

func memclrHasPointersImpl(ptr unsafe.Pointer, n uintptr) {
	if ptr == nil || n == 0 {
		return
	}
	hybridgc.MemclrPtr(ptr, n)
}

func recoverWriteBarrierCrit() {
	hybridgc.RecoverFaultCrit()
}

func copyToFresh(dst, src unsafe.Pointer, size uintptr) {
	hybridgc.CopyToFresh(dst, src, size)
}

func writeTyped(typ *abi.Type, dst, src unsafe.Pointer, size uintptr) {
	mask := typ.GCData
	if typ.Kind_&abi.KindGCProg != 0 || typ.TFlag&abi.TFlagGCMaskOnDemand != 0 {
		mask = nil // Scan the pointer prefix when the bitmap is not materialized.
	}
	hybridgc.WriteTyped(dst, src, size, typ.Size_, typ.PtrBytes, mask)
}
