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

// The ESP32-S31 clock reads the SYSTIMER unit-0 counter (XTAL-derived, so
// the CPU-clock switches a BT/PSRAM bring-up performs cannot skew it) and
// falls back to the cycle CSR only when the probe finds no live SYSTIMER -
// the file also owns that target's mcountinhibit guard, which must never
// reach the C3 family (see _wrap/clock_riscv32_systimer_s31.c). The
// alternative C file pairs live in z_clock_files_fiber.go /
// z_clock_files_fiber_c3.go.
const clockBaremetalLLGoFiles = "; _wrap/clock_riscv32_systimer_s31.c"
