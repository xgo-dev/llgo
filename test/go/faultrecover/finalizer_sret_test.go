package faultrecover

import (
	"runtime"
	"sync/atomic"
	"testing"
	"time"
)

type finB struct{ id int }

type finA struct {
	b  *finB
	id int
}

type finHuge struct{ id int }

type finIfaceObj struct{ id int }

type finPlain struct{ id int }

type finNamedPtr *finPlain

type finTag interface{ FinID() int }

func (o *finIfaceObj) FinID() int { return o.id }

var (
	finState    [64]atomic.Int32
	finBCount   atomic.Int32
	finHugeDone atomic.Int32
	finAnyDone  atomic.Int32
	finIfcDone  atomic.Int32
	finNamDone  atomic.Int32
)

func finalLargeA(a *finA) (unused [250]int) {
	if !finState[a.id].CompareAndSwap(0, 1) {
		panic("finalLargeA bad state")
	}
	return
}

func finalOrderB(b *finB) {
	if !finState[b.id].CompareAndSwap(1, 2) {
		panic("finalOrderB ran before finalLargeA")
	}
	finBCount.Add(1)
}

func finalHugeSRet(h *finHuge) (unused [10000]uint64) {
	_ = h.id
	finHugeDone.Add(1)
	return
}

func finalAnySRet(x any) (unused [300]int) {
	if x != nil {
		finAnyDone.Add(1)
	}
	return
}

func finalIfaceSRet(t finTag) (unused [300]int) {
	if t.FinID() == 77 {
		finIfcDone.Add(1)
	}
	return
}

func finalNamedToUnnamedSRet(o *finPlain) (unused [300]int) {
	if o.id == 88 {
		finNamDone.Add(1)
	}
	return
}

func nofinalCancel(b *finB) {
	panic("cleared finalizer ran")
}

//go:noinline
func allocFinalizerTargets() {
	for i := 0; i < len(finState); i++ {
		b := &finB{id: i}
		a := &finA{b: b, id: i}
		c := &finB{id: i}
		runtime.SetFinalizer(c, nofinalCancel)
		runtime.SetFinalizer(b, finalOrderB)
		runtime.SetFinalizer(a, finalLargeA)
		runtime.SetFinalizer(c, nil)
	}
	h := &finHuge{id: 1}
	runtime.SetFinalizer(h, finalHugeSRet)
	o1 := &finIfaceObj{id: 55}
	runtime.SetFinalizer(o1, finalAnySRet)
	o2 := &finIfaceObj{id: 77}
	runtime.SetFinalizer(o2, finalIfaceSRet)
	o3 := finNamedPtr(&finPlain{id: 88})
	runtime.SetFinalizer(o3, finalNamedToUnnamedSRet)
}

func TestSetFinalizerLargeReturnAndOrdering(t *testing.T) {
	for i := range finState {
		finState[i].Store(0)
	}
	finBCount.Store(0)
	finHugeDone.Store(0)
	finAnyDone.Store(0)
	finIfcDone.Store(0)
	finNamDone.Store(0)

	allocFinalizerTargets()
	for i := 0; i < 200; i++ {
		runtime.GC()
		runtime.Gosched()
		time.Sleep(2 * time.Millisecond)
		if finBCount.Load() >= int32(len(finState)*8/10) &&
			finHugeDone.Load() == 1 &&
			finAnyDone.Load() == 1 &&
			finIfcDone.Load() == 1 &&
			finNamDone.Load() == 1 {
			return
		}
	}
	t.Fatalf("finalizers incomplete: B=%d huge=%d any=%d iface=%d named=%d",
		finBCount.Load(), finHugeDone.Load(), finAnyDone.Load(), finIfcDone.Load(), finNamDone.Load())
}
