//go:build llgo && baremetal && llgo.baremetal.fiber && !nogc && esp32c3flash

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

// The ESP32-C3 flash target parks the scheduler in WFI until its earliest
// sleeper/timer deadline, woken by the SYSTIMER unit-0 target-0 comparator
// (the same XTAL-derived tick source the runtime clock reads). The C helper
// only runs while mstatus.MIE is clear (polled-WiFi configuration), so the
// wake-up line is acknowledged directly and never taken as a trap.
const idleWaitLLGoFiles = "; _wrap/idle_riscv32_c3flash.c"

const baremetalIdleSleepEnabled = true

//go:linkname baremetalIdleSleepC C.llgo_c3_idle_sleep
func baremetalIdleSleepC(deltaTicks uint32)

func baremetalIdleSleep(deltaTicks uint32) { baremetalIdleSleepC(deltaTicks) }
