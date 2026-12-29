//go:build llgo && baremetal && llgo.baremetal.fiber && !nogc && !esp32c3 && !esp32s31 && !esp32s3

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

// The clock helper reads a hardware counter that Go cannot express, so it
// lives in C next to the fiber helpers and is compiled into the runtime
// through the LLGoFiles chain in z_rt.go. This file is the RISC-V base
// cycle-CSR fallback; target-specific selectors override it: the ESP32-C3
// family and esp32s31 read SYSTIMER via z_clock_files_fiber_c3.go and
// z_clock_files_fiber_s31.go, and the ESP32-S3 reads Xtensa CCOUNT via
// z_clock_files_fiber_esp32s3.go.
const clockBaremetalLLGoFiles = "; _wrap/clock_riscv32.c"
