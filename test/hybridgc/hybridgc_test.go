//go:build (darwin || linux) && (amd64 || arm64) && go1.24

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

// Package hybridgc_test contains shared Go + LLGo (-tags hybridgc) regression
// tests verifying root scanning, hybrid write barriers (ordinary, atomic, and
// bulk), finalizer/cleanup/weak/pinner/cgo.Handle lifecycles, fault recovery,
// and coexistence of GC async preemption, runtime.Stack(all), and os/signal.
package hybridgc_test

import (
	"bytes"
	"fmt"
	"maps"
	"os"
	"os/signal"
	"reflect"
	"runtime"
	"runtime/cgo"
	"runtime/debug"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
	"unsafe"
	"weak"
)

type gcNode struct {
	ID    uint64
	Next  *gcNode
	Label string
	Extra []byte
	Magic uint64
}

const nodeMagic uint64 = 0x5A17CAFE12349876

func newNode(id uint64) *gcNode {
	buf := make([]byte, 32)
	buf[0] = byte(id)
	buf[31] = byte(id ^ 0xA5)
	return &gcNode{
		ID:    id,
		Label: fmt.Sprintf("node-%d", id),
		Extra: buf,
		Magic: nodeMagic ^ id,
	}
}

func checkNode(tb testing.TB, n *gcNode, wantID uint64, ctx string) {
	tb.Helper()
	if n == nil {
		tb.Fatalf("%s: nil node (want id=%d)", ctx, wantID)
	}
	if n.ID != wantID || n.Magic != (nodeMagic^wantID) {
		tb.Fatalf("%s: corrupted node id=%d (want %d) magic=%x", ctx, n.ID, wantID, n.Magic)
	}
	if len(n.Extra) != 32 || n.Extra[0] != byte(wantID) || n.Extra[31] != byte(wantID^0xA5) {
		tb.Fatalf("%s: corrupted node payload id=%d", ctx, wantID)
	}
}

var (
	globalRoot     *gcNode
	globalSlice    []*gcNode
	globalMap      map[int]*gcNode
	globalIface    any
	globalClosure  func() *gcNode
	globalImmortal = gcNode{ID: 777, Magic: nodeMagic ^ 777}
)

var churnSink atomic.Uint64

func churnHeap(mb int) {
	chunks := mb * 16
	var acc uint64
	for i := 0; i < chunks; i++ {
		buf := make([]byte, 64<<10)
		buf[0] = byte(i)
		buf[len(buf)-1] = byte(i ^ 0x5A)
		n := &gcNode{ID: uint64(i), Magic: nodeMagic}
		n.Next = &gcNode{ID: uint64(i + 1), Magic: nodeMagic}
		acc += uint64(buf[0]) + uint64(buf[len(buf)-1]) + n.Next.ID
	}
	churnSink.Add(acc)
}

//go:noinline
func deepStackRecurse(t *testing.T, depth int, anchor *gcNode, wantID uint64) uint64 {
	local := newNode(wantID + uint64(depth)*1000)
	var pad [1024]byte
	pad[0] = byte(depth)
	if depth == 0 {
		churnHeap(16)
		runtime.GC()
		checkNode(t, anchor, wantID, "deepStack/anchor")
		checkNode(t, local, wantID, "deepStack/local0")
		return anchor.ID + local.ID + uint64(pad[0])
	}
	sum := deepStackRecurse(t, depth-1, anchor, wantID)
	checkNode(t, local, wantID+uint64(depth)*1000, "deepStack/unwind")
	return sum + local.ID + uint64(pad[0])
}

func TestGlobalsAndDeepStack(t *testing.T) {
	globalRoot = newNode(101)
	globalRoot.Next = newNode(102)
	globalSlice = []*gcNode{newNode(103), newNode(104), newNode(105)}
	globalMap = map[int]*gcNode{1: newNode(106), 2: newNode(107)}
	globalIface = newNode(108)
	captured := newNode(109)
	globalClosure = func() *gcNode { return captured }
	defer func() {
		globalRoot = nil
		globalSlice = nil
		globalMap = nil
		globalIface = nil
		globalClosure = nil
	}()

	stackAnchor := newNode(200)
	if got := deepStackRecurse(t, 128, stackAnchor, 200); got == 0 {
		t.Fatal("unexpected zero sum")
	}

	checkNode(t, globalRoot, 101, "globalRoot")
	checkNode(t, globalRoot.Next, 102, "globalRoot.Next")
	for i, want := range []uint64{103, 104, 105} {
		checkNode(t, globalSlice[i], want, "globalSlice")
	}
	checkNode(t, globalMap[1], 106, "globalMap[1]")
	checkNode(t, globalMap[2], 107, "globalMap[2]")
	checkNode(t, globalIface.(*gcNode), 108, "globalIface")
	checkNode(t, globalClosure(), 109, "globalClosure")
}

