//go:build darwin && (amd64 || arm64) && !nogc && !baremetal && hybridgc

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

import (
	c "github.com/xgo-dev/llgo/runtime/internal/clite"
	"github.com/xgo-dev/llgo/runtime/internal/clite/hybridgc"
)

type chanAddressWaitArgs struct {
	addr     *uint32
	expected uint32
}

//llgo:cdecl
func chanAddressWaitBlockingFn(arg c.Pointer) c.Pointer {
	wait := (*chanAddressWaitArgs)(arg)
	r := chanAddressWait(wait.addr, wait.expected)
	return c.Pointer(uintptr(int(r)))
}

// chanAddressWaitParked enters TH_BLOCKING before sleeping in __ulock_wait2 so
// goroutines parked on channels never delay stop-the-world pauses.
func chanAddressWaitParked(addr *uint32, expected uint32) int32 {
	wait := chanAddressWaitArgs{addr: addr, expected: expected}
	// The blocking callback consumes wait before DoBlocking returns.
	r := hybridgc.DoBlocking(chanAddressWaitBlockingFn, noescape(c.Pointer(&wait)))
	return int32(int(uintptr(r)))
}
