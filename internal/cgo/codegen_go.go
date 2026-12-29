package cgo

import (
	"fmt"
	"go/format"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/target"
)

func emitGeneratedGoTypes(pkgName string, spec *target.Spec, flags *ResolvedFlags, pa *PackageAnalysis) ([]byte, []LinkBinding, error) {
	var body strings.Builder
	var bindings []LinkBinding
	var needStructs, needSyscall, needUnsafe bool

	charGo, _ := PrimitiveGoType("char", spec)
	intGo, _ := PrimitiveGoType("int", spec)
	sizeGo, _ := PrimitiveGoType("size_t", spec)

	for _, name := range slices.Sorted(maps.Keys(pa.Consts)) {
		fmt.Fprintf(&body, "const _Cconst_%s = %s\n", name, pa.Consts[name].GoExpr)
	}
	for _, name := range slices.Sorted(maps.Keys(pa.Types)) {
		switch pa.Types[name] {
		case CRefStructType:
			needStructs = true
			tag := strings.TrimPrefix(name, "struct_")
			fmt.Fprintf(&body, "type _Ctype_struct_%s struct {\n\t_ structs.HostLayout\n", tag)
			if sd := pa.Preamble.Structs[tag]; sd != nil {
				for _, f := range sd.Fields {
					if f.Type.UsesUnsafe(pa.Preamble.Typedefs) {
						needUnsafe = true
					}
					fmt.Fprintf(&body, "\t%s %s\n", sanitizeGoFieldName(f.Name), f.Type.GoType(spec, pa.Preamble.Typedefs))
				}
			}
			body.WriteString("}\n\n")
		case CRefUnionType:
			tag := strings.TrimPrefix(name, "union_")
			sz, _ := cTypeSizeAlign(CType{IsUnion: true, Tag: tag}, spec, pa.Preamble, make(map[string]bool))
			fmt.Fprintf(&body, "type _Ctype_union_%s [%d]byte\n", tag, max(sz, 1))
		case CRefEnumType:
			fmt.Fprintf(&body, "type _Ctype_%s = %s\n", name, intGo)
		case CRefTypedef:
			if td, ok := pa.Preamble.Typedefs[name]; ok {
				if td.UsesUnsafe(pa.Preamble.Typedefs) {
					needUnsafe = true
				}
				fmt.Fprintf(&body, "type _Ctype_%s = %s\n", name, td.GoType(spec, pa.Preamble.Typedefs))
			}
		}
	}
	for _, full := range slices.Sorted(maps.Keys(pa.Sizeofs)) {
		t := pa.Sizeofs[full]
		expr, usesUnsafe := emitSizeofExpr(t, spec, pa)
		if usesUnsafe {
			needUnsafe = true
		}
		fmt.Fprintf(&body, "const _Csizeof_%s = %s\n", t, expr)
	}
	for _, name := range slices.Sorted(maps.Keys(pa.Vars)) {
		localSym := "_Cvar_" + name
		if pa.Vars[name].Type.UsesUnsafe(pa.Preamble.Typedefs) {
			needUnsafe = true
		}
		fmt.Fprintf(&body, "//llgo:link %s C.%s\nvar %s %s\n\n", localSym, name, localSym, pa.Vars[name].Type.GoType(spec, pa.Preamble.Typedefs))
		bindings = append(bindings, LinkBinding{LocalSym: localSym, CSym: name, IsVar: true})
	}

	for _, name := range slices.Sorted(maps.Keys(pa.FuncPtrs)) {
		localSym := "_Cfpvar_fp_" + name
		cSym := "_llgo_cgo_fp_" + name
		fmt.Fprintf(&body, "//llgo:link %s C.%s\nvar %s *[0]byte\n\n", localSym, cSym, localSym)
		bindings = append(bindings, LinkBinding{LocalSym: localSym, CSym: cSym, IsVar: true})
	}
	for _, name := range slices.Sorted(maps.Keys(pa.Macros)) {
		m := pa.Macros[name]
		localSym := "_Cmacro_" + name
		cSym := "_llgo_cgo_macro_" + name
		if m.Type.UsesUnsafe(pa.Preamble.Typedefs) {
			needUnsafe = true
		}
		retGo := m.Type.GoType(spec, pa.Preamble.Typedefs)
		fmt.Fprintf(&body, "//llgo:link %s C.%s\nfunc %s() %s { panic(\"llgo:link\") }\n\n", localSym, cSym, localSym, retGo)
		bindings = append(bindings, LinkBinding{LocalSym: localSym, CSym: cSym})
	}

	for _, name := range slices.Sorted(maps.Keys(pa.Funcs)) {
		if len(pa.CalledFuncs) > 0 && !pa.CalledFuncs[name] {
			continue
		}
		if len(pa.CalledFuncs) == 0 && pa.FuncPtrs[name] != nil {
			continue
		}
		fn := pa.Funcs[name]
		localSym, cSym := "_Cfunc_"+name, name
		if fn.IsStatic && fn.HasBody {
			cSym = "_llgo_cgo_static_" + name
		}
		noEsc, noCb := flags.IsNoEscape(name), flags.IsNoCallback(name)
		allowNB, noCF := directive.IsAllowlistedNonBlockingC(name), directive.IsNoCFenceC(name)
		inferredNB := fn.InferredNonBlocking
		usesErrno := pa.ErrnoFuncs[name]

		fmt.Fprintf(&body, "//llgo:link %s C.%s\n", localSym, cSym)
		if (noCb || allowNB || inferredNB) && !noCF {
			body.WriteString("//llgo:nonblocking\n")
		}
		if noEsc {
			body.WriteString("//go:noescape\n")
		}
		paramsSig, callArgs, paramUnsafe := formatGoFuncParams(fn, spec, pa.Preamble.Typedefs)
		if paramUnsafe {
			needUnsafe = true
		}
		retGo := ""
		if !fn.IsVoid {
			if fn.Return.UsesUnsafe(pa.Preamble.Typedefs) {
				needUnsafe = true
			}
			retGo = " " + fn.Return.GoType(spec, pa.Preamble.Typedefs)
		}
		fmt.Fprintf(&body, "func %s(%s)%s { panic(\"llgo:link\") }\n\n", localSym, paramsSig, retGo)

		if usesErrno {
			if fn.IsVoid {
				fmt.Fprintf(&body, "func %s_errno(%s) error {\n\t*_Cgo_errno_ptr() = 0\n\t%s(%s)\n\treturn _Cgo_errno()\n}\n\n",
					localSym, paramsSig, localSym, callArgs)
			} else {
				retType := fn.Return.GoType(spec, pa.Preamble.Typedefs)
				fmt.Fprintf(&body, "func %s_errno(%s) (%s, error) {\n\t*_Cgo_errno_ptr() = 0\n\tr := %s(%s)\n\treturn r, _Cgo_errno()\n}\n\n",
					localSym, paramsSig, retType, localSym, callArgs)
			}
		}
		bindings = append(bindings, LinkBinding{
			LocalSym: localSym, CSym: cSym, NoEscape: noEsc, NoCallback: noCb,
			AllowlistedNonBlocking: allowNB, InferredNonBlocking: inferredNB,
			NoCFence: noCF, UsesErrno: usesErrno, Variadic: fn.Variadic,
		})
	}

	if len(pa.ErrnoFuncs) > 0 {
		needSyscall = true
		errnoSym := targetErrnoSymbol(spec)
		fmt.Fprintf(&body, "//llgo:link _Cgo_errno_ptr C.%s\n//llgo:nonblocking\nfunc _Cgo_errno_ptr() *int32 { panic(\"llgo:link\") }\n\n", errnoSym)
		body.WriteString("func _Cgo_errno() error {\n\te := *_Cgo_errno_ptr()\n\tif e == 0 {\n\t\treturn nil\n\t}\n\treturn syscall.Errno(e)\n}\n\n")
		bindings = append(bindings, LinkBinding{LocalSym: "_Cgo_errno_ptr", CSym: errnoSym, AllowlistedNonBlocking: true})
	}

	if pa.Helpers["CString"] || pa.Helpers["CBytes"] || pa.Helpers["_CMalloc"] {
		needUnsafe = true
		fmt.Fprintf(&body, "//llgo:link _Cgo_malloc C.malloc\n//llgo:nonblocking\nfunc _Cgo_malloc(n %s) unsafe.Pointer { panic(\"llgo:link\") }\n\n", sizeGo)
		bindings = append(bindings, LinkBinding{LocalSym: "_Cgo_malloc", CSym: "malloc", AllowlistedNonBlocking: true})
	}
	if pa.Helpers["GoString"] {
		fmt.Fprintf(&body, "//llgo:link _Cgo_strlen C.strlen\n//llgo:nonblocking\n//go:noescape\nfunc _Cgo_strlen(p *%s) %s { panic(\"llgo:link\") }\n\n", charGo, sizeGo)
		bindings = append(bindings, LinkBinding{LocalSym: "_Cgo_strlen", CSym: "strlen", NoEscape: true, AllowlistedNonBlocking: true})
	}
	if pa.Helpers["CString"] {
		needUnsafe = true
		fmt.Fprintf(&body, "func _Cgo_CString(s string) *%s {\n\tn := len(s)\n\tp := _Cgo_malloc(%s(n) + 1)\n\tif p == nil {\n\t\tpanic(\"cgo: CString out of memory\")\n\t}\n\tbuf := unsafe.Slice((*byte)(p), n+1)\n\tcopy(buf, s)\n\tbuf[n] = 0\n\treturn (*%s)(p)\n}\n\n", charGo, sizeGo, charGo)
	}
	if pa.Helpers["CBytes"] {
		needUnsafe = true
		fmt.Fprintf(&body, "func _Cgo_CBytes(b []byte) unsafe.Pointer {\n\tn := len(b)\n\talloc := max(n, 1)\n\tp := _Cgo_malloc(%s(alloc))\n\tif p == nil {\n\t\tpanic(\"cgo: CBytes out of memory\")\n\t}\n\tif n > 0 {\n\t\tcopy(unsafe.Slice((*byte)(p), n), b)\n\t}\n\treturn p\n}\n\n", sizeGo)
	}
	if pa.Helpers["GoString"] {
		needUnsafe = true
		fmt.Fprintf(&body, "func _Cgo_GoString(p *%s) string {\n\tif p == nil {\n\t\treturn \"\"\n\t}\n\tn := int(_Cgo_strlen(p))\n\tif n == 0 {\n\t\treturn \"\"\n\t}\n\treturn string(unsafe.Slice((*byte)(unsafe.Pointer(p)), n))\n}\n\n", charGo)
	}
	if pa.Helpers["GoStringN"] {
		needUnsafe = true
		fmt.Fprintf(&body, "func _Cgo_GoStringN(p *%s, n %s) string {\n\tif p == nil || n <= 0 {\n\t\treturn \"\"\n\t}\n\treturn string(unsafe.Slice((*byte)(unsafe.Pointer(p)), int(n)))\n}\n\n", charGo, intGo)
	}
	if pa.Helpers["GoBytes"] {
		needUnsafe = true
		fmt.Fprintf(&body, "func _Cgo_GoBytes(p unsafe.Pointer, n %s) []byte {\n\tif p == nil || n <= 0 {\n\t\treturn nil\n\t}\n\tsrc := unsafe.Slice((*byte)(p), int(n))\n\tout := make([]byte, len(src))\n\tcopy(out, src)\n\treturn out\n}\n\n", intGo)
	}

	if body.Len() == 0 {
		return nil, bindings, nil
	}
	if spec != nil && !spec.IsWindows() && !spec.IsWasm() && !spec.IsBareMetal() && !spec.IsFreestanding() && spec.GOOS != "" {
		body.WriteString("//llgo:cdecl\n")
		body.WriteString("type _Cgo_c_setenv_fn func(name, value *byte, overwrite int32) int32\n\n")
		body.WriteString("//llgo:cdecl\n")
		body.WriteString("type _Cgo_c_unsetenv_fn func(name *byte) int32\n\n")
		body.WriteString("//llgo:link _Cgo_libc_setenv C.setenv\n//llgo:nonblocking\nfunc _Cgo_libc_setenv(name, value *byte, overwrite int32) int32 { panic(\"llgo:link\") }\n\n")
		body.WriteString("//llgo:link _Cgo_libc_unsetenv C.unsetenv\n//llgo:nonblocking\nfunc _Cgo_libc_unsetenv(name *byte) int32 { panic(\"llgo:link\") }\n\n")
		body.WriteString("//llgo:link _Cgo_rt_register_env runtime.rtRegisterCgoEnvHooks\nfunc _Cgo_rt_register_env(setFn _Cgo_c_setenv_fn, unsetFn _Cgo_c_unsetenv_fn) { panic(\"llgo:link\") }\n\n")
		body.WriteString("func init() {\n\t_Cgo_rt_register_env(_Cgo_libc_setenv, _Cgo_libc_unsetenv)\n}\n\n")
	}
	var imports []string
	if needStructs {
		imports = append(imports, "structs")
	}
	if needSyscall {
		imports = append(imports, "syscall")
	}
	if needUnsafe {
		imports = append(imports, "unsafe")
	}

	var fileBuf strings.Builder
	fmt.Fprintf(&fileBuf, "// Code generated by llgo cgo; DO NOT EDIT.\n\npackage %s\n\n", pkgName)
	if len(imports) > 0 {
		fileBuf.WriteString("import (\n")
		for _, imp := range imports {
			fmt.Fprintf(&fileBuf, "\t%q\n", imp)
		}
		fileBuf.WriteString(")\n\n")
	}
	fileBuf.WriteString(body.String())

	formatted, err := format.Source([]byte(fileBuf.String()))
	if err != nil {
		return nil, nil, fmt.Errorf("format generated gotypes: %w\n%s", err, fileBuf.String())
	}
	slices.SortFunc(bindings, func(a, b LinkBinding) int { return strings.Compare(a.LocalSym, b.LocalSym) })
	return formatted, bindings, nil
}

