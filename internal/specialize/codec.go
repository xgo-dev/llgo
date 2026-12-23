package specialize

import (
	"fmt"
	"go/ast"
	"reflect"
	"strconv"
	"strings"
	"unicode"
)

// --- Fixed-Schema encoding/binary Specialization ---

// hasBlockedBinaryUsage scans all files for unshadowed reflect-heavy
// binary.Read or binary.Write references. When present, encoding/binary
// specialization is skipped so the package and reflect remain intact.
func hasBlockedBinaryUsage(c *pkgContext) bool {
	found := false
	for i, f := range c.files {
		fi := c.fileImports[i]
		if !fi.allPaths[pkgPathBinary] {
			continue
		}
		walkWithScope(f, fi, c.pkgDecls, func(sel *ast.SelectorExpr, sc *scope) {
			if found || sel.Sel == nil {
				return
			}
			id, ok := sel.X.(*ast.Ident)
			if !ok {
				return
			}
			if p, ok := sc.resolveImportPath(id.Name); ok && p == pkgPathBinary {
				if sel.Sel.Name == "Read" || sel.Sel.Name == "Write" {
					found = true
				}
			}
		})
		if found {
			return true
		}
	}
	return false
}

type binaryMethodSpec struct {
	isPut    bool
	bits     int
	wantArgs int
	uintType string
	retType  exprType
	slug     string
}

var binaryMethods = map[string]binaryMethodSpec{
	"Uint16":    {bits: 16, wantArgs: 1, uintType: "uint16", retType: primExprType(primUint16), slug: "uint16"},
	"Uint32":    {bits: 32, wantArgs: 1, uintType: "uint32", retType: primExprType(primUint32), slug: "uint32"},
	"Uint64":    {bits: 64, wantArgs: 1, uintType: "uint64", retType: primExprType(primUint64), slug: "uint64"},
	"PutUint16": {isPut: true, bits: 16, wantArgs: 2, uintType: "uint16", slug: "putuint16"},
	"PutUint32": {isPut: true, bits: 32, wantArgs: 2, uintType: "uint32", slug: "putuint32"},
	"PutUint64": {isPut: true, bits: 64, wantArgs: 2, uintType: "uint64", slug: "putuint64"},
}

func buildBinaryHelper(name string, bigEndian bool, m binaryMethodSpec) string {
	nBytes := m.bits / 8
	var b strings.Builder
	if m.isPut {
		fmt.Fprintf(&b, "func %s(b []byte, v %s) {\n\t_ = b[%d]\n", name, m.uintType, nBytes-1)
		for i := 0; i < nBytes; i++ {
			shift := i * 8
			if bigEndian {
				shift = (nBytes - 1 - i) * 8
			}
			if shift == 0 {
				fmt.Fprintf(&b, "\tb[%d] = byte(v)\n", i)
			} else {
				fmt.Fprintf(&b, "\tb[%d] = byte(v >> %d)\n", i, shift)
			}
		}
		b.WriteString("}\n")
		return b.String()
	}

	fmt.Fprintf(&b, "func %s(b []byte) %s {\n\t_ = b[%d]\n\treturn ", name, m.uintType, nBytes-1)
	for i := 0; i < nBytes; i++ {
		if i > 0 {
			b.WriteString(" | ")
		}
		idx := i
		if bigEndian {
			idx = nBytes - 1 - i
		}
		shift := i * 8
		if shift == 0 {
			fmt.Fprintf(&b, "%s(b[%d])", m.uintType, idx)
		} else {
			fmt.Fprintf(&b, "%s(b[%d])<<%d", m.uintType, idx, shift)
		}
	}
	b.WriteString("\n}\n")
	return b.String()
}

