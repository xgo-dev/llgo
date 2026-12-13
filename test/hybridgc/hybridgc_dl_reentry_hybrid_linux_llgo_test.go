//go:build llgo && linux && (amd64 || arm64) && hybridgc && go1.24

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
	"sync"
	"sync/atomic"
	"testing"
)

// TestLinuxDLIteratePhdrConcurrentSyncGC verifies HybridGC's off-coordinator
// dynamic ELF scanner + waiter-help protocol when synchronous runtime.GC()
// runs inside a glibc dl_iterate_phdr callback concurrently with another
// goroutine hammering GC.
func TestLinuxDLIteratePhdrConcurrentSyncGC(t *testing.T) {
	reentryGCPerCall.Store(3)

	var stop atomic.Bool
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for !stop.Load() {
			churnHeap(1)
			runtime.GC()
		}
	}()

	for round := 0; round < 5; round++ {
		reentryTestRuns.Store(0)
		cDlIteratePhdr(phdrSyncGCCallback, nil)
		if reentryTestRuns.Load() < 1 {
			stop.Store(true)
			wg.Wait()
			t.Fatalf("round %d: dl_iterate_phdr callback was not invoked", round)
		}
	}

	stop.Store(true)
	wg.Wait()
}
