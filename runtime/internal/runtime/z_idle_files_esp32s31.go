//go:build llgo && baremetal && llgo.baremetal.fiber && !nogc && esp32s31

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

import _ "unsafe"

// The ESP32-S31 parks the scheduler in WFI until its earliest sleeper/timer
// deadline, woken by the SYSTIMER unit-0 target-0 comparator (the same
// XTAL-derived tick source the runtime clock reads). The alarm is routed to
// a spare CPU interrupt line (the Wi-Fi stack owns line 1 and Bluedroid
// lines 2..9) and taken through the CLIC vector table when interrupts are
// enabled, or left pending to wake WFI when they are not.
const idleWaitLLGoFiles = "; _wrap/idle_riscv32_s31.c"

const baremetalIdleSleepEnabled = true

//go:linkname baremetalIdleSleepC C.llgo_s31_idle_sleep
func baremetalIdleSleepC(deltaTicks uint32)

func baremetalIdleSleep(deltaTicks uint32) { baremetalIdleSleepC(deltaTicks) }
