//go:build llgo

package test

import (
	"testing"
	"unsafe"

	"github.com/xgo-dev/llgo/runtime/abi"
	rt "github.com/xgo-dev/llgo/runtime/internal/runtime"
)

func TestMapClearsPointerSlots(t *testing.T) {
	mt := abi.TypeFor[map[*int]*int]().MapType()
	for _, op := range []string{"delete", "clear"} {
		t.Run(op, func(t *testing.T) {
			h := rt.MakeMap(mt, 0)
			key, value := new(int), new(int)
			*(**int)(rt.MapAssign(mt, h, unsafe.Pointer(&key))) = value

			// The iterator exposes the key and value slots in the bucket that
			// this one-entry map reuses after either operation.
			ok, k, v := rt.MapIterNext(mt, rt.NewMapIter(mt, h))
			keySlot, valueSlot := (**int)(k), (**int)(v)
			if !ok || *keySlot != key || *valueSlot != value {
				t.Fatal("iterator did not return the stored pointers")
			}
			if op == "delete" {
				rt.MapDelete(mt, h, unsafe.Pointer(&key))
			} else {
				rt.MapClear(mt, h)
			}
			if *keySlot != nil || *valueSlot != nil {
				t.Errorf("bucket still holds pointers after %s: key %p, value %p", op, *keySlot, *valueSlot)
			}
		})
	}
}
