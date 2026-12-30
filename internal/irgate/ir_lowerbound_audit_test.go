package irgate_test

import (
	"context"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/build"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/rtcontract"
	"github.com/xgo-dev/llgo/target"
)

const postO2LowerBoundAuditSrc = `package main

import (
	"runtime"
	"sync"
	"sync/atomic"
)

//go:linkname cBlockingWork C.c_blocking_work
func cBlockingWork(x int32) int32

//go:linkname cAbsFast C.abs
//llgo:nonblocking
func cAbsFast(x int32) int32

//llgo:cdecl
//export lb_c_callback_entry
func lbCCallbackEntry(x int32) int32 {
	return x + 1
}

type ptrBox struct {
	next *int
}

type scalarBox struct {
	val int64
}

var (
	globalPtrSink    *ptrBox
	globalScalarSink *scalarBox
	globalAtomicI64  atomic.Int64
	globalAtomicI32  atomic.Int32
	globalMu         sync.Mutex
	globalCh         chan int
)

//go:noinline
func TightLoopPreempt(n int) int {
	acc := 0
	for i := 0; i < n; i++ {
		acc += (i * 3) ^ (acc >> 1)
	}
	return acc
}

//go:noinline
func AtomicSeqCstAndAcqRel(a *atomic.Int64, b *atomic.Int32, delta int64) int64 {
	old := a.Add(delta)
	b.CompareAndSwap(0, 1)
	a.Store(old + 1)
	return a.Load() + int64(b.Load())
}

//go:noinline
func BlockingCCallWithCallback(x int32) int32 {
	return cBlockingWork(x)
}

//go:noinline
func NonBlockingCCallAllowlisted(x int32) int32 {
	return cAbsFast(x)
}

//go:noinline
func HeapPtrStoreWB(box *ptrBox, p *int) {
	box.next = p
}

//go:noinline
func HeapScalarStoreNoWB(box *scalarBox, v int64) {
	box.val = v
}

//go:noinline
func BlockingChanAndMutexSlow(ch chan int, mu *sync.Mutex, v int) int {
	mu.Lock()
	ch <- v
	got := <-ch
	mu.Unlock()
	return got
}

func main() {
	globalPtrSink = &ptrBox{}
	globalScalarSink = &scalarBox{}
	globalCh = make(chan int, 1)
	v := new(int)
	*v = 7
	HeapPtrStoreWB(globalPtrSink, v)
	HeapScalarStoreNoWB(globalScalarSink, 42)
	_ = AtomicSeqCstAndAcqRel(&globalAtomicI64, &globalAtomicI32, 3)

	done := make(chan struct{})
	go func() {
		_ = TightLoopPreempt(1000)
		_ = BlockingChanAndMutexSlow(globalCh, &globalMu, 9)
		runtime.Gosched()
		close(done)
	}()
	if len(done) > 1 {
		_ = BlockingCCallWithCallback(1)
		_ = NonBlockingCCallAllowlisted(-2)
	}
	<-done
}
`