func TestAtomicPointerWrites(t *testing.T) {
	var ap atomic.Pointer[gcNode]
	var raw unsafe.Pointer
	ap.Store(newNode(1))
	atomic.StorePointer(&raw, unsafe.Pointer(newNode(2)))

	var stop atomic.Bool
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for !stop.Load() {
			churnHeap(2)
			runtime.GC()
		}
	}()

	for i := uint64(3); i <= 4000; i++ {
		n1 := newNode(i)
		old1 := ap.Swap(n1)
		if old1 == nil || old1.Magic != (nodeMagic^old1.ID) {
			stop.Store(true)
			wg.Wait()
			t.Fatal("atomic.Pointer.Swap observed corrupted node")
		}
		if cur := ap.Load(); cur != n1 {
			stop.Store(true)
			wg.Wait()
			t.Fatal("atomic.Pointer.Load mismatch")
		}
		checkNode(t, n1, i, "atomic.Pointer")

		n2 := newNode(i + 10000)
		oldRaw := atomic.LoadPointer(&raw)
		if !atomic.CompareAndSwapPointer(&raw, oldRaw, unsafe.Pointer(n2)) {
			stop.Store(true)
			wg.Wait()
			t.Fatal("atomic.CompareAndSwapPointer failed unexpectedly")
		}
		checkNode(t, (*gcNode)(atomic.LoadPointer(&raw)), i+10000, "atomic.CAS")
	}
	stop.Store(true)
	wg.Wait()
}

func TestBulkCopyClearMapsReflectChan(t *testing.T) {
	var stop atomic.Bool
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for !stop.Load() {
			churnHeap(2)
			runtime.GC()
		}
	}()
	defer func() {
		stop.Store(true)
		wg.Wait()
	}()

	for round := 0; round < 200; round++ {
		base := uint64(round * 100)
		src := make([]*gcNode, 32)
		for i := range src {
			src[i] = newNode(base + uint64(i))
		}
		dst := make([]*gcNode, 32)
		if n := copy(dst, src); n != 32 {
			t.Fatalf("copy short: %d", n)
		}
		clear(src)
		for i := range src {
			if src[i] != nil {
				t.Fatalf("clear(slice) did not zero element %d", i)
			}
		}

		grown := make([]*gcNode, 0, 8)
		for i := 0; i < 8; i++ {
			grown = append(grown, dst[i])
		}
		grown = append(grown, dst[8:]...)
		clear(dst)
		for i := 0; i < 32; i++ {
			checkNode(t, grown[i], base+uint64(i), "bulk/slice")
		}

		rDst := make([]*gcNode, 32)
		if n := reflect.Copy(reflect.ValueOf(rDst), reflect.ValueOf(grown)); n != 32 {
			t.Fatalf("reflect.Copy short: %d", n)
		}
		clear(grown)
		for i := 0; i < 32; i++ {
			checkNode(t, rDst[i], base+uint64(i), "bulk/reflect.Copy")
		}

		small := map[int]*gcNode{1: rDst[0], 2: rDst[1]}
		smallClone := maps.Clone(small)
		delete(small, 1)
		clear(small)
		checkNode(t, smallClone[1], base, "bulk/maps.Clone(small)[1]")
		checkNode(t, smallClone[2], base+1, "bulk/maps.Clone(small)[2]")

		big := make(map[string]*gcNode, 32)
		for i := 0; i < 32; i++ {
			big[fmt.Sprintf("k%d", i)] = rDst[i]
		}
		bigClone := maps.Clone(big)
		clear(big)
		clear(rDst)
		for i := 0; i < 32; i++ {
			checkNode(t, bigClone[fmt.Sprintf("k%d", i)], base+uint64(i), "bulk/maps.Clone(big)")
		}

		ch := make(chan *gcNode, 8)
		for i := 0; i < 8; i++ {
			ch <- bigClone[fmt.Sprintf("k%d", i)]
		}
		clear(bigClone)
		for i := 0; i < 8; i++ {
			checkNode(t, <-ch, base+uint64(i), "bulk/chan")
		}
	}
}

func waitUntil(cond func() bool, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return true
		}
		runtime.GC()
		runtime.Gosched()
		time.Sleep(5 * time.Millisecond)
	}
	return cond()
}

type finChainState struct {
	mu           sync.Mutex
	order        []string
	weakNotClear bool
}

//go:noinline
func allocFinChain(st *finChainState, baseID uint64) weak.Pointer[gcNode] {
	b := newNode(baseID + 2)
	a := newNode(baseID + 1)
	a.Next = b
	w := weak.Make(a)
	if w.Value() != a || weak.Make(a) != w {
		panic("weak.Make(a) contract violated while live")
	}
	runtime.SetFinalizer(b, func(x *gcNode) {
		st.mu.Lock()
		st.order = append(st.order, "B")
		st.mu.Unlock()
	})
	runtime.SetFinalizer(a, func(x *gcNode) {
		st.mu.Lock()
		st.order = append(st.order, "A")
		if w.Value() != nil {
			st.weakNotClear = true
		}
		st.mu.Unlock()
	})
	return w
}

//go:noinline
func registerParentFinalizer(result chan<- bool) {
	child := newNode(17)
	parent := newNode(18)
	parent.Next = child
	weakChild := weak.Make(child)
	weakParent := weak.Make(parent)
	runtime.SetFinalizer(parent, func(p *gcNode) {
		result <- weakChild.Value() == p.Next && weakParent.Value() == nil
	})
}

func TestFinalizerKeepsChildWeakPointer(t *testing.T) {
	result := make(chan bool, 1)
	registered := make(chan struct{})
	go func() {
		registerParentFinalizer(result)
		close(registered)
	}()
	<-registered
	if !waitUntil(func() bool { return len(result) != 0 }, 5*time.Second) {
		t.Fatal("parent finalizer did not run")
	}
	if !<-result {
		t.Fatal("parent finalizer lost the child's weak handle or kept the parent's own weak handle")
	}
}

