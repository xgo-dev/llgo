package cgo

func (p *cDeclParser) skipBalanced(open, close string) {
	if p.peek() != open {
		return
	}
	p.next()
	for depth := 1; !p.eof() && depth > 0; {
		switch p.next() {
		case open:
			depth++
		case close:
			depth--
		}
	}
}

func (p *cDeclParser) skipAttributes() {
	for !p.eof() {
		switch p.peek() {
		case "__attribute__", "__attribute", "__declspec", "__asm__", "__asm", "asm":
			p.next()
			p.skipBalanced("(", ")")
		default:
			return
		}
	}
}

func (p *cDeclParser) skipToSync() {
	for !p.eof() {
		switch p.next() {
		case ";":
			return
		case "{":
			p.pos--
			p.skipBalanced("{", "}")
			return
		}
	}
}

// parseFuncPtrDeclarator parses a C function-pointer declarator of the form:
//
//	(*name)(params...)
//	(**name)(params...)
//	(*name[N])(params...)
//	(*)(params...)
//
// On success it consumes both parenthesized groups and returns the declared
// identifier (empty for unnamed parameters) along with a CType with
// IsFuncPtr=true. On mismatch it restores p.pos and returns ok=false.
func (p *cDeclParser) parseFuncPtrDeclarator(isParam bool) (string, CType, bool) {
	if p.peek() != "(" {
		return "", CType{}, false
	}
	saved := p.pos
	p.next() // '('
	p.skipAttributes()
	stars := 0
	for !p.eof() {
		tok := p.peek()
		if tok == "*" {
			stars++
			p.next()
		} else if isCTypeQualifier(tok) || tok == "__cdecl" || tok == "_cdecl" || tok == "__stdcall" || tok == "_stdcall" ||
			tok == "__fastcall" || tok == "_fastcall" || tok == "__thiscall" || tok == "__vectorcall" ||
			tok == "WINAPI" || tok == "APIENTRY" || tok == "CALLBACK" {
			p.next()
		} else if tok == "__attribute__" || tok == "__attribute" || tok == "__declspec" {
			p.skipAttributes()
		} else {
			break
		}
	}
	if stars == 0 {
		p.pos = saved
		return "", CType{}, false
	}
	name := ""
	if !p.eof() && isCIdentStart(p.peek()[0]) && !isCTypeQualifier(p.peek()) {
		name = p.next()
	}
	var dims []int64
	var unresolved string
	if p.peek() == "[" {
		dims, unresolved = p.parseArrayDims(name, isParam)
	}
	for !p.eof() && p.peek() != ")" {
		if isCTypeQualifier(p.peek()) {
			p.next()
		} else if p.peek() == "__attribute__" || p.peek() == "__attribute" || p.peek() == "__declspec" {
			p.skipAttributes()
		} else {
			break
		}
	}
	if p.peek() != ")" {
		p.pos = saved
		return "", CType{}, false
	}
	p.next() // ')'
	if p.peek() != "(" {
		p.pos = saved
		return "", CType{}, false
	}
	p.skipBalanced("(", ")")
	ct := CType{
		IsFuncPtr:           true,
		Pointer:             stars - 1,
		ArrayDims:           dims,
		UnresolvedArrayExpr: unresolved,
	}
	if isParam && len(ct.ArrayDims) > 0 {
		ct.Pointer++
		ct.ArrayDims = nil
	}
	return name, ct, true
}

// handleTopFuncPtrDecl handles a top-level function-pointer typedef or variable
// declarator starting at `(`. It returns (matched, continueCommaList).
func (p *cDeclParser) handleTopFuncPtrDecl(isTypedef, isExtern bool) (bool, bool) {
	name, fpType, ok := p.parseFuncPtrDeclarator(false)
	if !ok || name == "" {
		return false, false
	}
	if isTypedef {
		p.out.Typedefs[name] = fpType
	} else {
		if p.peek() == "=" {
			p.out.HasNonTrivialCode = true
			for !p.eof() && p.peek() != "," && p.peek() != ";" {
				p.next()
			}
		}
		if !isExtern {
			p.out.HasNonTrivialCode = true
		}
		p.out.Vars[name] = &CVarDecl{Name: name, Type: fpType, IsExtern: isExtern}
	}
	if p.peek() == "," {
		p.next()
		return true, true
	}
	p.skipToSync()
	return true, false
}
