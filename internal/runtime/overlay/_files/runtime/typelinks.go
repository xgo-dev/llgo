//go:build llgo && (!freestanding || wasm || ((embedded || baremetal) && !avr))

package runtime

import "unsafe"

// Compiled RTTI typelink registry populated at startup by per-package
// `<pkg>.$registerTypelinks` helpers emitted per CGU by
// internal/lower/reflectdata and invoked from entry startup when package
// reflect is reachable.

type rtTypelinkNode struct {
	next       *rtTypelinkNode
	types      unsafe.Pointer
	count      uintptr
	registered uintptr
}

type rtTypelinkSortedCache struct {
	gen   uint32
	types []unsafe.Pointer
}

type rtTypelinkOffCache struct {
	gen      uint32
	sections []unsafe.Pointer
	offsets  [][]int32
}

var (
	rtTypelinkLock      rtMutex
	rtTypelinkHead      *rtTypelinkNode
	rtTypelinkGen       uint32
	rtTypelinkSortedPtr unsafe.Pointer // *rtTypelinkSortedCache, published atomically
	rtTypelinkOffPtr    unsafe.Pointer // *rtTypelinkOffCache, published atomically
)

// Tag bit in rtTypelinkNode.count marking compact 4-byte base-relative int32
// offsets (target - &table) instead of pointer-sized absolute addresses.
const rtTypelinkRel32Flag = ^uintptr(0) ^ (^uintptr(0) >> 1)

//go:nosplit
func rtRegisterTypelinks(node *rtTypelinkNode) {
	if node == nil || node.types == nil || node.count&^rtTypelinkRel32Flag == 0 {
		return
	}
	rtTypelinkLock.lock()
	if node.registered != 0 {
		rtTypelinkLock.unlock()
		return
	}
	node.registered = 1
	node.next = rtTypelinkHead
	rtTypelinkHead = node
	rtAtomicStore32(&rtTypelinkGen, rtTypelinkGen+1)
	rtTypelinkLock.unlock()
}

func rtTypelinkLess(a, b unsafe.Pointer) bool {
	if a == b {
		return false
	}
	sa := rtTypeName((*rtABIType)(a))
	sb := rtTypeName((*rtABIType)(b))
	if sa != sb {
		return sa < sb
	}
	return uintptr(a) < uintptr(b)
}

func rtSiftDownTypelinks(s []unsafe.Pointer, root, end int) {
	for {
		child := 2*root + 1
		if child >= end {
			return
		}
		if child+1 < end && rtTypelinkLess(s[child], s[child+1]) {
			child++
		}
		if !rtTypelinkLess(s[root], s[child]) {
			return
		}
		s[root], s[child] = s[child], s[root]
		root = child
	}
}

func rtSortTypelinks(s []unsafe.Pointer) {
	n := len(s)
	if n < 2 {
		return
	}
	for i := n/2 - 1; i >= 0; i-- {
		rtSiftDownTypelinks(s, i, n)
	}
	for end := n - 1; end > 0; end-- {
		s[0], s[end] = s[end], s[0]
		rtSiftDownTypelinks(s, 0, end)
	}
}

func rtBuildSortedTypelinks() []unsafe.Pointer {
	gen := rtAtomicLoad32(&rtTypelinkGen)
	if gen == 0 {
		return nil
	}
	if c := (*rtTypelinkSortedCache)(rtAtomicLoadPtr(&rtTypelinkSortedPtr)); c != nil && c.gen == gen {
		return c.types
	}
	rtTypelinkLock.lock()
	head := rtTypelinkHead
	gen = rtTypelinkGen
	var total uintptr
	for n := head; n != nil; n = n.next {
		total += n.count &^ rtTypelinkRel32Flag
	}
	rtTypelinkLock.unlock()
	if total == 0 {
		return nil
	}
	ptrSz := unsafe.Sizeof(uintptr(0))
	buf := rtAllocZeroed(total * ptrSz)
	if buf == nil {
		return nil
	}
	all := unsafe.Slice((*unsafe.Pointer)(buf), int(total))
	idx := 0
	for n := head; n != nil && idx < int(total); n = n.next {
		cnt := n.count &^ rtTypelinkRel32Flag
		if (n.count & rtTypelinkRel32Flag) != 0 {
			for i := uintptr(0); i < cnt && idx < int(total); i++ {
				off := *(*int32)(unsafe.Add(n.types, i*4))
				if off != 0 {
					all[idx] = unsafe.Add(n.types, int(off))
					idx++
				}
			}
			continue
		}
		for i := uintptr(0); i < cnt && idx < int(total); i++ {
			p := *(*unsafe.Pointer)(unsafe.Add(n.types, i*ptrSz))
			if p != nil {
				all[idx] = p
				idx++
			}
		}
	}
	all = all[:idx]
	rtSortTypelinks(all)
	// Compact duplicate RTTI pointers (LinkOnceODR descriptors referenced by multiple packages).
	out := 0
	for i := 0; i < len(all); i++ {
		if out == 0 || all[i] != all[out-1] {
			all[out] = all[i]
			out++
		}
	}
	all = all[:out]
	entry := &rtTypelinkSortedCache{gen: gen, types: all}
	rtSetOptionalHook(&gcHookScanTypelinkRoots, rtFuncVal0Ptr(gcScanTypelinkRootsImpl))
	atomicStorePointer(&rtTypelinkSortedPtr, unsafe.Pointer(entry))
	return all
}

