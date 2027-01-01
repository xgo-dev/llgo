//go:build !baremetal && !nogc

package gotest

import (
	"runtime"
	"runtime/debug"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"
	"weak"
)

type precisionTarget struct {
	id      int
	payload [7]uint64
}

type deadProbe struct {
	addr    uintptr
	wp      weak.Pointer[precisionTarget]
	cleaned *atomic.Bool
}

//go:noinline
func makeDeadProbe(id int) deadProbe {
	obj := &precisionTarget{id: id}
	obj.payload[0] = uint64(id) ^ 0x5a5a5a5a
	cleaned := &atomic.Bool{}
	runtime.AddCleanup(obj, func(flag *atomic.Bool) { flag.Store(true) }, cleaned)
	return deadProbe{addr: uintptr(unsafe.Pointer(obj)), wp: weak.Make(obj), cleaned: cleaned}
}

//go:noinline
func makeLiveTarget(id int) (*precisionTarget, weak.Pointer[precisionTarget]) {
	obj := &precisionTarget{id: id}
	obj.payload[0] = uint64(id) + 1000
	return obj, weak.Make(obj)
}

func waitProbesCollected(t *testing.T, label string, probes []deadProbe) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		runtime.GC()
		runtime.Gosched()
		done := true
		for i := range probes {
			if probes[i].wp.Value() != nil || !probes[i].cleaned.Load() {
				done = false
				break
			}
		}
		if done {
			return
		}
		if time.Now().After(deadline) {
			var alive, uncleaned int
			for i := range probes {
				if probes[i].wp.Value() != nil {
					alive++
				}
				if !probes[i].cleaned.Load() {
					uncleaned++
				}
			}
			t.Fatalf("%s: false retention after GC: %d/%d weak live, %d/%d cleanups pending",
				label, alive, len(probes), uncleaned, len(probes))
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func checkLiveTargets(t *testing.T, label string, ptrs []*precisionTarget, weaks []weak.Pointer[precisionTarget], baseID int) {
	t.Helper()
	for i, p := range ptrs {
		if p == nil || p.id != baseID+i {
			t.Fatalf("%s: live target[%d] corrupted: ptr=%v", label, i, p)
		}
		if wv := weaks[i].Value(); wv != p {
			t.Fatalf("%s: weak pointer[%d] mismatch: got %v want %v", label, i, wv, p)
		}
	}
}

type smallMixedHolder struct {
	fake  uintptr
	real  *precisionTarget
	mid   [4]uint64
	real2 *precisionTarget
	tail  [8]uint64
}

type mediumMixedHolder struct {
	head [80]uint64
	fake uintptr
	real *precisionTarget
	tail [80]uint64
}

// oneSlot32KMixed is 28672 B on 64-bit (28664 B on 32-bit), hitting the 32 KiB
// 1-slot small scan class with inline heapBits.
type oneSlot32KMixed struct {
	head [2048]uint64
	fake uintptr
	real *precisionTarget
	tail [1534]uint64
}

type largeMixedHolder struct {
	head [4096]uint64
	fake uintptr
	real *precisionTarget
	tail [1024]uint64
}

type layout16A struct {
	p *precisionTarget
	a uintptr
}

type layout16B struct {
	a uintptr
	p *precisionTarget
}

type sliceElemMixed struct {
	fakeA uintptr
	real  *precisionTarget
	fakeB [3]uint64
}

func runStructPrecision(t *testing.T, label string) {
	// Small (<= 512 B fast path), medium (> 512 B tiled small), 32 KiB 1-slot
	// small, large (> 32 KiB elemType), and boxed interface (runtime.convT).
	var probes []deadProbe
	var live []*precisionTarget
	var weaks []weak.Pointer[precisionTarget]

	smalls := make([]*smallMixedHolder, 16)
	for i := range smalls {
		pF, pM, pT := makeDeadProbe(1000+i*3), makeDeadProbe(1001+i*3), makeDeadProbe(1002+i*3)
		r1, w1 := makeLiveTarget(50000 + len(live))
		r2, w2 := makeLiveTarget(50001 + len(live))
		h := &smallMixedHolder{fake: pF.addr, real: r1, real2: r2}
		h.mid[0], h.mid[3] = uint64(pM.addr), uint64(pM.addr)+8
		h.tail[0], h.tail[7] = uint64(pT.addr), uint64(pT.addr)+16
		smalls[i] = h
		probes = append(probes, pF, pM, pT)
		live = append(live, r1, r2)
		weaks = append(weaks, w1, w2)
	}

	pMH, pMF, pMT := makeDeadProbe(2000), makeDeadProbe(2001), makeDeadProbe(2002)
	rM, wM := makeLiveTarget(50000 + len(live))
	med := &mediumMixedHolder{fake: pMF.addr, real: rM}
	med.head[0], med.head[79] = uint64(pMH.addr), uint64(pMH.addr)+8
	med.tail[0], med.tail[79] = uint64(pMT.addr), uint64(pMT.addr)+8
	probes, live, weaks = append(probes, pMH, pMF, pMT), append(live, rM), append(weaks, wM)

	p32H, p32F, p32T := makeDeadProbe(2100), makeDeadProbe(2101), makeDeadProbe(2102)
	r32, w32 := makeLiveTarget(50000 + len(live))
	one32 := &oneSlot32KMixed{fake: p32F.addr, real: r32}
	one32.head[0], one32.head[2047] = uint64(p32H.addr), uint64(p32H.addr)+8
	one32.tail[0], one32.tail[1533] = uint64(p32T.addr), uint64(p32T.addr)+8
	probes, live, weaks = append(probes, p32H, p32F, p32T), append(live, r32), append(weaks, w32)

	pLH, pLF, pLT := makeDeadProbe(2200), makeDeadProbe(2201), makeDeadProbe(2202)
	rL, wL := makeLiveTarget(50000 + len(live))
	large := &largeMixedHolder{fake: pLF.addr, real: rL}
	large.head[0], large.head[2048], large.head[4095] = uint64(pLH.addr), uint64(pLH.addr)+8, uint64(pLH.addr)+16
	large.tail[0], large.tail[1023] = uint64(pLT.addr), uint64(pLT.addr)+8
	probes, live, weaks = append(probes, pLH, pLF, pLT), append(live, rL), append(weaks, wL)

	pBox := makeDeadProbe(2300)
	rBox, wBox := makeLiveTarget(50000 + len(live))
	var boxed any = smallMixedHolder{fake: pBox.addr, real: rBox}
	probes, live, weaks = append(probes, pBox), append(live, rBox), append(weaks, wBox)

	waitProbesCollected(t, label+"/structs", probes)
	checkLiveTargets(t, label+"/structs", live, weaks, 50000)

	// Read back every fake-address field after GC so -O2 cannot DSE any store.
	for i, h := range smalls {
		if h.fake != probes[i*3].addr || h.mid[0] != uint64(probes[i*3+1].addr) || h.tail[7] != uint64(probes[i*3+2].addr)+16 {
			t.Fatalf("%s/small[%d]: fake field mismatch", label, i)
		}
	}
	if med.head[0] != uint64(pMH.addr) || med.fake != pMF.addr || med.tail[79] != uint64(pMT.addr)+8 ||
		one32.head[0] != uint64(p32H.addr) || one32.fake != p32F.addr || one32.tail[1533] != uint64(p32T.addr)+8 ||
		large.head[0] != uint64(pLH.addr) || large.fake != pLF.addr || large.tail[1023] != uint64(pLT.addr)+8 ||
		boxed.(smallMixedHolder).fake != pBox.addr {
		t.Fatalf("%s/structs: fake field mismatch after GC", label)
	}
	runtime.KeepAlive(smalls)
	runtime.KeepAlive(med)
	runtime.KeepAlive(one32)
	runtime.KeepAlive(large)
	runtime.KeepAlive(boxed)
}

func runSameSizeClassAndReuse(t *testing.T, label string) {
	// Interleave opposite 16 B layouts in the same span/heapBits uint64 words,
	// then sweep half and reuse slots with opposite layout + untyped closures.
	const pairs = 32
	as := make([]*layout16A, pairs)
	bs := make([]*layout16B, pairs)
	var probes []deadProbe
	var live []*precisionTarget
	var weaks []weak.Pointer[precisionTarget]
	for i := range pairs {
		pA, pB := makeDeadProbe(3000+i*2), makeDeadProbe(3001+i*2)
		rA, wA := makeLiveTarget(70000 + i*2)
		rB, wB := makeLiveTarget(70001 + i*2)
		as[i] = &layout16A{p: rA, a: pA.addr}
		bs[i] = &layout16B{a: pB.addr, p: rB}
		probes = append(probes, pA, pB)
		live = append(live, rA, rB)
		weaks = append(weaks, wA, wB)
	}
	waitProbesCollected(t, label+"/same_class_mixed", probes)
	checkLiveTargets(t, label+"/same_class_mixed", live, weaks, 70000)
	for i := range pairs {
		if as[i].a != probes[i*2].addr || bs[i].a != probes[i*2+1].addr {
			t.Fatalf("%s/same_class_mixed[%d]: fake field mismatch", label, i)
		}
	}

	for i := 0; i < pairs; i += 2 {
		as[i] = nil
	}
	runtime.GC()
	var reuseProbes []deadProbe
	reuseB := make([]*layout16B, pairs/2)
	closures := make([]func() int, pairs/2)
	for i := range pairs / 2 {
		pr := makeDeadProbe(3900 + i)
		rt, _ := makeLiveTarget(79000 + i)
		reuseB[i] = &layout16B{a: pr.addr, p: rt}
		reuseProbes = append(reuseProbes, pr)
		captured := &precisionTarget{id: 89000 + i}
		closures[i] = func() int { return captured.id }
	}
	waitProbesCollected(t, label+"/same_class_reuse", reuseProbes)
	for i, b := range reuseB {
		if b.a != reuseProbes[i].addr || b.p == nil || b.p.id != 79000+i {
			t.Fatalf("%s/reuse_b[%d]: corrupted reused slot", label, i)
		}
		if got := closures[i](); got != 89000+i {
			t.Fatalf("%s/reuse_closure[%d] = %d, want %d", label, i, got, 89000+i)
		}
	}
	runtime.KeepAlive(as)
	runtime.KeepAlive(bs)
	runtime.KeepAlive(reuseB)
	runtime.KeepAlive(closures)
}

func checkMixedSlicePrecision(t *testing.T, label string, s []sliceElemMixed, idxs []int, probeBase, liveBase int) {
	t.Helper()
	probes := make([]deadProbe, 0, len(idxs)*2)
	live := make([]*precisionTarget, 0, len(idxs))
	weaks := make([]weak.Pointer[precisionTarget], 0, len(idxs))
	for k, idx := range idxs {
		pA, pB := makeDeadProbe(probeBase+k*2), makeDeadProbe(probeBase+k*2+1)
		r, w := makeLiveTarget(liveBase + k)
		s[idx] = sliceElemMixed{
			fakeA: pA.addr,
			real:  r,
			fakeB: [3]uint64{uint64(pB.addr), uint64(pA.addr) + 8, uint64(pB.addr) + 16},
		}
		probes = append(probes, pA, pB)
		live = append(live, r)
		weaks = append(weaks, w)
	}
	waitProbesCollected(t, label, probes)
	checkLiveTargets(t, label, live, weaks, liveBase)
	for k, idx := range idxs {
		if s[idx].fakeA != probes[k*2].addr || s[idx].fakeB[0] != uint64(probes[k*2+1].addr) {
			t.Fatalf("%s[%d]: fake field mismatch", label, idx)
		}
	}
	runtime.KeepAlive(s)
}

func runSlicePrecision(t *testing.T, label string) {
	smallIdxs := []int{0, 1, 7, 15, 31}
	// 2500 x 40 B = 100,000 B spans 4 x 32 KiB oblets; indices 819, 1638, 2457
	// straddle the exact 32 KiB, 64 KiB, and 96 KiB oblet boundaries.
	largeIdxs := []int{0, 1, 818, 819, 820, 1638, 1639, 2457, 2499}

	checkMixedSlicePrecision(t, label+"/make_small_slice", make([]sliceElemMixed, 32), smallIdxs, 5000, 90000)
	checkMixedSlicePrecision(t, label+"/make_large_slice", make([]sliceElemMixed, 2500), largeIdxs, 5200, 91000)

	var smallGrow []sliceElemMixed
	for range 48 {
		smallGrow = append(smallGrow, sliceElemMixed{})
	}
	checkMixedSlicePrecision(t, label+"/grow_small_slice", smallGrow, smallIdxs, 5400, 92000)

	var largeGrow []sliceElemMixed
	for range 2500 {
		largeGrow = append(largeGrow, sliceElemMixed{})
	}
	checkMixedSlicePrecision(t, label+"/grow_large_slice", largeGrow, largeIdxs, 5600, 93000)
}

func runConcurrentHeapBitsAndSpanIdxStress(t *testing.T, label string) {
	// Hammer conflicting small layouts, slices, and 1-slot 32 KiB allocations
	// concurrently while sibling Ms grow/shift gcSpanIdx and GC runs concurrently.
	stopGC := make(chan struct{})
	gcDone := make(chan struct{})
	go func() {
		defer close(gcDone)
		for {
			select {
			case <-stopGC:
				return
			default:
				runtime.GC()
				runtime.Gosched()
			}
		}
	}()

	var wg sync.WaitGroup
	errCh := make(chan string, 6)
	for w := range 2 {
		wg.Add(1)
		go func(wid int) {
			defer wg.Done()
			keepA := make([]*layout16A, 0, 32)
			keepB := make([]*layout16B, 0, 32)
			keep32 := make([]*oneSlot32KMixed, 0, 16)
			keepSl := make([]sliceElemMixed, 0, 16)
			for i := range 96 {
				id := wid*10000 + i
				rA := &precisionTarget{id: id}
				rB := &precisionTarget{id: id + 1}
				a := &layout16A{p: rA, a: uintptr(id) * 0x1000}
				b := &layout16B{a: uintptr(id) * 0x2000, p: rB}
				h32 := &oneSlot32KMixed{fake: uintptr(id) * 0x100, real: rA}
				keepA, keepB, keep32 = append(keepA, a), append(keepB, b), append(keep32, h32)
				keepSl = append(keepSl, sliceElemMixed{fakeA: uintptr(id), real: rB})
				if len(keepA) > 32 {
					keepA, keepB = keepA[16:], keepB[16:]
				}
				if len(keep32) > 16 {
					keep32 = keep32[8:]
				}
				if len(keepSl) > 40 {
					keepSl = keepSl[:0]
				}
				if a.p.id != id || b.p.id != id+1 || h32.real.id != id {
					errCh <- "corrupted live target under concurrent heapBits stress"
					return
				}
			}
			for _, h := range keep32 {
				if h.real == nil || h.real.id < wid*10000 {
					errCh <- "lost oneSlot32KMixed live pointer"
					return
				}
			}
			runtime.KeepAlive(keepA)
			runtime.KeepAlive(keepB)
			runtime.KeepAlive(keepSl)
		}(w)
	}
	for w := range 2 {
		wg.Add(1)
		go func(wid int) {
			defer wg.Done()
			spans := make([][]byte, 0, 64)
			for i := range 160 {
				b := make([]byte, 48*1024+((wid*160+i)&7)*16*1024)
				b[0] = byte(i)
				spans = append(spans, b)
				if len(spans) > 64 {
					spans = spans[32:]
				}
			}
			runtime.KeepAlive(spans)
		}(w)
	}
	wg.Wait()
	close(stopGC)
	<-gcDone
	close(errCh)
	for msg := range errCh {
		t.Fatalf("%s/concurrent_stress: %s", label, msg)
	}
}

func TestGCHeapPrecision(t *testing.T) {
	origProcs := runtime.GOMAXPROCS(0)
	defer runtime.GOMAXPROCS(origProcs)

	modes := []struct {
		name   string
		procs  int
		gogc   int
		stress bool
	}{
		{"STW_GOMAXPROCS1_GOGC1", 1, 1, false},
		{"Conc_GOMAXPROCS4_GOGC100", 4, 100, true},
		{"Conc_GOMAXPROCS4_GOGC1", 4, 1, true},
	}

	for _, m := range modes {
		t.Run(m.name, func(t *testing.T) {
			runtime.GOMAXPROCS(m.procs)
			oldGOGC := debug.SetGCPercent(m.gogc)
			defer debug.SetGCPercent(oldGOGC)

			runStructPrecision(t, m.name)
			runSameSizeClassAndReuse(t, m.name)
			runSlicePrecision(t, m.name)
			if m.stress {
				runConcurrentHeapBitsAndSpanIdxStress(t, m.name)
			}
		})
	}
}
