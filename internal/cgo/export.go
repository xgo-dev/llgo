package cgo

import (
	"fmt"
	"go/ast"
	"go/token"
	"maps"
	"slices"
	"strings"
	"unicode"

	"github.com/xgo-dev/llgo/diag"
	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/target"
)

func validateExportDirective(
	filename string, d directive.Directive, fd *directive.FileDirectives, spec *target.Spec, fset *token.FileSet,
	preamble *PreambleDecls, seenExports map[string]diag.Span, out *[]ExportFunc, bag *diag.Bag,
) {
	span := spanFromTokenPos(fset, filename, d.Pos)
	addErr := func(code string, sp diag.Span, msg, hint string) {
		bag.Add(diag.Diagnostic{Code: code, Severity: diag.SeverityError, Span: sp, Message: msg, FixHint: hint})
	}
	fn, ok := d.Target.(*ast.FuncDecl)
	if !ok || fn == nil || fn.Name == nil {
		addErr("LLGO0160", span, "//export must be attached to a top-level Go function", "")
		return
	}
	if fn.Recv != nil && len(fn.Recv.List) > 0 {
		addErr("LLGO0160", span, fmt.Sprintf("cannot //export method %s: only package-level functions may be exported", fn.Name.Name), "")
		return
	}
	if fn.Type.TypeParams != nil && len(fn.Type.TypeParams.List) > 0 {
		addErr("LLGO0161", span, fmt.Sprintf("cannot //export generic function %s", fn.Name.Name), "")
		return
	}
	if !isValidCIdent(d.LinkTarget) || isCKeyword(d.LinkTarget) {
		addErr("LLGO0162", span, fmt.Sprintf("invalid //export C symbol name %q", d.LinkTarget), "")
		return
	}
	// Standard cmd/cgo allows //export on both exported and unexported Go functions,
	// exposing the C symbol under d.LinkTarget.
	if prev, dup := seenExports[d.LinkTarget]; dup {
		addErr("LLGO0164", span, fmt.Sprintf("duplicate //export symbol %q (previously declared at %s)", d.LinkTarget, prev), "")
		return
	}
	if fn.Body == nil {
		addErr("LLGO0165", span, fmt.Sprintf("//export function %s must have a body", fn.Name.Name), "")
		return
	}

	cc := directive.CallConvCdecl
	if fd != nil {
		for _, nd := range fd.ForNode(fn) {
			if dirCC, ok := directive.CallConvFromDirectiveKind(nd.Kind); ok {
				cc = dirCC
			}
		}
	}
	ef := ExportFunc{File: filename, GoName: fn.Name.Name, ExportName: d.LinkTarget, CallConv: cc, Pos: d.Pos}
	valid := true
	if fn.Type.Params != nil {
		idx := 0
		for _, field := range fn.Type.Params.List {
			if _, isVar := field.Type.(*ast.Ellipsis); isVar {
				addErr("LLGO0165", spanFromTokenPos(fset, filename, field.Pos()), fmt.Sprintf("//export function %s cannot have variadic parameters", fn.Name.Name), "")
				valid = false
				continue
			}
			goType, cType, err := exportTypeToC(field.Type, spec, preamble)
			if err != nil {
				addErr("LLGO0165", spanFromTokenPos(fset, filename, field.Pos()), fmt.Sprintf("//export function %s has unsupported parameter type: %v", fn.Name.Name, err), "")
				valid = false
				continue
			}
			for i := 0; i < max(len(field.Names), 1); i++ {
				pname := fmt.Sprintf("p%d", idx)
				if i < len(field.Names) && field.Names[i].Name != "_" && !isCKeyword(field.Names[i].Name) {
					pname = field.Names[i].Name
				}
				ef.Params = append(ef.Params, ExportParam{Name: pname, GoType: goType, CType: cType})
				idx++
			}
		}
	}
	if fn.Type.Results != nil {
		idx := 0
		for _, field := range fn.Type.Results.List {
			goType, cType, err := exportTypeToC(field.Type, spec, preamble)
			if err != nil {
				addErr("LLGO0165", spanFromTokenPos(fset, filename, field.Pos()), fmt.Sprintf("//export function %s has unsupported return type: %v", fn.Name.Name, err), "")
				valid = false
				continue
			}
			for i := 0; i < max(len(field.Names), 1); i++ {
				rname := fmt.Sprintf("r%d", idx)
				if i < len(field.Names) && field.Names[i].Name != "_" && !isCKeyword(field.Names[i].Name) {
					rname = field.Names[i].Name
				}
				ef.Results = append(ef.Results, ExportParam{Name: rname, GoType: goType, CType: cType})
				idx++
			}
		}
	}
	if valid {
		seenExports[d.LinkTarget] = span
		*out = append(*out, ef)
	}
}