func formatGoFuncParams(fn *CFuncDecl, spec *target.Spec, typedefs map[string]CType) (string, string, bool) {
	var params, args []string
	used := make(map[string]bool)
	usesUnsafe := false
	for i, p := range fn.Params {
		pname := p.Name
		if pname == "" || pname == "_" || isGoKeyword(pname) || isGoPredeclaredConflict(pname) || used[pname] {
			pname = fmt.Sprintf("p%d", i)
		}
		used[pname] = true
		if p.Type.UsesUnsafe(typedefs) {
			usesUnsafe = true
		}
		params = append(params, pname+" "+p.Type.GoType(spec, typedefs))
		args = append(args, pname)
	}
	if fn.Variadic {
		params = append(params, "__llgo_va_list ...any")
		args = append(args, "__llgo_va_list...")
	}
	return strings.Join(params, ", "), strings.Join(args, ", "), usesUnsafe
}

func targetErrnoSymbol(spec *target.Spec) string {
	if spec == nil {
		return "__errno_location"
	}
	if spec.IsWindows() {
		return "_errno"
	}
	if spec.IsDarwin() || spec.GOOS == "freebsd" || spec.GOOS == "ios" {
		return "__error"
	}
	return "__errno_location"
}

func emitSizeofExpr(targetType string, spec *target.Spec, pa *PackageAnalysis) (string, bool) {
	if goType, ok := PrimitiveGoType(targetType, spec); ok {
		return strconv.FormatInt(goTypeSize(goType, spec), 10), false
	}
	if strings.HasPrefix(targetType, "struct_") || strings.HasPrefix(targetType, "union_") || strings.HasPrefix(targetType, "enum_") {
		return fmt.Sprintf("unsafe.Sizeof(*new(_Ctype_%s))", targetType), true
	}
	if _, ok := pa.Preamble.Typedefs[targetType]; ok {
		return fmt.Sprintf("unsafe.Sizeof(*new(_Ctype_%s))", targetType), true
	}
	return "0", false
}