func (c *pkgContext) tryRewriteBinaryCall(
	call *ast.CallExpr,
	sc *scope,
	endianName string,
	methodName string,
) (ast.Expr, bool) {
	if call.Ellipsis.IsValid() {
		return nil, false
	}

	var bigEndian bool
	var endianTag string
	switch endianName {
	case "LittleEndian":
		endianTag = "le"
	case "BigEndian":
		bigEndian = true
		endianTag = "be"
	default:
		return nil, false
	}

	m, ok := binaryMethods[methodName]
	if !ok || len(call.Args) != m.wantArgs {
		return nil, false
	}

	helperName := "__llgo_spec_binary_" + endianTag + "_" + m.slug
	if sc.isShadowed(helperName) || c.pkgBuiltinShadowed("byte", m.uintType, helperName) {
		return nil, false
	}

	c.helpers.add(helperName, buildBinaryHelper(helperName, bigEndian, m), m.retType)
	return &ast.CallExpr{
		Fun:  ast.NewIdent(helperName),
		Args: call.Args,
	}, true
}

// --- Fixed-Schema encoding/json Specialization ---

// JSONPrimitiveKind classifies a primitive field supported by flat-struct JSON specialization.
type JSONPrimitiveKind uint8

const (
	JSONPrimString JSONPrimitiveKind = iota + 1
	JSONPrimInt
	JSONPrimUint
	JSONPrimBool
)

// JSONFieldSpec describes one exported primitive field of an eligible flat JSON struct.
type JSONFieldSpec struct {
	GoName   string
	JSONName string
	Kind     JSONPrimitiveKind
}

// JSONStructSpec describes a flat struct eligible for zero-reflection json.Marshal specialization.
type JSONStructSpec struct {
	Name   string
	Fields []JSONFieldSpec
}

const (
	helperJSONAppendStr  = "__llgo_spec_json_append_string"
	helperJSONAppendInt  = "__llgo_spec_json_append_int"
	helperJSONAppendUint = "__llgo_spec_json_append_uint"
	helperJSONAppendBool = "__llgo_spec_json_append_bool"
)

// CanSpecializeJSONStruct reports whether structName declared in files is a
// flat JSON-encodable struct whose exported fields are strictly primitive
// types (string, int*, uint*, bool) without custom MarshalJSON/MarshalText
// methods, pointers, interfaces, embedded fields, omitempty/omitzero/string
// tag options, or shadowed predeclared type names.
func CanSpecializeJSONStruct(files []*ast.File, structName string) (*JSONStructSpec, bool) {
	if structName == "" || len(files) == 0 {
		return nil, false
	}

	var (
		targetStruct *ast.StructType
		foundCount   int
		pkgDecls     = make(map[string]bool)
	)

	for _, f := range files {
		if f == nil {
			continue
		}
		for _, decl := range f.Decls {
			switch d := decl.(type) {
			case *ast.FuncDecl:
				if d.Recv == nil {
					if d.Name != nil && d.Name.Name != "_" && d.Name.Name != "init" {
						pkgDecls[d.Name.Name] = true
					}
					continue
				}
				if receiverBaseTypeName(d.Recv) == structName && d.Name != nil {
					switch d.Name.Name {
					case "MarshalJSON", "MarshalText":
						return nil, false
					}
				}
			case *ast.GenDecl:
				for _, spec := range d.Specs {
					switch s := spec.(type) {
					case *ast.TypeSpec:
						if s.Name == nil || s.Name.Name == "_" {
							continue
						}
						pkgDecls[s.Name.Name] = true
						if s.Name.Name == structName {
							if s.Assign.IsValid() || (s.TypeParams != nil && len(s.TypeParams.List) > 0) {
								return nil, false
							}
							st, ok := s.Type.(*ast.StructType)
							if !ok {
								return nil, false
							}
							targetStruct = st
							foundCount++
						}
					case *ast.ValueSpec:
						for _, n := range s.Names {
							if n != nil && n.Name != "_" {
								pkgDecls[n.Name] = true
							}
						}
					}
				}
			}
		}
	}

	if foundCount != 1 || targetStruct == nil {
		return nil, false
	}

	return analyzeJSONStructType(structName, targetStruct, pkgDecls)
}

