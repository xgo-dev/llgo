//go:build llgo && (darwin || linux) && (amd64 || arm64) && !nogc && !baremetal && hybridgc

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
	"unsafe"

	c "github.com/xgo-dev/llgo/runtime/internal/clite"
	"github.com/xgo-dev/llgo/runtime/internal/clite/hybridgc"
	"github.com/xgo-dev/llgo/runtime/internal/thread"
)

func EnableForeignThreadRegistration() {
	hybridgc.Init()
}

func gLifecycleDestructor(_ thread.KeyDestructor) thread.KeyDestructor {
	return destroyForeignG
}

func destroyForeignG(ptr c.Pointer) {
	registered := hybridgc.RegisterForeignThread() != 0
	gp := (*g)(ptr)
	attached := gp != nil && gp.context != nil && gp.context.platform.foreignThreadAttached
	if currentG == uintptr(ptr) {
		currentG = 0
		currentGHasLifecycle = false
	}
	destroyG(ptr)
	if attached || registered {
		hybridgc.UnregisterForeignThread()
	}
}

func EnterForeignThread() bool {
	gp := (*g)(unsafe.Pointer(currentG))
	if gp != nil {
		if gp.context != nil && gp.context.platform.foreignThreadAttached {
			return false
		}
		if !currentGHasLifecycle {
			return false
		}
	}
	if hybridgc.ThreadIsRegistered() != 0 {
		return false
	}
	if hybridgc.RegisterForeignThread() == 0 {
		return false
	}
	return retainForeignThreadRegistration()
}

func retainForeignThreadRegistration() bool {
	ready := false
	defer func() {
		if !ready {
			hybridgc.UnregisterForeignThread()
		}
	}()
	gp := getg()
	gp.context.platform.foreignThreadAttached = true
	ready = true
	return true
}

func ExitForeignThread(registered bool) {
	if registered && !currentGUsesLifecycle() {
		hybridgc.UnregisterForeignThread()
	}
}
