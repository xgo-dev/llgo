package e2e

import (
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// runForeignSelfRetiredPShrink deterministically exercises GOMAXPROCS(2 -> 1)
// when the shrinking caller M itself holds retired proc 1 (with a runnable
// goroutine queued on proc 1):
//  1. Foreign M (mp.id < 0) stepping an ordinary goroutine (gRoleNormal):
//     must release retired proc 1, drain its local queue, and reacquire proc 0.
//  2. Pure foreign C callback (mp.id < 0, gRoleForeignExt) holding a borrowed
//     retired proc 1: must release retired proc 1, drain its local queue, and
//     resume with mp.p == nil (currentProcID() == -1, never retired proc 1).
//  3. Go M (mp.id >= 0) holding retired proc 1: must release and drain
//     retired proc 1 before resuming on proc 0 with zero stranded goroutines.
func runForeignSelfRetiredPShrink(t *testing.T, ldFlags []string) {
	t.Helper()
	t.Parallel()
	modDir := t.TempDir()
	writeTestFile(t, modDir, "go.mod", "module example.com/foreignselfshrink\n\ngo 1.24\n")
	writeTestFile(t, modDir, "helper.c", unifiedSchedStressHelperC)
	writeTestFile(t, modDir, "main.go", `package main

import (
	"runtime"
	"sync/atomic"
	"unsafe"
)

//llgo:cdecl
type VoidCB func()

//llgo:link startCB C.start_cb_slot
func startCB(slot int32, cb VoidCB) int32 { return 0 }

//llgo:link joinCB C.join_cb_slot
func joinCB(slot int32) {}

//go:linkname tlsPtr runtime.tlsPtr
func tlsPtr() unsafe.Pointer

//go:linkname rtCurrentM runtime.rtCurrentM
func rtCurrentM() unsafe.Pointer

//go:linkname rtAcquirePForForeignPin runtime.rtAcquirePForForeignPin
func rtAcquirePForForeignPin(mp unsafe.Pointer) unsafe.Pointer

//go:linkname rtReleasePIdle runtime.rtReleasePIdle
func rtReleasePIdle(mp unsafe.Pointer)

//go:nosplit
func currentProcID() int32 {
	p := *(*unsafe.Pointer)(unsafe.Add(tlsPtr(), 5*unsafe.Sizeof(uintptr(0))))
	if p == nil {
		return -1
	}
	return *(*int32)(p)
}

//go:nosplit
func currentMID() int32 {
	m := *(*unsafe.Pointer)(unsafe.Add(tlsPtr(), 2*unsafe.Sizeof(uintptr(0))))
	if m == nil {
		return 0
	}
	return *(*int32)(unsafe.Add(m, 4))
}

var (
	stepDone       atomic.Int32
	stepObserved   atomic.Int32
	stepBadP       atomic.Int32
	stepQueuedDone chan struct{}
	pureDone       atomic.Int32
	pureObserved   atomic.Int32
	pureBadP       atomic.Int32
	pureQueuedDone chan struct{}
	goDone         atomic.Int32
	goObserved     atomic.Int32
	goBadP         atomic.Int32
	goQueuedDone   chan struct{}
)

func runSteppedTarget() {
	if currentMID() >= 0 || currentProcID() != 1 {
		close(stepQueuedDone)
		stepDone.Store(1)
		return
	}
	go func() { close(stepQueuedDone) }()
	runtime.GOMAXPROCS(1)
	if currentProcID() != 0 {
		stepBadP.Add(1)
	}
	stepObserved.Add(1)
	stepDone.Store(1)
}

func foreignSteppedShrinkCB() {
	mp := rtCurrentM()
	_ = rtAcquirePForForeignPin(mp)
	defer rtReleasePIdle(mp)
	go runSteppedTarget()
	for stepDone.Load() == 0 {
		runtime.Gosched()
	}
}

func foreignPureShrinkCB() {
	mp := rtCurrentM()
	_ = rtAcquirePForForeignPin(mp)
	if currentMID() >= 0 || currentProcID() != 1 {
		rtReleasePIdle(mp)
		close(pureQueuedDone)
		pureDone.Store(1)
		return
	}
	go func() { close(pureQueuedDone) }()
	runtime.GOMAXPROCS(1)
	if currentProcID() != -1 {
		pureBadP.Add(1)
	}
	pureObserved.Add(1)
	pureDone.Store(1)
}

func main() {
	for round := 0; round < 64 && stepObserved.Load() < 3; round++ {
		runtime.GOMAXPROCS(1)
		runtime.GOMAXPROCS(2)
		for i := 0; i < 64 && currentProcID() != 0; i++ {
			runtime.Gosched()
		}
		stepDone.Store(0)
		stepQueuedDone = make(chan struct{})
		if startCB(0, VoidCB(foreignSteppedShrinkCB)) != 0 {
			panic("pthread_create failed")
		}
		for stepDone.Load() == 0 {
		}
		joinCB(0)
		if stepBadP.Load() != 0 {
			panic("foreign-stepped G did not hold proc 0 after self-shrink")
		}
		<-stepQueuedDone
	}
	if stepObserved.Load() == 0 {
		panic("foreign-stepped G never ran on retired proc 1")
	}

	for round := 0; round < 64 && pureObserved.Load() < 3; round++ {
		runtime.GOMAXPROCS(1)
		runtime.GOMAXPROCS(2)
		for i := 0; i < 64 && currentProcID() != 0; i++ {
			runtime.Gosched()
		}
		pureDone.Store(0)
		pureQueuedDone = make(chan struct{})
		if startCB(0, VoidCB(foreignPureShrinkCB)) != 0 {
			panic("pthread_create failed")
		}
		for pureDone.Load() == 0 {
		}
		joinCB(0)
		if pureBadP.Load() != 0 {
			panic("pure foreign callback still held retired proc 1 after self-shrink")
		}
		<-pureQueuedDone
	}
	if pureObserved.Load() == 0 {
		panic("pure foreign callback never held retired proc 1")
	}

	for round := 0; round < 64 && goObserved.Load() < 3; round++ {
		runtime.GOMAXPROCS(1)
		runtime.GOMAXPROCS(2)
		for i := 0; i < 64 && currentProcID() != 0; i++ {
			runtime.Gosched()
		}
		goDone.Store(0)
		goQueuedDone = make(chan struct{})
		go func() {
			if currentMID() < 0 || currentProcID() != 1 {
				close(goQueuedDone)
				goDone.Store(1)
				return
			}
			go func() { close(goQueuedDone) }()
			runtime.GOMAXPROCS(1)
			if currentProcID() != 0 {
				goBadP.Add(1)
			}
			goObserved.Add(1)
			goDone.Store(1)
		}()
		for goDone.Load() == 0 {
		}
		if goBadP.Load() != 0 {
			panic("go M did not hold proc 0 after self-shrink")
		}
		<-goQueuedDone
	}
	if goObserved.Load() == 0 {
		panic("go M never ran on retired proc 1")
	}
	println("FOREIGN_SELF_RETIRED_P_SHRINK_OK")
}
`)
	for _, opt := range []string{"-O0", "-O2"} {
		binPath, _ := llgoBuild(t, buildOpts{
			Dir:     modDir,
			Output:  filepath.Join(t.TempDir(), "foreignselfshrink_"+strings.TrimPrefix(opt, "-")),
			Opt:     opt,
			GC:      "precise",
			Coro:    "stackless",
			LDFlags: ldFlags,
		})
		for i := 0; i < 5; i++ {
			got := runNativeBinaryBounded(t, binPath, 20*time.Second)
			if !strings.Contains(got, "FOREIGN_SELF_RETIRED_P_SHRINK_OK") {
				t.Fatalf("opt=%s run %d: unexpected output: %q", opt, i, got)
			}
		}
	}
}