func analyzeJSONStructType(structName string, st *ast.StructType, pkgDecls map[string]bool) (*JSONStructSpec, bool) {
	spec := &JSONStructSpec{Name: structName}
	if st.Fields == nil {
		return spec, true
	}

	seenJSONNames := make(map[string]bool)
	for _, field := range st.Fields.List {
		// Embedded (anonymous) fields are conservatively rejected.
		if len(field.Names) == 0 {
			return nil, false
		}

		// Parse optional struct tag once for this field declaration.
		var (
			hasJSONTag bool
			jsonTag    string
		)
		if field.Tag != nil {
			rawTag, err := strconv.Unquote(field.Tag.Value)
			if err != nil {
				return nil, false
			}
			jsonTag, hasJSONTag = reflect.StructTag(rawTag).Lookup("json")
		}

		for _, name := range field.Names {
			if name == nil || !ast.IsExported(name.Name) {
				continue
			}

			jsonName := name.Name
			if hasJSONTag {
				if jsonTag == "-" {
					continue
				}
				parts := strings.Split(jsonTag, ",")
				if parts[0] != "" {
					if !isValidJSONTagName(parts[0]) {
						return nil, false
					}
					jsonName = parts[0]
				}
				for _, opt := range parts[1:] {
					if opt != "" {
						// Reject omitempty, omitzero, string, or any other tag option.
						return nil, false
					}
				}
			}

			kind, ok := classifyJSONPrimitiveField(field.Type, pkgDecls)
			if !ok {
				return nil, false
			}
			if seenJSONNames[jsonName] {
				return nil, false
			}
			seenJSONNames[jsonName] = true
			spec.Fields = append(spec.Fields, JSONFieldSpec{
				GoName:   name.Name,
				JSONName: jsonName,
				Kind:     kind,
			})
		}
	}

	return spec, true
}

func classifyJSONPrimitiveField(expr ast.Expr, pkgDecls map[string]bool) (JSONPrimitiveKind, bool) {
	id, ok := expr.(*ast.Ident)
	if !ok || id == nil {
		return 0, false
	}
	if pkgDecls[id.Name] {
		return 0, false
	}
	pk := lookupPredeclaredPrim(id.Name)
	switch {
	case pk == primString:
		return JSONPrimString, true
	case pk == primBool:
		return JSONPrimBool, true
	case pk.isSignedInt() && pk != primUntypedInt:
		return JSONPrimInt, true
	case pk.isUnsignedInt():
		return JSONPrimUint, true
	default:
		return 0, false
	}
}

// isValidJSONTagName matches encoding/json.isValidTag for JSON field names.
func isValidJSONTagName(s string) bool {
	if s == "" {
		return false
	}
	for _, c := range s {
		switch {
		case strings.ContainsRune("!#$%&()*+-./:;<=>?@[]^_{|}~ ", c):
			// Allowed punctuation in encoding/json tags.
		case !unicode.IsLetter(c) && !unicode.IsDigit(c):
			return false
		}
	}
	return true
}

func (c *pkgContext) jsonStructSpec(structName string) (*JSONStructSpec, bool) {
	if c.jsonChecked[structName] {
		spec := c.jsonSpecs[structName]
		return spec, spec != nil
	}
	c.jsonChecked[structName] = true
	if c.structDupes[structName] {
		return nil, false
	}
	st, ok := c.structTypes[structName]
	if !ok {
		return nil, false
	}
	if methods := c.structMethods[structName]; methods != nil {
		if methods["MarshalJSON"] || methods["MarshalText"] {
			return nil, false
		}
	}
	spec, ok := analyzeJSONStructType(structName, st, c.pkgDecls)
	if !ok {
		return nil, false
	}
	c.jsonSpecs[structName] = spec
	return spec, true
}

