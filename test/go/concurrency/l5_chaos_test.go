package concurrency_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"iter"
	"net"
	"reflect"
	"runtime"
	"runtime/debug"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

//go:noinline
func spawnL5EarlyPull(rid int, iterDefers, iterEarlyClean *atomic.Int64, iterCh chan<- transferredPull, firstErr *atomic.Pointer[string]) {
	sentinel := newGraphLeaf(uint64(rid+9000), 5)
	runtime.AddCleanup(sentinel, func(c *atomic.Int64) { c.Add(1) }, iterEarlyClean)
	df := new(atomic.Int32)
	next, stop := iter.Pull(func(yield func(*pullItem) bool) {
		defer func() {
			df.Add(1)
			iterDefers.Add(1)
		}()
		for k := 0; k < 6; k++ {
			if !verifyGraphLeaf(sentinel) || !yield(makePullItem(k)) {
				return
			}
		}
	})
	if it, ok := next(); !ok || !verifyPullItem(it, 0) {
		recordFirstErr(firstErr, "L5 iter early setup %d failed", rid)
		stop()
		return
	}
	iterCh <- transferredPull{round: rid, next: next, stop: stop, deferRan: df, panicAt: -2}
}

// TestL5_HighDensityAllSubsystemsChaos launches 64-96+ simultaneous goroutines
// (scaled safely under -race TSan and amplified under LLGO_STRESS=1) exercising
// all 8 runtime and stdlib subsystems concurrently under GOGC=10 (or stricter
// GOGC if already set lower in env):
//
//	(a) pointer-graph mutation + canary verification;
//	(b) loopback TCP echo pool with per-message CRC32 verification;
//	(c) concurrent reflect.MakeFunc + encoding/json + sync.Pool;
//	(d) timer create/reset/stop churn;
//	(e) iter.Pull cross-M migration + mid-stream panic/recover + abandonment;
//	(f) runtime.AddCleanup / runtime.SetFinalizer allocation & reclamation;
//	(g) concurrent runtime.Stack(buf, true) + runtime.Callers snapshots;
//	(h) short LockOSThread / UnlockOSThread worker churn.
func TestL5_HighDensityAllSubsystemsChaos(t *testing.T) {
	if runtime.GOARCH == "wasm" {
		t.Skip("loopback TCP sockets and multi-M chaos are not supported on wasm")
	}

	origGC := debug.SetGCPercent(10)
	if origGC > 0 && origGC < 10 {
		debug.SetGCPercent(origGC)
	}
	defer debug.SetGCPercent(origGC)

	// Worker counts: 76 normal (+ TCP server & LockOSThread peer goroutines -> ~90),
	// 32 under -race TSan, 128 under LLGO_STRESS=1.
	graphMutWorkers, graphRdrWorkers, graphOps := stressScale(12, 4, 20), stressScale(12, 4, 20), stressScale(48, 20, 120)
	tcpClients, tcpMsgs := stressScale(8, 4, 12), stressScale(12, 6, 24)
	reflectWorkers, reflectOps := stressScale(10, 4, 16), stressScale(24, 10, 60)
	timerWorkers, timerOps := stressScale(8, 4, 14), stressScale(36, 14, 90)
	iterProducers, iterConsumers, iterRounds := stressScale(4, 2, 8), stressScale(6, 3, 12), stressScale(6, 3, 14)
	cleanupWorkers, cleanupPerWorker := stressScale(6, 2, 10), stressScale(10, 5, 20)
	stackWorkers, stackOps := stressScale(4, 2, 6), stressScale(10, 4, 20)
	lockWorkers, lockOps := stressScale(6, 3, 10), stressScale(14, 6, 30)

	var firstErr atomic.Pointer[string]
	var stopReaders atomic.Bool
	var graphWrites, graphReads, tcpEchoed, reflectDone atomic.Int64
	var timerFired, timerStopped, iterConsumed, iterDefers atomic.Int64
	var iterEarlyTotal, iterEarlyClean, allocCleanups, cleanupsFired atomic.Int64
	var finsFired, stackSnaps, lockCompleted atomic.Int64

	diag := func() string {
		return fmt.Sprintf("graphW=%d graphR=%d tcp=%d reflect=%d timerF=%d timerS=%d iter=%d clean=%d/%d fin=%d/%d stacks=%d locked=%d",
			graphWrites.Load(), graphReads.Load(), tcpEchoed.Load(), reflectDone.Load(),
			timerFired.Load(), timerStopped.Load(), iterConsumed.Load(),
			cleanupsFired.Load(), allocCleanups.Load(), finsFired.Load(), allocCleanups.Load(),
			stackSnaps.Load(), lockCompleted.Load())
	}

	cancelWatchdog := requireDeadline(t, deadlineScale(25*time.Second), "L5_chaos_storm", diag)
	defer cancelWatchdog()

	cluster := newGraphCluster(32, 8, 16)
	srv := startLoopbackEchoServer(t, 0x2468ace0, &firstErr)
	sharedFn := makeDynamicReducer()
	bufPool := sync.Pool{New: func() any { return bytes.NewBuffer(make([]byte, 0, 256)) }}
	ops := []any{opScale{factor: 3}, opShift{offset: 11}, opMix{salt: 0x3c}}

	start := make(chan struct{})
	var workWG, rdrWG sync.WaitGroup

	// (a) Pointer-graph readers + mutators.
	for r := 0; r < graphRdrWorkers; r++ {
		rdrWG.Add(1)
		rid := r
		go func() {
			defer rdrWG.Done()
			<-start
			for step := 0; !stopReaders.Load(); step++ {
				if ok, msg := cluster.verifyStep(rid, step); !ok {
					recordFirstErr(&firstErr, "L5 %s", msg)
					return
				}
				graphReads.Add(1)
				if step&7 == 7 {
					runtime.Gosched()
				}
			}
		}()
	}
	for m := 0; m < graphMutWorkers; m++ {
		workWG.Add(1)
		mid := m
		go func() {
			defer workWG.Done()
			<-start
			for step := 1; step <= graphOps; step++ {
				cluster.mutateStep(mid, step)
				graphWrites.Add(1)
				if step&15 == 0 {
					runtime.Gosched()
				}
			}
		}()
	}

	// (b) Loopback TCP clients with per-message CRC32 verification.
	for c := 0; c < tcpClients; c++ {
		workWG.Add(1)
		cid := c
		go func() {
			defer workWG.Done()
			<-start
			conn, err := net.DialTimeout("tcp", srv.addr(), deadlineScale(5*time.Second))
			if err != nil {
				recordFirstErr(&firstErr, "L5 tcp client %d dial: %v", cid, err)
				return
			}
			defer conn.Close()
			for m := 0; m < tcpMsgs; m++ {
				_ = conn.SetDeadline(time.Now().Add(deadlineScale(8 * time.Second)))
				seq := uint32(cid*1000 + m + 1)
				payload := []byte(fmt.Sprintf("l5-tcp-%d-%d", cid, m))
				if _, err := conn.Write(encodeFrame(seq, payload)); err != nil {
					recordFirstErr(&firstErr, "L5 tcp client %d write: %v", cid, err)
					return
				}
				gotSeq, gotPayload, err := readFrame(conn)
				if err != nil || gotSeq != (seq^0x2468ace0) || !bytes.Equal(gotPayload, payload) {
					recordFirstErr(&firstErr, "L5 tcp client %d echo err=%v seq=%x", cid, err, gotSeq)
					return
				}
				tcpEchoed.Add(1)
			}
		}()
	}

	// (c) Concurrent reflect.MakeFunc + encoding/json + sync.Pool.
	for w := 0; w < reflectWorkers; w++ {
		workWG.Add(1)
		wid := w
		go func() {
			defer workWG.Done()
			<-start
			localFn := makeDynamicReducer()
			for i := 0; i < reflectOps; i++ {
				nums := []int{wid + 1, i + 2, (wid ^ i) + 3}
				tag := fmt.Sprintf("l5-%d-%d", wid, i)
				fn := sharedFn
				if i&1 == 1 {
					fn = localFn
				}
				res := fn.Call([]reflect.Value{reflect.ValueOf(i + 1), reflect.ValueOf(tag), reflect.ValueOf(nums)})
				sum := int(res[0].Int())
				wantSum := (i + 1) + nums[0] + nums[1] + nums[2]
				if sum != wantSum || !res[2].IsNil() {
					recordFirstErr(&firstErr, "L5 MakeFunc mismatch got=%d want=%d", sum, wantSum)
					return
				}
				score, label := ops[(wid+i)%len(ops)].(payloadOp).Apply(sum, res[1].String())
				raw, err := json.Marshal(jsonEnvelope{Worker: wid, Iter: i, Tag: label, Score: score, Values: nums})
				if err != nil {
					recordFirstErr(&firstErr, "L5 json.Marshal: %v", err)
					return
				}
				buf := bufPool.Get().(*bytes.Buffer)
				buf.Reset()
				buf.Write(raw)
				var dec jsonEnvelope
				err = json.Unmarshal(buf.Bytes(), &dec)
				buf.Reset()
				bufPool.Put(buf)
				if err != nil || dec.Score != score || dec.Tag != label {
					recordFirstErr(&firstErr, "L5 json.Unmarshal mismatch err=%v", err)
					return
				}
				reflectDone.Add(1)
			}
		}()
	}

	// (d) Timer create/reset/stop churn.
	for tw := 0; tw < timerWorkers; tw++ {
		workWG.Add(1)
		go func() {
			defer workWG.Done()
			<-start
			tm := time.NewTimer(time.Hour)
			defer tm.Stop()
			for i := 0; i < timerOps; i++ {
				if i%12 == 0 {
					tm.Reset(500 * time.Microsecond)
					<-tm.C
					timerFired.Add(1)
				} else {
					tm.Reset(time.Duration(10+i%30) * time.Millisecond)
					if tm.Stop() {
						timerStopped.Add(1)
					} else {
						select {
						case <-tm.C:
							timerFired.Add(1)
						default:
						}
					}
				}
			}
		}()
	}

	// (e) iter.Pull cross-M migration + panic/recover + early stop + abandonment.
	iterCh := make(chan transferredPull, 16)
	var iterProdWG sync.WaitGroup
	for p := 0; p < iterProducers; p++ {
		iterProdWG.Add(1)
		workWG.Add(1)
		pid := p
		go func() {
			defer workWG.Done()
			defer iterProdWG.Done()
			<-start
			if pid == 0 {
				spawnUnstoppedAbandonedPull(9900)
			}
			for r := 0; r < iterRounds; r++ {
				rid := pid*100 + r
				if r%3 == 2 {
					iterEarlyTotal.Add(1)
					spawnL5EarlyPull(rid, &iterDefers, &iterEarlyClean, iterCh, &firstErr)
					continue
				}
				panicAt := -1
				if r%3 == 1 {
					panicAt = 3
				}
				df := new(atomic.Int32)
				next, stop := iter.Pull(func(yield func(*pullItem) bool) {
					defer func() { df.Add(1); iterDefers.Add(1) }()
					for k := 0; k < 6; k++ {
						if panicAt >= 0 && k == panicAt {
							panic(fmt.Sprintf("l5-iter-panic-%d", rid))
						}
						if !yield(makePullItem(k)) {
							return
						}
					}
				})
				if it, ok := next(); !ok || !verifyPullItem(it, 0) {
					recordFirstErr(&firstErr, "L5 iter setup %d failed", rid)
					stop()
					return
				}
				iterCh <- transferredPull{round: rid, next: next, stop: stop, deferRan: df, expectCount: 6, panicAt: panicAt}
			}
		}()
	}
	go func() { iterProdWG.Wait(); close(iterCh) }()
	for c := 0; c < iterConsumers; c++ {
		workWG.Add(1)
		go func() {
			defer workWG.Done()
			<-start
			for tp := range iterCh {
				if err := consumeL5Pull(tp); err != "" {
					recordFirstErr(&firstErr, "%s", err)
					return
				}
				iterConsumed.Add(1)
			}
		}()
	}

	// (f) AddCleanup + SetFinalizer allocators.
	for cw := 0; cw < cleanupWorkers; cw++ {
		workWG.Add(1)
		wid := cw
		go func() {
			defer workWG.Done()
			<-start
			for i := 0; i < cleanupPerWorker; i++ {
				allocChurnCleanupAndFin(wid*1000+i, &cleanupsFired, &finsFired)
				allocCleanups.Add(1)
				if i&3 == 3 {
					runtime.Gosched()
				}
			}
		}()
	}

	// (g) Concurrent runtime.Stack(buf, true) + runtime.Callers snapshots.
	for sw := 0; sw < stackWorkers; sw++ {
		workWG.Add(1)
		go func() {
			defer workWG.Done()
			<-start
			buf := make([]byte, 32<<10)
			var pcs [24]uintptr
			for i := 0; i < stackOps; i++ {
				n := runtime.Stack(buf, true)
				if n <= 0 || !strings.Contains(string(buf[:n]), "goroutine ") {
					recordFirstErr(&firstErr, "L5 invalid runtime.Stack len=%d", n)
					return
				}
				if nc := runtime.Callers(1, pcs[:]); nc <= 0 {
					recordFirstErr(&firstErr, "L5 runtime.Callers returned %d", nc)
					return
				}
				stackSnaps.Add(1)
				runtime.Gosched()
			}
		}()
	}

	// (h) Short LockOSThread / UnlockOSThread channel ping-pong workers.
	for lw := 0; lw < lockWorkers; lw++ {
		workWG.Add(1)
		wid := lw + 1
		go func() {
			defer workWG.Done()
			<-start
			for step := 1; step <= lockOps; step++ {
				runtime.LockOSThread()
				pinned := osThreadID()
				req := make(chan int)
				resp := make(chan int, 1)
				peerDone := make(chan struct{})
				go func() { defer close(peerDone); resp <- (<-req) + 19 }()
				val := wid*100 + step
				req <- val
				got := <-resp
				<-peerDone
				cur := osThreadID()
				runtime.Gosched()
				runtime.UnlockOSThread()
				if got != val+19 {
					recordFirstErr(&firstErr, "L5 locked chan reply=%d want=%d", got, val+19)
					return
				}
				if pinned != 0 && cur != pinned {
					recordFirstErr(&firstErr, "L5 LockOSThread migrated TID %d -> %d", pinned, cur)
					return
				}
				lockCompleted.Add(1)
			}
		}()
	}

	close(start)
	waitWGTimeout(t, &workWG, deadlineScale(20*time.Second), "L5_chaos_workers", diag)
	stopReaders.Store(true)
	waitWGTimeout(t, &rdrWG, deadlineScale(5*time.Second), "L5_chaos_readers", diag)
	srv.closeAndWait(t, "L5_chaos_tcp_shutdown", diag)
	checkFirstErr(t, &firstErr)

	wantClean, wantIterEarly := allocCleanups.Load(), iterEarlyTotal.Load()
	for attempt := 0; attempt < 40; attempt++ {
		if cleanupsFired.Load() >= wantClean && finsFired.Load() >= wantClean && iterEarlyClean.Load() >= wantIterEarly {
			break
		}
		runtime.GC()
		runtime.Gosched()
		tm := time.NewTimer(5 * time.Millisecond)
		<-tm.C
	}

	cluster.verifyAllPostGC(t, "L5")
	wantIter := int64(iterProducers * iterRounds)
	if graphWrites.Load() != int64(graphMutWorkers*graphOps) || graphReads.Load() == 0 ||
		tcpEchoed.Load() != int64(tcpClients*tcpMsgs) ||
		reflectDone.Load() != int64(reflectWorkers*reflectOps) ||
		timerFired.Load() == 0 || timerStopped.Load() == 0 ||
		iterConsumed.Load() != wantIter || iterDefers.Load() != wantIter ||
		iterEarlyClean.Load() != wantIterEarly ||
		cleanupsFired.Load() != wantClean || finsFired.Load() != wantClean ||
		stackSnaps.Load() != int64(stackWorkers*stackOps) ||
		lockCompleted.Load() != int64(lockWorkers*lockOps) {
		t.Fatalf("L5 conservation mismatch (%s; iterDefers=%d/%d iterEarlyClean=%d/%d)",
			diag(), iterDefers.Load(), wantIter, iterEarlyClean.Load(), wantIterEarly)
	}
}
