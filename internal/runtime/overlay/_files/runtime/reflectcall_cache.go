//go:build llgo && !freestanding && !wasm

package runtime

import (
	"internal/abi"
	"unsafe"
)

// Lock-free write-once signature cache for runtime.reflectcall keyed by the
// canonical reflect.funcLayout frametype pointer (*_type). Eliminates repeated
// string parsing and typelink binary search on hot reflect.Value.Call paths.

const rtReflectSigCacheSize = 256 // power of two

type rtReflectSigCacheEntry struct {
	key  unsafe.Pointer // Atomic publish of stackArgsType (write-once)
	info rtReflectSigInfo
}

var (
	rtReflectSigCacheLock       rtMutex
	rtReflectSigCache           [rtReflectSigCacheSize]rtReflectSigCacheEntry
	rtReflectSigStringFallbacks uint64
	rtReflectSigSlowLayoutHits  uint64
)

// rtReadReflectSigStats reports diagnostic counters for runtime.reflectcall
// signature resolution:
//   - stringFallbacks: times rtParseReflectSig missed the {ftyp, isMethod}
//     registry and fell back to string parsing.
//   - slowLayoutHits: times rtReflectSigLookupSlow resolved {ftyp, isMethod}
//     from rtReflectLayoutMap after missing the 256-entry fast cache.
//   - fastCacheEntries: occupied slots in the 256-entry fast cache.
//
//go:nosplit
func rtReadReflectSigStats(stringFallbacks, slowLayoutHits, fastCacheEntries *uint64) {
	if stringFallbacks != nil {
		*stringFallbacks = rtAtomicLoad64(&rtReflectSigStringFallbacks)
	}
	if slowLayoutHits != nil {
		*slowLayoutHits = rtAtomicLoad64(&rtReflectSigSlowLayoutHits)
	}
	if fastCacheEntries != nil {
		var n uint64
		for i := 0; i < rtReflectSigCacheSize; i++ {
			if rtAtomicLoadPtr(&rtReflectSigCache[i].key) != nil {
				n++
			}
		}
		*fastCacheEntries = n
	}
}

//go:nosplit
func rtReflectIsDirectRegType(t *rtABIType, requireFullWord bool) bool {
	if t == nil || t.size == 0 {
		return false
	}
	k := abi.Kind(t.kind & abiKindMask)
	if k == abi.Struct || k == abi.Array {
		return false
	}
	if requireFullWord && (t.size < unsafe.Sizeof(uintptr(0)) || k == abi.Complex64) {
		return false
	}
	return true
}

func rtReflectComputeDirectRegOnly(info *rtReflectSigInfo) bool {
	if info.ftyp == nil || info.retHasPad {
		return false
	}
	base := rtReflectFuncParamBase(info.ftyp)
	numIn := int(info.ftyp.inCount)
	numOut := int(info.ftyp.outCount & ((1 << 15) - 1))
	for i := 0; i < numIn; i++ {
		if !rtReflectIsDirectRegType(rtReflectFuncParamAt(base, i), false) {
			return false
		}
	}
	multiOut := numOut > 1
	for i := 0; i < numOut; i++ {
		if !rtReflectIsDirectRegType(rtReflectFuncParamAt(base, numIn+i), multiOut) {
			return false
		}
	}
	return true
}

func rtReflectSigInfoFromLayout(ent rtReflectLayoutEntry) rtReflectSigInfo {
	info := rtReflectPopulateFromFuncType(ent.ftyp, ent.isMethod)
	info.directRegOnly = rtReflectComputeDirectRegOnly(&info)
	return info
}

