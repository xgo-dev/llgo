//go:build llgo && llgo_sched_stats && !wasm && !baremetal

package multicore

import (
	"io"
	"net"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	_ "unsafe"
)

//go:linkname schedStatsEnabled runtime.rtSchedStatsEnabled
func schedStatsEnabled() bool

//go:linkname readSchedStats runtime.rtReadSchedStats
func readSchedStats(suspends, parks, forcedPreemptions, futexWakes, netpollBreaks, watchdogWakes *uint64)

//go:linkname schedStatsSnapshot runtime.rtSchedStatsSnapshot
func schedStatsSnapshot() (runqPutLocal, runqPutGlobal, runqSteal, wakeP, parkM, syscallRetake uint64)

type schedStatsData struct {
	suspends          uint64
	parks             uint64
	forcedPreemptions uint64
	futexWakes        uint64
	netpollBreaks     uint64
	watchdogWakes     uint64
}

func snapshotSchedStats() schedStatsData {
	var s schedStatsData
	readSchedStats(&s.suspends, &s.parks, &s.forcedPreemptions, &s.futexWakes, &s.netpollBreaks, &s.watchdogWakes)
	return s
}

func (a schedStatsData) sub(b schedStatsData) schedStatsData {
	return schedStatsData{
		suspends:          a.suspends - b.suspends,
		parks:             a.parks - b.parks,
		forcedPreemptions: a.forcedPreemptions - b.forcedPreemptions,
		futexWakes:        a.futexWakes - b.futexWakes,
		netpollBreaks:     a.netpollBreaks - b.netpollBreaks,
		watchdogWakes:     a.watchdogWakes - b.watchdogWakes,
	}
}

func settleSchedForExactStats() {
	runtime.GC()
	time.Sleep(15 * time.Millisecond)
	for range 4 {
		runtime.Gosched()
	}
}

