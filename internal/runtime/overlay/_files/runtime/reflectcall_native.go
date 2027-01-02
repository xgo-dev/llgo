//go:build llgo && !freestanding && !wasm

package runtime

import (
	"internal/abi"
	"unsafe"
)

// Exact reflect.funcLayout descriptor registry, typed Go-ABI -> CCGo-ABI
// argument packing, and native //llgo:cdecl / //llgo:stdcall C ABI validation
// for runtime.reflectcall.

type rtReflectLayoutEntry struct {
	ftyp     *rtABIFuncType
	isMethod bool
}

var (
	rtReflectLayoutMu  rtMutex
	rtReflectLayoutMap map[uintptr]rtReflectLayoutEntry
)

// rtReflectFuncConvMismatch reports whether two abi.Type pointers are both
// abi.Func descriptors with different calling conventions (Go funcval
// PtrBytes > 0 vs native //llgo:cdecl / //llgo:stdcall PtrBytes == 0).
// Invoked at entry of unmodified GOROOT reflect.haveIdenticalUnderlyingType.
//
//go:nosplit
func rtReflectFuncConvMismatch(t, v unsafe.Pointer) bool {
	if t == nil || v == nil {
		return false
	}
	at := (*rtABIType)(t)
	av := (*rtABIType)(v)
	if abi.Kind(at.kind&abiKindMask) != abi.Func || abi.Kind(av.kind&abiKindMask) != abi.Func {
		return false
	}
	return (at.ptrBytes == 0) != (av.ptrBytes == 0)
}

// rtRecordReflectFuncLayout associates a reflect.funcLayout frametype pointer
// with its exact {ftyp, isMethod} descriptor (with isMethod derived directly
// from rcvr != nil). The registry is the exact descriptor source for
// runtime.reflectcall.
// Hot reflect.funcLayout cache hits check the lock-free rtReflectSigCache
// before taking rtReflectLayoutMu or writing rtReflectLayoutMap.
func rtRecordReflectFuncLayout(frametype, ftyp, rcvr unsafe.Pointer) {
	if frametype == nil || ftyp == nil {
		return
	}
	isMethod := rcvr != nil
	h := ((uintptr(frametype) >> 4) * 2654435761) & (rtReflectSigCacheSize - 1)
	for probe := uintptr(0); probe < 8; probe++ {
		e := &rtReflectSigCache[(h+probe)&(rtReflectSigCacheSize-1)]
		var k unsafe.Pointer
		if rtMultiM == 0 {
			k = e.key
		} else {
			k = rtAtomicLoadPtr(&e.key)
		}
		if k == frametype {
			if unsafe.Pointer(e.info.ftyp) == ftyp && e.info.isMethod == isMethod {
				return
			}
			break
		}
		if k == nil {
			break
		}
	}
	rtRecordReflectFuncLayoutSlow(frametype, ftyp, isMethod)
}

//go:noinline
func rtRecordReflectFuncLayoutSlow(frametype, ftyp unsafe.Pointer, isMethod bool) {
	ent := rtReflectLayoutEntry{
		ftyp:     (*rtABIFuncType)(ftyp),
		isMethod: isMethod,
	}
	rtReflectLayoutMu.lock()
	if rtReflectLayoutMap == nil {
		rtReflectLayoutMap = make(map[uintptr]rtReflectLayoutEntry)
	}
	key := uintptr(frametype)
	if rtReflectLayoutMap[key] != ent {
		rtReflectLayoutMap[key] = ent
	}
	rtReflectLayoutMu.unlock()
	rtReflectSigCacheStore(frametype, ent)
}

func rtLookupReflectFuncLayout(frametype *_type) (rtReflectLayoutEntry, bool) {
	if frametype == nil {
		return rtReflectLayoutEntry{}, false
	}
	rtReflectLayoutMu.lock()
	var ent rtReflectLayoutEntry
	var ok bool
	if rtReflectLayoutMap != nil {
		ent, ok = rtReflectLayoutMap[uintptr(unsafe.Pointer(frametype))]
	}
	rtReflectLayoutMu.unlock()
	if !ok || ent.ftyp == nil {
		return rtReflectLayoutEntry{}, false
	}
	return ent, true
}