// rtReflectSigCacheStore eagerly inserts (frametype, ent) into the lock-free
// rtReflectSigCache so subsequent reflect.funcLayout hits and the very first
// runtime.reflectcall avoid rtReflectLayoutMu and map lookups.
func rtReflectSigCacheStore(key unsafe.Pointer, ent rtReflectLayoutEntry) {
	rtSetOptionalHook(&gcHookScanReflectRoots, rtFuncVal0Ptr(gcScanReflectSigCacheImpl))
	info := rtReflectSigInfoFromLayout(ent)
	h := ((uintptr(key) >> 4) * 2654435761) & (rtReflectSigCacheSize - 1)
	rtReflectSigCacheLock.lock()
	for probe := uintptr(0); probe < 8; probe++ {
		e := &rtReflectSigCache[(h+probe)&(rtReflectSigCacheSize-1)]
		if e.key == key {
			rtReflectSigCacheLock.unlock()
			return
		}
		if e.key == nil {
			e.info = info
			rtAtomicStorePtrWB(&e.key, key)
			rtReflectSigCacheLock.unlock()
			return
		}
	}
	rtReflectSigCacheLock.unlock()
}

//go:noinline
func rtReflectSigLookupSlow(key unsafe.Pointer, stackArgsType *_type) rtReflectSigInfo {
	rtSetOptionalHook(&gcHookScanReflectRoots, rtFuncVal0Ptr(gcScanReflectSigCacheImpl))
	var info rtReflectSigInfo
	if ent, ok := rtLookupReflectFuncLayout(stackArgsType); ok {
		rtAtomicXadd64(&rtReflectSigSlowLayoutHits, 1)
		info = rtReflectSigInfoFromLayout(ent)
	} else {
		info = rtParseReflectSig(stackArgsType)
		info.directRegOnly = rtReflectComputeDirectRegOnly(&info)
	}
	h := ((uintptr(key) >> 4) * 2654435761) & (rtReflectSigCacheSize - 1)
	rtReflectSigCacheLock.lock()
	for probe := uintptr(0); probe < 8; probe++ {
		e := &rtReflectSigCache[(h+probe)&(rtReflectSigCacheSize-1)]
		if e.key == key {
			rtReflectSigCacheLock.unlock()
			return e.info
		}
		if e.key == nil {
			e.info = info
			rtAtomicStorePtrWB(&e.key, key)
			rtReflectSigCacheLock.unlock()
			return info
		}
	}
	rtReflectSigCacheLock.unlock()
	return info
}

// gcScanReflectSigCacheImpl explicitly shades all atomically published entries
// in rtReflectSigCache during STW mark without racing non-atomic global scans.
//
//go:nosplit
//go:nowritebarrierrec
func gcScanReflectSigCacheImpl() {
	for i := 0; i < rtReflectSigCacheSize; i++ {
		e := &rtReflectSigCache[i]
		if k := rtAtomicLoadPtr(&e.key); k != nil {
			gcShade(k)
			if e.info.ftyp != nil {
				gcShade(unsafe.Pointer(e.info.ftyp))
			}
			if e.info.paramsStr != "" {
				gcShade(unsafe.Pointer(unsafe.StringData(e.info.paramsStr)))
			}
			if e.info.retStr != "" {
				gcShade(unsafe.Pointer(unsafe.StringData(e.info.retStr)))
			}
		}
	}
}

func rtReflectSigLookup(stackArgsType *_type) rtReflectSigInfo {
	if stackArgsType == nil {
		return rtReflectSigInfo{}
	}
	key := unsafe.Pointer(stackArgsType)
	h := ((uintptr(key) >> 4) * 2654435761) & (rtReflectSigCacheSize - 1)
	for probe := uintptr(0); probe < 8; probe++ {
		e := &rtReflectSigCache[(h+probe)&(rtReflectSigCacheSize-1)]
		var k unsafe.Pointer
		if rtMultiM == 0 {
			k = e.key
		} else {
			k = rtAtomicLoadPtr(&e.key)
		}
		if k == key {
			return e.info
		}
		if k == nil {
			break
		}
	}
	return rtReflectSigLookupSlow(key, stackArgsType)
}

func rtReflectHasPtrBitFrom(bm abi.IntArgRegBitmap, start int) bool {
	for i := start; i < abi.IntArgRegs; i++ {
		if bm.Get(i) {
			return true
		}
	}
	return false
}