func (c *pkgContext) tryRewriteJSONCall(call *ast.CallExpr, sc *scope, fnName string) (ast.Expr, bool) {
	if fnName != "Marshal" || len(call.Args) != 1 || call.Ellipsis.IsValid() {
		return nil, false
	}
	argType := c.inferExprType(call.Args[0], sc)
	if argType.structName == "" {
		return nil, false
	}
	spec, ok := c.jsonStructSpec(argType.structName)
	if !ok {
		return nil, false
	}

	helperName := "__llgo_spec_json_marshal_" + spec.Name
	if sc.isShadowed(helperName) || c.pkgBuiltinShadowed("make", "append", "byte", "error", "nil", helperName) {
		return nil, false
	}

	needStr, needInt, needUint, needBool := false, false, false, false
	for _, f := range spec.Fields {
		switch f.Kind {
		case JSONPrimString:
			needStr = true
		case JSONPrimInt:
			needInt = true
		case JSONPrimUint:
			needUint = true
		case JSONPrimBool:
			needBool = true
		}
	}
	if needStr && c.pkgBuiltinShadowed("string", "len", helperJSONAppendStr) {
		return nil, false
	}
	if needInt && c.pkgBuiltinShadowed("int64", "uint64", "len", helperJSONAppendInt) {
		return nil, false
	}
	if needUint && c.pkgBuiltinShadowed("uint64", "len", helperJSONAppendUint) {
		return nil, false
	}
	if needBool && c.pkgBuiltinShadowed("bool", helperJSONAppendBool) {
		return nil, false
	}

	if needStr {
		c.registerJSONAppendStringHelper()
	}
	if needInt {
		c.registerJSONAppendIntHelper()
	}
	if needUint {
		c.registerJSONAppendUintHelper()
	}
	if needBool {
		c.registerJSONAppendBoolHelper()
	}

	c.helpers.add(helperName, buildJSONMarshalHelper(helperName, spec), unknownExprType())
	return &ast.CallExpr{
		Fun:  ast.NewIdent(helperName),
		Args: call.Args,
	}, true
}

func buildJSONMarshalHelper(helperName string, spec *JSONStructSpec) string {
	var b strings.Builder
	fmt.Fprintf(&b, "func %s(v %s) ([]byte, error) {\n", helperName, spec.Name)
	if len(spec.Fields) == 0 {
		b.WriteString("\treturn []byte(\"{}\"), nil\n}\n")
		return b.String()
	}
	b.WriteString("\tbuf := make([]byte, 0, 64)\n")
	b.WriteString("\tbuf = append(buf, '{')\n")
	for i, f := range spec.Fields {
		prefix := escapeJSONString(f.JSONName) + ":"
		if i > 0 {
			prefix = "," + prefix
		}
		fmt.Fprintf(&b, "\tbuf = append(buf, %s...)\n", strconv.Quote(prefix))
		switch f.Kind {
		case JSONPrimString:
			fmt.Fprintf(&b, "\tbuf = %s(buf, v.%s)\n", helperJSONAppendStr, f.GoName)
		case JSONPrimInt:
			fmt.Fprintf(&b, "\tbuf = %s(buf, int64(v.%s))\n", helperJSONAppendInt, f.GoName)
		case JSONPrimUint:
			fmt.Fprintf(&b, "\tbuf = %s(buf, uint64(v.%s))\n", helperJSONAppendUint, f.GoName)
		case JSONPrimBool:
			fmt.Fprintf(&b, "\tbuf = %s(buf, v.%s)\n", helperJSONAppendBool, f.GoName)
		}
	}
	b.WriteString("\tbuf = append(buf, '}')\n")
	b.WriteString("\treturn buf, nil\n}\n")
	return b.String()
}

// escapeJSONString encodes s as a double-quoted JSON string matching Go's
// encoding/json.Marshal HTML-safe escaping rules, including invalid UTF-8.
func escapeJSONString(s string) string {
	const hex = "0123456789abcdef"
	var b strings.Builder
	b.Grow(len(s) + 2)
	b.WriteByte('"')
	for i, r := range s {
		if r < 0x80 {
			c := byte(r)
			switch c {
			case '"':
				b.WriteString(`\"`)
			case '\\':
				b.WriteString(`\\`)
			case '\b':
				b.WriteString(`\b`)
			case '\f':
				b.WriteString(`\f`)
			case '\n':
				b.WriteString(`\n`)
			case '\r':
				b.WriteString(`\r`)
			case '\t':
				b.WriteString(`\t`)
			case '<', '>', '&':
				b.WriteString(`\u00`)
				b.WriteByte(hex[c>>4])
				b.WriteByte(hex[c&0xf])
			default:
				if c < 0x20 {
					b.WriteString(`\u00`)
					b.WriteByte(hex[c>>4])
					b.WriteByte(hex[c&0xf])
				} else {
					b.WriteByte(c)
				}
			}
			continue
		}
		if r == '\u2028' {
			b.WriteString(`\u2028`)
			continue
		}
		if r == '\u2029' {
			b.WriteString(`\u2029`)
			continue
		}
		if r == '\ufffd' && (i+3 > len(s) || s[i] != 0xef || s[i+1] != 0xbf || s[i+2] != 0xbd) {
			b.WriteString(`\ufffd`)
			continue
		}
		b.WriteRune(r)
	}
	b.WriteByte('"')
	return b.String()
}