// TestE2E_PostO2IRLowerBoundAudit compiles representative concurrent Go +
// C-callback + runtime code through LLVM -O2 and enforces bidirectional IR
// contracts: critical semantic barriers (preemption polls, atomic orderings and
// fences, asymmetric $cfence, GC write barriers, and blocking/parking transitions)
// must NEVER be eliminated by LLVM optimization, while non-blocking/scalar
// controls must stay barrier-free. It also runs negative self-tests stripping
// each barrier directly from the real post-O2 LLVM IR modules.
func TestE2E_PostO2IRLowerBoundAudit(t *testing.T) {
	t.Parallel()
	spec, _ := requireNativeToolchain(t)
	drv := sharedTestDriver(t)

	srcDir := t.TempDir()
	writeTestFile(t, srcDir, "go.mod", "module example.com/lowerbound\n\ngo 1.24\n")
	writeTestFile(t, srcDir, "main.go", postO2LowerBoundAuditSrc)

	cfg := build.Config{
		Dir:       srcDir,
		Mode:      build.ModeExe,
		Target:    spec,
		OptLevel:  build.OptO2,
		GCProfile: "precise",
		CoroMode:  "stackless",
	}
	arts, _, err := drv.InspectPackages(context.Background(), cfg, false, ".")
	if err != nil {
		t.Fatalf("InspectPackages(-O2): %v", err)
	}

	mainArt := arts["main"]
	if mainArt == nil || strings.TrimSpace(mainArt.IR) == "" {
		t.Fatal("missing main post-O2 IR artifact")
	}
	rtArt := arts["runtime"]
	if rtArt == nil || strings.TrimSpace(rtArt.IR) == "" {
		t.Fatal("missing runtime post-O2 IR artifact")
	}
	if mainArt.Facts == nil || !mainArt.Facts.LoopPreemptActive() {
		t.Fatalf("expected active go spawn -> ProgramFacts.LoopPreemptActive() == true")
	}

	mainSpecs := []rtcontract.IRLowerBoundSpec{
		{
			ID:      "main_preempt_poll_survives_O2",
			FuncSym: "main.TightLoopPreempt",
			Kind:    rtcontract.LowerBoundPreemptPoll,
		},
		{
			ID:      "main_atomic_orderings_survive_O2",
			FuncSym: "main.AtomicSeqCstAndAcqRel",
			Kind:    rtcontract.LowerBoundAtomicOrdering,
		},
		{
			ID:         "main_blocking_ccall_cfence_survives_O2",
			FuncSym:    "main.BlockingCCallWithCallback",
			Kind:       rtcontract.LowerBoundCFence,
			RequireAll: []string{"$cfence", "__llgo_cfence_safe_token"},
		},
		{
			ID:             "main_nonblocking_ccall_zero_cfence_upper_bound",
			FuncSym:        "main.NonBlockingCCallAllowlisted",
			Kind:           rtcontract.LowerBoundCustom,
			ForbidPatterns: []string{"$cfence", "__llgo_cfence_safe_token"},
		},
		{
			ID:      "main_heap_ptr_store_wb_survives_O2",
			FuncSym: "main.HeapPtrStoreWB",
			Kind:    rtcontract.LowerBoundWriteBarrier,
		},
		{
			ID:             "main_heap_scalar_store_zero_wb_upper_bound",
			FuncSym:        "main.HeapScalarStoreNoWB",
			Kind:           rtcontract.LowerBoundCustom,
			ForbidPatterns: []string{"gcWriteBarrier"},
		},
		{
			ID:         "main_blocking_chan_mutex_park_path_survives_O2",
			FuncSym:    "main.BlockingChanAndMutexSlow",
			Kind:       rtcontract.LowerBoundParkTransition,
			RequireAny: []string{"chansend", "chanrecv", "lockSlow", "Semacquire"},
			MinMatches: 2,
		},
	}

	if viols := rtcontract.AuditLLVMIRLowerBounds(mainArt.IR, mainSpecs); len(viols) != 0 {
		for _, v := range viols {
			t.Errorf("main post-O2 lower-bound failure: %s", v)
			if _, body, ok := rtcontract.ExtractIRFuncBody(mainArt.IR, v.FuncSym); ok {
				t.Logf("IR for %s:\n%s", v.FuncSym, body)
			}
		}
	}

	rtSpecs := rtcontract.DefaultRuntimeLowerBoundSpecs()
	if viols := rtcontract.AuditLLVMIRLowerBounds(rtArt.IR, rtSpecs); len(viols) != 0 {
		for _, v := range viols {
			t.Errorf("runtime post-O2 lower-bound failure: %s", v)
			if _, body, ok := rtcontract.ExtractIRFuncBody(rtArt.IR, v.FuncSym); ok {
				t.Logf("IR for %s:\n%s", v.FuncSym, body)
			}
		}
	}

	// Negative self-tests directly on the REAL compiled -O2 LLVM IR modules:
	// stripping any critical barrier must cause AuditLLVMIRLowerBounds to fail.
	t.Run("NegativeSelfTestsOnRealO2IR", func(t *testing.T) {
		t.Parallel()
		cases := []struct {
			name string
			ir   string
			spec rtcontract.IRLowerBoundSpec
		}{
			{"StripMainPreemptPoll", mainArt.IR, mainSpecs[0]},
			{"StripMainAtomicOrdering", mainArt.IR, mainSpecs[1]},
			{"StripMainCFence", mainArt.IR, mainSpecs[2]},
			{"StripMainWriteBarrier", mainArt.IR, mainSpecs[4]},
			{"StripMainParkTransition", mainArt.IR, mainSpecs[6]},
			{"StripRuntimeNetpollDekkerFence", rtArt.IR, rtSpecs[0]},
			{"StripRuntimeChanSendParkSlow", rtArt.IR, rtSpecs[1]},
			{"StripRuntimeChanRecvParkSlow", rtArt.IR, rtSpecs[2]},
			{"StripRuntimeSemaAcquirePark", rtArt.IR, rtSpecs[3]},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				mutated := rtcontract.StripIRBarrierForTest(tc.ir, tc.spec.FuncSym, tc.spec.Kind)
				viols := rtcontract.AuditLLVMIRLowerBounds(mutated, []rtcontract.IRLowerBoundSpec{tc.spec})
				if len(viols) == 0 {
					t.Fatalf("auditor failed to detect stripped %s barrier in real -O2 IR of %s",
						tc.spec.Kind, tc.spec.FuncSym)
				}
			})
		}
	})
}