var exportScalarCTypes = map[string]string{
	"bool": "GoUint8", "int8": "GoInt8", "uint8": "GoUint8", "byte": "GoUint8",
	"int16": "GoInt16", "uint16": "GoUint16", "int32": "GoInt32", "rune": "GoInt32",
	"uint32": "GoUint32", "int64": "GoInt64", "uint64": "GoUint64",
	"int": "GoInt", "uint": "GoUint", "uintptr": "GoUintptr",
	"float32": "GoFloat32", "float64": "GoFloat64",
	"complex64": "GoComplex64", "complex128": "GoComplex128", "string": "GoString",
}

var cgoNameToCSyntaxMap = map[string]string{
	"schar": "signed char", "uchar": "unsigned char", "ushort": "unsigned short",
	"uint": "unsigned int", "ulong": "unsigned long", "longlong": "long long",
	"ulonglong": "unsigned long long", "complexfloat": "float _Complex", "complexdouble": "double _Complex",
}

func exportTypeToC(expr ast.Expr, spec *target.Spec, preamble *PreambleDecls) (string, string, error) {
	switch t := expr.(type) {
	case *ast.Ident:
		if ct, ok := exportScalarCTypes[t.Name]; ok {
			return t.Name, ct, nil
		}
		return "", "", fmt.Errorf("Go type %q cannot be exported to C", t.Name)
	case *ast.SelectorExpr:
		id, ok := t.X.(*ast.Ident)
		if !ok {
			return "", "", fmt.Errorf("unsupported qualified type")
		}
		if id.Name == "unsafe" && t.Sel.Name == "Pointer" {
			return "unsafe.Pointer", "void*", nil
		}
		if id.Name == "C" {
			cname := t.Sel.Name
			if gt, ok := PrimitiveGoType(cname, spec); ok {
				if syn, ok := cgoNameToCSyntaxMap[cname]; ok {
					return gt, syn, nil
				}
				return gt, cname, nil
			}
			for _, pfx := range []struct{ goPfx, cPfx string }{{"struct_", "struct "}, {"union_", "union "}, {"enum_", "enum "}} {
				if rest, ok := strings.CutPrefix(cname, pfx.goPfx); ok {
					return "_Ctype_" + cname, pfx.cPfx + rest, nil
				}
			}
			if preamble != nil {
				if _, ok := preamble.Typedefs[cname]; ok {
					return "_Ctype_" + cname, cname, nil
				}
			}
			return "", "", fmt.Errorf("unresolved C type C.%s", cname)
		}
		return "", "", fmt.Errorf("unsupported external type %s.%s", id.Name, t.Sel.Name)
	case *ast.StarExpr:
		if sel, ok := t.X.(*ast.SelectorExpr); ok {
			if id, ok := sel.X.(*ast.Ident); ok && id.Name == "C" && sel.Sel.Name == "void" {
				return "unsafe.Pointer", "void*", nil
			}
		}
		ig, ic, err := exportTypeToC(t.X, spec, preamble)
		if err != nil {
			return "", "", err
		}
		return "*" + ig, ic + "*", nil
	case *ast.ArrayType:
		if t.Len == nil {
			if elt, ok := t.Elt.(*ast.Ident); ok && (elt.Name == "byte" || elt.Name == "uint8") {
				return "[]" + elt.Name, "GoSlice", nil
			}
			return "", "", fmt.Errorf("only []byte/[]uint8 slices can be exported to C")
		}
		return "", "", fmt.Errorf("fixed-size Go array type cannot be exported directly")
	default:
		return "", "", fmt.Errorf("unsupported Go type %T", expr)
	}
}

