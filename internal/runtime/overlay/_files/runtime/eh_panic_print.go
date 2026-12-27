//go:build llgo && !embedded

package runtime

import "unsafe"

// Pure-Go, zero-allocation, non-unwinding uncaught panic value formatting
// shared across all hosted and Wasm targets. Formats built-in runtime and
// stdlib error values, predeclared scalar types, named basic types
// (e.g. pkg.myInt8(-128)), and fallback "(type) 0x..." pointers matching Go's
// runtime panic output without triggering GC allocations, write barriers, or
// unwinding user callbacks. Bare-metal embedded targets use the minimal
// zero-libcall formatter in eh_panic_print_embedded.go.

const (
	abiKindBool    uint8 = 1
	abiKindInt     uint8 = 2
	abiKindInt8    uint8 = 3
	abiKindInt16   uint8 = 4
	abiKindInt32   uint8 = 5
	abiKindInt64   uint8 = 6
	abiKindUint    uint8 = 7
	abiKindUint8   uint8 = 8
	abiKindUint16  uint8 = 9
	abiKindUint32  uint8 = 10
	abiKindUint64  uint8 = 11
	abiKindUintptr uint8 = 12
)

// Static non-pointer scratch buffers for crash-time scalar formatting. Using
// static storage avoids stack-buffer escape to gcAllocNoScan on targets where
// osWriteFD does not carry //go:noescape (such as WASI iovec wrappers).
// Protected by crash serialization in ehPrintUncaughtAndExit / ehRaisePanicVal.
var (
	ehFmtUintBuf  [24]byte
	ehFmtHexBuf   [20]byte
	ehFmtFloatBuf [64]byte
)

//go:nosplit
//go:nowritebarrierrec
func ehWriteBytes(p unsafe.Pointer, n int) {
	if p != nil && n > 0 {
		osWriteFD(2, p, int32(n))
	}
}

//go:nosplit
//go:nowritebarrierrec
func ehWriteStr(s string) {
	rtFatalWrite(s)
}

//go:nosplit
//go:nowritebarrierrec
func ehWriteIndented(p unsafe.Pointer, n int) {
	if p == nil || n <= 0 {
		return
	}
	start := 0
	for i := 0; i < n; i++ {
		if *(*byte)(unsafe.Add(p, uintptr(i))) == '\n' {
			ehWriteBytes(unsafe.Add(p, uintptr(start)), i+1-start)
			ehWriteStr("\t")
			start = i + 1
		}
	}
	if start < n {
		ehWriteBytes(unsafe.Add(p, uintptr(start)), n-start)
	}
}

//go:nosplit
//go:nowritebarrierrec
func ehWriteIndentedStr(s string) {
	if len(s) > 0 {
		ehWriteIndented(unsafe.Pointer(unsafe.StringData(s)), len(s))
	}
}

//go:nosplit
//go:nowritebarrierrec
func ehWriteUint(v uint64) {
	i := rtFormatUintBuf(&ehFmtUintBuf, v)
	ehWriteBytes(unsafe.Add(unsafe.Pointer(&ehFmtUintBuf[0]), uintptr(i)), len(ehFmtUintBuf)-i)
}

//go:nosplit
//go:nowritebarrierrec
func ehWriteInt(v int64) {
	if v < 0 {
		ehWriteStr("-")
		ehWriteUint(uint64(-v))
		return
	}
	ehWriteUint(uint64(v))
}

//go:nosplit
//go:nowritebarrierrec
func ehWriteHex(v uint64) {
	i := rtFormatHexBuf(&ehFmtHexBuf, v)
	ehWriteBytes(unsafe.Add(unsafe.Pointer(&ehFmtHexBuf[0]), uintptr(i)), len(ehFmtHexBuf)-i)
}

//go:nosplit
//go:nowritebarrierrec
func ehWriteFloat32(v float32) {
	n := rtAppendFloat32(&ehFmtFloatBuf, 0, v)
	ehWriteBytes(unsafe.Pointer(&ehFmtFloatBuf[0]), n)
}

//go:nosplit
//go:nowritebarrierrec
func ehWriteFloat64(v float64) {
	n := rtAppendFloat64(&ehFmtFloatBuf, 0, v)
	ehWriteBytes(unsafe.Pointer(&ehFmtFloatBuf[0]), n)
}

//go:nosplit
//go:nowritebarrierrec
func ehWriteComplex64(re, im float32) {
	n := rtAppendComplex64(&ehFmtFloatBuf, re, im)
	ehWriteBytes(unsafe.Pointer(&ehFmtFloatBuf[0]), n)
}

//go:nosplit
//go:nowritebarrierrec
func ehWriteComplex128(re, im float64) {
	n := rtAppendComplex128(&ehFmtFloatBuf, re, im)
	ehWriteBytes(unsafe.Pointer(&ehFmtFloatBuf[0]), n)
}

