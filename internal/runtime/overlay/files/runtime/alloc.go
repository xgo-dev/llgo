//go:build llgo

package runtime

import "unsafe"

// Pure-Go memory allocator and byte primitives backed directly by osAllocPages
// / osFreePages (zero libc malloc/calloc/free dependency).

const allocAlign = 16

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
	if need < size {
		rtFatalWrite("llgo runtime: out of memory\n")
		osExit(2)
	}
	chunkSize := osAllocChunkSize()
	largeMin := chunkSize >> 2
	if largeMin < allocAlign {
		largeMin = allocAlign
	}
	if need >= largeMin {
		p := osAllocPages(need)
		if p == nil {
			rtFatalWrite("llgo runtime: out of memory\n")
			osExit(2)
		}
		return p
	}
	if heapCur == nil || heapEnd-uintptr(heapCur) < need {
		chunk := osAllocPages(chunkSize)
		if chunk == nil {
			rtFatalWrite("llgo runtime: out of memory\n")
			osExit(2)
		}
		heapCur = chunk
		heapEnd = uintptr(chunk) + chunkSize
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
	// Overlapping backward copy: word-at-a-time with byte tail.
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

//go:nosplit
func gcRegisterRootTable(nodeRaw unsafe.Pointer) {
	_ = nodeRaw
}
