//go:build llgo && (darwin || linux) && (amd64 || arm64) && hybridgc && go1.24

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
	"time"
	"weak"
)

type assistNode struct {
	next    *assistNode
	payload []byte
	id      uint64
}

//go:noinline
func runAssistLargeWorkPhase(t *testing.T) weak.Pointer[assistNode] {
	// 96,000 * 8 B = 768 KiB backing array -> routed through work_large.
	const n = 96000
	nodes := make([]*assistNode, n)
	for i := 0; i < n; i++ {
		buf := make([]byte, 32)
		buf[0] = byte(i & 0xff)
		buf[31] = byte((i >> 8) & 0xff)
		nodes[i] = &assistNode{
			payload: buf,
			id:      uint64(i)*31 + 7,
		}
		if i > 0 {
			nodes[i].next = nodes[i-1]
		}
	}
	sentinelWeak := weak.Make(nodes[n-1])

	var done atomic.Bool
	var wg sync.WaitGroup

	// 4 concurrent allocating mutators to force sustained concurrent mark + assist.
	for w := 0; w < 4; w++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			ring := make([][]byte, 64)
			for i := 0; i < 6000; i++ {
				b1 := make([]byte, 4096)
				b2 := make([]byte, 8192)
				b1[0] = byte(i + id)
				b2[0] = byte(i ^ id)
				ring[i&63] = b1
				_ = b2
				if i&15 == 0 {
					tmp := &assistNode{id: uint64(i), payload: b2[:32]}
					if tmp.id != uint64(i) {
						t.Errorf("unexpected tmp.id=%d", tmp.id)
					}
				}
			}
		}(w)
	}

	// Concurrent STW #1/#2 transitions while mutators assist and workers drain work_large.
	var gcWG sync.WaitGroup
	gcWG.Add(1)
	go func() {
		defer gcWG.Done()
		for i := 0; i < 8 && !done.Load(); i++ {
			runtime.GC()
		}
	}()

	wg.Wait()
	done.Store(true)
	gcWG.Wait()

	// Verify 100% reachability of every node reached through the 768 KiB pointer slice.
	for i := 0; i < n; i++ {
		nd := nodes[i]
		if nd == nil || nd.id != uint64(i)*31+7 || len(nd.payload) != 32 ||
			nd.payload[0] != byte(i&0xff) || nd.payload[31] != byte((i>>8)&0xff) {
			t.Fatalf("corrupted node %d after concurrent assist + work_large cycles", i)
		}
	}
	if sentinelWeak.Value() == nil {
		t.Fatal("sentinel node in work_large slice was prematurely collected")
	}
	runtime.KeepAlive(nodes)
	return sentinelWeak
}

// TestHybridGCAssistAndLargeWorkQueue stresses bounded byte-debt mutator assist,
// background post-STW batched sweep, and the background-only work_large queue
// (> 256 KiB scanned pointer slices) under concurrent allocations and repeated
// STW #1/#2 transitions.
func TestHybridGCAssistAndLargeWorkQueue(t *testing.T) {
	var before runtime.MemStats
	runtime.ReadMemStats(&before)

	sentinelWeak := runAssistLargeWorkPhase(t)

	// Verify work_large / post-STW sweep reclaims the dropped slice cleanly once
	// runAssistLargeWorkPhase's stack frame is gone.
	for i := 0; i < 12 && sentinelWeak.Value() != nil; i++ {
		churnHeap(4)
		runtime.GC()
		time.Sleep(5 * time.Millisecond)
	}
	if sentinelWeak.Value() != nil {
		t.Fatal("sentinel node remained live after dropping work_large slice")
	}

	var after runtime.MemStats
	runtime.ReadMemStats(&after)
	if after.NumGC <= before.NumGC {
		t.Fatalf("expected NumGC to advance: before=%d after=%d", before.NumGC, after.NumGC)
	}
}

type sparseLeaf struct {
	data [32]byte
}

//go:noinline
func runSparseLargeSlicePhase(t *testing.T) weak.Pointer[sparseLeaf] {
	// 8 MiB pointer slice (1,048,576 pointers) with only the very last slot populated;
	// exercises chunked work_large scanning across 32 x 256 KiB oblets.
	const slots = (8 << 20) / 8
	arr := make([]*sparseLeaf, slots)
	leaf := &sparseLeaf{}
	leaf.data[0] = 0x5a
	leaf.data[31] = 0xa5
	arr[slots-1] = leaf
	w := weak.Make(leaf)
	leaf = nil

	for i := 0; i < 4; i++ {
		churnHeap(4)
		runtime.GC()
		got := w.Value()
		if got == nil || got.data[0] != 0x5a || got.data[31] != 0xa5 {
			t.Fatalf("round %d: tail slot in 8 MiB sparse pointer slice was lost or corrupted", i)
		}
	}
	runtime.KeepAlive(arr)
	return w
}

func TestHybridGCSparseLargePointerSliceScanAndReclaim(t *testing.T) {
	w := runSparseLargeSlicePhase(t)
	for i := 0; i < 12 && w.Value() != nil; i++ {
		churnHeap(4)
		runtime.GC()
		time.Sleep(5 * time.Millisecond)
	}
	if w.Value() != nil {
		t.Fatal("tail leaf remained live after dropping 8 MiB sparse pointer slice")
	}
}
