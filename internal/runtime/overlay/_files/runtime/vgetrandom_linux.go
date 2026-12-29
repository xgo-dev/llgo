//go:build llgo && linux && (amd64 || arm64) && !freestanding

package runtime

import "unsafe"

// Linux 6.11+ userspace vDSO getrandom (zero syscalls on hot path).
// Follows the kernel vgetrandom protocol: query opaque state parameters once,
// allocate cache-line-aligned non-page-straddling states via mmap using the
// kernel-supplied prot/flags (including MAP_DROPPABLE), and cache one state
// per M in mState.vgetrandomState.

type vgetrandomParams struct {
	sizeOfOpaqueState uint32
	mmapProt          uint32
	mmapFlags         uint32
	reserved          [13]uint32
}

var vgetrandomAlloc struct {
	lock      rtMutex
	states    unsafe.Pointer // *uintptr off-heap free-list stack
	count     uintptr
	cap       uintptr
	stateSize uintptr
	mmapProt  uintptr
	mmapFlags uintptr
}

//go:noinline
//go:nosplit
//go:nowritebarrierrec
func vdsoCallGetrandom(buf, length, flags, state, stateSize uintptr) int {
	prevCtx := gTLS.closureCtx
	fvp := unsafe.Pointer(&vdsoGetrandomSym)
	f := *(*func(uintptr, uintptr, uintptr, uintptr, uintptr) int)(unsafe.Pointer(&fvp))
	ret := f(buf, length, flags, state, stateSize)
	gTLS.closureCtx = prevCtx
	return ret
}

func vgetrandomInit() {
	if rtAtomicLoadRelaxed64((*uint64)(unsafe.Pointer(&vdsoGetrandomSym))) == 0 {
		return
	}
	var params vgetrandomParams
	if vdsoCallGetrandom(0, 0, 0, uintptr(unsafe.Pointer(&params)), ^uintptr(0)) != 0 {
		return
	}
	if params.sizeOfOpaqueState == 0 {
		return
	}
	vgetrandomAlloc.mmapProt = uintptr(params.mmapProt)
	vgetrandomAlloc.mmapFlags = uintptr(params.mmapFlags)
	rtAtomicStore64((*uint64)(unsafe.Pointer(&vgetrandomAlloc.stateSize)), uint64(params.sizeOfOpaqueState))
}

//go:nosplit
func vgetrandomEnsureCapLocked(need uintptr) bool {
	if need <= vgetrandomAlloc.cap {
		return true
	}
	newCap := vgetrandomAlloc.cap * 2
	if newCap < 64 {
		newCap = 64
	}
	for newCap < need {
		newCap *= 2
	}
	ptrSz := unsafe.Sizeof(uintptr(0))
	pageSz := vdsoPageSize
	if pageSz < 4096 {
		pageSz = 4096
	}
	allocBytes := (newCap*ptrSz + pageSz - 1) &^ (pageSz - 1)
	raw := osAllocPages(allocBytes)
	if raw == nil {
		return false
	}
	oldBuf := vgetrandomAlloc.states
	oldCap := vgetrandomAlloc.cap
	if oldBuf != nil && vgetrandomAlloc.count > 0 {
		memmove(raw, oldBuf, vgetrandomAlloc.count*ptrSz)
	}
	vgetrandomAlloc.states = raw
	vgetrandomAlloc.cap = allocBytes / ptrSz
	if oldBuf != nil && oldCap > 0 {
		oldBytes := (oldCap*ptrSz + pageSz - 1) &^ (pageSz - 1)
		osFreePages(oldBuf, oldBytes)
	}
	return true
}

//go:noinline
//go:nosplit
func vgetrandomGetState() uintptr {
	stateSize := uintptr(rtAtomicLoad64((*uint64)(unsafe.Pointer(&vgetrandomAlloc.stateSize))))
	if stateSize == 0 {
		return 0
	}
	vgetrandomAlloc.lock.lock()
	if vgetrandomAlloc.count == 0 {
		pageSz := vdsoPageSize
		if pageSz < 4096 {
			pageSz = 4096
		}
		const cacheLine uintptr = 128
		aligned := (stateSize + cacheLine - 1) &^ (cacheLine - 1)
		if aligned > pageSz {
			vgetrandomAlloc.lock.unlock()
			return 0
		}
		num := uintptr(rtAtomicLoadRelaxed32(&rtNumCPUVal))
		if num < 4 {
			num = 4
		}
		allocSize := (num*aligned + pageSz - 1) &^ (pageSz - 1)
		perPage := pageSz / aligned
		totalStates := perPage * (allocSize / pageSz)
		r := rawSyscall6(sysNrMmap, 0, allocSize, vgetrandomAlloc.mmapProt, vgetrandomAlloc.mmapFlags, ^uintptr(0), 0)
		if linuxSyscallErr(r) || r == 0 {
			vgetrandomAlloc.lock.unlock()
			return 0
		}
		if !vgetrandomEnsureCapLocked(totalStates) {
			rawSyscall5(sysNrMunmap, r, allocSize, 0, 0, 0)
			vgetrandomAlloc.lock.unlock()
			return 0
		}
		ptrSz := unsafe.Sizeof(uintptr(0))
		cur := r
		for i := uintptr(0); i < totalStates; i++ {
			if (cur&(pageSz-1))+stateSize > pageSz {
				cur = (cur + pageSz - 1) &^ (pageSz - 1)
			}
			*(*uintptr)(unsafe.Add(vgetrandomAlloc.states, vgetrandomAlloc.count*ptrSz)) = cur
			vgetrandomAlloc.count++
			cur += aligned
		}
	}
	vgetrandomAlloc.count--
	state := *(*uintptr)(unsafe.Add(vgetrandomAlloc.states, vgetrandomAlloc.count*unsafe.Sizeof(uintptr(0))))
	vgetrandomAlloc.lock.unlock()
	return state
}

//go:nosplit
func vgetrandomDestroy(mp *mState) {
	if mp == nil || mp.vgetrandomState == 0 {
		return
	}
	state := mp.vgetrandomState
	mp.vgetrandomState = 0
	vgetrandomAlloc.lock.lock()
	if vgetrandomEnsureCapLocked(vgetrandomAlloc.count + 1) {
		*(*uintptr)(unsafe.Add(vgetrandomAlloc.states, vgetrandomAlloc.count*unsafe.Sizeof(uintptr(0)))) = state
		vgetrandomAlloc.count++
	}
	vgetrandomAlloc.lock.unlock()
}

func vgetrandom(p []byte, flags uint32) (ret int, supported bool) {
	stateSize := uintptr(rtAtomicLoadRelaxed64((*uint64)(unsafe.Pointer(&vgetrandomAlloc.stateSize))))
	if stateSize == 0 {
		return -1, false
	}
	mp := gTLS.m
	if mp == nil {
		mp = rtCurrentM()
		if mp == nil {
			return -1, false
		}
	}
	state := mp.vgetrandomState
	if state == 0 {
		state = vgetrandomGetState()
		if state == 0 {
			return -1, false
		}
		mp.vgetrandomState = state
	}
	return vdsoCallGetrandom(uintptr(unsafe.Pointer(unsafe.SliceData(p))), uintptr(len(p)), uintptr(flags), state, stateSize), true
}