//go:noinline
func allocResurrect(resSlot *atomic.Pointer[gcNode], done *atomic.Bool) {
	n := newNode(9010)
	runtime.SetFinalizer(n, func(x *gcNode) {
		resSlot.Store(x)
		done.Store(true)
	})
}

//go:noinline
func allocCleanups(ranA, ranB, ranStopped *atomic.Bool) {
	obj := newNode(9020)
	runtime.AddCleanup(obj, func(flag *atomic.Bool) { flag.Store(true) }, ranA)
	runtime.AddCleanup(obj, func(flag *atomic.Bool) { flag.Store(true) }, ranB)
	cStop := runtime.AddCleanup(obj, func(flag *atomic.Bool) { flag.Store(true) }, ranStopped)
	cStop.Stop()
}

func TestFinalizersCleanupsWeakPinnerCgoHandle(t *testing.T) {
	// Allocate multiple independent A->B chains so a single conservative
	// false/interior pointer on an unrelated stack (e.g. under default BDWGC)
	// cannot mask topological finalizer ordering and pre-finalizer weak clearing.
	const nChains = 8
	states := make([]*finChainState, nChains)
	weaks := make([]weak.Pointer[gcNode], nChains)
	doneAlloc := make(chan struct{})
	go func() {
		for i := 0; i < nChains; i++ {
			st := &finChainState{}
			states[i] = st
			weaks[i] = allocFinChain(st, uint64(9000+i*10))
		}
		close(doneAlloc)
	}()
	<-doneAlloc

	completedChains := func() int {
		n := 0
		for _, st := range states {
			st.mu.Lock()
			if len(st.order) >= 2 {
				n++
			}
			st.mu.Unlock()
		}
		return n
	}
	if !waitUntil(func() bool { return completedChains() >= nChains/2 }, 5*time.Second) {
		var summary []string
		for i, st := range states {
			st.mu.Lock()
			summary = append(summary, fmt.Sprintf("#%d=%v", i, st.order))
			st.mu.Unlock()
		}
		t.Fatalf("finalizer chains A->B did not complete enough chains (%d/%d): %v",
			completedChains(), nChains, summary)
	}
	for i, st := range states {
		st.mu.Lock()
		ord := append([]string(nil), st.order...)
		weakNotClear := st.weakNotClear
		st.mu.Unlock()
		if weakNotClear {
			t.Fatalf("chain #%d: weak pointer was not cleared before A finalizer", i)
		}
		if len(ord) > 0 && ord[0] != "A" {
			t.Fatalf("chain #%d: finalizer order violated: got %v, want A before B", i, ord)
		}
		if len(ord) >= 2 {
			if len(ord) != 2 || ord[0] != "A" || ord[1] != "B" {
				t.Fatalf("chain #%d: finalizer order mismatch: got %v, want [A B]", i, ord)
			}
			if weaks[i].Value() != nil {
				t.Fatalf("chain #%d: weak pointer still non-nil after collection", i)
			}
		}
	}

	wImm := weak.Make(&globalImmortal)
	runtime.GC()
	if wImm.Value() != &globalImmortal {
		t.Fatal("weak pointer to package global unexpectedly cleared")
	}

	var resSlot atomic.Pointer[gcNode]
	var resDone atomic.Bool
	doneSpawn := make(chan struct{})
	go func() {
		allocResurrect(&resSlot, &resDone)
		close(doneSpawn)
	}()
	<-doneSpawn
	if !waitUntil(func() bool { return resDone.Load() }, 5*time.Second) {
		t.Fatal("resurrection finalizer did not run")
	}
	churnHeap(16)
	runtime.GC()
	checkNode(t, resSlot.Load(), 9010, "resurrected node")
	resSlot.Store(nil)

	var ranA, ranB, ranStopped atomic.Bool
	doneCln := make(chan struct{})
	go func() {
		allocCleanups(&ranA, &ranB, &ranStopped)
		close(doneCln)
	}()
	<-doneCln
	if !waitUntil(func() bool { return ranA.Load() && ranB.Load() }, 5*time.Second) {
		t.Fatalf("cleanups did not run: ranA=%v ranB=%v", ranA.Load(), ranB.Load())
	}
	runtime.GC()
	time.Sleep(20 * time.Millisecond)
	if ranStopped.Load() {
		t.Fatal("stopped cleanup unexpectedly executed")
	}

	var pinner runtime.Pinner
	pinned := newNode(9030)
	pinner.Pin(pinned)
	pinnedAddr := uintptr(unsafe.Pointer(pinned))
	pinned = nil
	churnHeap(16)
	runtime.GC()
	checkNode(t, (*gcNode)(unsafe.Pointer(pinnedAddr)), 9030, "Pinner")
	pinner.Unpin()

	hObj := newNode(9040)
	h := cgo.NewHandle(hObj)
	hObj = nil
	churnHeap(16)
	runtime.GC()
	checkNode(t, h.Value().(*gcNode), 9040, "cgo.Handle")
	h.Delete()
}

