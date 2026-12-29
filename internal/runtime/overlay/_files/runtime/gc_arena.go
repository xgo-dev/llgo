//go:build llgo && !(embedded && gc_nogc)

package runtime

import "unsafe"

const gcSmallArenaBytes uintptr = 2 << 20

// POSIX contiguous 2 MiB OS-zeroed arenas for 16 KiB [0] and 64 KiB [1] small
// spans (protected by gcHeapLock). Cuts per-span mmap syscalls 32x-128x while
// remaining compatible with per-span POSIX munmap/madvise reclamation.
var gcSmallArena [2]struct {
	cur uintptr
	end uintptr
}

//go:nosplit
func gcDrainSmallArenasUnlocked() {
	var p0, p1 unsafe.Pointer
	var n0, n1 uintptr
	gcHeapLock.lock()
	if gcSmallArena[0].cur < gcSmallArena[0].end {
		p0 = unsafe.Pointer(gcSmallArena[0].cur)
		n0 = gcSmallArena[0].end - gcSmallArena[0].cur
		gcSmallArena[0].cur = 0
		gcSmallArena[0].end = 0
	}
	if gcSmallArena[1].cur < gcSmallArena[1].end {
		p1 = unsafe.Pointer(gcSmallArena[1].cur)
		n1 = gcSmallArena[1].end - gcSmallArena[1].cur
		gcSmallArena[1].cur = 0
		gcSmallArena[1].end = 0
	}
	gcHeapLock.unlock()
	if p0 != nil {
		osFreePages(p0, n0)
	}
	if p1 != nil {
		osFreePages(p1, n1)
	}
}

// gcCarveSmallSpanPagesLocked obtains a fresh small-span page run, carving from
// the 2 MiB POSIX arena when available and mapping a new arena strictly outside
// gcHeapLock on miss. Caller holds gcHeapLock; returns holding gcHeapLock. Any
// excess race tail must be released via osFreePages after unlocking gcHeapLock.
//
//go:noinline
//go:nosplit
//go:nowritebarrierrec
func gcCarveSmallSpanPagesLocked(spanBytes uintptr) (raw, excessPtr unsafe.Pointer, excessBytes uintptr, dirty uint8) {
	useArena := GOOS != "windows" && gcIsNativeOS() && (spanBytes == gcSmallSpan16K || spanBytes == gcSmallSpan64K)
	arenaSlot := 0
	if spanBytes == gcSmallSpan64K {
		arenaSlot = 1
	}
	if useArena && gcSmallArena[arenaSlot].end-gcSmallArena[arenaSlot].cur >= spanBytes {
		raw = unsafe.Pointer(gcSmallArena[arenaSlot].cur)
		gcSmallArena[arenaSlot].cur += spanBytes
		return raw, nil, 0, 0
	}
	gcHeapLock.unlock()
	allocBytes := spanBytes
	if useArena {
		allocBytes = gcSmallArenaBytes
	}
	raw = osAllocPages(allocBytes)
	if raw == nil {
		if useArena {
			raw = osAllocPages(spanBytes)
			allocBytes = spanBytes
		}
		if raw == nil {
			rtOOM()
		}
	}
	if !gcIsNativeOS() {
		dirty = 1
	}
	gcHeapLock.lock()
	if useArena && allocBytes > spanBytes {
		if gcSmallArena[arenaSlot].cur >= gcSmallArena[arenaSlot].end {
			gcSmallArena[arenaSlot].cur = uintptr(raw) + spanBytes
			gcSmallArena[arenaSlot].end = uintptr(raw) + allocBytes
		} else {
			excessPtr = unsafe.Add(raw, spanBytes)
			excessBytes = allocBytes - spanBytes
		}
	}
	return raw, excessPtr, excessBytes, dirty
}
