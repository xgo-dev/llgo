//go:build llgo && baremetal && llgo.baremetal.fiber && !nogc && tinygo.riscv32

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

// RV32 fiber swap-frame geometry shared with _wrap/context_riscv32.c. The
// frame keeps ra plus all twelve RV32I callee-saved integer registers
// (s0-s11), the a0 argument slot, and the RV32F callee-saved float state
// (fs0-fs11 plus fcsr) on hard-float builds. It preserves the psABI 16-byte
// stack alignment.
const (
	fiberFrameSize   = 112
	fiberFrameRAOff  = 0
	fiberFrameArgOff = 52
)

// fiberStackGuardMargin mirrors llgoFiberGuardMargin in
// _wrap/context_riscv32.c: the swap frame (112) plus the canary word (4).
const fiberStackGuardMargin = fiberFrameSize + 4

// fiberMinStackSize floors explicit stack sizes so the swap guard's math
// always holds: the guard margin (116) plus the initial swap frame (112)
// must fit above the floor even after the 16-byte alignment round-down of
// the top shaves up to 15 bytes (116+112+15 = 243), with a little room for
// the entry stub beyond that.
const fiberMinStackSize = 256

// initBaremetalFiber allocates gp's fiber stack and writes the initial swap
// frame so the first fiberSwap enters entry with arg in a0.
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
	*(*uintptr)(unsafe.Add(frame, fiberFrameRAOff)) = uintptr(entry)
	*(*uintptr)(unsafe.Add(frame, fiberFrameArgOff)) = uintptr(arg)
	ctx.sp = uintptr(frame)
	return true
}
