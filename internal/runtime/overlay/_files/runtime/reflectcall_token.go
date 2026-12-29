//go:build llgo && !freestanding && !wasm

package runtime

import (
	"internal/abi"
	"unsafe"
)

// Declaration-ordered Go-ABI -> CCGo-ABI argument packer for runtime.reflectcall,
// handling both compiled *rtABIFuncType descriptors and dynamic/unregistered
// signature strings (such as reflect.FuncOf) with typelink fallback.

// rtPackReflectCallArgs translates Go-ABI (regArgs + stackArgs[0..stackRetOffset])
// arguments into declaration-ordered CCGo register + stack slots.
// Returns true if exact signature packing succeeded; returns false only when
// signature metadata is absent/ambiguous so the caller can fall back safely.
func rtPackReflectCallArgs(info rtReflectSigInfo, regArgs *abi.RegArgs, stackArgs unsafe.Pointer, stackRetOffset uint32, dst *rtReflectPackedArgs) bool {
	if !info.sigParsed {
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

	if info.ftyp != nil {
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

	// Fallback for dynamically constructed reflect.FuncOf / unregistered method
	// signatures: parse comma-separated parameter tokens, resolving named types
	// through typelinks whenever available.
	list := info.paramsStr
	if len(list) == 0 {
		return true
	}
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
		if t := rtLookupTypelinkByName(tok, 0); t != nil {
			if !dst.packOneABIType(t, &goCur, regArgs, stackArgs, stackRetOffset) {
				return false
			}
			continue
		}
		if !dst.packToken(tok, &goCur, regArgs, stackArgs, stackRetOffset) {
			return false
		}
	}
	return true
}

func (p *rtReflectPackedArgs) packToken(tok string, goCur *rtReflectGoCursor, regArgs *abi.RegArgs, stackArgs unsafe.Pointer, stackRetOffset uint32) bool {
	ws := unsafe.Sizeof(uintptr(0))
	iw, fw, sz, align, canReg, ok := rtReflectEstimateToken(tok, ws)
	if !ok {
		return false
	}
	if sz == 0 {
		goCur.stackBytes = rtReflectAlignUp(goCur.stackBytes, align)
		return true
	}
	isLarge := sz > rtReflectCCGoMaxScalarBytes && (rtStrHasPrefix(tok, "struct{") ||
		rtStrHasPrefix(tok, "struct {") || rtStrHasPrefix(tok, "hoststruct{") ||
		(tok[0] == '[' && !rtStrHasPrefix(tok, "[]")))

	fitsReg := canReg && goCur.iregs+iw <= abi.IntArgRegs && goCur.fregs+fw <= abi.FloatArgRegs
	if fitsReg {
		ir, fr := goCur.iregs, goCur.fregs
		goCur.iregs += iw
		goCur.fregs += fw
		if isLarge {
			return false
		}
		return p.emitTokenFromRegs(tok, regArgs, &ir, &fr, ws)
	}
	goCur.stackBytes = rtReflectAlignUp(goCur.stackBytes, align)
	off := goCur.stackBytes
	goCur.stackBytes += sz
	if stackArgs == nil || off+sz > uintptr(stackRetOffset) {
		return false
	}
	src := unsafe.Add(stackArgs, off)
	if isLarge {
		p.pushByVal(src, sz)
		return true
	}
	return p.emitTokenFromMem(tok, src, ws)
}

func (p *rtReflectPackedArgs) emitTokenFromRegs(tok string, regArgs *abi.RegArgs, ireg, freg *int, ws uintptr) bool {
	if t := rtLookupTypelinkByName(tok, 0); t != nil {
		p.emitABITypeFromRegs(t, regArgs, ireg, freg)
		return true
	}
	switch tok {
	case "bool", "int8", "uint8", "byte":
		p.pushInt(rtReflectGetIntReg(regArgs, *ireg), 1)
		*ireg++
		return true
	case "int16", "uint16":
		p.pushInt(rtReflectGetIntReg(regArgs, *ireg), 2)
		*ireg++
		return true
	case "int32", "uint32", "rune":
		p.pushInt(rtReflectGetIntReg(regArgs, *ireg), 4)
		*ireg++
		return true
	case "int64", "uint64":
		if ws == 4 {
			p.pushInt(rtReflectGetIntReg(regArgs, *ireg), 4)
			*ireg++
			p.pushInt(rtReflectGetIntReg(regArgs, *ireg), 4)
			*ireg++
		} else {
			p.pushInt(rtReflectGetIntReg(regArgs, *ireg), 8)
			*ireg++
		}
		return true
	case "int", "uint", "uintptr", "unsafe.Pointer", "unsafe_ptr":
		p.pushInt(rtReflectGetIntReg(regArgs, *ireg), ws)
		*ireg++
		return true
	case "float32":
		p.pushFloat(rtReflectGetFloatReg(regArgs, *freg), 4)
		*freg++
		return true
	case "float64":
		p.pushFloat(rtReflectGetFloatReg(regArgs, *freg), 8)
		*freg++
		return true
	case "complex64":
		p.pushFloat(rtReflectGetFloatReg(regArgs, *freg), 4)
		*freg++
		p.pushFloat(rtReflectGetFloatReg(regArgs, *freg), 4)
		*freg++
		return true
	case "complex128":
		p.pushFloat(rtReflectGetFloatReg(regArgs, *freg), 8)
		*freg++
		p.pushFloat(rtReflectGetFloatReg(regArgs, *freg), 8)
		*freg++
		return true
	case "string", "error", `N("error")`, "any", "interface {}", "interface{}":
		p.pushInt(rtReflectGetIntReg(regArgs, *ireg), ws)
		*ireg++
		p.pushInt(rtReflectGetIntReg(regArgs, *ireg), ws)
		*ireg++
		return true
	case "struct {}", "struct{}":
		return true
	}
	if tok[0] == '*' || rtStrHasPrefix(tok, "map[") || rtStrHasPrefix(tok, "func(") ||
		rtStrHasPrefix(tok, "chan ") || rtStrHasPrefix(tok, "chan(") ||
		rtStrHasPrefix(tok, "<-chan ") || rtStrHasPrefix(tok, "chan<- ") {
		p.pushInt(rtReflectGetIntReg(regArgs, *ireg), ws)
		*ireg++
		return true
	}
	if rtStrHasPrefix(tok, "[]") {
		for j := 0; j < 3; j++ {
			p.pushInt(rtReflectGetIntReg(regArgs, *ireg), ws)
			*ireg++
		}
		return true
	}
	if rtStrHasPrefix(tok, "interface {") || rtStrHasPrefix(tok, "interface{") {
		p.pushInt(rtReflectGetIntReg(regArgs, *ireg), ws)
		*ireg++
		p.pushInt(rtReflectGetIntReg(regArgs, *ireg), ws)
		*ireg++
		return true
	}
	if tok[0] == '[' {
		end := rtFindMatchingClose(tok, 0, '[', ']')
		if end > 1 {
			n, ok := rtParseDecimal(tok[1:end])
			if ok && n == 0 {
				return true
			}
			if ok && n == 1 {
				return p.emitTokenFromRegs(rtTrimSpace(tok[end+1:]), regArgs, ireg, freg, ws)
			}
		}
		return false
	}
	if rtStrHasPrefix(tok, "struct{") || rtStrHasPrefix(tok, "struct {") || rtStrHasPrefix(tok, "hoststruct{") {
		open := 0
		for open < len(tok) && tok[open] != '{' {
			open++
		}
		if open < len(tok) && tok[len(tok)-1] == '}' {
			return p.emitStructTokenFromRegs(tok[open+1:len(tok)-1], regArgs, ireg, freg, ws)
		}
	}
	return false
}

func (p *rtReflectPackedArgs) emitStructTokenFromRegs(body string, regArgs *abi.RegArgs, ireg, freg *int, ws uintptr) bool {
	start := 0
	depthParen, depthBrack, depthBrace := 0, 0, 0
	inQuote, escaped := false, false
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
		if len(ftok) == 0 || !p.emitTokenFromRegs(ftok, regArgs, ireg, freg, ws) {
			return false
		}
	}
	return true
}