func rtChooseReflectRetShape(info rtReflectSigInfo, stackRetBytes uint32, regArgs *abi.RegArgs) uint8 {
	if stackRetBytes > 64 || (info.retKnown && info.retTotalBytes > 64) {
		return rtRetShapeSRet
	}
	if info.ftyp != nil && rtFuncUsesExplicitSRet(info.ftyp) {
		return rtRetShapeSRet
	}
	if GOARCH == "amd64" {
		if info.retKnown {
			if info.retIntWords > 8 || info.retFloatWords > 8 {
				return rtRetShapeSRet
			}
			if info.retIntWords > 3 || info.retFloatWords > 4 {
				if info.retFloatWords == 0 {
					return rtRetShapeInt8
				}
				if info.retIntWords == 0 {
					return rtRetShapeFloat8
				}
				return rtRetShapeSRet
			}
			switch info.retFloatWords {
			case 3:
				return rtRetShapeFloat3
			case 4:
				return rtRetShapeFloat4
			default:
				return rtRetShapeDefault
			}
		}
		if stackRetBytes > 24 {
			return rtRetShapeInt8
		}
		if info.retIntWords >= 4 || rtReflectHasPtrBitFrom(regArgs.ReturnIsPtr, 3) {
			return rtRetShapeInt8
		}
		if info.retFloatWords > 2 {
			if info.retIntWords == 0 {
				switch info.retFloatWords {
				case 3:
					return rtRetShapeFloat3
				case 4:
					return rtRetShapeFloat4
				default:
					return rtRetShapeFloat8
				}
			}
			return rtRetShapeSRet
		}
		return rtRetShapeDefault
	}
	if GOARCH == "arm64" {
		if info.retKnown && (info.retIntWords > 8 || info.retFloatWords > 8) {
			return rtRetShapeSRet
		}
		if stackRetBytes > 32 && info.retFloatWords == 0 {
			return rtRetShapeInt8
		}
		if info.retFloatWords == 0 && (info.retIntWords > 4 || rtReflectHasPtrBitFrom(regArgs.ReturnIsPtr, 4)) {
			return rtRetShapeInt8
		}
		if info.retIntWords == 0 && info.retFloatWords > 4 {
			return rtRetShapeFloat8
		}
		return rtRetShapeDefault
	}
	if GOARCH == "386" {
		// LLVM RetCC_X86_32_C returns <=3 integer words (eax, edx, ecx) and <=2
		// x87 floats (st0, st1) directly in registers; >3 int words or >2 floats
		// demote to hidden sret at [esp+0] (ret $4 on SysV Linux, ret on MSVC).
		if info.retKnown {
			if info.retIntWords > 3 || info.retFloatWords > 2 {
				return rtRetShapeSRet
			}
		} else if info.retIntWords > 3 || info.retFloatWords > 2 || (info.retFloatWords == 0 && stackRetBytes > 12) {
			return rtRetShapeSRet
		}
		switch info.retFloatWords {
		case 1:
			return rtRetShapeFloat1
		case 2:
			return rtRetShapeFloat2
		default:
			return rtRetShapeDefault
		}
	}
	if GOARCH == "arm" {
		// LLVM RetCC_ARM_AAPCS_Common returns <=4 integer words (r0..r3)
		// sequentially (including split i64 halves, without even-register
		// alignment); >4 int words demote to hidden sret in r0. Keep float
		// returns on sret (ARM packs float32 pairs into s0/s1 inside d0 rather
		// than d0/d1; VFP float-register reflectcall dispatch is not wired).
		if info.retKnown {
			if info.retIntWords > 4 || info.retFloatWords > 0 {
				return rtRetShapeSRet
			}
		} else if info.retIntWords > 4 || info.retFloatWords > 0 || stackRetBytes > 16 {
			return rtRetShapeSRet
		}
		return rtRetShapeDefault
	}
	return rtRetShapeDefault
}