func isValidCIdent(s string) bool {
	if s == "" {
		return false
	}
	for i, r := range s {
		if r > 0x7f || (i == 0 && !unicode.IsLetter(r) && r != '_') || (i > 0 && !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '_') {
			return false
		}
	}
	return true
}

func isCKeyword(s string) bool {
	switch s {
	case "auto", "break", "case", "char", "const", "continue", "default", "do", "double", "else",
		"enum", "extern", "float", "for", "goto", "if", "inline", "int", "long", "register",
		"restrict", "return", "short", "signed", "sizeof", "static", "struct", "switch", "typedef",
		"union", "unsigned", "void", "volatile", "while", "_Bool", "_Complex", "_Imaginary":
		return true
	}
	return false
}

// EmitExportHeader renders the C header declaring all //export functions
// collected in pa for -buildmode=c-shared and -buildmode=c-archive outputs.
func EmitExportHeader(spec *target.Spec, pa *PackageAnalysis) []byte {
	if pa == nil || len(pa.Exports) == 0 {
		return nil
	}
	return emitExportHeader(spec, pa)
}

func emitExportHeader(spec *target.Spec, pa *PackageAnalysis) []byte {
	var b strings.Builder
	b.WriteString("/* Code generated by llgo cgo; DO NOT EDIT. */\n\n#ifndef _LLGO_CGO_EXPORT_H\n#define _LLGO_CGO_EXPORT_H\n\n#include <stddef.h>\n#include <stdint.h>\n\n")

	exportFiles := make(map[string]bool, len(pa.Exports))
	for _, ef := range pa.Exports {
		if ef.File != "" {
			exportFiles[ef.File] = true
		}
	}

	// Mirror cmd/cgo: copy declaration-only C preambles from files that declare
	// //export functions so guarded #include blocks (e.g. sqlite3-binding.h) and
	// preamble typedefs referenced by exported signatures are visible to every
	// translation unit that includes _cgo_export.h.
	emittedIncludes := make(map[string]bool)
	emittedTypedefs := make(map[string]bool)
	seenPreambles := make(map[string]bool)
	var exportPreambles []string
	for _, fp := range pa.FilePreambles {
		if !exportFiles[fp.File] || fp.Decls == nil || fp.Decls.HasNonTrivialCode {
			continue
		}
		trimmed := strings.TrimSpace(fp.Raw)
		if trimmed == "" {
			continue
		}
		for inc := range collectPreambleIncludes(trimmed) {
			emittedIncludes[inc] = true
		}
		for name := range fp.OwnTypedefs {
			emittedTypedefs[name] = true
		}
		for name := range fp.Decls.Typedefs {
			emittedTypedefs[name] = true
		}
		if seenPreambles[trimmed] {
			continue
		}
		seenPreambles[trimmed] = true
		exportPreambles = append(exportPreambles, trimmed)
	}
	for _, raw := range exportPreambles {
		b.WriteString(raw)
		b.WriteString("\n\n")
	}

	wroteTopInclude := false
	for _, inc := range pa.Preamble.Includes {
		if emittedIncludes[strings.TrimSpace(inc)] {
			continue
		}
		fmt.Fprintf(&b, "#include %s\n", inc)
		wroteTopInclude = true
	}
	if wroteTopInclude {
		b.WriteByte('\n')
	}

	emitMissingExportTypedefs(&b, pa, exportFiles, emittedTypedefs)

	b.WriteString("typedef signed char GoInt8;\ntypedef unsigned char GoUint8;\ntypedef short GoInt16;\ntypedef unsigned short GoUint16;\ntypedef int GoInt32;\ntypedef unsigned int GoUint32;\ntypedef long long GoInt64;\ntypedef unsigned long long GoUint64;\n")

	wordSize := int64(8)
	if spec != nil && spec.WordSize() > 0 {
		wordSize = spec.WordSize()
	}
	switch wordSize {
	case 2:
		b.WriteString("typedef GoInt16 GoInt;\ntypedef GoUint16 GoUint;\n")
	case 4:
		b.WriteString("typedef GoInt32 GoInt;\ntypedef GoUint32 GoUint;\n")
	default:
		b.WriteString("typedef GoInt64 GoInt;\ntypedef GoUint64 GoUint;\n")
	}
	b.WriteString("typedef size_t GoUintptr;\ntypedef float GoFloat32;\ntypedef double GoFloat64;\ntypedef struct { const char *p; ptrdiff_t n; } GoString;\ntypedef struct { void *data; GoInt len; GoInt cap; } GoSlice;\n\n#ifdef __cplusplus\nextern \"C\" {\n#endif\n\n")

	exports := slices.Clone(pa.Exports)
	slices.SortFunc(exports, func(a, b ExportFunc) int { return strings.Compare(a.ExportName, b.ExportName) })
	for _, ef := range exports {
		retType := "void"
		if len(ef.Results) == 1 {
			retType = ef.Results[0].CType
		} else if len(ef.Results) > 1 {
			retType = fmt.Sprintf("struct %s_return", ef.ExportName)
			fmt.Fprintf(&b, "struct %s_return {\n", ef.ExportName)
			for _, r := range ef.Results {
				fmt.Fprintf(&b, "\t%s %s;\n", r.CType, r.Name)
			}
			b.WriteString("};\n")
		}
		var cparams []string
		if len(ef.Params) == 0 {
			cparams = []string{"void"}
		} else {
			for _, p := range ef.Params {
				cparams = append(cparams, p.CType+" "+p.Name)
			}
		}
		ccAttr := ""
		if attr := ef.CallConv.CAttr(); attr != "" {
			ccAttr = attr + " "
		}
		fmt.Fprintf(&b, "extern %s %s%s(%s);\n", retType, ccAttr, ef.ExportName, strings.Join(cparams, ", "))
	}
	b.WriteString("\n#ifdef __cplusplus\n}\n#endif\n\n#endif /* _LLGO_CGO_EXPORT_H */\n")
	return []byte(b.String())
}

