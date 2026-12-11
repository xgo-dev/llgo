// The runtime must provide the private iterator ABI without an import of reflect.
package main

import "unsafe"

type iterator struct {
	key, elem, typ, cursor unsafe.Pointer
	guard                  [10]uintptr
}

//go:linkname iterInit reflect.mapiterinit
func iterInit(typ, m unsafe.Pointer, it *iterator)

//go:linkname iterNext reflect.mapiternext
func iterNext(it *iterator)

//go:linkname iterKey reflect.mapiterkey
func iterKey(it *iterator) unsafe.Pointer

//go:linkname iterElem reflect.mapiterelem
func iterElem(it *iterator) unsafe.Pointer

func main() {
	m := map[int]int{1: 11, 2: 12}
	var boxed any = m
	words := *(*[2]unsafe.Pointer)(unsafe.Pointer(&boxed))
	// Check every word past the four-word ABI, including the end of a
	// pre-Go 1.24 caller's 12-word allocation.
	guard := [10]uintptr{1, 2, 3, 4, 5, 6, 7, 8, 9, 10}
	it := iterator{guard: guard}
	iterInit(words[0], words[1], &it)
	var seen [3]bool
	for {
		if it.typ != words[0] || it.guard != guard {
			panic("iterator changed its type or wrote past the fourth word")
		}
		if iterKey(&it) != it.key || iterElem(&it) != it.elem {
			panic("accessors disagree with the caller's key or element slot")
		}
		if it.key == nil {
			break
		}
		k := *(*int)(it.key)
		if k < 1 || k > 2 || seen[k] || it.elem == nil || *(*int)(it.elem) != m[k] {
			panic("unexpected map entry")
		}
		seen[k] = true
		iterNext(&it)
	}
	if !seen[1] || !seen[2] || it.elem != nil {
		panic("iterator did not exhaust both entries")
	}

	it = iterator{key: words[1], elem: words[1]}
	iterNext(&it)
	if it.key != nil || it.elem != nil {
		panic("iterator without a cursor retained an entry")
	}
	println("ok")
}
