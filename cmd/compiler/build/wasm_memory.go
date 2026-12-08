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

package build

import (
	"strconv"
	"strings"

	"github.com/xgo-dev/llgo/cmd/compiler/clang"
)

// Retain the previous 64 MiB total minus 10 MiB process-stack heap budget,
// without capping static data at the remainder of that total. wasm-ld adds this
// heap reservation after static data and the process stack, so a normal module
// initially has 64 MiB plus its static data (rounded to Wasm pages). This does
// not change the process stack or impose a maximum linear-memory size.
// The 10 MiB value matches -z stack-size=10485760 in crosscompile.go.
const defaultWASIHeapFlag = "-Wl,--initial-heap=56623104"

func defaultWASIHeapArgs(ctx *context, linker *clang.Cmd, args []string) []string {
	if ctx == nil || ctx.buildConf == nil || ctx.buildConf.Goos != "wasip1" || ctx.buildConf.Goarch != "wasm" {
		return nil
	}
	// Wait until all flags, including package link directives and the linker
	// command prefix, are available. An explicit initial-memory or initial-heap
	// option owns the complete policy; adding a default heap alongside an exact
	// initial-memory size could make an otherwise valid user setting too small.
	// A user response file also owns the policy: it may contain either option,
	// including in a nested file. Leave its contents and quoting to the driver.
	// The driver's automatic response-file creation happens after inspection.
	// Reuse the command that will perform the link. Its MSVC library resolution
	// is a no-op for WASI targets, so inspecting these flags performs no file I/O.
	for _, arg := range linker.LinkArguments(args...) {
		options := []string{arg}
		if strings.HasPrefix(arg, "-Wl,") {
			options = strings.Split(strings.TrimPrefix(arg, "-Wl,"), ",")
		}
		for _, option := range options {
			if strings.HasPrefix(option, "@") ||
				option == "--initial-memory" || strings.HasPrefix(option, "--initial-memory=") ||
				option == "--initial-heap" || strings.HasPrefix(option, "--initial-heap=") {
				return nil
			}
		}
	}
	if size := ctx.crossCompile.WASIInitialMemory; size != 0 {
		return []string{"-Wl,--initial-memory=" + strconv.FormatUint(size, 10)}
	}
	if useMinimalWASIStartup(ctx) {
		// The CRT and Go entry no longer copy argv or initialize a Go heap.
		// Keep libc's exported allocator available with WASI memory growth.
		return nil
	}
	return []string{defaultWASIHeapFlag}
}
