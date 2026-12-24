//go:build llgo

package runtime

import "unsafe"

// Pure-Go memory allocator and byte primitives backed directly by osAllocPages
// / osFreePages (zero libc malloc/calloc/free dependency).

const (
	allocAlign     = 16
	allocChunkSize = 1 << 20 // 1 MiB arena chunks
	allocLargeMin  = 1 << 18 // 256 KiB direct OS page allocation
)

var (
	heapCur unsafe.Pointer
	heapEnd uintptr
)

//go:nosplit
func alignAllocSize(n uintptr) uintptr {
	if n == 0 {
		return allocAlign
	}
	return (n + allocAlign - 1) &^ (allocAlign - 1)
}

//go:nosplit
func rtAllocZeroed(size uintptr) unsafe.Pointer {
	if size == 0 {
		size = 1
	}
	need := alignAllocSize(size)
	if need >= allocLargeMin {
		p := osAllocPages(need)
		if p == nil {
			rtFatalWrite("llgo runtime: out of memory\n")
			osExit(2)
		}
		return p
	}
	if heapCur == nil || uintptr(heapCur)+need > heapEnd {
		chunk := osAllocPages(allocChunkSize)
		if chunk == nil {
			rtFatalWrite("llgo runtime: out of memory\n")
			osExit(2)
		}
		heapCur = chunk
		heapEnd = uintptr(chunk) + allocChunkSize
	}
	p := heapCur
	heapCur = unsafe.Add(heapCur, need)
	return p
}

//go:nosplit
func rtFatalWrite(msg string) {
	if len(msg) > 0 {
		osWriteFD(2, unsafe.Pointer(unsafe.StringData(msg)), int32(len(msg)))
	}
}

//go:nosplit
func gcAlloc(size uintptr, rtti unsafe.Pointer) unsafe.Pointer {
	_ = rtti
	return rtAllocZeroed(size)
}

//go:nosplit
func gcAllocNoScan(size uintptr) unsafe.Pointer {
	return rtAllocZeroed(size)
}

//go:nosplit
func coroAllocFrame(size uintptr) unsafe.Pointer {
	return rtAllocZeroed(size)
}

//go:nosplit
func coroFreeFrame(frame unsafe.Pointer) {
	_ = frame
}

//go:nosplit
func memmove(to, from unsafe.Pointer, n uintptr) {
	if n == 0 || to == from || to == nil || from == nil {
		return
	}
	dst := uintptr(to)
	src := uintptr(from)
	if dst < src || dst >= src+n {
		var i uintptr
		for ; i+8 <= n; i += 8 {
			*(*uint64)(unsafe.Add(to, i)) = *(*uint64)(unsafe.Add(from, i))
		}
		for ; i < n; i++ {
			*(*byte)(unsafe.Add(to, i)) = *(*byte)(unsafe.Add(from, i))
		}
		return
	}
	// Overlapping backward copy.
	for i := n; i > 0; i-- {
		*(*byte)(unsafe.Add(to, i-1)) = *(*byte)(unsafe.Add(from, i-1))
	}
}

//go:nosplit
func memclrNoHeapPointers(ptr unsafe.Pointer, n uintptr) {
	if n == 0 || ptr == nil {
		return
	}
	var i uintptr
	for ; i+8 <= n; i += 8 {
		*(*uint64)(unsafe.Add(ptr, i)) = 0
	}
	for ; i < n; i++ {
		*(*byte)(unsafe.Add(ptr, i)) = 0
	}
}