func alignUp(n, align int64) int64 {
	if align <= 1 {
		return n
	}
	rem := n % align
	if rem == 0 {
		return n
	}
	return n + (align - rem)
}

// cTypeSizeAlign computes the C ABI byte size and alignment of ct recursively,
// honoring nested structs, unions, multi-dimensional arrays, pointers, typedefs,
// and target pointer/64-bit alignment rules.
func cTypeSizeAlign(ct CType, spec *target.Spec, p *PreambleDecls, visiting map[string]bool) (int64, int64) {
	var typedefs map[string]CType
	if p != nil {
		typedefs = p.Typedefs
	}
	cur := resolveTypedefChain(ct, typedefs)
	if len(cur.ArrayDims) > 0 {
		dims := cur.ArrayDims
		cur.ArrayDims = nil
		elemSz, elemAlign := cTypeSizeAlign(cur, spec, p, visiting)
		total := elemSz
		for _, d := range dims {
			if d <= 0 {
				return 0, max(elemAlign, 1)
			}
			total *= d
		}
		return total, max(elemAlign, 1)
	}

	ptrSize, i64Align := int64(8), int64(8)
	if spec != nil {
		if ps := spec.PtrSize(); ps > 0 {
			ptrSize = ps
		}
		if a := spec.Info().I64Align; a > 0 {
			i64Align = a
		}
	}
	if cur.Pointer > 0 {
		return ptrSize, min(ptrSize, i64Align)
	}

	switch {
	case cur.IsStruct:
		key := "struct:" + cur.Tag
		if p == nil || visiting[key] {
			return 0, 1
		}
		sd := p.Structs[cur.Tag]
		if sd == nil || len(sd.Fields) == 0 {
			return 0, 1
		}
		visiting[key] = true
		defer delete(visiting, key)
		var offset, maxAlign int64 = 0, 1
		for _, f := range sd.Fields {
			fsz, falign := cTypeSizeAlign(f.Type, spec, p, visiting)
			falign = max(falign, 1)
			maxAlign = max(maxAlign, falign)
			offset = alignUp(offset, falign) + fsz
		}
		return alignUp(offset, maxAlign), maxAlign

	case cur.IsUnion:
		key := "union:" + cur.Tag
		if p == nil || visiting[key] {
			return 1, 1
		}
		ud := p.Unions[cur.Tag]
		if ud == nil || len(ud.Fields) == 0 {
			return 1, 1
		}
		visiting[key] = true
		defer delete(visiting, key)
		var maxSize, maxAlign int64 = 0, 1
		for _, f := range ud.Fields {
			fsz, falign := cTypeSizeAlign(f.Type, spec, p, visiting)
			falign = max(falign, 1)
			maxAlign = max(maxAlign, falign)
			maxSize = max(maxSize, fsz)
		}
		sz := alignUp(maxSize, maxAlign)
		if sz == 0 {
			sz = 1
		}
		return sz, maxAlign

	case cur.IsEnum:
		if ptrSize == 2 {
			return 2, min(2, i64Align)
		}
		return 4, min(4, i64Align)
	}

	mapped := canonicalizeCBaseType(cur.Base)
	if goType, ok := PrimitiveGoType(mapped, spec); ok {
		return goTypeSize(goType, spec), goTypeAlign(goType, spec)
	}
	return ptrSize, ptrSize
}

