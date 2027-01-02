//go:build llgo && windows && !amd64

package runtime

import "unsafe"

// Frame-pointer stack backtracer for Windows ARM64 (x29/x30) and Windows 386
// (ebp/eip), validated against Win32 GetCurrentThreadStackLimits bounds.

const (
	ehWinFPMinValidAddr = uintptr(4096)
	ehWinFPMaxDelta     = uintptr(16 << 20)
)

// ehWalkFPChain walks a validated frame-pointer chain starting at fp within
// [stackLo, stackHi), recording return addresses, zeroed entry slots, and
// optional caller frame pointers after skipping skip frames.
//
//go:nosplit
//go:nowritebarrierrec
func ehWalkFPChain(fp, stackLo, stackHi uintptr, skip int, pcs, entries, fps *uintptr, maxFrames, maxEntries int) int {
	if maxFrames <= 0 || pcs == nil {
		return 0
	}
	if skip < 0 {
		skip = 0
	}
	const ptrSz = unsafe.Sizeof(uintptr(0))
	if fp < ehWinFPMinValidAddr || (fp&(ptrSz-1)) != 0 || stackHi <= stackLo || fp < stackLo || fp+2*ptrSz > stackHi {
		return 0
	}
	seen, count := 0, 0
	maxSteps := skip + maxFrames + 16
	if maxSteps < 4096 {
		maxSteps = 4096
	}
	if maxSteps > 16448 {
		maxSteps = 16448
	}
	for steps := 0; steps < maxSteps; steps++ {
		if fp == 0 || (fp&(ptrSz-1)) != 0 || fp < stackLo || fp+2*ptrSz > stackHi {
			break
		}
		nextFP := *(*uintptr)(unsafe.Pointer(fp))
		retPC := *(*uintptr)(unsafe.Pointer(fp + ptrSz))
		if retPC < ehWinFPMinValidAddr {
			break
		}
		if seen < skip {
			seen++
		} else {
			off := uintptr(count) * ptrSz
			*(*uintptr)(unsafe.Add(unsafe.Pointer(pcs), off)) = retPC
			if entries != nil && count < maxEntries {
				*(*uintptr)(unsafe.Add(unsafe.Pointer(entries), off)) = 0
			}
			if fps != nil {
				*(*uintptr)(unsafe.Add(unsafe.Pointer(fps), off)) = nextFP
			}
			count++
			if count >= maxFrames {
				break
			}
		}
		if nextFP == 0 || nextFP <= fp || nextFP+2*ptrSz > stackHi || nextFP-fp > ehWinFPMaxDelta || (nextFP&(ptrSz-1)) != 0 {
			break
		}
		fp = nextFP
	}
	return count
}

// ehWalkFPBacktrace walks the Windows ARM64 (x29/x30) or Windows 386 (ebp/eip)
// frame-pointer chain directly using llvm.frameaddress(0) and thread stack
// bounds from GetCurrentThreadStackLimits.
//
//go:noinline
//go:nosplit
//go:nowritebarrierrec
func ehWalkFPBacktrace(skip int, pcs, entries, fps *uintptr, maxFrames, maxEntries int) int {
	if maxFrames <= 0 || pcs == nil {
		return 0
	}
	if skip < 0 {
		skip = 0
	}
	const ptrSz = unsafe.Sizeof(uintptr(0))
	fp := rtFrameAddress()
	if fp < ehWinFPMinValidAddr || (fp&(ptrSz-1)) != 0 {
		return 0
	}
	mp := gTLS.m
	var stackLo, stackHi uintptr
	if mp != nil {
		stackLo, stackHi = mp.stackLo, mp.stackHi
	}
	if stackHi == 0 || fp < stackLo || fp+2*ptrSz > stackHi {
		lo, hi := osThreadStackBounds(fp)
		if hi <= lo || fp < lo || fp+2*ptrSz > hi {
			return 0
		}
		stackLo, stackHi = lo, hi
		if mp != nil && (mp.stackHi == 0 || hi == mp.stackHi) {
			mp.stackLo, mp.stackHi = lo, hi
		}
	}
	return ehWalkFPChain(fp, stackLo, stackHi, skip, pcs, entries, fps, maxFrames, maxEntries)
}

//go:nosplit
func ehBacktraceSupported() bool { return true }

//go:noinline
//go:nosplit
func ehBacktrace(skip int, pcs, entries *uintptr, maxFrames, maxEntries int) int {
	return ehBacktraceWithFP(skip+1, pcs, entries, nil, maxFrames, maxEntries)
}

//go:noinline
//go:nosplit
func ehBacktraceWithFP(skip int, pcs, entries, fps *uintptr, maxFrames, maxEntries int) int {
	return ehWalkFPBacktrace(skip, pcs, entries, fps, maxFrames, maxEntries)
}

//go:noinline
//go:nosplit
func ehBacktraceUnwindWithFP(skip int, pcs, entries, fps *uintptr, maxFrames, maxEntries int) int {
	return ehWalkFPBacktrace(skip, pcs, entries, fps, maxFrames, maxEntries)
}