func TestConcurrentGraphMutationStress(t *testing.T) {
	const numWorkers = 4
	const slotsPerWorker = 64
	shared := make([]atomic.Pointer[gcNode], numWorkers*slotsPerWorker)
	for i := range shared {
		shared[i].Store(newNode(uint64(i + 1)))
	}

	var wg sync.WaitGroup
	for w := 0; w < numWorkers; w++ {
		wg.Add(1)
		go func(wid int) {
			defer wg.Done()
			localMap := make(map[int]*gcNode, 64)
			localSlice := make([]*gcNode, 0, 64)
			for iter := 0; iter < 400; iter++ {
				baseID := uint64(wid*100000 + iter*100)
				_ = make([]byte, 32<<10)
				for s := 0; s < 16; s++ {
					idx := (wid*slotsPerWorker + (iter+s)%slotsPerWorker) % len(shared)
					n := newNode(baseID + uint64(s))
					n.Next = shared[(idx+7)%len(shared)].Load()
					old := shared[idx].Swap(n)
					if old != nil && old.Magic != (nodeMagic^old.ID) {
						panic("stress/old corrupted")
					}
					localMap[s] = n
					localSlice = append(localSlice, n)
				}
				if len(localSlice) > 128 {
					copy(localSlice[:32], localSlice[len(localSlice)-32:])
					clear(localSlice[32:])
					localSlice = localSlice[:32]
				}
				for s := 0; s < 16; s++ {
					n := localMap[s]
					if n == nil || n.ID != baseID+uint64(s) || n.Magic != (nodeMagic^(baseID+uint64(s))) {
						panic("stress/localMap corrupted")
					}
				}
			}
			for _, n := range localSlice {
				if n == nil || n.Magic != (nodeMagic^n.ID) {
					panic("stress/finalSlice corrupted")
				}
			}
		}(w)
	}
	wg.Wait()
	for i := range shared {
		n := shared[i].Load()
		checkNode(t, n, n.ID, "stress/finalShared")
	}
}

func TestMemStatsAndSetGCPercent(t *testing.T) {
	prev := debug.SetGCPercent(-1)
	defer debug.SetGCPercent(prev)

	var ms1, ms2, ms3 runtime.MemStats
	runtime.ReadMemStats(&ms1)
	churnHeap(8)
	runtime.ReadMemStats(&ms2)
	if ms2.NumGC != ms1.NumGC {
		t.Fatalf("automatic GC ran while GOGC=-1: %d -> %d", ms1.NumGC, ms2.NumGC)
	}
	runtime.GC()
	runtime.ReadMemStats(&ms3)
	if ms3.NumGC <= ms2.NumGC {
		t.Fatalf("explicit runtime.GC() did not advance NumGC: %d -> %d", ms2.NumGC, ms3.NumGC)
	}
	if restored := debug.SetGCPercent(prev); restored != -1 {
		t.Fatalf("restored prev GOGC=%d, want -1", restored)
	}
}

//go:noinline
func triggerNilPtrStoreFault(val *gcNode) (recovered bool) {
	defer func() {
		if r := recover(); r != nil {
			recovered = true
		}
	}()
	var nilSlot **gcNode
	*nilSlot = val
	return false
}

//go:noinline
func spinUncooperative(stop *atomic.Bool, held *gcNode, iters *atomic.Uint64) {
	acc := held.ID
	var n uint64
	for !stop.Load() {
		acc = acc*6364136223846793005 + 1442695040888963407
		n++
	}
	iters.Store(n)
	if held.Magic != (nodeMagic^held.ID) || acc == 0xdeadbeefdeadbeef {
		panic("corrupted held node during async preemption")
	}
}

func TestFaultRecoveryAndWBPreemption(t *testing.T) {
	for i := uint64(0); i < 32; i++ {
		if !triggerNilPtrStoreFault(newNode(50000 + i)) {
			t.Fatal("expected nil-pointer store to panic and recover")
		}
		if i%8 == 0 {
			runtime.GC()
		}
	}

	var stop atomic.Bool
	var spinIters atomic.Uint64
	var wg sync.WaitGroup

	spinHeld := newNode(51000)
	wg.Add(1)
	go func() {
		defer wg.Done()
		spinUncooperative(&stop, spinHeld, &spinIters)
	}()

	wg.Add(1)
	go func() {
		defer wg.Done()
		for !stop.Load() {
			runtime.GC()
			time.Sleep(150 * time.Microsecond)
		}
	}()

	var parent gcNode
	var atomSlot atomic.Pointer[gcNode]
	src := make([]*gcNode, 16)
	dst := make([]*gcNode, 16)
	for round := uint64(0); round < 2000; round++ {
		nOrd := newNode(60000 + round)
		parent.Next = nOrd

		nAtom := newNode(70000 + round)
		atomSlot.Store(nAtom)
		old := atomSlot.Load()
		nCas := newNode(80000 + round)
		if !atomSlot.CompareAndSwap(old, nCas) {
			stop.Store(true)
			wg.Wait()
			t.Fatal("CAS failed unexpectedly")
		}

		for j := range src {
			src[j] = newNode(90000 + round*16 + uint64(j))
		}
		copy(dst, src)
		clear(src)

		if round%250 == 0 && !triggerNilPtrStoreFault(nOrd) {
			stop.Store(true)
			wg.Wait()
			t.Fatal("expected nil-pointer store fault recovery during active GC")
		}

		checkNode(t, parent.Next, 60000+round, "wb-preempt/ordinary")
		checkNode(t, atomSlot.Load(), 80000+round, "wb-preempt/atomic")
		for j := range dst {
			checkNode(t, dst[j], 90000+round*16+uint64(j), "wb-preempt/bulk")
		}
	}

	stop.Store(true)
	wg.Wait()
	if spinIters.Load() == 0 {
		t.Fatal("uncooperative spinner did not run")
	}
}

