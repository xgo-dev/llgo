//go:build llgo && !windows && !wasm

package multicore

import (
	"fmt"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	_ "unsafe"
)

// Non-allowlisted C functions exercising the full blocking C-call boundary
// (m.cState enter/exit + sysmon P-retake + STW GC synchronization).
//
//go:linkname cBoundaryGetpid C.getpid
func cBoundaryGetpid() int32

//go:linkname cBoundaryUsleep C.usleep
func cBoundaryUsleep(usec uint32) int32

func init() {
	multicoreSubprocessModes["c_call_boundary_stress"] = runCCallBoundaryStressSubprocess
}

type cBoundaryNode struct {
	id   uint64
	sig  uint64
	data [8]uint64
}

func makeCBoundaryNode(id uint64) *cBoundaryNode {
	n := &cBoundaryNode{id: id, sig: 0xa5a5a5a500000000 ^ id}
	for i := range n.data {
		n.data[i] = id*17 + uint64(i)
	}
	return n
}

func checkCBoundaryNode(n *cBoundaryNode, id uint64) {
	if n == nil || n.id != id || n.sig != (0xa5a5a5a500000000^id) {
		panic(fmt.Sprintf("corrupted heap sentinel across C call: id=%d got=%+v", id, n))
	}
	for i := range n.data {
		if n.data[i] != id*17+uint64(i) {
			panic(fmt.Sprintf("corrupted payload word %d for id=%d", i, id))
		}
	}
}

func runCCallBoundaryStressSubprocess() {
	if runtime.GOMAXPROCS(0) != 4 {
		panic(fmt.Sprintf("expected GOMAXPROCS=4, got %d", runtime.GOMAXPROCS(0)))
	}

	wantPID := cBoundaryGetpid()
	if wantPID <= 0 {
		panic(fmt.Sprintf("invalid pid from C.getpid: %d", wantPID))
	}

	var stop atomic.Bool
	var shortCalls atomic.Int64
	var longCalls atomic.Int64
	var gcCycles atomic.Int64
	var wg sync.WaitGroup

	// 4 workers hammering rapid short non-allowlisted C calls while checking
	// live Go heap objects across every C boundary and concurrent STW cycle.
	for w := 0; w < 4; w++ {
		wg.Add(1)
		wid := uint64(w + 1)
		go func() {
			defer wg.Done()
			keep := makeCBoundaryNode(wid * 1000)
			for i := 0; i < 4000 || !stop.Load(); i++ {
				if i >= 4000 && stop.Load() {
					break
				}
				if got := cBoundaryGetpid(); got != wantPID {
					panic(fmt.Sprintf("getpid mismatch: got=%d want=%d", got, wantPID))
				}
				shortCalls.Add(1)
				if (i & 63) == 0 {
					tmp := makeCBoundaryNode(wid*100000 + uint64(i))
					checkCBoundaryNode(keep, wid*1000)
					checkCBoundaryNode(tmp, wid*100000+uint64(i))
				}
				if i >= 120000 {
					break
				}
			}
			checkCBoundaryNode(keep, wid*1000)
		}()
	}

	// 4 workers executing blocking C sleeps (> 5ms sysmon retake threshold)
	// repeatedly so sysmon retakes Ps concurrently with STW GC cycles.
	for w := 0; w < 4; w++ {
		wg.Add(1)
		wid := uint64(w + 100)
		go func() {
			defer wg.Done()
			keep := makeCBoundaryNode(wid * 1000)
			for i := 0; i < 12; i++ {
				cBoundaryUsleep(7000) // 7ms triggers sysmon P retake
				longCalls.Add(1)
				checkCBoundaryNode(keep, wid*1000)
				_ = make([]byte, 2048)
			}
		}()
	}

	// 2 GC hammer goroutines triggering continuous back-to-back STW GC cycles.
	var gcWG sync.WaitGroup
	for g := 0; g < 2; g++ {
		gcWG.Add(1)
		go func() {
			defer gcWG.Done()
			for i := 0; i < 20; i++ {
				for k := 0; k < 16; k++ {
					_ = make([]uint64, 128)
				}
				runtime.GC()
				gcCycles.Add(1)
				time.Sleep(3 * time.Millisecond)
			}
		}()
	}

	gcWG.Wait()
	stop.Store(true)
	wg.Wait()

	if shortCalls.Load() < 16000 || longCalls.Load() != 48 || gcCycles.Load() != 40 {
		panic(fmt.Sprintf("unexpected stress counts: short=%d long=%d gc=%d",
			shortCalls.Load(), longCalls.Load(), gcCycles.Load()))
	}
	fmt.Printf("PASS c_call_boundary_stress short=%d long=%d gc=%d\n",
		shortCalls.Load(), longCalls.Load(), gcCycles.Load())
}

// TestCCallBoundaryConcurrentSTWAndSysmonStress verifies zero deadlocks, zero
// heap corruption, and zero lost P-retake/STW handshakes when rapid short C
// calls and long blocking C calls execute concurrently with continuous
// runtime.GC() cycles under GOMAXPROCS=4.
func TestCCallBoundaryConcurrentSTWAndSysmonStress(t *testing.T) {
	out, err := runMulticoreSubprocessWithEnv(t, "c_call_boundary_stress", 30*time.Second, "GOMAXPROCS=4")
	if err != nil {
		t.Fatalf("failed: %v\noutput:\n%s", err, out)
	}
	trimmed := strings.TrimSpace(out)
	if !strings.HasPrefix(trimmed, "PASS c_call_boundary_stress ") {
		t.Fatalf("unexpected output: %q", trimmed)
	}
	t.Logf("%s", trimmed)
}

var cCallBenchSink int32

func BenchmarkCCallBoundaryGetpid(b *testing.B) {
	var acc int32
	for i := 0; i < b.N; i++ {
		acc ^= cBoundaryGetpid()
	}
	cCallBenchSink = acc
}