func emitMissingExportTypedefs(b *strings.Builder, pa *PackageAnalysis, exportFiles, emitted map[string]bool) {
	ownTypedefs := make(map[string]CType)
	for _, fp := range pa.FilePreambles {
		if !exportFiles[fp.File] {
			continue
		}
		for name, td := range fp.OwnTypedefs {
			if _, ok := ownTypedefs[name]; !ok {
				ownTypedefs[name] = td
			}
		}
	}
	for _, fp := range pa.FilePreambles {
		if exportFiles[fp.File] {
			continue
		}
		for name, td := range fp.OwnTypedefs {
			if _, ok := ownTypedefs[name]; !ok {
				ownTypedefs[name] = td
			}
		}
	}
	if len(ownTypedefs) == 0 {
		return
	}

	var wanted []string
	seenWanted := make(map[string]bool)
	recordCType := func(ct string) {
		base := strings.TrimSpace(strings.TrimRight(ct, "*"))
		if base == "" || strings.ContainsAny(base, " \t") || emitted[base] || seenWanted[base] {
			return
		}
		if _, ok := ownTypedefs[base]; ok {
			seenWanted[base] = true
			wanted = append(wanted, base)
		}
	}
	for _, ef := range pa.Exports {
		for _, p := range ef.Params {
			recordCType(p.CType)
		}
		for _, r := range ef.Results {
			recordCType(r.CType)
		}
	}
	if len(wanted) == 0 {
		return
	}
	slices.Sort(wanted)

	visiting := make(map[string]bool)
	wrote := false
	var emitOne func(name string)
	emitOne = func(name string) {
		if emitted[name] || visiting[name] {
			return
		}
		td, ok := ownTypedefs[name]
		if !ok || td.IsFuncPtr || len(td.ArrayDims) > 0 || strings.HasPrefix(td.Tag, "anon_") {
			return
		}
		visiting[name] = true
		if !td.IsStruct && !td.IsUnion && !td.IsEnum && td.Base != "" && td.Base != name {
			if _, depOK := ownTypedefs[td.Base]; depOK {
				emitOne(td.Base)
			}
		}
		delete(visiting, name)
		emitted[name] = true
		fmt.Fprintf(b, "typedef %s %s;\n", td.CString(), name)
		wrote = true
	}
	for _, name := range wanted {
		emitOne(name)
	}
	if wrote {
		b.WriteByte('\n')
	}
}

