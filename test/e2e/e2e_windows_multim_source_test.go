package e2e

const windowsMultiMSource = `package main

import (
	"runtime"
	"sync"
	"sync/atomic"
)

//llgo:link winGetTickCount64 stdcall.GetTickCount64
//llgo:nonblocking
func winGetTickCount64() uint64 { panic("llgo:link") }

func testMultiMOverlapHandshake() {
	numCPU := runtime.NumCPU()
	gomaxprocs := runtime.GOMAXPROCS(0)
	if numCPU < 2 {
		if winGetCurrentThreadId() == 0 {
			failCode("zero Win32 thread id", 0, 0, int(winGetLastError()))
		}
		return
	}

	const timeoutMs uint64 = 3000
	deadline := winGetTickCount64() + timeoutMs
	// phase: 0=init, 1=a_entered, 2=b_distinct_tid_ok, 3=a_timeout_or_error
	var phase atomic.Int32
	var curTidA atomic.Uint32
	var tidA atomic.Uint32
	var tidB atomic.Uint32
	var bDone atomic.Int32
	var bSameThreadHits atomic.Int32
	var wg sync.WaitGroup
	wg.Add(2)

	// Goroutine A records its Win32 OS thread ID and continuously occupies its M
	// without calling runtime.Gosched() until goroutine B proves concurrent
	// progress on a distinct Win32 OS thread or the deadline expires.
	go func() {
		defer wg.Done()
		aTID := winGetCurrentThreadId()
		curTidA.Store(aTID)
		tidA.Store(aTID)
		if aTID == 0 {
			phase.Store(3)
			return
		}
		phase.Store(1)
		for bDone.Load() == 0 && phase.Load() == 1 {
			if cur := winGetCurrentThreadId(); cur != 0 && cur != aTID {
				aTID = cur
				curTidA.Store(cur)
			}
			if winGetTickCount64() >= deadline {
				if phase.CompareAndSwap(1, 3) {
					tidA.Store(aTID)
				}
				return
			}
		}
	}()

	// Goroutine B waits for A to enter phase 1 and verifies it executes on a
	// distinct Win32 OS thread before releasing A.
	go func() {
		defer wg.Done()
		for {
			p := phase.Load()
			if p >= 2 {
				return
			}
			if winGetTickCount64() >= deadline {
				return
			}
			if p == 0 {
				runtime.Gosched()
				continue
			}
			bTID := winGetCurrentThreadId()
			tidB.Store(bTID)
			if bTID == 0 {
				phase.CompareAndSwap(1, 3)
				return
			}
			aTID := curTidA.Load()
			if aTID != 0 && bTID != aTID {
				if phase.CompareAndSwap(1, 2) {
					tidA.Store(aTID)
					tidB.Store(bTID)
					bDone.Store(1)
				}
				return
			}
			if bTID == aTID {
				bSameThreadHits.Add(1)
			}
			runtime.Gosched()
		}
	}()

	wg.Wait()
	gotPhase := phase.Load()
	gotA := tidA.Load()
	gotB := tidB.Load()
	if bDone.Load() != 1 || gotPhase != 2 || gotA == 0 || gotB == 0 || gotA == gotB {
		println(
			"fail: multim overlap handshake",
			"last_phase=", gotPhase,
			"tidA=", gotA,
			"tidB=", gotB,
			"same_tid_hits=", bSameThreadHits.Load(),
			"numCPU=", numCPU,
			"gomaxprocs=", gomaxprocs,
		)
		panic("multim overlap handshake")
	}
}

func testMultiMFutexAndThreads() {
	println("step:multim:start")
	runtime.GOMAXPROCS(4)

	testMultiMOverlapHandshake()
	println("step:multim:threads-ok")

	// Verify sync.Mutex contention across concurrent workers.
	const workers = 8
	const iters = 2000
	var mu sync.Mutex
	var shared int
	var wg sync.WaitGroup
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range iters {
				mu.Lock()
				shared++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if shared != workers*iters {
		failCode("mutex counter mismatch", shared, workers*iters, 0)
	}

	// Verify sync.Cond + STW GC storm exercising osFutexWait/Wake.
	var condMu sync.Mutex
	cond := sync.NewCond(&condMu)
	ready := false
	var condDone atomic.Int32
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			condMu.Lock()
			for !ready {
				cond.Wait()
			}
			condMu.Unlock()
			condDone.Add(1)
		}()
	}
	winSleepMs(5)
	runtime.GC()
	condMu.Lock()
	ready = true
	cond.Broadcast()
	condMu.Unlock()
	wg.Wait()
	if condDone.Load() != 4 {
		failCode("cond broadcast wake mismatch", int(condDone.Load()), 4, 0)
	}
	println("step:multim:cond-gc-ok")
}
`