//go:linkname reflectCompiledTypelinks reflect.compiledTypelinks
func reflectCompiledTypelinks() ([]unsafe.Pointer, [][]unsafe.Pointer) {
	return rtBuildSortedTypelinks(), nil
}

//go:linkname reflectTypelinks reflect.typelinks
func reflectTypelinks() ([]unsafe.Pointer, [][]int32) {
	all := rtBuildSortedTypelinks()
	if len(all) == 0 {
		return nil, nil
	}
	gen := rtAtomicLoad32(&rtTypelinkGen)
	if c := (*rtTypelinkOffCache)(rtAtomicLoadPtr(&rtTypelinkOffPtr)); c != nil && c.gen == gen {
		return c.sections, c.offsets
	}
	const maxSpan = uint64(0x7fffffff)
	minPtr := all[0]
	minAddr := uintptr(minPtr)
	maxAddr := minAddr
	for i := 1; i < len(all); i++ {
		u := uintptr(all[i])
		if u < minAddr {
			minAddr = u
			minPtr = all[i]
		}
		if u > maxAddr {
			maxAddr = u
		}
	}
	var secs []unsafe.Pointer
	var offs [][]int32
	if uint64(maxAddr-minAddr) <= maxSpan {
		o := make([]int32, len(all))
		for i, p := range all {
			o[i] = int32(uintptr(p) - minAddr)
		}
		secs = []unsafe.Pointer{minPtr}
		offs = [][]int32{o}
	} else {
		// Fallback when descriptors span > 2 GiB (e.g. dynamic plugins): one section per entry.
		secs = make([]unsafe.Pointer, len(all))
		offs = make([][]int32, len(all))
		zeroOff := []int32{0}
		for i, p := range all {
			secs[i] = p
			offs[i] = zeroOff
		}
	}
	entry := &rtTypelinkOffCache{gen: gen, sections: secs, offsets: offs}
	rtSetOptionalHook(&gcHookScanTypelinkRoots, rtFuncVal0Ptr(gcScanTypelinkRootsImpl))
	atomicStorePointer(&rtTypelinkOffPtr, unsafe.Pointer(entry))
	return secs, offs
}

// gcScanTypelinkRootsImpl explicitly shades the atomically published Go-heap
// typelink caches during STW mark without racing against non-atomic global scans.
//
//go:nosplit
//go:nowritebarrierrec
func gcScanTypelinkRootsImpl() {
	if p := rtAtomicLoadPtr(&rtTypelinkSortedPtr); p != nil {
		gcShade(p)
	}
	if p := rtAtomicLoadPtr(&rtTypelinkOffPtr); p != nil {
		gcShade(p)
	}
}

//go:linkname reflectResolveNameOff reflect.resolveNameOff
func reflectResolveNameOff(ptrInModule unsafe.Pointer, off int32) unsafe.Pointer {
	return rtReflectResolveOff(ptrInModule, off)
}

//go:linkname reflectResolveTypeOff reflect.resolveTypeOff
func reflectResolveTypeOff(rtype unsafe.Pointer, off int32) unsafe.Pointer {
	return rtReflectResolveOff(rtype, off)
}

//go:linkname reflectResolveTextOff reflect.resolveTextOff
func reflectResolveTextOff(rtype unsafe.Pointer, off int32) unsafe.Pointer {
	return rtReflectResolveOff(rtype, off)
}

//go:linkname reflectAddReflectOff reflect.addReflectOff
func reflectAddReflectOff(ptr unsafe.Pointer) int32 { return rtReflectAddOff(ptr) }
