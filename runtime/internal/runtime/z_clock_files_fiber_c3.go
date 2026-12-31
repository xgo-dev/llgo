//go:build llgo && baremetal && llgo.baremetal.fiber && !nogc && esp32c3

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

// The ESP32-C3 family implements no base cycle CSR, and its performance-
// counter CSR ticks at an uncalibrated core frequency, so the runtime clock
// reads the SYSTIMER unit-0 counter (40 MHz XTAL on real silicon; see
// _wrap/clock_riscv32_systimer_c3.c). The alternative C file pair lives in
// z_clock_files_fiber.go.
const clockBaremetalLLGoFiles = "; _wrap/clock_riscv32_systimer_c3.c"
