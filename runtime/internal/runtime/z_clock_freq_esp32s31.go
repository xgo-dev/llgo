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

// Cycle-CSR fallback rate for the ESP32-S31: the esp-emu model advances
// the cycle CSR at the simulated 240 MHz, and a PLL clock bring-up on real
// silicon lands within a few percent of it. The primary clock source is
// the SYSTIMER (see z_clock_files_fiber_s31.go), whose tick rate the boot
// code calibrates, so this constant only seeds the conversion until the
// first calibrated reading and covers the emu fallback path, whose rate
// really is 240 MHz. esp-emu's esp32s31 model advances the cycle CSR, so
// the emulation suite exercises the clock and the mutex starvation feed is
// live.
const (
	baremetalCpuMHz     = 240
	BaremetalCycleClock = true
)