func rtReflectPopulateFromFuncType(ftyp *rtABIFuncType, isMethod bool) rtReflectSigInfo {
	var info rtReflectSigInfo
	info.ftyp = ftyp
	info.isMethod = isMethod
	info.retKnown = true
	if isMethod {
		info.argIntWords = 1
	}
	base := rtReflectFuncParamBase(ftyp)
	numIn := int(ftyp.inCount)
	numOut := int(ftyp.outCount & ((1 << 15) - 1))
	for i := 0; i < numIn; i++ {
		ai, af, _, _, _ := rtReflectClassifyABIType(rtReflectFuncParamAt(base, i))
		info.argIntWords += ai
		info.argFloatWords += af
	}
	var maxAlign uintptr = 1
	for i := 0; i < numOut; i++ {
		ri, rf, sz, al, rp := rtReflectClassifyABIType(rtReflectFuncParamAt(base, numIn+i))
		if al > maxAlign {
			maxAlign = al
		}
		info.retTotalBytes = rtReflectAlignUp(info.retTotalBytes, al) + sz
		info.retIntWords += ri
		info.retFloatWords += rf
		if rp {
			info.retHasPad = true
		}
	}
	info.retTotalBytes = rtReflectAlignUp(info.retTotalBytes, maxAlign)
	return info
}

// rtPackReflectCallArgs translates Go-ABI (regArgs + stackArgs[0..stackRetOffset])
// arguments into declaration-ordered CCGo register + stack slots using the
// exact *rtABIFuncType descriptor recorded by reflect.funcLayout.
// Returns true if exact signature packing succeeded; returns false when
// signature metadata (info.ftyp) is absent or when argument packing / stack
// bounds validation fails (e.g., nil stackArgs or receiver/argument exceeding
// stackRetOffset).
func rtPackReflectCallArgs(info rtReflectSigInfo, regArgs *abi.RegArgs, stackArgs unsafe.Pointer, stackRetOffset uint32, dst *rtReflectPackedArgs) bool {
	if info.ftyp == nil {
		return false
	}
	ws := unsafe.Sizeof(uintptr(0))
	var goCur rtReflectGoCursor

	if info.isMethod {
		if abi.IntArgRegs >= 1 {
			dst.pushInt(rtReflectGetIntReg(regArgs, 0), ws)
			goCur.iregs = 1
		} else {
			if stackArgs == nil || ws > uintptr(stackRetOffset) {
				return false
			}
			dst.pushInt(*(*uintptr)(stackArgs), ws)
			goCur.stackBytes = ws
		}
	}

	base := rtReflectFuncParamBase(info.ftyp)
	numIn := int(info.ftyp.inCount)
	for i := 0; i < numIn; i++ {
		t := rtReflectFuncParamAt(base, i)
		if !dst.packOneABIType(t, &goCur, regArgs, stackArgs, stackRetOffset) {
			return false
		}
	}
	return true
}

func rtReflectIsNativeIntOrPtr(t *rtABIType) bool {
	if t == nil {
		return false
	}
	switch abi.Kind(t.kind & abiKindMask) {
	case abi.Bool, abi.Int, abi.Int8, abi.Int16, abi.Int32, abi.Int64,
		abi.Uint, abi.Uint8, abi.Uint16, abi.Uint32, abi.Uint64, abi.Uintptr,
		abi.Pointer, abi.UnsafePointer, abi.Chan, abi.Map, abi.Func:
		return true
	default:
		return false
	}
}

func rtReflectIsNativeFloat(t *rtABIType) bool {
	if t == nil {
		return false
	}
	k := abi.Kind(t.kind & abiKindMask)
	return k == abi.Float32 || k == abi.Float64
}

func rtReflectIsNativeTwoWordHdr(t *rtABIType) bool {
	if t == nil {
		return false
	}
	k := abi.Kind(t.kind & abiKindMask)
	return k == abi.String || k == abi.Interface
}

const (
	rtNativeRetVoid    uint8 = 0
	rtNativeRetInt1    uint8 = 1
	rtNativeRetInt2    uint8 = 2
	rtNativeRetFloat32 uint8 = 3
	rtNativeRetFloat64 uint8 = 4
	rtNativeRetSRet16  uint8 = 5
)

//go:nosplit
func rtReflectFloat32ToBits(v float32) uint64 {
	return uint64(*(*uint32)(unsafe.Pointer(&v)))
}

