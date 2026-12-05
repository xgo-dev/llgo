//go:build (darwin || linux) && (amd64 || arm64) && !nogc && !baremetal && hybridgc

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
	"runtime"

	"github.com/xgo-dev/llgo/runtime/internal/clite/hybridgc"
	llruntime "github.com/xgo-dev/llgo/runtime/internal/runtime"
)

func init() {
	hybridgc.Init()
	enableForeignThreadRegistration()
}

func ReadMemStats(m *runtime.MemStats) {
	if m == nil {
		return
	}
	var heapAlloc, totalAlloc, heapSys, heapInuse, heapReleased, mallocs, frees, pauseTotalNs uint64
	var numGC uint32
	hybridgc.GetMemStats(&heapAlloc, &totalAlloc, &heapSys, &heapInuse, &heapReleased, &mallocs, &frees, &numGC, &pauseTotalNs)
	var heapIdle uint64
	if heapSys > heapInuse {
		heapIdle = heapSys - heapInuse
	}
	*m = runtime.MemStats{
		Alloc:        heapAlloc,
		TotalAlloc:   totalAlloc,
		Sys:          heapSys,
		Mallocs:      mallocs,
		Frees:        frees,
		HeapAlloc:    heapAlloc,
		HeapSys:      heapSys,
		HeapIdle:     heapIdle,
		HeapInuse:    heapInuse,
		HeapReleased: heapReleased,
		HeapObjects:  mallocs - frees,
		NumGC:        numGC,
		PauseTotalNs: pauseTotalNs,
	}
}

func GC() {
	requestExplicitGC()
	unique_runtime_notifyMapCleanup()
	if poolCleanup != nil {
		poolCleanup()
	}
}

func collectExplicitGCBatch() {
	collectAndEnqueueFinalizers()
	// Run one extra cycle for collector-side weak-pointer and resurrected-object
	// reclamation before map cleanup callbacks.
	collectAndEnqueueFinalizers()
}

func collectAndEnqueueFinalizers() {
	hybridgc.Collect()
	hybridgc.DrainFinalizers()
	llruntime.Gosched()
}
