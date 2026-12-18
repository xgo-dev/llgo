//go:build llgo

package test

import (
	"testing"
	"unsafe"

	"github.com/xgo-dev/llgo/runtime/abi"
	rt "github.com/xgo-dev/llgo/runtime/internal/runtime"
)

func TestMapIterClearReusesOverflowBucket(t *testing.T) {
	mt := *abi.TypeFor[map[int]int]().MapType()
	// Each group of 16 fills a different primary bucket and one overflow
	// bucket. This table has a single preallocated overflow bucket to reuse.
	mt.Hasher = func(key unsafe.Pointer, seed uintptr) uintptr {
		return uintptr(*(*int)(key) / 16)
	}
	h := rt.MakeMap(&mt, 64)
	fill := func(start int) {
		for k := start; k < start+16; k++ {
			*(*int)(rt.MapAssign(&mt, h, unsafe.Pointer(&k))) = k
		}
	}
	fill(0)
	pending := rt.NewMapIter(&mt, h)
	inOverflow := rt.NewMapIter(&mt, h)
	var oldSlot unsafe.Pointer
	for i := 0; i < 9; i++ {
		ok, _, slot := rt.MapIterNext(&mt, inOverflow)
		if !ok {
			t.Fatal("iterator ended before reaching the overflow bucket")
		}
		oldSlot = slot
	}

	refillKey := *(*int)(oldSlot) + 16
	rt.MapClear(&mt, h)
	fill(16)
	if slot := rt.MapAccess1(&mt, h, unsafe.Pointer(&refillKey)); slot != oldSlot {
		t.Fatalf("refill used overflow value slot %p, want the original slot %p", slot, oldSlot)
	}
	for _, it := range []*rt.MapIter{pending, inOverflow} {
		if ok, k, v := rt.MapIterNext(&mt, it); ok || k != nil || v != nil {
			t.Fatal("pre-clear iterator yielded an entry after overflow reuse")
		}
	}
}