func TestSIGURGStackAndOSSignalCoexistence(t *testing.T) {
	pid := os.Getpid()

	chUrg := make(chan os.Signal, 16)
	chUsr2 := make(chan os.Signal, 16)
	signal.Notify(chUrg, syscall.SIGURG)
	signal.Notify(chUsr2, syscall.SIGUSR2)
	defer signal.Stop(chUrg)
	defer signal.Stop(chUsr2)

	if err := syscall.Kill(pid, syscall.SIGURG); err != nil {
		t.Fatalf("kill SIGURG failed: %v", err)
	}
	select {
	case <-chUrg:
	case <-time.After(2 * time.Second):
		t.Fatal("os/signal did not receive initial user SIGURG")
	}
	if err := syscall.Kill(pid, syscall.SIGUSR2); err != nil {
		t.Fatalf("kill SIGUSR2 failed: %v", err)
	}
	select {
	case <-chUsr2:
	case <-time.After(2 * time.Second):
		t.Fatal("os/signal did not receive initial user SIGUSR2")
	}

	var stop atomic.Bool
	var spinIters atomic.Uint64
	var stackCount atomic.Uint64
	var gcCount atomic.Uint64
	var wg sync.WaitGroup

	wg.Add(1)
	go func() {
		defer wg.Done()
		spinUncooperative(&stop, newNode(95000), &spinIters)
	}()

	wg.Add(1)
	go func() {
		defer wg.Done()
		buf := make([]byte, 256<<10)
		for !stop.Load() {
			n := runtime.Stack(buf, true)
			if n == 0 || !bytes.Contains(buf[:n], []byte("goroutine ")) {
				panic("runtime.Stack(buf, true) returned invalid stack dump")
			}
			stackCount.Add(1)
			time.Sleep(500 * time.Microsecond)
		}
	}()

	wg.Add(1)
	go func() {
		defer wg.Done()
		for !stop.Load() {
			churnHeap(1)
			runtime.GC()
			gcCount.Add(1)
		}
	}()

	for gcCount.Load() < 2 {
		time.Sleep(1 * time.Millisecond)
	}
	for i := 0; i < 8; i++ {
		if err := syscall.Kill(pid, syscall.SIGURG); err != nil {
			stop.Store(true)
			wg.Wait()
			t.Fatalf("in-storm kill SIGURG #%d failed: %v", i, err)
		}
		select {
		case <-chUrg:
		case <-time.After(2 * time.Second):
			stop.Store(true)
			wg.Wait()
			t.Fatalf("application SIGURG #%d swallowed during active GC/STW storm (gcs=%d)", i, gcCount.Load())
		}
		time.Sleep(2 * time.Millisecond)
	}

	stop.Store(true)
	wg.Wait()

	select {
	case s := <-chUsr2:
		t.Fatalf("unexpected spurious signal on SIGUSR2 channel during GC: %v", s)
	default:
	}

	for {
		select {
		case <-chUrg:
		default:
			goto drained
		}
	}
drained:

	if err := syscall.Kill(pid, syscall.SIGURG); err != nil {
		t.Fatalf("post-storm kill SIGURG failed: %v", err)
	}
	select {
	case <-chUrg:
	case <-time.After(2 * time.Second):
		t.Fatal("os/signal did not receive post-storm user SIGURG")
	}
	if err := syscall.Kill(pid, syscall.SIGUSR2); err != nil {
		t.Fatalf("post-storm kill SIGUSR2 failed: %v", err)
	}
	select {
	case <-chUsr2:
	case <-time.After(2 * time.Second):
		t.Fatal("os/signal did not receive post-storm user SIGUSR2")
	}

	signal.Stop(chUrg)
	signal.Ignore(syscall.SIGURG)
	for _, phase := range []string{"Ignore", "Reset"} {
		if phase == "Reset" {
			signal.Reset(syscall.SIGURG)
		}
		var stop2 atomic.Bool
		var iters2 atomic.Uint64
		var wg2 sync.WaitGroup
		wg2.Add(1)
		go func() {
			defer wg2.Done()
			if runtime.Compiler == "gc" {
				for !stop2.Load() {
					iters2.Add(1)
					runtime.Gosched()
				}
				return
			}
			spinUncooperative(&stop2, newNode(96000), &iters2)
		}()
		for i := 0; i < 6; i++ {
			runtime.GC()
			buf := make([]byte, 128<<10)
			if n := runtime.Stack(buf, true); n == 0 || !bytes.Contains(buf[:n], []byte("goroutine ")) {
				stop2.Store(true)
				wg2.Wait()
				t.Fatalf("runtime.Stack failed after signal.%s(SIGURG)", phase)
			}
		}
		stop2.Store(true)
		wg2.Wait()
	}

	if stackCount.Load() == 0 {
		t.Fatal("all-goroutine runtime.Stack loop did not execute")
	}
}

type tenPtrSlot struct {
	P [10]*gcNode
}