func TestLayer2SchedStatsExactCounts(t *testing.T) {
	if !schedStatsEnabled() {
		t.Fatal("rtSchedStatsEnabled() == false under -tags=llgo_sched_stats")
	}
	origProcs := runtime.GOMAXPROCS(0)
	defer runtime.GOMAXPROCS(origProcs)

	t.Run("NonBlockingHotPath_ExactZeroCounters", func(t *testing.T) {
		runtime.GOMAXPROCS(1)
		settleSchedForExactStats()

		ch := make(chan uint64, 4)
		var mu sync.Mutex
		var pool sync.Pool
		pool.New = func() any { return new(uint64) }
		pItem := new(uint64)
		pool.Put(pItem)
		tm := time.NewTimer(10 * time.Second)
		defer tm.Stop()

		var sink uint64
		before := snapshotSchedStats()
		for i := uint64(1); i <= 1000; i++ {
			ch <- i
			sink += <-ch

			mu.Lock()
			sink += i
			mu.Unlock()

			select {
			case ch <- i:
				sink += <-ch
			default:
				sink++
			}

			v := pool.Get().(*uint64)
			*v = i
			sink += *v
			pool.Put(v)
		}
		after := snapshotSchedStats()
		d := after.sub(before)

		if sink == 0 {
			t.Fatal("unexpected zero sink")
		}
		if d.suspends != 0 || d.parks != 0 || d.forcedPreemptions != 0 ||
			d.futexWakes != 0 || d.netpollBreaks != 0 || d.watchdogWakes != 0 {
			t.Fatalf("non-blocking hot path had non-zero scheduler counters: %+v", d)
		}
	})

	t.Run("GoschedSingleP_SoloZeroSuspendsAndPeerExactSuspends", func(t *testing.T) {
		runtime.GOMAXPROCS(1)
		settleSchedForExactStats()

		const yields = 256
		beforeSolo := snapshotSchedStats()
		for range yields {
			runtime.Gosched()
		}
		afterSolo := snapshotSchedStats()
		dSolo := afterSolo.sub(beforeSolo)

		if dSolo.suspends != 0 || dSolo.parks != 0 || dSolo.forcedPreemptions != 0 ||
			dSolo.futexWakes != 0 || dSolo.watchdogWakes != 0 {
			t.Fatalf("Gosched solo single-P unexpected counters: %+v", dSolo)
		}

		var turn, stop atomic.Uint64
		done := make(chan struct{})
		go func() {
			for stop.Load() == 0 {
				if turn.Load() == 1 {
					turn.Store(0)
				}
				runtime.Gosched()
			}
			close(done)
		}()
		for range 4 {
			turn.Store(1)
			for turn.Load() != 0 {
				runtime.Gosched()
			}
		}

		beforePeer := snapshotSchedStats()
		for range yields {
			turn.Store(1)
			for turn.Load() != 0 {
				runtime.Gosched()
			}
		}
		afterPeer := snapshotSchedStats()
		stop.Store(1)
		<-done

		dPeer := afterPeer.sub(beforePeer)
		if dPeer.suspends < 2*yields {
			t.Fatalf("Gosched 2-G single-P suspends=%d, want >= %d (delta=%+v)", dPeer.suspends, 2*yields, dPeer)
		}
		if dPeer.parks != 0 || dPeer.forcedPreemptions != 0 || dPeer.futexWakes != 0 || dPeer.watchdogWakes != 0 {
			t.Fatalf("Gosched 2-G single-P unexpected counters: %+v", dPeer)
		}
	})

	t.Run("IdleCoreCompute_ZeroForcedPreemptions", func(t *testing.T) {
		runtime.GOMAXPROCS(4)

		futureTimer := time.NewTimer(10 * time.Second)
		defer futureTimer.Stop()

		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("net.Listen: %v", err)
		}
		var acceptWG sync.WaitGroup
		acceptWG.Add(1)
		go func() {
			defer acceptWG.Done()
			c, aerr := ln.Accept()
			if aerr == nil && c != nil {
				_ = c.Close()
			}
		}()
		defer func() {
			_ = ln.Close()
			acceptWG.Wait()
		}()

		time.Sleep(25 * time.Millisecond)
		runtime.Gosched()

		before := snapshotSchedStats()
		start := time.Now()
		var acc uint64 = 1
		for time.Since(start) < 65*time.Millisecond {
			acc = computeBurnChunk(acc, 50_000)
		}
		after := snapshotSchedStats()
		d := after.sub(before)

		if acc == 0 {
			t.Fatal("unexpected zero compute checksum")
		}
		if d.forcedPreemptions != 0 || d.suspends != 0 || d.parks != 0 {
			t.Fatalf("idle-core compute triggered unexpected scheduler counters: %+v", d)
		}
	})

	t.Run("SaturatedSingleP_ForcedPreemption", func(t *testing.T) {
		runtime.GOMAXPROCS(1)
		settleSchedForExactStats()

		started := make(chan struct{}, 1)
		var stop atomic.Bool
		var sink atomic.Uint64
		var wg sync.WaitGroup

		before := snapshotSchedStats()
		wg.Add(1)
		go func() {
			defer wg.Done()
			started <- struct{}{}
			acc := uint64(5)
			for !stop.Load() {
				acc = computeBurnChunk(acc, 4096)
			}
			sink.Store(acc)
		}()

		<-started
		stop.Store(true)
		wg.Wait()
		after := snapshotSchedStats()
		d := after.sub(before)

		if sink.Load() == 0 {
			t.Fatal("spinner returned zero checksum")
		}
		if d.forcedPreemptions < 1 || d.suspends < 1 {
			t.Fatalf("saturated GOMAXPROCS(1) expected forcedPreemptions>=1 and suspends>=1, got %+v", d)
		}
		if d.watchdogWakes != 0 {
			t.Fatalf("unexpected watchdogWakes=%d on saturated single-P test", d.watchdogWakes)
		}
	})

	t.Run("ChannelPingPong_SingleAndDualP", func(t *testing.T) {
		// Single-P ping-pong: every round-trip parks/suspends both sides with 0 futexWakes.
		runtime.GOMAXPROCS(1)
		settleSchedForExactStats()

		const hops1 = 128
		ping := make(chan uint64)
		pong := make(chan uint64)
		done := make(chan struct{})
		go func() {
			defer close(done)
			for v := range ping {
				pong <- v + 1
			}
		}()
		// Warm up one exchange so peer is parked on <-ping before snapshot.
		ping <- 1
		<-pong

		before := snapshotSchedStats()
		var v uint64 = 1
		for range hops1 {
			ping <- v
			v = <-pong
		}
		after := snapshotSchedStats()
		close(ping)
		<-done

		d1 := after.sub(before)
		if v != hops1+1 {
			t.Fatalf("single-P ping-pong checksum=%d, want %d", v, hops1+1)
		}
		if d1.suspends < 2*hops1 || d1.parks < 2*hops1 {
			t.Fatalf("single-P ping-pong expected suspends,parks >= %d, got %+v", 2*hops1, d1)
		}
		if d1.forcedPreemptions != 0 || d1.futexWakes != 0 || d1.watchdogWakes != 0 {
			t.Fatalf("single-P ping-pong unexpected counters: %+v", d1)
		}

		// Dual-P ping-pong: verify exact suspend/park lower bounds and 0 watchdog wakes.
		runtime.GOMAXPROCS(2)
		settleSchedForExactStats()

		const hops2 = 256
		ping2 := make(chan uint64)
		pong2 := make(chan uint64)
		done2 := make(chan struct{})
		go func() {
			defer close(done2)
			for x := range ping2 {
				pong2 <- x + 1
			}
		}()
		ping2 <- 1
		<-pong2

		before2 := snapshotSchedStats()
		v = 1
		for range hops2 {
			ping2 <- v
			v = <-pong2
		}
		after2 := snapshotSchedStats()
		close(ping2)
		<-done2

		d2 := after2.sub(before2)
		if v != hops2+1 {
			t.Fatalf("dual-P ping-pong checksum=%d, want %d", v, hops2+1)
		}
		if d2.suspends < hops2 || d2.parks > d2.suspends || d2.parks < hops2/2 {
			t.Fatalf("dual-P ping-pong expected suspends>=%d and %d<=parks<=suspends, got %+v", hops2, hops2/2, d2)
		}
		if d2.watchdogWakes != 0 {
			t.Fatalf("dual-P ping-pong unexpected watchdogWakes=%d (%+v)", d2.watchdogWakes, d2)
		}
		t.Logf("ping-pong P1=%+v P2=%+v", d1, d2)
	})

	t.Run("FanoutCloseChan_BatchedWakePN", func(t *testing.T) {
		runtime.GOMAXPROCS(4)
		const waiters = 64
		gate := make(chan struct{})
		var armed atomic.Int32
		var wg sync.WaitGroup
		wg.Add(waiters)
		for range waiters {
			go func() {
				defer wg.Done()
				armed.Add(1)
				<-gate
			}()
		}
		deadline := time.Now().Add(5 * time.Second)
		for armed.Load() < waiters {
			if time.Now().After(deadline) {
				close(gate)
				t.Fatalf("timed out arming waiters: %d/%d", armed.Load(), waiters)
			}
			runtime.Gosched()
		}
		// Allow all waiters to finish parking and idle workers to settle.
		time.Sleep(15 * time.Millisecond)

		before := snapshotSchedStats()
		beforePut, _, _, beforeWakeP, _, _ := schedStatsSnapshot()
		close(gate)
		wg.Wait()
		after := snapshotSchedStats()
		afterPut, _, _, afterWakeP, _, _ := schedStatsSnapshot()
		d := after.sub(before)

		if d.watchdogWakes != 0 {
			t.Fatalf("fanout close(ch) triggered watchdogWakes=%d (%+v)", d.watchdogWakes, d)
		}
		// rtWakePN batches wakeups for at most GOMAXPROCS-1 idle workers instead
		// of firing 64 per-waiter futex wakes.
		if d.futexWakes > 16 {
			t.Fatalf("fanout close(ch) emitted excessive futexWakes=%d (want <=16 with rtWakePN; wakeP=%d runqPutLocal=%d)",
				d.futexWakes, afterWakeP-beforeWakeP, afterPut-beforePut)
		}
		t.Logf("fanout close(ch) 64 waiters on P=4: futexWakes=%d wakeP=%d runqPutLocal=%d watchdogWakes=%d",
			d.futexWakes, afterWakeP-beforeWakeP, afterPut-beforePut, d.watchdogWakes)
	})

	t.Run("NetpollInterrupt_CountsNetpollBreak", func(t *testing.T) {
		runtime.GOMAXPROCS(2)
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("net.Listen: %v", err)
		}
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			c, aerr := ln.Accept()
			if aerr == nil && c != nil {
				_ = c.Close()
			}
		}()

		time.Sleep(20 * time.Millisecond)
		before := snapshotSchedStats()
		_ = ln.Close()
		wg.Wait()
		after := snapshotSchedStats()
		d := after.sub(before)

		if d.netpollBreaks < 1 {
			t.Fatalf("closing blocked TCP listener expected netpollBreaks>=1, got %+v", d)
		}
		if d.watchdogWakes != 0 {
			t.Fatalf("netpoll close triggered watchdogWakes=%d (%+v)", d.watchdogWakes, d)
		}
		t.Logf("netpoll close: netpollBreaks=%d futexWakes=%d", d.netpollBreaks, d.futexWakes)
	})

	t.Run("TCPPingPong_DirectHandoffZeroBreakStorm", func(t *testing.T) {
		runtime.GOMAXPROCS(2)
		settleSchedForExactStats()

		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("net.Listen: %v", err)
		}
		defer ln.Close()

		var srvWG sync.WaitGroup
		srvWG.Add(1)
		go func() {
			defer srvWG.Done()
			c, aerr := ln.Accept()
			if aerr != nil {
				return
			}
			defer c.Close()
			var buf [8]byte
			for {
				if _, rerr := io.ReadFull(c, buf[:]); rerr != nil {
					return
				}
				buf[0]++
				if _, werr := c.Write(buf[:]); werr != nil {
					return
				}
			}
		}()

		conn, err := net.Dial("tcp", ln.Addr().String())
		if err != nil {
			t.Fatalf("net.Dial: %v", err)
		}
		defer func() {
			_ = conn.Close()
			srvWG.Wait()
		}()

		var msg [8]byte
		// Warm up connection and let idle worker settle before taking stats.
		for range 16 {
			if _, err := conn.Write(msg[:]); err != nil {
				t.Fatalf("warmup write: %v", err)
			}
			if _, err := io.ReadFull(conn, msg[:]); err != nil {
				t.Fatalf("warmup read: %v", err)
			}
		}

		const rtts = 512
		before := snapshotSchedStats()
		_, _, _, beforeWakeP, beforeParkM, _ := schedStatsSnapshot()
		for range rtts {
			if _, err := conn.Write(msg[:]); err != nil {
				t.Fatalf("write: %v", err)
			}
			if _, err := io.ReadFull(conn, msg[:]); err != nil {
				t.Fatalf("read: %v", err)
			}
		}
		after := snapshotSchedStats()
		_, _, _, afterWakeP, afterParkM, _ := schedStatsSnapshot()
		d := after.sub(before)
		dWakeP := afterWakeP - beforeWakeP
		dParkM := afterParkM - beforeParkM

		// Batched netpoll direct handoff + empty-runq worker-loop skip must
		// eliminate the self-netpollBreak and wakeP/futexWake storm.
		if d.netpollBreaks > 8 {
			t.Fatalf("TCP ping-pong (%d RTTs) emitted excessive netpollBreaks=%d (want <=8; stats=%+v)", rtts, d.netpollBreaks, d)
		}
		if dWakeP > 64 {
			t.Fatalf("TCP ping-pong (%d RTTs) emitted excessive wakeP=%d (want <=64; parkM=%d stats=%+v)", rtts, dWakeP, dParkM, d)
		}
		if d.futexWakes > 64 {
			t.Fatalf("TCP ping-pong (%d RTTs) emitted excessive futexWakes=%d (want <=64; stats=%+v)", rtts, d.futexWakes, d)
		}
		if d.watchdogWakes != 0 {
			t.Fatalf("TCP ping-pong triggered watchdogWakes=%d (%+v)", d.watchdogWakes, d)
		}
		t.Logf("TCP ping-pong (%d RTTs, P=2): wakeP=%d parkM=%d futexWakes=%d netpollBreaks=%d susp=%d parks=%d",
			rtts, dWakeP, dParkM, d.futexWakes, d.netpollBreaks, d.suspends, d.parks)
	})
}