func goTypeAlign(goType string, spec *target.Spec) int64 {
	ptrSize, wordSize, i64Align := int64(8), int64(8), int64(8)
	if spec != nil {
		if ps := spec.PtrSize(); ps > 0 {
			ptrSize = ps
		}
		if ws := spec.WordSize(); ws > 0 {
			wordSize = ws
		}
		if a := spec.Info().I64Align; a > 0 {
			i64Align = a
		}
	}
	if strings.HasPrefix(goType, "*") || goType == "unsafe.Pointer" || goType == "uintptr" {
		return min(ptrSize, i64Align)
	}
	switch goType {
	case "bool", "int8", "uint8", "byte", "[0]byte":
		return 1
	case "int16", "uint16":
		return min(2, i64Align)
	case "int32", "uint32", "float32", "rune":
		return min(4, i64Align)
	case "int64", "uint64", "float64", "complex64", "complex128":
		return i64Align
	case "int", "uint":
		return min(wordSize, i64Align)
	default:
		return min(ptrSize, i64Align)
	}
}

func goTypeSize(goType string, spec *target.Spec) int64 {
	ptrSize, wordSize := int64(8), int64(8)
	if spec != nil {
		if ps := spec.PtrSize(); ps > 0 {
			ptrSize = ps
		}
		if ws := spec.WordSize(); ws > 0 {
			wordSize = ws
		}
	}
	if strings.HasPrefix(goType, "*") || goType == "unsafe.Pointer" || goType == "uintptr" {
		return ptrSize
	}
	switch goType {
	case "bool", "int8", "uint8", "byte":
		return 1
	case "int16", "uint16":
		return 2
	case "int32", "uint32", "float32", "rune":
		return 4
	case "int64", "uint64", "float64", "complex64":
		return 8
	case "complex128":
		return 16
	case "int", "uint":
		return wordSize
	case "[0]byte":
		return 0
	default:
		return ptrSize
	}
}

func sanitizeGoFieldName(name string) string {
	if name == "" {
		return "_"
	}
	if isGoKeyword(name) {
		return "_" + name
	}
	return name
}

func isGoKeyword(s string) bool {
	switch s {
	case "break", "case", "chan", "const", "continue", "default", "defer", "else", "fallthrough",
		"for", "func", "go", "goto", "if", "import", "interface", "map", "package", "range",
		"return", "select", "struct", "switch", "type", "var":
		return true
	}
	return false
}

func isGoPredeclaredConflict(s string) bool {
	switch s {
	case "int", "int8", "int16", "int32", "int64", "uint", "uint8", "uint16", "uint32", "uint64",
		"uintptr", "float32", "float64", "complex64", "complex128", "bool", "byte", "rune", "string",
		"error", "any", "unsafe", "syscall", "structs", "panic", "len", "cap", "make", "new", "copy":
		return true
	}
	return false
}
