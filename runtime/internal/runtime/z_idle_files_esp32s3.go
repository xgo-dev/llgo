//go:build llgo && baremetal && llgo.baremetal.fiber && !nogc && esp32s3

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

// The ESP32-S3 parks the scheduler in WAITI until its earliest sleeper/timer
// deadline, woken by Xtensa timer 0 (CCOMPARE0 -> CPU interrupt 6, level 1).
// The comparator counts the same CCOUNT cycle counter the runtime clock
// reads, so a deadline needs no conversion. CPU interrupt 6 is level 1,
// which Xtensa delivers through the user exception vector (EXCCAUSE 4);
// targets/device/esp/esp32s3.S routes that cause to llgo_s3_level1_vector,
// the handler in _wrap/idle_xtensa_s3.c.
const idleWaitLLGoFiles = "; _wrap/idle_xtensa_s3.c"

const baremetalIdleSleepEnabled = true

//go:linkname baremetalIdleSleepC C.llgo_s3_idle_sleep
func baremetalIdleSleepC(deltaTicks uint32)

func baremetalIdleSleep(deltaTicks uint32) { baremetalIdleSleepC(deltaTicks) }