const crossTargetOSVerifySrc = `package main

import (
	"os"
	"syscall"
)

var (
	gp   *os.Process
	gps  *os.ProcessState
	gsig os.Signal = syscall.Signal(0)
)

func main() {
	if gp != nil {
		_ = gp.Signal(gsig)
	}
	if gps != nil {
		_ = gps.String()
	}
}
`

// TestE2E_CrossTargetOSVerifyRegression cross-compiles os + syscall + runtime
// for linux/amd64 and windows/amd64 at -O2 with post-opt verifiers active so
// host-platform test runs catch OS-specific escape/prove/coro verifier issues
// (such as Linux (*os.Process).Signal and Windows (*os.ProcessState).String).
func TestE2E_CrossTargetOSVerifyRegression(t *testing.T) {
	t.Parallel()
	if !goir.VerifyEnabled() {
		t.Fatal("expected goir.VerifyEnabled() == true during go test")
	}
	requireNativeToolchain(t)
	drv := sharedTestDriver(t)

	srcDir := t.TempDir()
	writeTestFile(t, srcDir, "go.mod", "module example.com/crosstargetos\n\ngo 1.24\n")
	writeTestFile(t, srcDir, "main.go", crossTargetOSVerifySrc)

	targets := []struct {
		goos   string
		goarch string
	}{
		{"linux", "amd64"},
		{"windows", "amd64"},
	}
	for _, tc := range targets {
		t.Run(tc.goos+"_"+tc.goarch, func(t *testing.T) {
			t.Parallel()
			spec, err := target.Resolve(tc.goos, tc.goarch, "")
			if err != nil {
				t.Fatalf("target.Resolve(%s/%s): %v", tc.goos, tc.goarch, err)
			}
			cfg := build.Config{
				Dir:       srcDir,
				Mode:      build.ModeExe,
				Target:    spec,
				OptLevel:  build.OptO2,
				GCProfile: "precise",
				CoroMode:  "stackless",
			}
			arts, _, err := drv.InspectPackages(context.Background(), cfg, false, ".")
			if err != nil {
				t.Fatalf("InspectPackages(%s/%s -O2): %v", tc.goos, tc.goarch, err)
			}
			if arts["os"] == nil || strings.TrimSpace(arts["os"].IR) == "" {
				t.Fatalf("missing os post-O2 IR artifact for %s/%s", tc.goos, tc.goarch)
			}
		})
	}
}
