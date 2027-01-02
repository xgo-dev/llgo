//go:build llgo && !freestanding && !wasm

package runtime

import (
	"internal/abi"
	"unsafe"
)

// Pure-Go runtime.reflectcall implementation bridging unmodified GOROOT
// reflect.Value.Call / reflect.callMethod (which marshal arguments into
// abi.RegArgs + stackArgs) to LLGo's LLVM C-ABI Go function calling convention
// across arm64, amd64, and generic/32-bit targets.

const (
	rtRetShapeDefault uint8 = 0 // Mixed scalar/float register return (arm64: 4i+4f, amd64: 3i+2f)
	rtRetShapeInt8    uint8 = 1 // Wide integer register return (arm64: 8i; amd64: 4..8i via hidden sret)
	rtRetShapeFloat8  uint8 = 2 // Wide float register return (arm64: 8f; amd64: 5..8f via hidden sret)
	rtRetShapeSRet    uint8 = 3 // Explicit >64B or mixed-hidden sret aggregate return
	rtRetShapeFloat3  uint8 = 4 // amd64 LLVM RetCC_X86_64_C <=3i+3f return (rax, rdx, rcx, xmm0, xmm1, st0; no sret)
	rtRetShapeFloat4  uint8 = 5 // amd64 LLVM RetCC_X86_64_C <=3i+4f return (rax, rdx, rcx, xmm0, xmm1, st0, st1; no sret)
	rtRetShapeFloat1  uint8 = 6 // 386 register return with 1 x87 float (eax, edx, ecx, st0)
	rtRetShapeFloat2  uint8 = 7 // 386 register return with 2 x87 floats (eax, edx, ecx, st0, st1)
)

type rtReflectSigInfo struct {
	ftyp          *rtABIFuncType
	isMethod      bool
	nativeC       bool
	sigParsed     bool
	directRegOnly bool
	argIntWords   int
	argFloatWords int
	retIntWords   int
	retFloatWords int
	retTotalBytes uintptr
	retKnown      bool
	retHasPad     bool
	paramsStr     string
	retStr        string
}

