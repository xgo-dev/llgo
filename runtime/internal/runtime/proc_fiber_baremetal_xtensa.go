//go:build llgo && baremetal && llgo.baremetal.fiber && !nogc && xtensa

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

// Xtensa windowed-ABI fiber frame geometry shared with _wrap/context_xtensa.c.
//
// A suspended fiber's context points into a 32-byte frame laid out like the
// frame llgoFiberSwap's entry instruction allocates. llgoFiberSwap resumes a
// fiber by loading a0 from [sp] and executing retw.n; the window-underflow
// exception then reloads a0-a3 from [sp-16..sp-4], so a fresh fiber's frame
// looks like a call4 return into llgoFiberStartTask with arg in a2 and the
// Go entry point in a3:
//
//	frame+0:  a0 (bottommost; unused by the entry stub)
//	frame+4:  a1 (startTask's stack pointer = frame+32)
//	frame+8:  a2 (entry argument)
//	frame+12: a3 (entry function pointer)
//	frame+16: locals[0] = encoded return address of llgoFiberStartTask
//	          (this is where ctx.sp points)
const (
	fiberFrameSize = 32
	// fiberStackGuardMargin covers what one llgoFiberSwap needs below the
	// outgoing sp: the 32-byte swap frame, the 15-level call4 window spill
	// (15 * 16 = 240 bytes), the 16-byte ABI spill area and the 4-byte floor
	// canary word. Rounded up for headroom; mirrored by
	// llgoFiberGuardMargin in _wrap/context_xtensa.c.
	fiberStackGuardMargin = 304
	// fiberMinStackSize covers the guard margin, the initial 32-byte frame
	// and the 15-byte alignment round-down, with room for the entry stub.
	fiberMinStackSize = 512
)

//go:linkname fiberStartAddr C.llgoFiberStartAddr
func fiberStartAddr() uintptr

// initBaremetalFiber allocates gp's fiber stack and builds the initial
// windowed-ABI frame consumed by llgoFiberSwap's retw.n.
func initBaremetalFiber(gp *g, entry unsafe.Pointer, arg unsafe.Pointer, stackSize uintptr) bool {
	if stackSize == 0 {
		stackSize = defaultBaremetalGoroutineStack
	}
	if stackSize < fiberMinStackSize {
		stackSize = fiberMinStackSize
	}
	stack := allocFiberStack(stackSize)
	if stack == nil {
		return false
	}
	ctx := &gp.context.platform.context
	ctx.stackLo = uintptr(unsafe.Pointer(stack))
	top := (ctx.stackLo + stackSize) &^ 15
	ctx.stackHi = top
	*(*uintptr)(stack) = fiberStackCanary
	frame := unsafe.Pointer(top - fiberFrameSize)
	*(*uintptr)(frame) = 0
	*(*uintptr)(unsafe.Add(frame, 4)) = top
	*(*uintptr)(unsafe.Add(frame, 8)) = uintptr(arg)
	*(*uintptr)(unsafe.Add(frame, 12)) = uintptr(entry)
	*(*uintptr)(unsafe.Add(frame, 16)) = fiberStartAddr()
	ctx.sp = uintptr(frame) + 16
	return true
}
