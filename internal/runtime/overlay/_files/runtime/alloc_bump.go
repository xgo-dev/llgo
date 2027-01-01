//go:build llgo && embedded && gc_nogc

package runtime

import "unsafe"

// Ultra-compact zero-table bump allocator for bare-metal embedded targets with
// -gc=none. Eliminates all GC span bitmaps, mark queues, sweep tables, and
// cframe slabs to minimize Flash and SRAM footprint.

const (
	gcMaxSmallSize    uintptr = 0
	gcPhaseMark       uint32  = 1
	cframeFlagCFrame  uint32  = 1
	cframeMagicMask   uint32  = 0xFFFFFFFC
	cframeMagicBase   uint32  = 0x4346524C
	cframeMagicPool   uint32  = 0x4346524D
	cframeMagicInline uint32  = 0x4346524F
	cframeHdrSize     uintptr = 16
)

type cframeHeader struct {
	magic  uint32
	class  uint8
	flags  uint8
	_      uint16
	parent unsafe.Pointer
}

var (
	gcZeroBase     uintptr
	gcPhase        uint32
	gcInProgress   uint32
	gcSTWRequested uint32
	gcSTWSeq       uint32
	gcCollectorM   unsafe.Pointer
)

//go:nosplit
func gcSTWCheck() {}

//go:nosplit
//go:nowritebarrierrec
func gcSTWPark() {}

//go:nosplit
func gcSTWWait(seq uint32) { _ = seq }

//go:nosplit
func gcStopTheWorld(self *mState) { _ = self }

//go:nosplit
func gcStartTheWorld(self *mState) { _ = self }

//go:nosplit
func gcBeforeFork() {}

//go:nosplit
func gcAfterFork() {}

//go:nosplit
//go:nowritebarrierrec
func gcRegisterMultiMCollectHook() {}

//go:nosplit
//go:norace
func gcAfterForkInChild() {}

//go:nosplit
//go:norace
func gcAfterCOWForkInChild() {}

//go:nosplit
func gcFlushAndReleaseMCache(mp *mState) { _ = mp }

//go:nosplit
func gcSizeToClass(size uintptr) int {
	_ = size
	return 0
}

//go:nosplit
func gcClassSize(cls int) uintptr {
	_ = cls
	return 0
}

//go:nosplit
func gcTrailingZeros64(x uint64) uint16 {
	if x == 0 {
		return 64
	}
	var n uint16
	for (x & 1) == 0 {
		x >>= 1
		n++
	}
	return n
}

//go:nosplit
func rtFatalWrite(msg string) {
	if len(msg) > 0 {
		osWriteFD(2, unsafe.Pointer(unsafe.StringData(msg)), int32(len(msg)))
	}
}

//go:nosplit
func rtOOM() {
	rtFatalWrite("llgo runtime: out of memory\n")
	osExit(2)
}

//go:nosplit
//go:nowritebarrierrec
func gcAllocObject(size uintptr, noscan bool) unsafe.Pointer {
	_ = noscan
	if size == 0 {
		return unsafe.Pointer(&gcZeroBase)
	}
	p := osAllocPages(size)
	if p == nil {
		rtOOM()
	}
	memclrNoHeapPointers(p, size)
	return p
}

//go:nosplit
//go:nowritebarrierrec
func gcAllocNoScanUninit(size uintptr) unsafe.Pointer {
	p, _ := gcAllocNoScanRaw(size)
	return p
}

//go:nosplit
//go:nowritebarrierrec
func gcAllocNoScanRaw(size uintptr) (unsafe.Pointer, bool) {
	if size == 0 {
		return unsafe.Pointer(&gcZeroBase), false
	}
	p := osAllocPages(size)
	if p == nil {
		rtOOM()
	}
	return p, true
}

//go:nosplit
//go:nowritebarrierrec
func gcAllocObjectNoTrigger(size uintptr, noscan bool) unsafe.Pointer {
	return gcAllocObject(size, noscan)
}

//go:nosplit
//go:nowritebarrierrec
func rtAllocZeroed(size uintptr) unsafe.Pointer {
	return gcAllocObject(size, false)
}

//go:nosplit
func gcAlloc(size uintptr, rtti unsafe.Pointer) unsafe.Pointer {
	noscan := rtti != nil && (*rtABIType)(rtti).ptrBytes == 0
	return gcAllocObject(size, noscan)
}

//go:nosplit
func gcAllocNoScan(size uintptr) unsafe.Pointer {
	return gcAllocObject(size, true)
}

//go:nosplit
func rtRunGC() {}

//go:nosplit
//go:nowritebarrierrec
func gcShade(p unsafe.Pointer) { _ = p }