// rtReflectPlanNativeC validates that a native //llgo:cdecl / //llgo:stdcall
// function signature matches the platform C ABI supported by
// rtReflectCallNativeC and returns (retKind, ok). Signatures whose C ABI
// differs from the supported register/16B-return forms (such as aggregate
// structs like struct{ a, b int32 }, arrays, slices, complex values, variadic
// calls, or stack-spilled args) return (_, false) so reflectcall fails closed
// instead of corrupting registers.
func rtReflectPlanNativeC(info *rtReflectSigInfo) (uint8, bool) {
	ftyp := info.ftyp
	if ftyp == nil || info.isMethod {
		return 0, false
	}
	if ftyp.outCount&(1<<15) != 0 {
		return 0, false
	}
	isWin64 := GOARCH == "amd64" && GOOS == "windows"
	isSysV64 := GOARCH == "amd64" && GOOS != "windows"
	isARM64 := GOARCH == "arm64"
	if !isWin64 && !isSysV64 && !isARM64 {
		return 0, false
	}

	base := rtReflectFuncParamBase(ftyp)
	numIn := int(ftyp.inCount)
	numOut := int(ftyp.outCount & ((1 << 15) - 1))

	// 1. Validate return shape and determine whether platform C ABI uses sret.
	retKind := rtNativeRetVoid
	usesSRet := false
	switch numOut {
	case 0:
		retKind = rtNativeRetVoid
	case 1:
		rt := rtReflectFuncParamAt(base, numIn)
		switch {
		case rtReflectIsNativeIntOrPtr(rt):
			retKind = rtNativeRetInt1
		case rtReflectIsNativeFloat(rt):
			if abi.Kind(rt.kind&abiKindMask) == abi.Float32 {
				retKind = rtNativeRetFloat32
			} else {
				retKind = rtNativeRetFloat64
			}
		case rtReflectIsNativeTwoWordHdr(rt):
			// 16-byte string/interface: 2 int regs on SysV64/ARM64; hidden sret on Win64.
			if isWin64 {
				retKind = rtNativeRetSRet16
				usesSRet = true
			} else {
				retKind = rtNativeRetInt2
			}
		default:
			return 0, false
		}
	case 2:
		r0 := rtReflectFuncParamAt(base, numIn)
		r1 := rtReflectFuncParamAt(base, numIn+1)
		if !rtReflectIsNativeIntOrPtr(r0) || !rtReflectIsNativeIntOrPtr(r1) {
			return 0, false
		}
		al1 := uintptr(r1.align)
		if al1 < 1 {
			al1 = 1
		}
		off1 := rtReflectAlignUp(r0.size, al1)
		// Require field 0 in word 0 and field 1 in word 1 (16B total) so
		// platform C ABI matches a 2-word register/sret return (e.g. (bool, int),
		// (int, int)) and rejects sub-word packed pairs like (int32, int32).
		if off1 != 8 || r1.size > 8 {
			return 0, false
		}
		if isWin64 {
			retKind = rtNativeRetSRet16
			usesSRet = true
		} else {
			retKind = rtNativeRetInt2
		}
	default:
		return 0, false
	}

	// 2. Validate parameters fit strictly in C ABI argument registers without
	// struct/array/slice packing mismatches or stack-spill layout differences.
	intRegs := 0
	floatRegs := 0
	winSlots := 0
	for i := 0; i < numIn; i++ {
		pt := rtReflectFuncParamAt(base, i)
		switch {
		case rtReflectIsNativeIntOrPtr(pt):
			intRegs++
			winSlots++
		case rtReflectIsNativeFloat(pt):
			floatRegs++
			winSlots++
		case rtReflectIsNativeTwoWordHdr(pt):
			if isWin64 {
				// Win64 passes >8B aggregates indirectly via pointer in one slot.
				winSlots++
			} else {
				// SysV64 and ARM64 pass 16B {ptr, word} in 2 integer registers.
				intRegs += 2
			}
		default:
			return 0, false
		}
	}

	switch {
	case isWin64:
		maxSlots := 4
		if usesSRet {
			maxSlots = 3
		}
		if winSlots > maxSlots {
			return 0, false
		}
	case isSysV64:
		maxInt := 6
		if usesSRet {
			maxInt = 5
		}
		if intRegs > maxInt || floatRegs > 8 {
			return 0, false
		}
	case isARM64:
		if intRegs > 8 || floatRegs > 8 {
			return 0, false
		}
	}

	info.nativeC = true
	return retKind, true
}