// reflectcall invokes fn with reflection-marshaled register and stack arguments.
func reflectcall(stackArgsType *_type, fn, stackArgs unsafe.Pointer, stackArgsSize, stackRetOffset, frameSize uint32, regArgs *abi.RegArgs) {
	_ = frameSize
	if fn == nil {
		gopanic(plainError("runtime.reflectcall: call of nil function"))
	}
	origFn := fn
	fn = rtResolveReflectCallFn(fn)
	if regArgs == nil {
		var zeroRegs abi.RegArgs
		regArgs = &zeroRegs
	}

	var stackRetBytes uint32
	if stackArgsSize > stackRetOffset {
		stackRetBytes = stackArgsSize - stackRetOffset
	}
	info := rtReflectSigLookup(stackArgsType)
	if fn != origFn && info.ftyp == nil {
		if ft := rtLookupDynMethodFuncType(fn); ft != nil {
			info = rtReflectSigInfoFromLayout(rtReflectLayoutEntry{ftyp: ft, isMethod: false})
		}
	}
	shape := rtChooseReflectRetShape(info, stackRetBytes, regArgs)

	prevCtx := gTLS.closureCtx
	if info.ftyp != nil && info.ftyp.ptrBytes == 0 {
		// Native //llgo:cdecl / //llgo:stdcall function descriptors have
		// PtrBytes == 0 (non-direct-iface), so unmodified GOROOT reflect.Value.call
		// dereferences the slot and passes the raw C code pointer as fn rather
		// than a *rtFuncVal. Validate platform C ABI compatibility and dispatch
		// through native //llgo:cdecl trampolines so packing/unpacking stay in
		// Go state while lowerCCall brackets strictly the foreign C call.
		nativeRetKind, ok := rtReflectPlanNativeC(&info)
		if !ok {
			gopanic(plainError("runtime.reflectcall: unsupported native C ABI signature for reflection call"))
		}
		rtReflectCallNativeC(fn, stackArgs, stackArgsSize, stackRetOffset, regArgs, info, nativeRetKind)
	} else {
		if GOARCH == "arm64" && info.directRegOnly && shape == rtRetShapeDefault &&
			stackArgsSize == 0 && stackRetOffset == 0 &&
			info.argIntWords <= 8 && info.argFloatWords <= 8 {
			ir := (*[8]uintptr)(unsafe.Pointer(&regArgs.Ints))
			fr := (*[8]uint64)(unsafe.Pointer(&regArgs.Floats))
			var f func(
				uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr,
				float64, float64, float64, float64, float64, float64, float64, float64,
			) (uintptr, uintptr, uintptr, uintptr, float64, float64, float64, float64)
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			r0, r1, r2, r3, rf0, rf1, rf2, rf3 := f(
				ir[0], ir[1], ir[2], ir[3], ir[4], ir[5], ir[6], ir[7],
				rtReflectBitsToFloat64(fr[0]), rtReflectBitsToFloat64(fr[1]),
				rtReflectBitsToFloat64(fr[2]), rtReflectBitsToFloat64(fr[3]),
				rtReflectBitsToFloat64(fr[4]), rtReflectBitsToFloat64(fr[5]),
				rtReflectBitsToFloat64(fr[6]), rtReflectBitsToFloat64(fr[7]),
			)
			ir[0], ir[1], ir[2], ir[3] = r0, r1, r2, r3
			fr[0] = rtReflectFloat64ToBits(rf0)
			fr[1] = rtReflectFloat64ToBits(rf1)
			fr[2] = rtReflectFloat64ToBits(rf2)
			fr[3] = rtReflectFloat64ToBits(rf3)
		} else if GOARCH == "amd64" && GOOS != "windows" && info.directRegOnly && shape == rtRetShapeDefault &&
			stackArgsSize == 0 && stackRetOffset == 0 &&
			info.argIntWords <= 6 && info.argFloatWords <= 8 {
			ir := (*[6]uintptr)(unsafe.Pointer(&regArgs.Ints))
			fr := (*[8]uint64)(unsafe.Pointer(&regArgs.Floats))
			var f func(
				uintptr, uintptr, uintptr, uintptr, uintptr, uintptr,
				float64, float64, float64, float64, float64, float64, float64, float64,
			) (uintptr, uintptr, uintptr, float64, float64)
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			r0, r1, r2, rf0, rf1 := f(
				ir[0], ir[1], ir[2], ir[3], ir[4], ir[5],
				rtReflectBitsToFloat64(fr[0]), rtReflectBitsToFloat64(fr[1]),
				rtReflectBitsToFloat64(fr[2]), rtReflectBitsToFloat64(fr[3]),
				rtReflectBitsToFloat64(fr[4]), rtReflectBitsToFloat64(fr[5]),
				rtReflectBitsToFloat64(fr[6]), rtReflectBitsToFloat64(fr[7]),
			)
			ir[0], ir[1], ir[2] = r0, r1, r2
			fr[0] = rtReflectFloat64ToBits(rf0)
			fr[1] = rtReflectFloat64ToBits(rf1)
		} else {
			rtReflectCallDispatch(fn, stackArgs, stackArgsSize, stackRetOffset, regArgs, info, shape)
		}
		gTLS.closureCtx = prevCtx
	}

	// Mirror returned integer registers that hold Go pointers into regArgs.Ptrs,
	// because unmodified GOROOT reflect.Value.call reads regArgs.Ptrs[ireg] for
	// every abiStepPointer return step. Skip the loop completely when no return
	// registers carry pointers.
	if regArgs.ReturnIsPtr != (abi.IntArgRegBitmap{}) {
		for i := 0; i < len(regArgs.Ints); i++ {
			if regArgs.ReturnIsPtr.Get(i) {
				regArgs.Ptrs[i] = *(*unsafe.Pointer)(unsafe.Pointer(&regArgs.Ints[i]))
			} else {
				regArgs.Ptrs[i] = nil
			}
		}
	}
}

func rtReflectLoadStackWords(stackArgs unsafe.Pointer, nBytes uint32, dst *[16]uintptr) {
	if stackArgs == nil || nBytes == 0 {
		return
	}
	maxBytes := uint32(len(dst)) * uint32(unsafe.Sizeof(uintptr(0)))
	if nBytes > maxBytes {
		rtRuntimeErrorPanic("runtime.reflectcall: stack argument frame exceeds 16-word buffer")
		return
	}
	memmove(unsafe.Pointer(&dst[0]), stackArgs, uintptr(nBytes))
}

func rtReflectStoreStackBytes(stackArgs unsafe.Pointer, stackRetOffset, stackArgsSize uint32, src unsafe.Pointer, srcCap uintptr) {
	if stackArgs == nil || stackArgsSize <= stackRetOffset {
		return
	}
	n := uintptr(stackArgsSize - stackRetOffset)
	if n > srcCap {
		rtRuntimeErrorPanic("runtime.reflectcall: stack return frame exceeds buffer capacity")
		return
	}
	memmove(unsafe.Add(stackArgs, uintptr(stackRetOffset)), src, n)
}