func (p *rtReflectPackedArgs) emitTokenFromMem(tok string, src unsafe.Pointer, ws uintptr) bool {
	if t := rtLookupTypelinkByName(tok, 0); t != nil {
		p.emitABITypeFromMem(t, src)
		return true
	}
	switch tok {
	case "bool":
		p.pushInt(uintptr(*(*uint8)(src)&1), 1)
		return true
	case "int8":
		p.pushInt(uintptr(int(*(*int8)(src))), 1)
		return true
	case "uint8", "byte":
		p.pushInt(uintptr(*(*uint8)(src)), 1)
		return true
	case "int16":
		p.pushInt(uintptr(int(*(*int16)(src))), 2)
		return true
	case "uint16":
		p.pushInt(uintptr(*(*uint16)(src)), 2)
		return true
	case "int32", "rune":
		p.pushInt(uintptr(int(*(*int32)(src))), 4)
		return true
	case "uint32":
		p.pushInt(uintptr(*(*uint32)(src)), 4)
		return true
	case "int64", "uint64":
		if ws == 4 {
			p.pushInt(uintptr(*(*uint32)(src)), 4)
			p.pushInt(uintptr(*(*uint32)(unsafe.Add(src, 4))), 4)
		} else {
			p.pushInt(uintptr(*(*uint64)(src)), 8)
		}
		return true
	case "int", "uint", "uintptr", "unsafe.Pointer", "unsafe_ptr":
		p.pushInt(*(*uintptr)(src), ws)
		return true
	case "float32":
		p.pushFloat(uint64(*(*uint32)(src)), 4)
		return true
	case "float64":
		p.pushFloat(*(*uint64)(src), 8)
		return true
	case "complex64":
		p.pushFloat(uint64(*(*uint32)(src)), 4)
		p.pushFloat(uint64(*(*uint32)(unsafe.Add(src, 4))), 4)
		return true
	case "complex128":
		p.pushFloat(*(*uint64)(src), 8)
		p.pushFloat(*(*uint64)(unsafe.Add(src, 8)), 8)
		return true
	case "string", "error", `N("error")`, "any", "interface {}", "interface{}":
		p.pushInt(*(*uintptr)(src), ws)
		p.pushInt(*(*uintptr)(unsafe.Add(src, ws)), ws)
		return true
	case "struct {}", "struct{}":
		return true
	}
	if tok[0] == '*' || rtStrHasPrefix(tok, "map[") || rtStrHasPrefix(tok, "func(") ||
		rtStrHasPrefix(tok, "chan ") || rtStrHasPrefix(tok, "chan(") ||
		rtStrHasPrefix(tok, "<-chan ") || rtStrHasPrefix(tok, "chan<- ") {
		p.pushInt(*(*uintptr)(src), ws)
		return true
	}
	if rtStrHasPrefix(tok, "[]") {
		p.pushInt(*(*uintptr)(src), ws)
		p.pushInt(*(*uintptr)(unsafe.Add(src, ws)), ws)
		p.pushInt(*(*uintptr)(unsafe.Add(src, 2*ws)), ws)
		return true
	}
	if rtStrHasPrefix(tok, "interface {") || rtStrHasPrefix(tok, "interface{") {
		p.pushInt(*(*uintptr)(src), ws)
		p.pushInt(*(*uintptr)(unsafe.Add(src, ws)), ws)
		return true
	}
	if tok[0] == '[' {
		end := rtFindMatchingClose(tok, 0, '[', ']')
		if end > 1 {
			n, ok := rtParseDecimal(tok[1:end])
			if ok {
				if n == 0 {
					return true
				}
				elemTok := rtTrimSpace(tok[end+1:])
				_, _, esz, _, _, eok := rtReflectEstimateToken(elemTok, ws)
				if !eok {
					return false
				}
				for i := uint64(0); i < n; i++ {
					if !p.emitTokenFromMem(elemTok, unsafe.Add(src, uintptr(i)*esz), ws) {
						return false
					}
				}
				return true
			}
		}
		return false
	}
	if rtStrHasPrefix(tok, "struct{") || rtStrHasPrefix(tok, "struct {") || rtStrHasPrefix(tok, "hoststruct{") {
		open := 0
		for open < len(tok) && tok[open] != '{' {
			open++
		}
		if open < len(tok) && tok[len(tok)-1] == '}' {
			return p.emitStructTokenFromMem(tok[open+1:len(tok)-1], src, ws)
		}
	}
	return false
}

func (p *rtReflectPackedArgs) emitStructTokenFromMem(body string, src unsafe.Pointer, ws uintptr) bool {
	var off uintptr
	start := 0
	depthParen, depthBrack, depthBrace := 0, 0, 0
	inQuote, escaped := false, false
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
			return false
		}
		_, _, fsz, fal, _, fok := rtReflectEstimateToken(ftok, ws)
		if !fok {
			return false
		}
		off = rtReflectAlignUp(off, fal)
		if !p.emitTokenFromMem(ftok, unsafe.Add(src, off), ws) {
			return false
		}
		off += fsz
	}
	return true
}