// TestRecycledScannedSlotTailZeroing verifies that allocating a smaller
// scanned object into a recycled larger size-class slot zeroes the full slot
// before publication so stale tail pointers cannot pin dead objects or race
// with concurrent marking.
func TestRecycledScannedSlotTailZeroing(t *testing.T) {
	const batch = 128
	var weakDead []weak.Pointer[gcNode]

	// Step 1: Populate 80-byte size-class slots with trailing pointers at words 8 & 9,
	// then drop all strong references and collect so those slots are freed.
	func() {
		slots := make([]*tenPtrSlot, batch)
		for i := range slots {
			tail := newNode(uint64(10000 + i))
			weakDead = append(weakDead, weak.Make(tail))
			slots[i] = &tenPtrSlot{}
			slots[i].P[8] = tail
			slots[i].P[9] = tail
		}
		runtime.KeepAlive(slots)
	}()
	for i := 0; i < 4; i++ {
		runtime.GC()
	}

	// Step 2: Allocate 64-byte untyped []*gcNode slices into the recycled 80-byte
	// size class (64 + 1 -> 80-byte class) and verify the dead tail objects do not
	// get resurrected or retained, and verify large scanned slices (> 64 KiB)
	// are completely zeroed on allocation.
	reused := make([][]*gcNode, batch*4)
	for i := range reused {
		reused[i] = make([]*gcNode, 8) // 64 B -> 80 B size class
		for j, v := range reused[i] {
			if v != nil {
				t.Fatalf("non-nil element reused[%d][%d] = %v", i, j, v)
			}
		}
	}
	big := make([]*gcNode, 16384) // 128 KiB > 64 KiB large scanned object
	for i, v := range big {
		if v != nil {
			t.Fatalf("non-nil element in large scanned slice at %d: %v", i, v)
		}
	}
	big[0] = newNode(1)
	big[len(big)-1] = newNode(2)
	runtime.GC()
	if big[0].ID != 1 || big[len(big)-1].ID != 2 {
		t.Fatalf("large scanned slice roots corrupted: %d / %d", big[0].ID, big[len(big)-1].ID)
	}

	cleared := 0
	for _, w := range weakDead {
		if w.Value() == nil {
			cleared++
		}
	}
	if cleared < batch/2 {
		t.Fatalf("expected recycled tail targets to be collected, only %d/%d cleared", cleared, batch)
	}
	runtime.KeepAlive(reused)
	runtime.KeepAlive(big)
}

// TestConcurrentWeakValueAcrossGC stresses weak.Pointer.Value() across rapid
// concurrent GC cycles to verify that resurrecting a strong pointer across
// STW #1 / write-barrier activation never returns a pointer that is collected
// while still held by the caller.
func TestConcurrentWeakValueAcrossGC(t *testing.T) {
	const workers = 4
	const iters = 200
	var stop atomic.Bool
	var gcWG sync.WaitGroup
	gcWG.Add(1)
	go func() {
		defer gcWG.Done()
		for !stop.Load() {
			runtime.GC()
		}
	}()

	var wg sync.WaitGroup
	errCh := make(chan error, workers)
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(wid int) {
			defer wg.Done()
			for i := 0; i < iters; i++ {
				id := uint64(wid*100000 + i + 1)
				obj := newNode(id)
				wp := weak.Make(obj)
				strong := wp.Value()
				runtime.KeepAlive(obj)
				obj = nil
				if strong == nil {
					errCh <- fmt.Errorf("worker %d iter %d: weak.Value returned nil while obj was live", wid, i)
					return
				}
				_ = make([]*gcNode, 32)
				if strong.ID != id {
					errCh <- fmt.Errorf("worker %d iter %d: strong.ID = %d, want %d", wid, i, strong.ID, id)
					return
				}
				runtime.KeepAlive(strong)
			}
		}(w)
	}
	wg.Wait()
	stop.Store(true)
	gcWG.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}
}

// TestLargePointerSliceAcrossGC verifies that marking a pointer slice exceeding
// the pre-warmed WorkBuf capacity (>32,768 pointers) both during normal marking
// and during STW #2 finalizer resurrection dynamically grows WorkBuf slabs
// without exhausting the pool or corrupting retained objects.
func TestLargePointerSliceAcrossGC(t *testing.T) {
	// 1. Retained pointer slice larger than 64 * 512 = 32,768 WorkBuf entries.
	const liveN = 70000
	live := make([]*gcNode, liveN)
	for i := 0; i < liveN; i++ {
		live[i] = newNode(uint64(i + 1))
	}
	for i := 0; i < 3; i++ {
		runtime.GC()
	}
	for i := 0; i < liveN; i += 997 {
		if live[i] == nil || live[i].ID != uint64(i+1) {
			t.Fatalf("live[%d] corrupted: %+v", i, live[i])
		}
	}
	if live[liveN-1] == nil || live[liveN-1].ID != liveN {
		t.Fatalf("live[%d] corrupted: %+v", liveN-1, live[liveN-1])
	}

	// 2. Finalizer resurrection of a 40,000-pointer slice forces STW #2 serial
	// tracing to push >32,768 grey objects and grow mmap WorkBuf slabs in STW.
	type bigHolder struct {
		refs []*gcNode
	}
	const finN = 40000
	done := make(chan uint64, 1)
	func() {
		h := &bigHolder{refs: make([]*gcNode, finN)}
		for i := 0; i < finN; i++ {
			h.refs[i] = newNode(uint64(1000000 + i))
		}
		runtime.SetFinalizer(h, func(x *bigHolder) {
			var sum uint64
			for i := 0; i < len(x.refs); i += 1000 {
				if x.refs[i] != nil {
					sum += x.refs[i].ID
				}
			}
			done <- sum
		})
	}()
	for i := 0; i < 6; i++ {
		runtime.GC()
		select {
		case sum := <-done:
			var want uint64
			for j := 0; j < finN; j += 1000 {
				want += uint64(1000000 + j)
			}
			if sum != want {
				t.Fatalf("finalizer checksum = %d, want %d", sum, want)
			}
			runtime.KeepAlive(live)
			return
		default:
			time.Sleep(10 * time.Millisecond)
		}
	}
	runtime.KeepAlive(live)
	t.Fatal("finalizer on large pointer slice did not fire")
}

