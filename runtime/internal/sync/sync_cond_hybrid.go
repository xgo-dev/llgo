//go:build (darwin || linux) && (amd64 || arm64) && !baremetal && !nogc && hybridgc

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

package sync

import (
	"unsafe"

	c "github.com/xgo-dev/llgo/runtime/internal/clite"
	"github.com/xgo-dev/llgo/runtime/internal/clite/hybridgc"
)

// condWait transitions the thread to TH_BLOCKING (saving registers and stack
// pointer) before pthread_cond_wait on both Darwin and Linux.
func condWait(cond *Cond, mutex *Mutex) c.Int {
	return hybridgc.CondWait(unsafe.Pointer(cond), unsafe.Pointer(mutex))
}
