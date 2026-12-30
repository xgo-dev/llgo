package overlay_test

import (
	"strings"
	"testing"
	"time"
)

// TestConcurrentGCMarkRuntimeStressAndLatency compiles and executes real native
// LLGo binaries to stress concurrent tri-color marking end-to-end:
//  1. Multi-goroutine pointer-graph churn across slices, maps, channels,
//     interfaces, closures, reflect.Value.Set, atomic.Pointer, Pinner, weak
//     pointers, SetFinalizer child resurrection, AddCleanup, explicit
//     runtime.GC(), and dynamic GOMAXPROCS transitions.
//  2. Bounded heap growth and mutator mark assist under GOMEMLIMIT + GOGC=off.
//  3. STW pause latency comparison (GOMAXPROCS=4 concurrent marking vs
//     GOMAXPROCS=1 full-STW marking) on an identical large live pointer graph.
//  4. GOMAXPROCS=1 synchronous STW fallback + explicit runtime.GC().
func TestConcurrentGCMarkRuntimeStressAndLatency(t *testing.T) {
	llgoBin, cacheDir := getConcTestLLGO(t)

	t.Run("MultiGoroutineMutationFinalizersWeakAndPinner", func(t *testing.T) {
		t.Parallel()
		const src = `package main

import (
	"fmt"
	"reflect"
	"runtime"
	"sync"
	"sync/atomic"
	"unsafe"
	"weak"
)

//go:linkname readGCConcStats runtime.rtReadGCConcStats
func readGCConcStats(cycles, markedBytes, bgBytes, assistBytes, lastSTW1Ns, lastSTW2Ns, lastMarkNs *uint64)

type graphNode struct {
	id    uint64
	magic uint64
	left  *graphNode
	right *graphNode
	iface any
	fn    func() uint64
	data  [6]uint64
}

const nodeMagic uint64 = 0x5A17C0FFEE123456

func newNode(id uint64) *graphNode {
	n := &graphNode{id: id, magic: nodeMagic}
	for i := range n.data {
		n.data[i] = id*31 + uint64(i)*17
	}
	v := id
	n.iface = &v
	n.fn = func() uint64 { return v ^ nodeMagic }
	return n
}

func checkNode(n *graphNode) {
	if n == nil {
		return
	}
	if n.magic != nodeMagic {
		panic(fmt.Sprintf("corrupted magic=%x id=%d", n.magic, n.id))
	}
	for i := range n.data {
		want := n.id*31 + uint64(i)*17
		if n.data[i] != want {
			panic(fmt.Sprintf("corrupted data[%d]=%d want=%d id=%d", i, n.data[i], want, n.id))
		}
	}
	if n.fn == nil || n.fn() != (n.id^nodeMagic) {
		panic(fmt.Sprintf("corrupted closure on id=%d", n.id))
	}
	if p, ok := n.iface.(*uint64); !ok || p == nil || *p != n.id {
		panic(fmt.Sprintf("corrupted iface on id=%d", n.id))
	}
}

type resParent struct {
	child *graphNode
	tag   uint64
}

var (
	resMu      sync.Mutex
	resurrect  []*graphNode
	finCount   atomic.Int64
	cleanCount atomic.Int64
)

func main() {
	runtime.GOMAXPROCS(4)

	pinned := newNode(999001)
	var pinner runtime.Pinner
	pinner.Pin(pinned)
	defer pinner.Unpin()
	liveWeak := weak.Make(pinned)

	const nTracked = 64
	deadWeaks := make([]weak.Pointer[graphNode], nTracked)
	func() {
		for i := 0; i < nTracked; i++ {
			dn := newNode(uint64(800000 + i))
			deadWeaks[i] = weak.Make(dn)

			p := &resParent{child: newNode(uint64(700000 + i)), tag: uint64(i)}
			runtime.SetFinalizer(p, func(obj *resParent) {
				finCount.Add(1)
				resMu.Lock()
				resurrect = append(resurrect, obj.child)
				resMu.Unlock()
			})

			cobj := newNode(uint64(600000 + i))
			runtime.AddCleanup(cobj, func(v uint64) {
				if v != nodeMagic {
					panic("bad cleanup arg")
				}
				cleanCount.Add(1)
			}, nodeMagic)
		}
	}()

	const numWorkers = 8
	const slotsPerWorker = 128
	var sharedAtomics [numWorkers]atomic.Pointer[graphNode]
	sharedSlice := make([]*graphNode, numWorkers*slotsPerWorker)
	for i := range sharedSlice {
		sharedSlice[i] = newNode(uint64(i + 1))
	}
	for i := 0; i < numWorkers; i++ {
		sharedAtomics[i].Store(newNode(uint64(10000 + i)))
	}

	ch := make(chan *graphNode, 64)
	var wg sync.WaitGroup
	var mu sync.Mutex
	sharedMap := make(map[int]*graphNode, 256)
	for i := 0; i < 128; i++ {
		sharedMap[i] = newNode(uint64(20000 + i))
	}

	done := make(chan struct{})
	var ctrlWG sync.WaitGroup
	ctrlWG.Add(1)
	go func() {
		defer ctrlWG.Done()
		seq := []int{4, 2, 4, 3, 4}
		idx := 0
		for {
			select {
			case <-done:
				runtime.GOMAXPROCS(4)
				return
			default:
				runtime.GOMAXPROCS(seq[idx%len(seq)])
				idx++
				if idx%2 == 0 {
					runtime.GC()
				}
				runtime.Gosched()
			}
		}
	}()

	for w := 0; w < numWorkers; w++ {
		wg.Add(1)
		go func(wid int) {
			defer wg.Done()
			base := wid * slotsPerWorker
			for iter := 0; iter < 1200; iter++ {
				id := uint64(wid*100000 + iter + 1)
				a := newNode(id)
				b := newNode(id + 5000000)
				a.left = b
				b.right = a

				idx := base + (iter % slotsPerWorker)
				old := sharedSlice[idx]
				sharedSlice[idx] = a
				checkNode(old)

				prev := sharedAtomics[wid].Swap(b)
				checkNode(prev)

				if iter%7 == 0 {
					tmp := &graphNode{id: id, magic: nodeMagic}
					reflect.ValueOf(&tmp.left).Elem().Set(reflect.ValueOf(b))
					checkNode(tmp.left)
				}

				if iter%5 == 0 {
					mu.Lock()
					k := (wid*31 + iter) & 127
					oldM := sharedMap[k]
					sharedMap[k] = a
					mu.Unlock()
					checkNode(oldM)
				}
				select {
				case ch <- b:
				default:
					select {
					case got := <-ch:
						checkNode(got)
					default:
					}
				}

				junk := make([]*graphNode, 32)
				junk[0] = newNode(id + 9000000)
				_ = junk
			}
		}(w)
	}
	wg.Wait()
	close(done)
	ctrlWG.Wait()
	runtime.GOMAXPROCS(4)

	for {
		select {
		case got := <-ch:
			checkNode(got)
		default:
			goto drained
		}
	}
drained:
	runtime.GC()
	runtime.GC()

	for _, n := range sharedSlice {
		checkNode(n)
		checkNode(n.left)
	}
	for i := range sharedAtomics {
		checkNode(sharedAtomics[i].Load())
	}
	for _, n := range sharedMap {
		checkNode(n)
	}
	checkNode(pinned)
	if liveWeak.Value() != pinned {
		panic("live weak pointer cleared prematurely")
	}
	deadCleared := 0
	for i := range deadWeaks {
		if deadWeaks[i].Value() == nil {
			deadCleared++
		}
	}
	if deadCleared < nTracked/2 {
		panic(fmt.Sprintf("too few dead weak pointers cleared: %d/%d", deadCleared, nTracked))
	}

	resMu.Lock()
	resN := len(resurrect)
	for _, child := range resurrect {
		checkNode(child)
	}
	resMu.Unlock()
	if finCount.Load() == 0 || resN == 0 {
		panic(fmt.Sprintf("finalizer resurrection did not fire: fin=%d res=%d", finCount.Load(), resN))
	}
	if cleanCount.Load() == 0 {
		panic("cleanups did not fire")
	}

	var cycles, marked, bg, assist, stw1, stw2, wall uint64
	readGCConcStats(&cycles, &marked, &bg, &assist, &stw1, &stw2, &wall)
	fmt.Printf("METRIC cycles=%d marked=%d bg=%d assist=%d stw1=%d stw2=%d wall=%d fin=%d res=%d clean=%d deadWeak=%d\n",
		cycles, marked, bg, assist, stw1, stw2, wall, finCount.Load(), resN, cleanCount.Load(), deadCleared)
	runtime.KeepAlive(pinned)
	_ = unsafe.Pointer(pinned)
}
`
		bin := compileLLGOProgram(t, llgoBin, cacheDir, src)
		out := runCompiledProgram(t, bin, nil, []string{"GOMAXPROCS=4", "GOGC=25"}, 60*time.Second)
		t.Logf("stress output:\n%s", strings.TrimSpace(out))
		m := parseKeyValueMetrics(t, out)
		if m["cycles"] == 0 || m["marked"] == 0 || m["bg"]+m["assist"] == 0 {
			t.Fatalf("expected concurrent marking activity, got metrics=%v", m)
		}
	})

	t.Run("GOMEMLIMITBoundedHeapAndMutatorAssist", func(t *testing.T) {
		t.Parallel()
		const src = `package main

import (
	"fmt"
	"runtime"
	"sync"
)

//go:linkname readGCConcStats runtime.rtReadGCConcStats
func readGCConcStats(cycles, markedBytes, bgBytes, assistBytes, lastSTW1Ns, lastSTW2Ns, lastMarkNs *uint64)

type item struct {
	id   uint64
	next *item
	buf  [14]uint64
}

func main() {
	runtime.GOMAXPROCS(4)

	// Retain a ~3 MiB live pointer graph.
	const anchorCount = 24000
	anchor := make([]*item, anchorCount)
	for i := 0; i < anchorCount; i++ {
		it := &item{id: uint64(i + 1)}
		it.buf[0] = uint64(i) ^ 0xCAFEBABE12345678
		if i > 0 {
			it.next = anchor[i-1]
		}
		anchor[i] = it
	}

	// Allocate ~140 MiB of transient 2-node pointer pairs across 4 goroutines
	// with GOGC=off and GOMEMLIMIT=24MiB so concurrent marking + assist bound heap.
	var peakAlloc uint64
	var peakMu sync.Mutex
	var wg sync.WaitGroup
	for w := 0; w < 4; w++ {
		wg.Add(1)
		go func(wid int) {
			defer wg.Done()
			ring := make([]*item, 64)
			for i := 0; i < 140000; i++ {
				child := &item{id: uint64(wid*1000000 + i*2 + 1)}
				it := &item{id: uint64(wid*1000000 + i*2), next: child}
				ring[i&63] = it
				if i&2047 == 0 {
					var ms runtime.MemStats
					runtime.ReadMemStats(&ms)
					peakMu.Lock()
					if ms.HeapAlloc > peakAlloc {
						peakAlloc = ms.HeapAlloc
					}
					peakMu.Unlock()
				}
			}
			runtime.KeepAlive(ring)
		}(w)
	}
	wg.Wait()
	runtime.GC()

	for i, it := range anchor {
		if it.id != uint64(i+1) || it.buf[0] != (uint64(i)^0xCAFEBABE12345678) {
			panic(fmt.Sprintf("anchor corrupted at %d", i))
		}
	}

	var cycles, marked, bg, assist, stw1, stw2, wall uint64
	readGCConcStats(&cycles, &marked, &bg, &assist, &stw1, &stw2, &wall)
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	fmt.Printf("METRIC cycles=%d marked=%d bg=%d assist=%d peakAlloc=%d finalAlloc=%d numGC=%d\n",
		cycles, marked, bg, assist, peakAlloc, ms.HeapAlloc, ms.NumGC)
	runtime.KeepAlive(anchor)
}
`
		bin := compileLLGOProgram(t, llgoBin, cacheDir, src)
		out := runCompiledProgram(t, bin, nil, []string{"GOMAXPROCS=4", "GOGC=off", "GOMEMLIMIT=24MiB"}, 60*time.Second)
		t.Logf("memlimit output:\n%s", strings.TrimSpace(out))
		m := parseKeyValueMetrics(t, out)
		if m["cycles"] < 3 || m["marked"] == 0 || m["assist"] == 0 {
			t.Fatalf("expected >=3 concurrent cycles with mutator assist under GOMEMLIMIT, got %v", m)
		}
		if m["peakAlloc"] > 44*1024*1024 {
			t.Fatalf("heap grew unbounded under GOMEMLIMIT=24MiB: peakAlloc=%d MiB", m["peakAlloc"]/(1024*1024))
		}
	})

	t.Run("STWPauseLatencyComparisonConcurrentVsFullSTW", func(t *testing.T) {
		const src = `package main

import (
	"fmt"
	"os"
	"runtime"
	"slices"
	"sync/atomic"
	"time"
)

//go:linkname readGCConcStats runtime.rtReadGCConcStats
func readGCConcStats(cycles, markedBytes, bgBytes, assistBytes, lastSTW1Ns, lastSTW2Ns, lastMarkNs *uint64)

type treeNode struct {
	val   uint64
	left  *treeNode
	right *treeNode
	extra *treeNode
	pad   [4]uint64
}

func buildTree(n int, base uint64) *treeNode {
	if n <= 0 {
		return nil
	}
	leftN := (n - 1) / 2
	rightN := n - 1 - leftN
	node := &treeNode{val: base}
	node.left = buildTree(leftN, base*2+1)
	node.right = buildTree(rightN, base*2+2)
	return node
}

func verifyTree(n *treeNode, expected uint64) int {
	if n == nil {
		return 0
	}
	if n.val != expected {
		panic("tree corrupted")
	}
	return 1 + verifyTree(n.left, expected*2+1) + verifyTree(n.right, expected*2+2)
}

func main() {
	mode := "concurrent"
	if len(os.Args) > 1 {
		mode = os.Args[1]
	}
	if mode == "stw" {
		runtime.GOMAXPROCS(1)
	} else {
		runtime.GOMAXPROCS(4)
	}

	// Build a large pointer-rich live tree (~260,000 nodes, ~16 MiB live pointers).
	const totalNodes = 260000
	root := buildTree(totalNodes, 1)

	var stopProbe atomic.Bool
	var maxGapNs atomic.Int64
	probeDone := make(chan struct{})
	go func() {
		defer close(probeDone)
		prev := time.Now().UnixNano()
		for !stopProbe.Load() {
			time.Sleep(100 * time.Microsecond)
			now := time.Now().UnixNano()
			gap := now - prev
			prev = now
			for {
				old := maxGapNs.Load()
				if gap <= old || maxGapNs.CompareAndSwap(old, gap) {
					break
				}
			}
		}
	}()

	// Warm up once, then measure 5 consecutive GC cycles and compare medians
	// so a single OS/VM scheduling preemption spike cannot skew the result.
	runtime.GC()
	maxGapNs.Store(0)

	const iters = 5
	stw1s := make([]uint64, iters)
	stw2s := make([]uint64, iters)
	stwMaxs := make([]uint64, iters)
	walls := make([]uint64, iters)
	durs := make([]uint64, iters)
	var c0, m0, b0, a0, s10, s20, w0 uint64
	readGCConcStats(&c0, &m0, &b0, &a0, &s10, &s20, &w0)
	for i := 0; i < iters; i++ {
		t0 := time.Now().UnixNano()
		runtime.GC()
		dur := uint64(time.Now().UnixNano() - t0)
		var cycles, marked, bg, assist, stw1, stw2, wall uint64
		readGCConcStats(&cycles, &marked, &bg, &assist, &stw1, &stw2, &wall)
		fmt.Printf("ITER i=%d dur=%d stw1=%d stw2=%d wall=%d\n", i, dur, stw1, stw2, wall)
		stw1s[i] = stw1
		stw2s[i] = stw2
		m := stw1
		if stw2 > m {
			m = stw2
		}
		stwMaxs[i] = m
		walls[i] = wall
		durs[i] = dur
	}
	slices.Sort(stw1s)
	slices.Sort(stw2s)
	slices.Sort(stwMaxs)
	slices.Sort(walls)
	slices.Sort(durs)
	mid := iters / 2

	stopProbe.Store(true)
	<-probeDone

	got := verifyTree(root, 1)
	if got != totalNodes {
		panic(fmt.Sprintf("node count mismatch: %d != %d", got, totalNodes))
	}
	var cycles, marked, bg, assist, stw1, stw2, wall uint64
	readGCConcStats(&cycles, &marked, &bg, &assist, &stw1, &stw2, &wall)
	fmt.Printf("METRIC cycles=%d medSTW1Ns=%d medSTW2Ns=%d medSTWMaxNs=%d medWallNs=%d medFullNs=%d maxGapNs=%d marked=%d bg=%d assist=%d\n",
		cycles, stw1s[mid], stw2s[mid], stwMaxs[mid], walls[mid], durs[mid], maxGapNs.Load(), marked-m0, bg-b0, assist-a0)
	runtime.KeepAlive(root)
}
`
		bin := compileLLGOProgram(t, llgoBin, cacheDir, src)
		concOut := runCompiledProgram(t, bin, []string{"concurrent"}, []string{"GOMAXPROCS=4", "GOGC=100"}, 60*time.Second)
		stwOut := runCompiledProgram(t, bin, []string{"stw"}, []string{"GOMAXPROCS=1", "GOGC=100"}, 60*time.Second)
		t.Logf("concurrent (GOMAXPROCS=4):\n%s", strings.TrimSpace(concOut))
		t.Logf("full-STW   (GOMAXPROCS=1):\n%s", strings.TrimSpace(stwOut))

		cm := parseKeyValueMetrics(t, concOut)
		sm := parseKeyValueMetrics(t, stwOut)
		if cm["cycles"] < 5 {
			t.Fatalf("expected >= 5 concurrent cycles on GOMAXPROCS=4, got %v", cm)
		}
		const minConcMarkedBytes = 5 * 14 * 1024 * 1024
		if cm["marked"] < minConcMarkedBytes || cm["bg"] == 0 {
			t.Fatalf("expected concurrent marking to cover live tree (>= %d B) with bg > 0, got %v", minConcMarkedBytes, cm)
		}
		if sm["cycles"] != 0 {
			t.Fatalf("expected 0 concurrent cycles on GOMAXPROCS=1 fallback, got %v", sm)
		}
		t.Logf("STW pause comparison (median of 5): concurrent STW1=%d us STW2=%d us max(STW1,STW2)=%d us vs full-STW GC=%d us (concurrent wall=%d us, marked=%d B, bgMark=%d B, assist=%d B)",
			cm["medSTW1Ns"]/1000, cm["medSTW2Ns"]/1000, cm["medSTWMaxNs"]/1000, sm["medFullNs"]/1000, cm["medWallNs"]/1000, cm["marked"], cm["bg"], cm["assist"])
		if cm["medSTWMaxNs"] >= sm["medFullNs"] {
			t.Errorf("expected median concurrent STW pause (%d ns) < median full-STW GC pause (%d ns)", cm["medSTWMaxNs"], sm["medFullNs"])
		}
	})

	t.Run("GOMAXPROCS1FallbackAndExplicitGC", func(t *testing.T) {
		t.Parallel()
		const src = `package main

import (
	"fmt"
	"runtime"
	"sync/atomic"
	"weak"
)

//go:linkname readGCConcStats runtime.rtReadGCConcStats
func readGCConcStats(cycles, markedBytes, bgBytes, assistBytes, lastSTW1Ns, lastSTW2Ns, lastMarkNs *uint64)

type rec struct {
	id   uint64
	next *rec
}

func main() {
	runtime.GOMAXPROCS(1)
	var finDone atomic.Int64
	var cleanDone atomic.Int64

	var deadW weak.Pointer[rec]
	func() {
		r := &rec{id: 42}
		deadW = weak.Make(r)
		f := &rec{id: 43}
		runtime.SetFinalizer(f, func(x *rec) {
			if x.id == 43 {
				finDone.Add(1)
			}
		})
		c := &rec{id: 44}
		runtime.AddCleanup(c, func(v uint64) {
			if v == 44 {
				cleanDone.Add(1)
			}
		}, uint64(44))
	}()

	runtime.GC()
	runtime.GC()

	if deadW.Value() != nil {
		panic("weak pointer not cleared on GOMAXPROCS=1")
	}
	if finDone.Load() != 1 || cleanDone.Load() != 1 {
		panic(fmt.Sprintf("finalizer/cleanup mismatch on GOMAXPROCS=1: fin=%d clean=%d", finDone.Load(), cleanDone.Load()))
	}
	var cycles, marked, bg, assist, stw1, stw2, wall uint64
	readGCConcStats(&cycles, &marked, &bg, &assist, &stw1, &stw2, &wall)
	fmt.Printf("METRIC cycles=%d fin=%d clean=%d\n", cycles, finDone.Load(), cleanDone.Load())
}
`
		bin := compileLLGOProgram(t, llgoBin, cacheDir, src)
		out := runCompiledProgram(t, bin, nil, []string{"GOMAXPROCS=1"}, 30*time.Second)
		t.Logf("gomaxprocs=1 output:\n%s", strings.TrimSpace(out))
		m := parseKeyValueMetrics(t, out)
		if m["cycles"] != 0 {
			t.Fatalf("expected 0 concurrent cycles on GOMAXPROCS=1, got %v", m)
		}
	})

	// Regression guard for runtime-internal write barriers during concurrent
	// marking: hammers multi-case select (>4 cases -> selectgoLarge + sudog
	// pool + waitq) and timer stop/reset churn across 4 Ps under GOGC=1 so any
	// missing write barrier inside //go:nosplit runtime code surfaces rapidly.
	t.Run("SelectSudogAndTimerPoolConcurrentGC", func(t *testing.T) {
		t.Parallel()
		const src = `package main

import (
	"fmt"
	"runtime"
	"sync"
	"time"
)

//go:linkname readGCConcStats runtime.rtReadGCConcStats
func readGCConcStats(cycles, markedBytes, bgBytes, assistBytes, lastSTW1Ns, lastSTW2Ns, lastMarkNs *uint64)

type payload struct {
	id   uint64
	pad  [6]uint64
	next *payload
}

var selectStressSink [8][]*payload

func main() {
	runtime.GOMAXPROCS(4)
	anchor := make([]*payload, 4096)
	for i := range anchor {
		anchor[i] = &payload{id: uint64(i)}
	}
	done := make(chan struct{})
	var gcWG sync.WaitGroup
	gcWG.Add(1)
	go func() {
		defer gcWG.Done()
		for {
			select {
			case <-done:
				return
			default:
				runtime.GC()
				runtime.Gosched()
			}
		}
	}()
	const workers = 6
	const rounds = 800
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(wid int) {
			defer wg.Done()
			c1 := make(chan *payload)
			c2 := make(chan *payload)
			c3 := make(chan *payload)
			c4 := make(chan *payload)
			c5 := make(chan *payload)
			c6 := make(chan *payload)
			stop := make(chan struct{})
			go func() {
				for i := 0; i < rounds; i++ {
					p := &payload{id: uint64(wid*10000 + i), next: &payload{id: uint64(i)}}
					switch i % 6 {
					case 0:
						c1 <- p
					case 1:
						c2 <- p
					case 2:
						c3 <- p
					case 3:
						c4 <- p
					case 4:
						c5 <- p
					default:
						c6 <- p
					}
				}
				close(stop)
			}()
			tm := time.NewTimer(time.Hour)
			defer tm.Stop()
			for i := 0; i < rounds; i++ {
				tm.Reset(250 * time.Millisecond)
				var got *payload
				select {
				case got = <-c1:
				case got = <-c2:
				case got = <-c3:
				case got = <-c4:
				case got = <-c5:
				case got = <-c6:
				case <-tm.C:
					panic("unexpected timer expiration")
				}
				if got == nil || got.next == nil || got.id != uint64(wid*10000+i) {
					panic("corrupted payload")
				}
				tm.Stop()
				if i%4 == 0 {
					buf := make([]*payload, 256)
					buf[0] = got
					selectStressSink[wid] = buf
				}
			}
			<-stop
		}(w)
	}
	wg.Wait()
	close(done)
	gcWG.Wait()
	runtime.KeepAlive(anchor)
	var cycles, marked, bg, assist, stw1, stw2, wall uint64
	readGCConcStats(&cycles, &marked, &bg, &assist, &stw1, &stw2, &wall)
	fmt.Printf("METRIC cycles=%d marked=%d\n", cycles, marked)
}
`
		bin := compileLLGOProgram(t, llgoBin, cacheDir, src)
		out := runCompiledProgram(t, bin, nil, []string{"GOMAXPROCS=4", "GOGC=1"}, 60*time.Second)
		t.Logf("select/sudog/timer concurrent GC output:\n%s", strings.TrimSpace(out))
		m := parseKeyValueMetrics(t, out)
		if m["cycles"] == 0 || m["marked"] == 0 {
			t.Fatalf("expected concurrent GC cycles during select/sudog/timer churn, got %v", m)
		}
	})
}
