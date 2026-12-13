//go:build llgo && linux && (amd64 || arm64) && go1.24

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

package hybridgc_test

import (
	"runtime"
	"sync/atomic"
	"testing"
	"unsafe"
)

//llgo:cdecl
type dlPhdrCallback func(info unsafe.Pointer, size uintptr, data unsafe.Pointer) int32

//go:linkname cDlIteratePhdr C.dl_iterate_phdr
func cDlIteratePhdr(cb dlPhdrCallback, data unsafe.Pointer) int32

var (
	reentryTestRuns  atomic.Int32
	reentryGCPerCall atomic.Int32
)

//llgo:cdecl
func phdrSyncGCCallback(info unsafe.Pointer, size uintptr, data unsafe.Pointer) int32 {
	if reentryTestRuns.Add(1) == 1 {
		n := int(reentryGCPerCall.Load())
		for i := 0; i < n; i++ {
			runtime.GC()
		}
	}
	return 0
}

// TestLinuxDLIteratePhdrSyncGC verifies that synchronously triggering
// runtime.GC() from inside a glibc dl_iterate_phdr callback (while the caller
// already holds glibc's recursive loader lock) completes without deadlocking
// under both default BDWGC and -tags hybridgc.
func TestLinuxDLIteratePhdrSyncGC(t *testing.T) {
	reentryGCPerCall.Store(3)
	reentryTestRuns.Store(0)
	cDlIteratePhdr(phdrSyncGCCallback, nil)
	if reentryTestRuns.Load() < 1 {
		t.Fatal("dl_iterate_phdr callback was not invoked")
	}
}