var exportHeaderBuiltinIdents = map[string]bool{
	"GoInt8": true, "GoUint8": true, "GoInt16": true, "GoUint16": true,
	"GoInt32": true, "GoUint32": true, "GoInt64": true, "GoUint64": true,
	"GoInt": true, "GoUint": true, "GoUintptr": true,
	"GoFloat32": true, "GoFloat64": true, "GoComplex64": true, "GoComplex128": true,
	"GoString": true, "GoSlice": true,
}

func preambleNeedsExportHeader(pa *PackageAnalysis, raw string, decls *PreambleDecls, hasExportHeader bool) bool {
	if !hasExportHeader || pa == nil || len(pa.Exports) == 0 {
		return false
	}
	if decls == nil || !decls.HasNonTrivialCode {
		return true
	}
	if collectPreambleIncludes(raw)["\"_cgo_export.h\""] {
		return false
	}
	for _, ef := range pa.Exports {
		if _, declared := decls.Funcs[ef.ExportName]; declared {
			return false
		}
	}
	wanted := make(map[string]bool, len(pa.Exports)*2)
	for _, ef := range pa.Exports {
		if ef.ExportName != "" {
			wanted[ef.ExportName] = true
			if len(ef.Results) > 1 {
				wanted[ef.ExportName+"_return"] = true
			}
		}
	}
	for _, tok := range lexCTokens(stripCCommentsAndJoinLines(raw)) {
		if wanted[tok] || exportHeaderBuiltinIdents[tok] {
			return true
		}
	}
	return false
}

func writePreambleWithExportHeader(b *strings.Builder, raw string, includeExportHeader bool) {
	if !includeExportHeader {
		if raw != "" {
			b.WriteString(raw)
			b.WriteString("\n\n")
		}
		return
	}
	if raw == "" {
		b.WriteString("#include \"_cgo_export.h\"\n\n")
		return
	}
	splitAt := findPreambleSentinelOffset(raw)
	prefix := raw[:splitAt]
	rest := raw[splitAt:]
	if prefix != "" {
		b.WriteString(prefix)
		if !strings.HasSuffix(prefix, "\n") {
			b.WriteByte('\n')
		}
	}
	b.WriteString("#include \"_cgo_export.h\"\n\n")
	if rest != "" {
		b.WriteString(rest)
		b.WriteString("\n\n")
	}
}

func emitCompanionCSource(pa *PackageAnalysis, hasExportHeader bool) []byte {
	if !pa.Preamble.HasNonTrivialCode && !hasExportHeader {
		return nil
	}
	var b strings.Builder
	b.WriteString("/* Code generated by llgo cgo; DO NOT EDIT. */\n\n")
	includeExportHeader := preambleNeedsExportHeader(pa, pa.Preamble.RawPreamble, pa.Preamble, hasExportHeader)
	if pa.Preamble.HasNonTrivialCode && pa.Preamble.RawPreamble != "" {
		writePreambleWithExportHeader(&b, pa.Preamble.RawPreamble, includeExportHeader)
	} else if includeExportHeader {
		b.WriteString("#include \"_cgo_export.h\"\n\n")
	}
	for _, key := range slices.Sorted(maps.Keys(pa.Funcs)) {
		fn := pa.Funcs[key]
		if !fn.IsStatic || !fn.HasBody {
			continue
		}
		writeStaticWrapper(&b, key, fn)
	}
	return []byte(b.String())
}