func rtReflectBitsToFloat64(u uint64) float64 {
	return *(*float64)(unsafe.Pointer(&u))
}

func rtReflectFloat64ToBits(f float64) uint64 {
	return *(*uint64)(unsafe.Pointer(&f))
}

func rtReflectTypesABIEqual(a, b *rtABIType) bool {
	if a == b {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	ka := abi.Kind(a.kind & abiKindMask)
	kb := abi.Kind(b.kind & abiKindMask)
	if ka != kb || a.size != b.size || a.align != b.align {
		return false
	}
	switch ka {
	case abi.Array:
		aa := (*rtABIArrayType)(unsafe.Pointer(a))
		ab := (*rtABIArrayType)(unsafe.Pointer(b))
		return aa.len == ab.len && rtReflectTypesABIEqual(aa.elem, ab.elem)
	case abi.Struct:
		sa := (*rtABIStructType)(unsafe.Pointer(a))
		sb := (*rtABIStructType)(unsafe.Pointer(b))
		if len(sa.fields) != len(sb.fields) {
			return false
		}
		for i := range sa.fields {
			if sa.fields[i].offset != sb.fields[i].offset ||
				!rtReflectTypesABIEqual(sa.fields[i].typ, sb.fields[i].typ) {
				return false
			}
		}
		return true
	case abi.Func:
		fa := (*rtABIFuncType)(unsafe.Pointer(a))
		fb := (*rtABIFuncType)(unsafe.Pointer(b))
		naIn, nbIn := int(fa.inCount), int(fb.inCount)
		naOut, nbOut := int(fa.outCount&((1<<15)-1)), int(fb.outCount&((1<<15)-1))
		if naIn != nbIn || naOut != nbOut {
			return false
		}
		ba := rtReflectFuncParamBase(fa)
		bb := rtReflectFuncParamBase(fb)
		for i := 0; i < naIn+naOut; i++ {
			if !rtReflectTypesABIEqual(rtReflectFuncParamAt(ba, i), rtReflectFuncParamAt(bb, i)) {
				return false
			}
		}
		return true
	default:
		return true
	}
}

// rtLookupTypelinkByName binary-searches the sorted compiled RTTI typelink
// registry for a type whose rtTypeName matches name (optionally constrained to
// wantKind != 0). Returns nil if absent or if distinct ABI layouts collide on
// the same short name.
func rtLookupTypelinkByName(name string, wantKind uint8) *rtABIType {
	all := rtBuildSortedTypelinks()
	if len(all) == 0 || len(name) == 0 {
		return nil
	}
	lo, hi := 0, len(all)
	for lo < hi {
		mid := int(uint(lo+hi) >> 1)
		if rtTypeName((*rtABIType)(all[mid])) < name {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	var found *rtABIType
	for i := lo; i < len(all); i++ {
		t := (*rtABIType)(all[i])
		if rtTypeName(t) != name {
			break
		}
		if wantKind != 0 && (t.kind&abiKindMask) != wantKind {
			continue
		}
		if found == nil {
			found = t
		} else if !rtReflectTypesABIEqual(found, t) {
			return nil
		}
	}
	return found
}

func rtReflectClassifyABIType(t *rtABIType) (intWords, floatWords int, size, align uintptr, hasPad bool) {
	if t == nil {
		return 0, 0, 0, 1, false
	}
	al := uintptr(t.align)
	if al < 1 {
		al = 1
	}
	if t.size == 0 {
		return 0, 0, 0, al, false
	}
	ws := unsafe.Sizeof(uintptr(0))
	switch abi.Kind(t.kind & abiKindMask) {
	case abi.UnsafePointer, abi.Pointer, abi.Chan, abi.Map, abi.Func,
		abi.Bool, abi.Int, abi.Uint, abi.Int8, abi.Uint8,
		abi.Int16, abi.Uint16, abi.Int32, abi.Uint32, abi.Uintptr:
		return 1, 0, t.size, al, false
	case abi.Int64, abi.Uint64:
		if ws == 4 {
			return 2, 0, 8, al, false
		}
		return 1, 0, 8, al, false
	case abi.Float32, abi.Float64:
		return 0, 1, t.size, al, false
	case abi.Complex64, abi.Complex128:
		return 0, 2, t.size, al, false
	case abi.String, abi.Interface:
		return 2, 0, 2 * ws, al, false
	case abi.Slice:
		return 3, 0, 3 * ws, al, false
	case abi.Array:
		at := (*rtABIArrayType)(unsafe.Pointer(t))
		if at.len == 0 || at.elem == nil {
			return 0, 0, 0, al, false
		}
		ei, ef, _, _, ep := rtReflectClassifyABIType(at.elem)
		return int(at.len) * ei, int(at.len) * ef, t.size, al, ep
	case abi.Struct:
		st := (*rtABIStructType)(unsafe.Pointer(t))
		packed, tailPad := rtStructCCGoPadding(t)
		if packed {
			var curOff uintptr
			for i := range st.fields {
				f := &st.fields[i]
				if f.offset > curOff {
					intWords += int(f.offset - curOff)
					hasPad = true
					curOff = f.offset
				}
				fi, ff, _, _, fp := rtReflectClassifyABIType(f.typ)
				intWords += fi
				floatWords += ff
				if fp {
					hasPad = true
				}
				if f.typ != nil {
					curOff = f.offset + f.typ.size
				}
			}
			if t.size > curOff {
				intWords += int(t.size - curOff)
				hasPad = true
			}
		} else {
			for i := range st.fields {
				fi, ff, _, _, fp := rtReflectClassifyABIType(st.fields[i].typ)
				intWords += fi
				floatWords += ff
				if fp {
					hasPad = true
				}
			}
			if tailPad > 0 {
				intWords += int(tailPad)
				hasPad = true
			}
		}
		return intWords, floatWords, t.size, al, hasPad
	default:
		return 1, 0, t.size, al, false
	}
}

// rtParseReflectSig resolves {ftyp, isMethod} from the reflect.funcLayout
// registry first without inspecting frametype.Str, falling back to string
// parsing of "funcargs(func(<in>) <out>)" or
// "methodargs(<rcvr>)(func(<in>) <out>)" only when the registry misses.
func rtParseReflectSig(stackArgsType *_type) rtReflectSigInfo {
	if stackArgsType == nil {
		return rtReflectSigInfo{}
	}
	// Resolve exact {ftyp, isMethod} recorded by reflect.funcLayout first so
	// named function types across packages with identical short package names
	// (including //llgo:cdecl vs Go funcs) never collide by display name and
	// never check frametype.Str on registry hits.
	if ent, ok := rtLookupReflectFuncLayout(stackArgsType); ok {
		return rtReflectPopulateFromFuncType(ent.ftyp, ent.isMethod)
	}
	rtAtomicXadd64(&rtReflectSigStringFallbacks, 1)
	s := rtTypeName((*rtABIType)(unsafe.Pointer(stackArgsType)))
	if len(s) == 0 {
		return rtReflectSigInfo{}
	}
	var isMethod bool
	if rtStrHasPrefix(s, "funcargs(") && s[len(s)-1] == ')' {
		s = s[len("funcargs(") : len(s)-1]
	} else if rtStrHasPrefix(s, "methodargs(") && s[len(s)-1] == ')' {
		isMethod = true
		idx := rtFindMatchingClose(s, len("methodargs(")-1, '(', ')')
		if idx < 0 || idx+2 >= len(s) || s[idx+1] != '(' {
			return rtReflectSigInfo{}
		}
		s = s[idx+2 : len(s)-1]
	} else {
		return rtReflectSigInfo{}
	}
	var info rtReflectSigInfo
	info.isMethod = isMethod

	if !rtStrHasPrefix(s, "func(") {
		return rtReflectSigInfo{}
	}
	paramsClose := rtFindMatchingClose(s, 4, '(', ')')
	if paramsClose < 0 {
		return rtReflectSigInfo{}
	}

	info.sigParsed = true
	info.paramsStr = s[5:paramsClose]
	retStr := rtTrimSpace(s[paramsClose+1:])
	if rtStrHasPrefix(retStr, "->") {
		retStr = rtTrimSpace(retStr[2:])
	}
	if len(retStr) > 0 && retStr[0] == '(' && retStr[len(retStr)-1] == ')' && rtFindMatchingClose(retStr, 0, '(', ')') == len(retStr)-1 {
		retStr = retStr[1 : len(retStr)-1]
	}
	info.retStr = retStr

	info.retKnown = true
	if isMethod {
		info.argIntWords = 1
	}
	if len(info.paramsStr) > 0 {
		ai, af, _, _ := rtCountTypeList(info.paramsStr)
		info.argIntWords += ai
		info.argFloatWords += af
	}
	if len(info.retStr) == 0 {
		return info
	}
	ri, rf, rb, ok := rtCountTypeList(info.retStr)
	info.retIntWords = ri
	info.retFloatWords = rf
	info.retTotalBytes = rb
	info.retKnown = ok
	return info
}

func rtCountTypeList(list string) (intWords, floatWords int, totalBytes uintptr, known bool) {
	known = true
	ws := unsafe.Sizeof(uintptr(0))
	var maxAlign uintptr = 1
	start := 0
	depthParen, depthBrack, depthBrace := 0, 0, 0
	for i := 0; i <= len(list); i++ {
		if i < len(list) {
			switch list[i] {
			case '(':
				depthParen++
			case ')':
				depthParen--
			case '[':
				depthBrack++
			case ']':
				depthBrack--
			case '{':
				depthBrace++
			case '}':
				depthBrace--
			}
			if list[i] != ',' || depthParen != 0 || depthBrack != 0 || depthBrace != 0 {
				continue
			}
		}
		tok := rtTrimSpace(list[start:i])
		start = i + 1
		if len(tok) == 0 {
			continue
		}
		if rtStrHasPrefix(tok, "...") {
			tok = "[]" + tok[3:]
		}
		iw, fw, sz, align, _, ok := rtReflectEstimateToken(tok, ws)
		if !ok {
			known = false
		}
		if align > maxAlign {
			maxAlign = align
		}
		totalBytes = rtReflectAlignUp(totalBytes, align) + sz
		intWords += iw
		floatWords += fw
	}
	totalBytes = rtReflectAlignUp(totalBytes, maxAlign)
	return intWords, floatWords, totalBytes, known
}

func rtReflectEstimateToken(tok string, ws uintptr) (intWords, floatWords int, size, align uintptr, canReg, known bool) {
	if len(tok) == 0 {
		return 0, 0, 0, 1, true, false
	}
	switch tok {
	case "bool", "int8", "uint8", "byte":
		return 1, 0, 1, 1, true, true
	case "int16", "uint16":
		return 1, 0, 2, 2, true, true
	case "int32", "uint32", "rune":
		return 1, 0, 4, 4, true, true
	case "int64", "uint64":
		if ws == 4 {
			return 2, 0, 8, 4, true, true
		}
		return 1, 0, 8, 8, true, true
	case "int", "uint", "uintptr", "unsafe.Pointer", "unsafe_ptr":
		return 1, 0, ws, ws, true, true
	case "float32":
		return 0, 1, 4, 4, uintptr(abi.EffectiveFloatRegSize) >= 4, true
	case "float64":
		return 0, 1, 8, 8, uintptr(abi.EffectiveFloatRegSize) >= 8, true
	case "complex64":
		return 0, 2, 8, 4, uintptr(abi.EffectiveFloatRegSize) >= 4, true
	case "complex128":
		return 0, 2, 16, 8, uintptr(abi.EffectiveFloatRegSize) >= 8, true
	case "string", "error", `N("error")`, "any", "interface {}", "interface{}":
		return 2, 0, 2 * ws, ws, true, true
	case "struct {}", "struct{}":
		return 0, 0, 0, 1, true, true
	}
	if tok[0] == '*' || rtStrHasPrefix(tok, "map[") || rtStrHasPrefix(tok, "func(") ||
		rtStrHasPrefix(tok, "chan ") || rtStrHasPrefix(tok, "chan(") ||
		rtStrHasPrefix(tok, "<-chan ") || rtStrHasPrefix(tok, "chan<- ") {
		return 1, 0, ws, ws, true, true
	}
	if rtStrHasPrefix(tok, "[]") {
		return 3, 0, 3 * ws, ws, true, true
	}
	if rtStrHasPrefix(tok, "interface {") || rtStrHasPrefix(tok, "interface{") {
		return 2, 0, 2 * ws, ws, true, true
	}
	if rtStrHasPrefix(tok, "struct{") || rtStrHasPrefix(tok, "struct {") || rtStrHasPrefix(tok, "hoststruct{") {
		open := 0
		for open < len(tok) && tok[open] != '{' {
			open++
		}
		if open < len(tok) && tok[len(tok)-1] == '}' {
			return rtEstimateStructFields(tok[open+1:len(tok)-1], ws)
		}
	}
	if tok[0] == '[' {
		end := rtFindMatchingClose(tok, 0, '[', ']')
		if end > 1 {
			n, ok := rtParseDecimal(tok[1:end])
			if ok {
				if n == 0 {
					return 0, 0, 0, 1, true, true
				}
				ei, ef, esz, eal, eCanReg, eok := rtReflectEstimateToken(rtTrimSpace(tok[end+1:]), ws)
				if eok {
					if n == 1 {
						return ei, ef, esz, eal, eCanReg, true
					}
					return int(n) * ei, int(n) * ef, uintptr(n) * esz, eal, false, true
				}
			}
		}
	}
	if t := rtLookupTypelinkByName(tok, 0); t != nil {
		iw, fw, sz, al, _ := rtReflectClassifyABIType(t)
		var c rtReflectGoCursor
		return iw, fw, sz, al, c.canRegAssignType(t), true
	}
	return 1, 0, ws, ws, true, false
}

func rtStrHasPrefix(s, p string) bool {
	return len(s) >= len(p) && s[:len(p)] == p
}

func rtTrimSpace(s string) string {
	for len(s) > 0 && (s[0] == ' ' || s[0] == '\t') {
		s = s[1:]
	}
	for len(s) > 0 && (s[len(s)-1] == ' ' || s[len(s)-1] == '\t') {
		s = s[:len(s)-1]
	}
	return s
}

func rtFindMatchingClose(s string, openIdx int, openCh, closeCh byte) int {
	depth := 0
	for i := openIdx; i < len(s); i++ {
		if s[i] == openCh {
			depth++
		} else if s[i] == closeCh {
			depth--
			if depth == 0 {
				return i
			}
		}
	}
	return -1
}

func rtParseDecimal(s string) (uint64, bool) {
	if len(s) == 0 {
		return 0, false
	}
	var v uint64
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c < '0' || c > '9' {
			return 0, false
		}
		v = v*10 + uint64(c-'0')
	}
	return v, true
}

func rtEstimateStructFields(body string, ws uintptr) (intWords, floatWords int, size, align uintptr, canReg, known bool) {
	known = true
	canReg = true
	align = 1
	start := 0
	depthParen, depthBrack, depthBrace := 0, 0, 0
	inQuote := false
	escaped := false
	for i := 0; i <= len(body); i++ {
		if i < len(body) {
			c := body[i]
			if inQuote {
				if escaped {
					escaped = false
				} else if c == '\\' {
					escaped = true
				} else if c == '"' {
					inQuote = false
				}
				continue
			}
			switch c {
			case '"':
				inQuote = true
			case '(':
				depthParen++
			case ')':
				depthParen--
			case '[':
				depthBrack++
			case ']':
				depthBrack--
			case '{':
				depthBrace++
			case '}':
				depthBrace--
			}
			if c != ';' || depthParen != 0 || depthBrack != 0 || depthBrace != 0 {
				continue
			}
		}
		field := rtTrimSpace(body[start:i])
		start = i + 1
		if len(field) == 0 {
			continue
		}
		ftok := rtExtractStructFieldType(field)
		if len(ftok) == 0 {
			known = false
			continue
		}
		iw, fw, fsz, fal, fCanReg, fok := rtReflectEstimateToken(ftok, ws)
		if !fok {
			known = false
		}
		if !fCanReg {
			canReg = false
		}
		if fal > align {
			align = fal
		}
		size = rtReflectAlignUp(size, fal) + fsz
		intWords += iw
		floatWords += fw
	}
	size = rtReflectAlignUp(size, align)
	return intWords, floatWords, size, align, canReg, known
}

func rtExtractStructFieldType(field string) string {
	// LLGo canonical encoding: "Name":"PkgPath":0:"Tag":<Type>
	if len(field) > 0 && field[0] == '"' {
		colons := 0
		inQuote := false
		escaped := false
		for i := 0; i < len(field); i++ {
			c := field[i]
			if inQuote {
				if escaped {
					escaped = false
				} else if c == '\\' {
					escaped = true
				} else if c == '"' {
					inQuote = false
				}
				continue
			}
			if c == '"' {
				inQuote = true
			} else if c == ':' {
				colons++
				if colons == 4 {
					return rtTrimSpace(field[i+1:])
				}
			}
		}
	}
	// Go standard reflect string encoding: Name Type `tag`
	for i := 0; i < len(field); i++ {
		if field[i] == ' ' {
			rest := rtTrimSpace(field[i+1:])
			for j := 0; j < len(rest); j++ {
				if rest[j] == '`' {
					return rtTrimSpace(rest[:j])
				}
			}
			return rest
		}
	}
	return field
}
