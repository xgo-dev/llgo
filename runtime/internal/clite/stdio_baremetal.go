//go:build baremetal && !llgo.baremetal.cstdio

/*
 * Copyright (c) 2024 The XGo Authors (xgo.dev). All rights reserved.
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

package c

import (
	_ "unsafe"
)

const (
	// we want to execute init(), link / decl skips executing init()
	LLGoPackage = true
)

var Stdin FilePtr = Fopen(Str("/dev/stdin"), Str("r"))
var Stdout FilePtr = Fopen(Str("/dev/stdout"), Str("w"))
var Stderr FilePtr = Stdout

func init() {
	// A bare-metal console is a character device nobody waits on. newlib
	// fully buffers such streams (1 KiB: the line-buffered tty heuristic
	// needs _fstat/_isatty support the device files don't provide), so a
	// short line would sit in the buffer until 1 KiB accumulated or the
	// program exited - logs and crash output must arrive immediately
	// (measured on real silicon: a 13-byte println only reached the host
	// once a later 400-byte write flushed the buffer). Unbuffered is what
	// a serial console means; the cost is at most one extra memcpy per
	// write.
	if Stdout != nil {
		Setbuf(Stdout, nil)
	}
	if Stderr != nil && Stderr != Stdout {
		Setbuf(Stderr, nil)
	}
}
