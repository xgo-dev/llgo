//go:build llgo && baremetal && esp32s31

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

// The ESP32-S31 has two HP cores that can run Go code, so getg() has to know
// which one it is running on: the hart-id helper compiles into the runtime
// core through the LLGoFiles chain in z_rt.go. Other baremetal targets have a
// single Go-executing hart and need no helper.
const hartRiscv32LLGoFiles = "; _wrap/s31_hart.c"