//go:nosplit
//go:nowritebarrierrec
func ehTypeUncommon(t *rtABIType) *rtABIUncommonType {
	if t == nil || (t.tflag&abiTFlagUncommon) == 0 {
		return nil
	}
	base := unsafe.Sizeof(rtABIType{})
	switch t.kind & abiKindMask {
	case abiKindStruct:
		base = unsafe.Sizeof(rtABIStructType{})
	case abiKindPointer:
		base = unsafe.Sizeof(rtABIPtrType{})
	case abiKindFunc:
		base = unsafe.Sizeof(rtABIFuncType{})
	case abiKindSlice:
		base = unsafe.Sizeof(rtABISliceType{})
	case abiKindArray:
		base = unsafe.Sizeof(rtABIArrayType{})
	case abiKindChan:
		base = unsafe.Sizeof(rtABIChanType{})
	case abiKindMap:
		base = rtABIMapTypeSize()
	case abiKindInterface:
		base = unsafe.Sizeof(rtABIInterfaceType{})
	}
	return (*rtABIUncommonType)(unsafe.Add(unsafe.Pointer(t), base))
}

//go:nosplit
//go:nowritebarrierrec
func ehTypePkgPath(t *rtABIType) string {
	if t == nil {
		return ""
	}
	if ut := ehTypeUncommon(t); ut != nil && ut.pkgPath != 0 {
		if p := rtReflectResolveOff(unsafe.Pointer(t), ut.pkgPath); p != nil {
			return rtNameString(rtABIName{bytes: (*byte)(p)})
		}
	}
	switch t.kind & abiKindMask {
	case abiKindStruct:
		return rtNameString((*rtABIStructType)(unsafe.Pointer(t)).pkgPath)
	case abiKindInterface:
		return rtNameString((*rtABIInterfaceType)(unsafe.Pointer(t)).pkgPath)
	}
	return ""
}

//go:nosplit
//go:nowritebarrierrec
func ehWriteTypeDisplay(t *rtABIType, nilStr string) {
	if t == nil {
		ehWriteStr(nilStr)
		return
	}
	if s := rtTypeName(t); s != "" {
		ehWriteStr(s)
		return
	}
	ehWriteStr("<type>")
}

//go:nosplit
//go:nowritebarrierrec
func ehWriteTypeAssertionError(e *TypeAssertionError) {
	if e == nil {
		ehWriteStr("interface conversion: <nil>")
		return
	}
	ehWriteStr("interface conversion: ")
	if e.concrete == nil {
		ehWriteTypeDisplay(e._interface, "interface")
		ehWriteStr(" is nil, not ")
		ehWriteTypeDisplay(e.asserted, "<nil>")
		return
	}
	if e.missingMethod == "" {
		ehWriteTypeDisplay(e._interface, "interface")
		ehWriteStr(" is ")
		ehWriteTypeDisplay(e.concrete, "<nil>")
		ehWriteStr(", not ")
		ehWriteTypeDisplay(e.asserted, "<nil>")
		cs := rtTypeName(e.concrete)
		as := rtTypeName(e.asserted)
		if cs != "" && cs == as {
			if ehTypePkgPath(e.concrete) != ehTypePkgPath(e.asserted) {
				ehWriteStr(" (types from different packages)")
			} else {
				ehWriteStr(" (types from different scopes)")
			}
		}
		return
	}
	ehWriteTypeDisplay(e.concrete, "<nil>")
	ehWriteStr(" is not ")
	ehWriteTypeDisplay(e.asserted, "<nil>")
	ehWriteStr(": missing method ")
	ehWriteIndentedStr(e.missingMethod)
}

//go:nosplit
//go:nowritebarrierrec
func ehIsPredeclaredBasic(kind uint8, name string) bool {
	switch kind {
	case abiKindBool:
		return name == "bool"
	case abiKindInt:
		return name == "int"
	case abiKindInt8:
		return name == "int8"
	case abiKindInt16:
		return name == "int16"
	case abiKindInt32:
		return name == "int32"
	case abiKindInt64:
		return name == "int64"
	case abiKindUint:
		return name == "uint"
	case abiKindUint8:
		return name == "uint8"
	case abiKindUint16:
		return name == "uint16"
	case abiKindUint32:
		return name == "uint32"
	case abiKindUint64:
		return name == "uint64"
	case abiKindUintptr:
		return name == "uintptr"
	case abiKindFloat32:
		return name == "float32"
	case abiKindFloat64:
		return name == "float64"
	case abiKindComplex64:
		return name == "complex64"
	case abiKindComplex128:
		return name == "complex128"
	case abiKindString:
		return name == "string"
	}
	return false
}