type sparseGCObject struct {
	Head  *gcNode
	Pad   [32]uint64
	Tail  *gcNode
	Label string
	Extra []byte
}

type wideWBStruct struct {
	Ptrs [10]*gcNode
	Pad  [4]uint64
	Tail *gcNode
}

//go:noinline
func makeSparseWithFakeDeadRef(headID, tailID uint64) (*sparseGCObject, weak.Pointer[gcNode]) {
	dead := newNode(88001)
	wDead := weak.Make(dead)
	// Store the raw address of dead in a non-pointer uint64 field of a sparse
	// object: with exact sparse GCData bitmaps, GC skips Pad and collects dead.
	obj := &sparseGCObject{
		Head:  newNode(headID),
		Tail:  newNode(tailID),
		Label: "sparse-const-label",
		Extra: []byte("sparse-extra-payload"),
	}
	obj.Pad[7] = uint64(uintptr(unsafe.Pointer(dead)))
	obj.Pad[19] = uint64(uintptr(unsafe.Pointer(dead))) ^ 0x10
	return obj, wDead
}

func TestStage22SparseAllocNestedWBAndLargeGuardPage(t *testing.T) {
	// 1. Exact 64 KiB large slice: verify guard page is not exposed in cap,
	//    one-past-the-end stays valid, and burst+idle cycles recycle cleanly.
	b64 := make([]byte, 64<<10)
	if len(b64) != 64<<10 || cap(b64) != 64<<10 {
		t.Fatalf("make([]byte, 64KiB): len=%d cap=%d, want 65536/65536", len(b64), cap(b64))
	}
	b64[0] = 0x11
	b64[len(b64)-1] = 0xEE
	endSlice := b64[len(b64):len(b64)]
	if len(endSlice) != 0 || cap(endSlice) != 0 {
		t.Fatalf("endSlice len=%d cap=%d, want 0/0", len(endSlice), cap(endSlice))
	}

	// Burst large spans, collect multiple cycles (exercising idle scavenging),
	// then reallocate and verify zeroed contents.
	for round := 0; round < 4; round++ {
		burst := make([][]byte, 96)
		for i := range burst {
			buf := make([]byte, 64<<10)
			buf[0] = byte(round + i)
			buf[len(buf)-1] = byte(i ^ 0xA5)
			burst[i] = buf
		}
		burst = nil
		runtime.GC()
		runtime.GC()
		runtime.GC()
	}
	reused := make([]byte, 64<<10)
	if reused[0] != 0 || reused[len(reused)-1] != 0 || cap(reused) != 64<<10 {
		t.Fatalf("reused 64KiB buffer dirty or wrong cap: [0]=%d [end]=%d cap=%d",
			reused[0], reused[len(reused)-1], cap(reused))
	}
	if b64[0] != 0x11 || b64[len(b64)-1] != 0xEE {
		t.Fatalf("live 64KiB buffer corrupted across GC/scavenge")
	}

	// 1b. Exiting worker threads that hold cached 64 KiB large spans must not
	//     underflow HeapInuse.
	var exitWG sync.WaitGroup
	for g := 0; g < 8; g++ {
		exitWG.Add(1)
		go func() {
			defer exitWG.Done()
			runtime.LockOSThread()
			defer runtime.UnlockOSThread()
			tmp := make([][]byte, 16)
			for i := range tmp {
				tmp[i] = make([]byte, 64<<10)
				tmp[i][0] = byte(i)
			}
			tmp = nil
			runtime.GC()
			// Re-populate per-thread large page cache before thread exit.
			b := make([]byte, 64<<10)
			b[0] = 1
			runtime.KeepAlive(b)
		}()
	}
	exitWG.Wait()
	runtime.GC()
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	if ms.HeapInuse > 64<<30 {
		t.Fatalf("HeapInuse underflow after exiting threads with 64KiB large spans: %d", ms.HeapInuse)
	}

	// 2. Sparse object allocated via AllocBitmapZ: live pointer fields survive
	//    across GC, and non-pointer Pad fields work under concurrent churn.
	objCh := make(chan *sparseGCObject, 1)
	wCh := make(chan weak.Pointer[gcNode], 1)
	go func() {
		o, w := makeSparseWithFakeDeadRef(88101, 88102)
		objCh <- o
		wCh <- w
	}()
	obj := <-objCh
	wDead := <-wCh
	churnHeap(8)
	runtime.GC()
	runtime.GC()
	checkNode(t, obj.Head, 88101, "sparse/Head")
	checkNode(t, obj.Tail, 88102, "sparse/Tail")
	if obj.Label != "sparse-const-label" || string(obj.Extra) != "sparse-extra-payload" {
		t.Fatalf("sparse object string/slice fields corrupted: %q / %q", obj.Label, string(obj.Extra))
	}
	_ = wDead.Value()

	// 3. Recursive nested struct WB and >8-ptr bitmap struct WB under concurrent GC storm,
	//    including fresh-zeroed aggregate initialization of a >8-ptr field.
	var stop atomic.Bool
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for !stop.Load() {
			churnHeap(1)
			runtime.GC()
		}
	}()

	holder := &wideWBStruct{}
	for i := uint64(1); i <= 400; i++ {
		var ptrs [10]*gcNode
		for j := 0; j < len(ptrs); j++ {
			ptrs[j] = newNode(i*100 + uint64(j))
		}
		freshWide := &wideWBStruct{
			Ptrs: ptrs,
			Tail: newNode(i*100 + 99),
		}
		freshWide.Pad[0] = 0xDEADBEEFCAFE0000 + i
		freshWide.Pad[3] = uint64(uintptr(unsafe.Pointer(ptrs[0])))
		*holder = *freshWide
		// Also exercise fresh-alloc constant + runtime initialization + nested struct store.
		s := &sparseGCObject{
			Head:  nil,
			Label: "const-init",
			Tail:  freshWide.Tail,
		}
		s.Head = freshWide.Ptrs[0]
		checkNode(t, holder.Ptrs[0], i*100, "wideWB/Ptrs[0]")
		checkNode(t, holder.Ptrs[9], i*100+9, "wideWB/Ptrs[9]")
		checkNode(t, holder.Tail, i*100+99, "wideWB/Tail")
		checkNode(t, s.Head, i*100, "freshSparse/Head")
		checkNode(t, s.Tail, i*100+99, "freshSparse/Tail")
	}

	stop.Store(true)
	wg.Wait()
	checkNode(t, holder.Ptrs[0], 40000, "wideWB/final/Ptrs[0]")
	checkNode(t, holder.Tail, 40099, "wideWB/final/Tail")
}

