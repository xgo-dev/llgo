//go:build llgo && !freestanding && (darwin || linux) && !(embedded && sched_none)

package runtime

import "unsafe"

// Unix creator-PC capture and STW-parked frame-pointer stack walking.
// Uses LLGo's guaranteed frame-pointer chain ("frame-pointer"="all") with zero
// signals, zero locks, and zero heap allocations.

// rtCaptureCreatorPC returns the caller return PC of newproc/newprocFunc by
// stepping one frame up the live frame-pointer chain.
//
//go:noinline
//go:nosplit
//go:nowritebarrierrec
func rtCaptureCreatorPC() uintptr {
	if GOARCH != "arm64" && GOARCH != "amd64" && GOARCH != "386" {
		return 0
	}
	const ptrSz = unsafe.Sizeof(uintptr(0))
	myFP := uintptr(ehLLVMFrameAddress(0))
	if myFP < 4096 || (myFP&(ptrSz-1)) != 0 {
		return 0
	}
	callerFP := *(*uintptr)(unsafe.Pointer(myFP))
	if callerFP <= myFP || callerFP-myFP >= (1<<20) || (callerFP&(ptrSz-1)) != 0 {
		return 0
	}
	return *(*uintptr)(unsafe.Pointer(callerFP + ptrSz))
}

// rtSaveSTWFrame records the STW-parked caller's frame pointer on mp and caches
// mp's thread stack bounds once per M so runtime.Stack(buf, true) can inspect
// frozen OS stacks during STW without signals or runtime locks.
//
//go:noinline
//go:nosplit
//go:nowritebarrierrec
func rtSaveSTWFrame(mp *mState) {
	if mp == nil || (GOARCH != "arm64" && GOARCH != "amd64" && GOARCH != "386") {
		return
	}
	const ptrSz = unsafe.Sizeof(uintptr(0))
	myFP := uintptr(ehLLVMFrameAddress(0))
	if myFP < 4096 || (myFP&(ptrSz-1)) != 0 {
		mp.stwFP = 0
		return
	}
	if mp.stackHi == 0 {
		lo, hi := osThreadStackBounds(myFP)
		if hi > lo {
			mp.stackLo = lo
			mp.stackHi = hi
		}
	}
	parkFP := *(*uintptr)(unsafe.Pointer(myFP))
	if parkFP > myFP && (parkFP&(ptrSz-1)) == 0 && (mp.stackHi == 0 || (parkFP >= mp.stackLo && parkFP+2*ptrSz <= mp.stackHi)) {
		mp.stwFP = parkFP
	} else {
		mp.stwFP = 0
	}
}

//go:nosplit
//go:nowritebarrierrec
func rtClearSTWFrame(mp *mState) {
	if mp != nil {
		mp.stwFP = 0
	}
}

//go:nosplit
//go:nowritebarrierrec
func rtSTWSnapPrepare() {}

//go:nosplit
//go:nowritebarrierrec
func rtSTWSnapRelease() {}

// rtWalkSTWMStack walks mp's frozen OS stack starting at mp.stwFP, storing
// return PCs into dst[0:maxN]. When PCLN is present, pe.flags&pclnFlagSkip is
// authoritative. When PCLN is absent and nextFP carries ehWrapKindSingleBody,
// dropMarked=true (stripped binary / no local symbols) skips the frame directly
// without consuming dst/pcUsed budget, whereas dropMarked=false tags flags[i]=1
// for outside-STW symbol disambiguation (never invoking dladdr during STW).
//
//go:nosplit
//go:nowritebarrierrec
func rtWalkSTWMStack(mp *mState, dst *uintptr, flags *byte, maxN int, dropMarked bool) int {
	if mp == nil || dst == nil || maxN <= 0 || mp.stwFP == 0 {
		return 0
	}
	const ptrSz = unsafe.Sizeof(uintptr(0))
	fp := mp.stwFP
	lo, hi := mp.stackLo, mp.stackHi
	if hi <= lo || fp < lo || fp+2*ptrSz > hi {
		return 0
	}
	base := unsafe.Pointer(dst)
	fbase := unsafe.Pointer(flags)
	wrapCur := mp.ehWrap.n
	var prevOutline pclnRawEntry
	hasPrevOutline := false
	n := 0
	for fp != 0 && n < maxN {
		if (fp&(ptrSz-1)) != 0 || fp < lo || fp+2*ptrSz > hi {
			break
		}
		nextFP := *(*uintptr)(unsafe.Pointer(fp))
		savedLR := *(*uintptr)(unsafe.Pointer(fp + ptrSz))
		if savedLR == 0 {
			break
		}
		q := savedLR
		if q > 1 {
			q--
		}
		skipFrame := false
		var flag byte
		if pe, ok := ehPCLNFindEntryNoAlloc(q); ok {
			// PCLN is authoritative for savedLR's actual function: never drop a
			// non-skip frameless helper that inherited a marked outer wrapper FP.
			skipFrame = (pe.flags & pclnFlagSkip) != 0
			if !skipFrame {
				if hasPrevOutline {
					hasPrevOutline = false
					if ehPCLNEntryNamesEqual(pe, prevOutline) {
						skipFrame = true
					}
				}
				if !skipFrame && pe.flags&pclnFlagOutline != 0 {
					prevOutline = pe
					hasPrevOutline = true
				}
			}
		} else if nextFP != 0 {
			hasPrevOutline = false
			if nextFP == mp.schedResumeFP {
				break
			}
			wk := ehWrapCursorKind(mp, &wrapCur, nextFP)
			if wk == ehWrapKindCoroStop {
				break
			}
			if wk == ehWrapKindSingleBody || wk == ehWrapKindDeferUnwind {
				if dropMarked || fbase == nil {
					skipFrame = true
				} else {
					flag = byte(wk)
				}
			}
		} else {
			hasPrevOutline = false
		}
		if !skipFrame {
			*(*uintptr)(unsafe.Add(base, uintptr(n)*ptrSz)) = savedLR
			if fbase != nil {
				*(*byte)(unsafe.Add(fbase, uintptr(n))) = flag
			}
			n++
		}
		if nextFP == 0 || nextFP <= fp || nextFP+2*ptrSz > hi || (nextFP&(ptrSz-1)) != 0 {
			break
		}
		fp = nextFP
	}
	return n
}