//go:nosplit
//go:nowritebarrierrec
func ehPrintBasicData(kind uint8, data unsafe.Pointer) bool {
	if data == nil {
		return false
	}
	switch kind {
	case abiKindBool:
		if *(*bool)(data) {
			ehWriteStr("true")
		} else {
			ehWriteStr("false")
		}
	case abiKindInt:
		ehWriteInt(int64(*(*int)(data)))
	case abiKindInt8:
		ehWriteInt(int64(*(*int8)(data)))
	case abiKindInt16:
		ehWriteInt(int64(*(*int16)(data)))
	case abiKindInt32:
		ehWriteInt(int64(*(*int32)(data)))
	case abiKindInt64:
		ehWriteInt(*(*int64)(data))
	case abiKindUint:
		ehWriteUint(uint64(*(*uint)(data)))
	case abiKindUint8:
		ehWriteUint(uint64(*(*uint8)(data)))
	case abiKindUint16:
		ehWriteUint(uint64(*(*uint16)(data)))
	case abiKindUint32:
		ehWriteUint(uint64(*(*uint32)(data)))
	case abiKindUint64:
		ehWriteUint(*(*uint64)(data))
	case abiKindUintptr:
		ehWriteUint(uint64(*(*uintptr)(data)))
	case abiKindFloat32:
		ehWriteFloat32(*(*float32)(data))
	case abiKindFloat64:
		ehWriteFloat64(*(*float64)(data))
	case abiKindComplex64:
		c := (*[2]float32)(data)
		ehWriteComplex64(c[0], c[1])
	case abiKindComplex128:
		c := (*[2]float64)(data)
		ehWriteComplex128(c[0], c[1])
	default:
		return false
	}
	return true
}

//go:nosplit
//go:nowritebarrierrec
func ehPrintKnownError(rt *rtABIType, kind uint8, name string, data unsafe.Pointer) bool {
	if kind == abiKindString && data != nil {
		switch name {
		case "runtime.errorString":
			ehWriteStr("runtime error: ")
			s := (*llgoString)(data)
			ehWriteIndented(unsafe.Pointer(s.ptr), s.len)
			return true
		case "runtime.plainError":
			s := (*llgoString)(data)
			ehWriteIndented(unsafe.Pointer(s.ptr), s.len)
			return true
		}
	}
	if name == "*runtime.PanicNilError" {
		ehWriteStr(panicNilErrorMsg)
		return true
	}
	if name == "runtime.errorAddressString" && kind == abiKindStruct && data != nil {
		ehWriteStr("runtime error: ")
		s := (*llgoString)(data)
		ehWriteIndented(unsafe.Pointer(s.ptr), s.len)
		return true
	}
	if name == "*runtime.TypeAssertionError" && data != nil {
		ehWriteTypeAssertionError((*TypeAssertionError)(data))
		return true
	}
	if kind == abiKindPointer && data != nil &&
		(name == "*errors.errorString" || name == "*fmt.wrapError" || name == "*fmt.wrapErrors") {
		elem := (*rtABIPtrType)(unsafe.Pointer(rt)).elem
		if elem != nil && (elem.kind&abiKindMask) == abiKindStruct && elem.size >= unsafe.Sizeof(llgoString{}) {
			s := (*llgoString)(data)
			ehWriteIndented(unsafe.Pointer(s.ptr), s.len)
			return true
		}
	}
	return false
}

//go:nosplit
//go:nowritebarrierrec
func ehPrintPanicVal(ef efaceWord) {
	if ef.typ == nil {
		ehWriteStr("nil")
		return
	}
	rt := (*rtABIType)(ef.typ)
	kind := rt.kind & abiKindMask
	name := rtTypeName(rt)

	if ehPrintKnownError(rt, kind, name, ef.data) {
		return
	}

	if ehIsPredeclaredBasic(kind, name) && ef.data != nil {
		if kind == abiKindString {
			s := (*llgoString)(ef.data)
			ehWriteIndented(unsafe.Pointer(s.ptr), s.len)
			return
		}
		if ehPrintBasicData(kind, ef.data) {
			return
		}
	}

	if ef.data != nil {
		if kind == abiKindString {
			ehWriteStr(name)
			ehWriteStr(`("`)
			s := (*llgoString)(ef.data)
			ehWriteIndented(unsafe.Pointer(s.ptr), s.len)
			ehWriteStr(`")`)
			return
		}
		if kind == abiKindComplex64 || kind == abiKindComplex128 {
			ehWriteStr(name)
			ehPrintBasicData(kind, ef.data)
			return
		}
		if kind >= abiKindBool && kind <= abiKindFloat64 {
			ehWriteStr(name)
			ehWriteStr("(")
			ehPrintBasicData(kind, ef.data)
			ehWriteStr(")")
			return
		}
	}

	ehWriteStr("(")
	if name != "" {
		ehWriteStr(name)
	} else {
		ehWriteStr("<value>")
	}
	ehWriteStr(") ")
	ehWriteHex(uint64(uintptr(ef.data)))
}
