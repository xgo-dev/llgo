//go:build llgo && baremetal && tinygo.riscv32 && !nogc && esp32c3 && !esp32c3flash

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

// Nominal ESP32-C3 core frequency, used to convert PCCR cycles to
// nanoseconds. The counter is the custom performance CSR 0x7e2
// (_wrap/clock_riscv32_pccr.c) on the SRAM boot path and the SYSTIMER unit 0
// counter on the flash target, whose device file overrides the clock symbol.
//
// A bare-metal program runs the core at whatever frequency the ROM left it
// at; IDF's 160 MHz is the nominal value its clock init programs. esp-emu
// advances the PCCR at its retired-instruction rate instead, so emulated
// durations are stretched while ordering and ratios stay exact.
const (
	baremetalCpuMHz     = 160
	BaremetalCycleClock = true
)
