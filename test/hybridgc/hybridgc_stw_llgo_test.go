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
	"os"
	"os/signal"
	"runtime"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
	"unsafe"
)

//go:linkname usingSharedSIGURG C.llgo_hgc_using_shared_sigurg
func usingSharedSIGURG() int32

//go:linkname wbCritEnter C.hgc_wb_crit_enter
func wbCritEnter()

//go:linkname wbCritExit C.hgc_wb_crit_exit
func wbCritExit()

//go:linkname wbSigPending C.llgo_hgc_wb_sig_pending
func wbSigPending() int32

func busyWaitDuration(d time.Duration) {
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
	}
}

// TestControlledInSTWSIGURGDelivery deterministically holds STW #1 open via
// the write-barrier critical bracket while an uncooperative goroutine is parked
// in TH_SIG_STOPPED, and verifies that application-sent syscall.Kill(pid, SIGURG)
// is delivered through LLGo's shared SIGURG dispatcher rather than swallowed.
func TestControlledInSTWSIGURGDelivery(t *testing.T) {
	if usingSharedSIGURG() != 1 {
		t.Fatal("expected HybridGC to use shared runtime/internal/stacktrace SIGURG dispatcher")
	}

	pid := os.Getpid()
	chUrg := make(chan os.Signal, 16)
	chUsr2 := make(chan os.Signal, 16)
	signal.Notify(chUrg, syscall.SIGURG)
	signal.Notify(chUsr2, syscall.SIGUSR2)
	defer signal.Stop(chUrg)
	defer signal.Stop(chUsr2)

	// Phase A: Idle application SIGURG delivery.
	if err := syscall.Kill(pid, syscall.SIGURG); err != nil {
		t.Fatalf("idle kill SIGURG failed: %v", err)
	}
	select {
	case <-chUrg:
	case <-time.After(2 * time.Second):
		t.Fatal("idle application SIGURG was not delivered")
	}

	// Start an uncooperative spinner so STW exercises real async SIGURG parking.
	var stopSpin atomic.Bool
	var spinIters atomic.Uint64
	var spinWG sync.WaitGroup
	spinWG.Add(1)
	go func() {
		defer spinWG.Done()
		spinUncooperative(&stopSpin, newNode(98000), &spinIters)
	}()
	defer func() {
		stopSpin.Store(true)
		spinWG.Wait()
	}()

	// Phase B: Hold STW #1 open across 3 independent rounds and send
	// application SIGURG strictly inside each active STW window.
	for round := 0; round < 3; round++ {
		var startGC atomic.Bool
		gcDone := make(chan struct{})
		go func() {
			for !startGC.Load() {
				runtime.Gosched()
			}
			runtime.GC()
			close(gcDone)
		}()

		deadline := time.Now().Add(3 * time.Second)
		wbCritEnter()
		startGC.Store(true)
		for wbSigPending() == 0 {
			if time.Now().After(deadline) {
				wbCritExit()
				t.Fatalf("round %d: no pending GC suspension within 3 seconds", round)
			}
		}
		// STW #1 is now deterministically active (stw_requested == 1) and
		// stop_the_world() has sent async SIGURG to running mutators.
		busyWaitDuration(2 * time.Millisecond)

		killErr := syscall.Kill(pid, syscall.SIGURG)

		// Keep STW #1 open long enough for kernel signal delivery to execute
		// strictly inside the STW window.
		busyWaitDuration(2 * time.Millisecond)
		wbCritExit()

		<-gcDone
		if killErr != nil {
			t.Fatalf("round %d: in-STW kill SIGURG failed: %v", round, killErr)
		}
		select {
		case <-chUrg:
		case <-time.After(2 * time.Second):
			t.Fatalf("round %d: application SIGURG sent during held STW window was swallowed", round)
		}
	}

	// Phase C: Post-STW delivery remains healthy and zero spurious SIGUSR2 fired.
	if err := syscall.Kill(pid, syscall.SIGURG); err != nil {
		t.Fatalf("post-STW kill SIGURG failed: %v", err)
	}
	select {
	case <-chUrg:
	case <-time.After(2 * time.Second):
		t.Fatal("post-STW application SIGURG was not delivered")
	}

	select {
	case sig := <-chUsr2:
		t.Fatalf("unexpected spurious SIGUSR2 delivered during GC: %v", sig)
	default:
	}
}

//go:linkname registerCancelable github.com/xgo-dev/llgo/runtime/internal/runtime.AddCancelableCleanupPtr
func registerCancelable(unsafe.Pointer, func()) uint64

//go:linkname stopCancelable github.com/xgo-dev/llgo/runtime/internal/runtime.StopCleanupPtr
func stopCancelable(uint64)

func TestStoppedCleanupSlotReuse(t *testing.T) {
	target := new([32]byte)
	var previous uint64
	for i := 0; i < 256; i++ {
		id := registerCancelable(unsafe.Pointer(target), func() { t.Error("stopped cleanup ran") })
		if i > 0 && (uint32(id) != uint32(previous) || id == previous) {
			t.Fatalf("stopped cleanup slot was not reused with a new generation: %x -> %x", previous, id)
		}
		stopCancelable(previous)
		stopCancelable(id)
		previous = id
	}
	runtime.KeepAlive(target)
}

var nonHeapCleanupTarget [32]byte

func TestNonHeapCleanupReleasesSlot(t *testing.T) {
	target := new([32]byte)
	first := registerCancelable(unsafe.Pointer(target), func() {})
	stopCancelable(first)
	if id := registerCancelable(unsafe.Pointer(&nonHeapCleanupTarget), func() {}); id != 0 {
		t.Fatalf("non-heap cleanup returned a live handle %x", id)
	}
	next := registerCancelable(unsafe.Pointer(target), func() {})
	defer stopCancelable(next)
	if first == 0 || uint32(first) != uint32(next) || first == next {
		t.Fatalf("cleanup slot was not released and reused: %x -> %x", first, next)
	}
	runtime.KeepAlive(target)
}