//go:nosplit
func gcShadeRangeWords(p unsafe.Pointer, size uintptr) { _, _ = p, size }

//go:nosplit
func gcCollectShadowStackObjs(top *shadowFrame) { _ = top }

//go:nosplit
func gcScanShadowStack(top *shadowFrame) { _ = top }

//go:nosplit
func gcScanCoroFrameChain(frame unsafe.Pointer) { _ = frame }

//go:nosplit
func gcRegisterCoroDescNode(nodeRaw unsafe.Pointer) { _ = nodeRaw }

//go:nosplit
func gcSweepAllRemaining() {}

//go:nosplit
//go:nowritebarrierrec
func coroAllocFrame(size uintptr) unsafe.Pointer {
	raw := rtAllocZeroed(cframeHdrSize + size)
	hdr := (*cframeHeader)(raw)
	hdr.magic = cframeMagicPool
	return unsafe.Add(raw, cframeHdrSize)
}

//go:nosplit
//go:nowritebarrierrec
func coroAllocFrameDesc(size uintptr, descNode unsafe.Pointer) unsafe.Pointer {
	_ = descNode
	return coroAllocFrame(size)
}

//go:nosplit
//go:nowritebarrierrec
func coroFreeFrame(frame unsafe.Pointer) { _ = frame }

//go:nosplit
func coroPoolAlloc(size uintptr) unsafe.Pointer {
	return coroAllocFrame(size)
}

//go:nosplit
func coroPoolFree(frame unsafe.Pointer) { _ = frame }

//go:nosplit
func cframeHasHeader() bool { return true }

//go:nosplit
func cframeSetParent(frame, parent unsafe.Pointer) {
	if frame == nil {
		return
	}
	hdr := (*cframeHeader)(unsafe.Add(frame, -int(cframeHdrSize)))
	if (hdr.magic & cframeMagicMask) == cframeMagicBase {
		hdr.parent = parent
	}
}

//go:nosplit
func cframeGetParent(frame unsafe.Pointer) unsafe.Pointer {
	if frame == nil {
		return nil
	}
	hdr := (*cframeHeader)(unsafe.Add(frame, -int(cframeHdrSize)))
	if (hdr.magic & cframeMagicMask) == cframeMagicBase {
		return hdr.parent
	}
	return nil
}

//go:nosplit
func rtFlushMCFrameCache(mp *mState) { _ = mp }

//go:nosplit
func rtReadGCAllStats(live, totalAlloc, totalAllocs, cycles, forced, freed *uint64) {
	_, _, _, _, _, _ = live, totalAlloc, totalAllocs, cycles, forced, freed
}

//go:nosplit
func rtReadGCLastGC() uint64 { return 0 }

//go:nosplit
func rtReadGCExtraStats(osBytes, liveSpans, freedSpans, nextTarget *uint64) {
	_, _, _, _ = osBytes, liveSpans, freedSpans, nextTarget
}

//go:nosplit
func rtReadCFrameStats(inUse, freeSlots, reused, osBytes *uint64) {
	_, _, _, _ = inUse, freeSlots, reused, osBytes
}

//go:nosplit
func memmove(to, from unsafe.Pointer, n uintptr) {
	if n == 0 || to == from || to == nil || from == nil {
		return
	}
	const wordSize = unsafe.Sizeof(uintptr(0))
	dst := uintptr(to)
	src := uintptr(from)
	if dst < src || dst >= src+n {
		var i uintptr
		for ; i+wordSize <= n; i += wordSize {
			*(*uintptr)(unsafe.Add(to, i)) = *(*uintptr)(unsafe.Add(from, i))
		}
		for ; i < n; i++ {
			*(*byte)(unsafe.Add(to, i)) = *(*byte)(unsafe.Add(from, i))
		}
		return
	}
	rem := n
	for rem >= wordSize {
		rem -= wordSize
		*(*uintptr)(unsafe.Add(to, rem)) = *(*uintptr)(unsafe.Add(from, rem))
	}
	for rem > 0 {
		rem--
		*(*byte)(unsafe.Add(to, rem)) = *(*byte)(unsafe.Add(from, rem))
	}
}

//go:nosplit
func memclrNoHeapPointers(ptr unsafe.Pointer, n uintptr) {
	if n == 0 || ptr == nil {
		return
	}
	const wordSize = unsafe.Sizeof(uintptr(0))
	var i uintptr
	for ; i+wordSize <= n; i += wordSize {
		*(*uintptr)(unsafe.Add(ptr, i)) = 0
	}
	for ; i < n; i++ {
		*(*byte)(unsafe.Add(ptr, i)) = 0
	}
}