func TestOverlappingPointerCopyAcrossChunks(t *testing.T) {
	const n = 8199
	for _, right := range []bool{false, true} {
		v := make([]*int, n)
		for i := range v {
			v[i] = new(int)
			*v[i] = i
		}
		if right {
			copy(v[3:], v[:n-3])
		} else {
			copy(v[:n-3], v[3:])
		}
		runtime.GC()
		for i := 0; i < n-3; i++ {
			src, dst := i+3, i
			if right {
				src, dst = i, i+3
			}
			if v[dst] == nil || *v[dst] != src {
				t.Fatalf("right=%t, bad copy at %d", right, dst)
			}
		}
		clear(v)
		for _, p := range v {
			if p != nil {
				t.Fatal("incomplete clear")
			}
		}
	}
}

// TestFreeSpanScavengeBurstAndReuse verifies that scavenging a burst of idle
// small, medium-large, and oversized (>16-page) spans runs in linear time and
// cleanly reuses scavenged spans on subsequent allocations.
func TestFreeSpanScavengeBurstAndReuse(t *testing.T) {
	func() {
		// ~32 MiB of small spans (bucket 1), ~4 MiB of 4-page spans (bucket 4),
		// and ~8 MiB of 20-page oversized spans (bucket 0).
		small := make([]*gcNode, 400_000)
		for i := range small {
			small[i] = newNode(uint64(i + 1))
		}
		med := make([][]byte, 128)
		for i := range med {
			med[i] = make([]byte, 32*1024)
			med[i][0] = byte(i)
		}
		huge := make([][]byte, 48)
		for i := range huge {
			huge[i] = make([]byte, 160*1024)
			huge[i][0] = byte(i)
		}
		runtime.KeepAlive(small)
		runtime.KeepAlive(med)
		runtime.KeepAlive(huge)
	}()

	// Age freed spans past >= 2 GC cycles so the scavenger advises and moves
	// them to scavenged_spans across buckets 0, 1, and 4.
	start := time.Now()
	for i := 0; i < 4; i++ {
		runtime.GC()
	}
	if elapsed := time.Since(start); elapsed > 10*time.Second {
		t.Fatalf("burst free-span scavenge took too long: %v", elapsed)
	}

	// Re-allocate across all three bucket kinds to exercise scavenged_spans reuse.
	reSmall := make([]*gcNode, 64_000)
	for i := range reSmall {
		reSmall[i] = newNode(uint64(700_000 + i))
	}
	reMed := make([][]byte, 64)
	for i := range reMed {
		reMed[i] = make([]byte, 32*1024)
		reMed[i][len(reMed[i])-1] = byte(i)
	}
	reHuge := make([][]byte, 16)
	for i := range reHuge {
		reHuge[i] = make([]byte, 160*1024)
		reHuge[i][len(reHuge[i])-1] = byte(i)
	}
	runtime.GC()
	checkNode(t, reSmall[0], 700_000, "scavengeReuse/small0")
	checkNode(t, reSmall[len(reSmall)-1], 763_999, "scavengeReuse/smallLast")
	if reMed[63][len(reMed[63])-1] != 63 || reHuge[15][len(reHuge[15])-1] != 15 {
		t.Fatal("scavenged large span contents corrupted")
	}
}