func (c *pkgContext) registerJSONAppendStringHelper() {
	c.helpers.add(helperJSONAppendStr, `func __llgo_spec_json_append_string(buf []byte, s string) []byte {
	const hex = "0123456789abcdef"
	buf = append(buf, '"')
	start := 0
	for i, r := range s {
		if r < 0x80 {
			c := byte(r)
			if c >= 0x20 && c != '"' && c != '\\' && c != '<' && c != '>' && c != '&' {
				continue
			}
			if start < i {
				buf = append(buf, s[start:i]...)
			}
			switch c {
			case '"':
				buf = append(buf, '\\', '"')
			case '\\':
				buf = append(buf, '\\', '\\')
			case '\b':
				buf = append(buf, '\\', 'b')
			case '\f':
				buf = append(buf, '\\', 'f')
			case '\n':
				buf = append(buf, '\\', 'n')
			case '\r':
				buf = append(buf, '\\', 'r')
			case '\t':
				buf = append(buf, '\\', 't')
			default:
				buf = append(buf, '\\', 'u', '0', '0', hex[c>>4], hex[c&0xf])
			}
			start = i + 1
			continue
		}
		if r == '\u2028' || r == '\u2029' {
			if start < i {
				buf = append(buf, s[start:i]...)
			}
			if r == '\u2028' {
				buf = append(buf, '\\', 'u', '2', '0', '2', '8')
			} else {
				buf = append(buf, '\\', 'u', '2', '0', '2', '9')
			}
			start = i + 3
			continue
		}
		if r == '\ufffd' && (i+3 > len(s) || s[i] != 0xef || s[i+1] != 0xbf || s[i+2] != 0xbd) {
			if start < i {
				buf = append(buf, s[start:i]...)
			}
			buf = append(buf, '\\', 'u', 'f', 'f', 'f', 'd')
			start = i + 1
		}
	}
	if start < len(s) {
		buf = append(buf, s[start:]...)
	}
	return append(buf, '"')
}
`, unknownExprType())
}

func (c *pkgContext) registerJSONAppendIntHelper() {
	c.helpers.add(helperJSONAppendInt, `func __llgo_spec_json_append_int(buf []byte, v int64) []byte {
	if v == 0 {
		return append(buf, '0')
	}
	u := uint64(v)
	if v < 0 {
		buf = append(buf, '-')
		u = ^u + 1
	}
	var tmp [20]byte
	i := len(tmp)
	for u > 0 {
		i--
		tmp[i] = byte('0' + u%10)
		u /= 10
	}
	return append(buf, tmp[i:]...)
}
`, unknownExprType())
}

func (c *pkgContext) registerJSONAppendUintHelper() {
	c.helpers.add(helperJSONAppendUint, `func __llgo_spec_json_append_uint(buf []byte, u uint64) []byte {
	if u == 0 {
		return append(buf, '0')
	}
	var tmp [20]byte
	i := len(tmp)
	for u > 0 {
		i--
		tmp[i] = byte('0' + u%10)
		u /= 10
	}
	return append(buf, tmp[i:]...)
}
`, unknownExprType())
}

func (c *pkgContext) registerJSONAppendBoolHelper() {
	c.helpers.add(helperJSONAppendBool, `func __llgo_spec_json_append_bool(buf []byte, v bool) []byte {
	if v {
		return append(buf, "true"...)
	}
	return append(buf, "false"...)
}
`, unknownExprType())
}
