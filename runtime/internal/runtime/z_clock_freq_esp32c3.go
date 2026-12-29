//go:build llgo && baremetal && llgo.baremetal.fiber && !nogc && esp32c3 && !esp32c3flash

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

// ESP32-C3 SYSTIMER rate, used to convert counter ticks to nanoseconds. The
// clock source is the SYSTIMER unit-0 counter (_wrap/clock_riscv32_systimer_c3.c),
// which ticks from the 40 MHz XTAL on real silicon - a real board measures
// 40 MHz exactly, cross-checked against 200 ms sampling windows - and at
// 16 MHz under esp-emu. Emulated durations therefore stretch ~2.5x while
// ordering and ratios stay exact (the fixtures assert behaviour, not
// wall-clock durations).
const (
	baremetalCpuMHz     = 40
	BaremetalCycleClock = true
)
