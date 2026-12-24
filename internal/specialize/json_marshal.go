package specialize

import (
	"fmt"
	"go/ast"
	"strconv"
	"strings"
)

const (
	helperJSONErrType     = "__llgo_spec_json_err"
	helperStrconvAlias    = "__llgo_spec_strconv"
	helperJSONAppendStr   = "__llgo_spec_json_append_string"
	helperJSONAppendInt   = "__llgo_spec_json_append_int"
	helperJSONAppendUint  = "__llgo_spec_json_append_uint"
	helperJSONAppendBool  = "__llgo_spec_json_append_bool"
	helperJSONAppendFloat = "__llgo_spec_json_append_float"
)

func jsonAppendStructHelperName(structName string) string {
	return "__llgo_spec_json_append_struct_" + structName
}

func (c *pkgContext) tryRewriteJSONMarshal(call *ast.CallExpr, sc *scope) (ast.Expr, bool) {
	if len(call.Args) != 1 || call.Ellipsis.IsValid() {
		return nil, false
	}
	argType := c.inferExprType(call.Args[0], sc)
	if argType.structName == "" || argType.isSlice {
		return nil, false
	}
	spec, ok := c.jsonStructSpec(argType.structName)
	if !ok {
		return nil, false
	}

	caps := c.collectJSONCaps(spec)
	if caps.hasFloat && !c.strconvAvailable {
		return nil, false
	}

	helperName := "__llgo_spec_json_marshal_" + spec.Name
	if argType.isPtr {
		helperName = "__llgo_spec_json_marshal_ptr_" + spec.Name
	}

	if sc.isShadowed(helperName) || c.pkgBuiltinShadowed("make", "append", "byte", "error", "nil", helperName) {
		return nil, false
	}
	if caps.hasStr && c.pkgBuiltinShadowed("string", "len", helperJSONAppendStr) {
		return nil, false
	}
	if caps.hasInt && c.pkgBuiltinShadowed("int64", "uint64", "len", helperJSONAppendInt) {
		return nil, false
	}
	if caps.hasUint && c.pkgBuiltinShadowed("uint64", "len", helperJSONAppendUint) {
		return nil, false
	}
	if caps.hasBool && c.pkgBuiltinShadowed("bool", helperJSONAppendBool) {
		return nil, false
	}
	if caps.hasSlice && c.pkgBuiltinShadowed("len") {
		return nil, false
	}
	if caps.hasFloat && c.pkgBuiltinShadowed(
		"float64", "float32", "int", "len", "string",
		helperJSONErrType, helperStrconvAlias, helperJSONAppendFloat,
	) {
		return nil, false
	}
	for _, st := range caps.structs {
		if c.pkgBuiltinShadowed(jsonAppendStructHelperName(st.Name)) {
			return nil, false
		}
	}

	// All safety checks passed; register required helpers.
	if caps.hasStr {
		c.registerJSONAppendStringHelper()
	}
	if caps.hasInt {
		c.registerJSONAppendIntHelper()
	}
	if caps.hasUint {
		c.registerJSONAppendUintHelper()
	}
	if caps.hasBool {
		c.registerJSONAppendBoolHelper()
	}
	if caps.hasFloat {
		c.registerJSONErrHelper()
		c.registerJSONAppendFloatHelper()
	}
	for _, st := range caps.structs {
		appendName := jsonAppendStructHelperName(st.Name)
		c.helpers.add(appendName, buildJSONAppendStructHelper(appendName, st, caps.structCanErr))
	}

	entrySrc := buildJSONMarshalEntryHelper(helperName, spec, argType.isPtr, caps.structCanErr[spec.Name])
	c.helpers.add(helperName, entrySrc, byteSliceExprType(), unknownExprType())
	return &ast.CallExpr{
		Fun:  ast.NewIdent(helperName),
		Args: call.Args,
	}, true
}

func estimateJSONBufCap(spec *JSONStructSpec) int {
	if len(spec.Fields) == 0 {
		return 2
	}
	est := 2
	hasComplex := false
	for _, f := range spec.Fields {
		est += len(escapeJSONString(f.JSONName)) + 2
		switch f.Kind {
		case JSONPrimString:
			est += 20
		case JSONPrimInt, JSONPrimUint:
			est += 10
		case JSONPrimFloat:
			est += 14
		case JSONPrimBool:
			est += 5
		case JSONPrimSlice:
			est += 48
			hasComplex = true
		case JSONPrimStruct:
			est += 40
			hasComplex = true
		}
	}
	if hasComplex && est < 128 {
		return 128
	}
	if est < 64 {
		return 64
	}
	if est > 512 {
		return 512
	}
	return est
}

func buildJSONMarshalEntryHelper(helperName string, spec *JSONStructSpec, isPtr, canErr bool) string {
	var b strings.Builder
	paramType := spec.Name
	argRef := "&__v"
	if isPtr {
		paramType = "*" + spec.Name
		argRef = "__v"
	}
	fmt.Fprintf(&b, "func %s(__v %s) ([]byte, error) {\n", helperName, paramType)
	if isPtr {
		b.WriteString("\tif __v == nil {\n\t\treturn []byte(\"null\"), nil\n\t}\n")
	}
	if len(spec.Fields) == 0 {
		b.WriteString("\treturn []byte(\"{}\"), nil\n}\n")
		return b.String()
	}
	fmt.Fprintf(&b, "\t__b := make([]byte, 0, %d)\n", estimateJSONBufCap(spec))
	appendName := jsonAppendStructHelperName(spec.Name)
	if canErr {
		fmt.Fprintf(&b, "\treturn %s(__b, %s)\n}\n", appendName, argRef)
	} else {
		fmt.Fprintf(&b, "\treturn %s(__b, %s), nil\n}\n", appendName, argRef)
	}
	return b.String()
}

func buildJSONAppendStructHelper(helperName string, spec *JSONStructSpec, structCanErr map[string]bool) string {
	canErr := structCanErr[spec.Name]
	var b strings.Builder
	if canErr {
		fmt.Fprintf(&b, "func %s(__b []byte, __v *%s) ([]byte, error) {\n", helperName, spec.Name)
	} else {
		fmt.Fprintf(&b, "func %s(__b []byte, __v *%s) []byte {\n", helperName, spec.Name)
	}
	if len(spec.Fields) == 0 {
		if canErr {
			b.WriteString("\treturn append(__b, \"{}\"...), nil\n}\n")
		} else {
			b.WriteString("\treturn append(__b, \"{}\"...)\n}\n")
		}
		return b.String()
	}
	if canErr {
		b.WriteString("\tvar __err error\n")
	}

	hasEffOmitEmpty := false
	for _, f := range spec.Fields {
		if f.OmitEmpty && f.Kind != JSONPrimStruct {
			hasEffOmitEmpty = true
			break
		}
	}

	if !hasEffOmitEmpty {
		for i, f := range spec.Fields {
			prefix := escapeJSONString(f.JSONName) + ":"
			if i == 0 {
				prefix = "{" + prefix
			} else {
				prefix = "," + prefix
			}
			fmt.Fprintf(&b, "\t__b = append(__b, %s...)\n", strconv.Quote(prefix))
			emitJSONMarshalValue(&b, "__v."+f.GoName, f.Type, "\t", 0, structCanErr)
		}
		if canErr {
			b.WriteString("\treturn append(__b, '}'), nil\n}\n")
		} else {
			b.WriteString("\treturn append(__b, '}')\n}\n")
		}
		return b.String()
	}

	b.WriteString("\t__b = append(__b, '{')\n")
	needWrote := len(spec.Fields) > 1
	if needWrote {
		b.WriteString("\t__wrote := false\n")
	}
	for i, f := range spec.Fields {
		valExpr := "__v." + f.GoName
		indent := "\t"
		useCond := f.OmitEmpty && f.Kind != JSONPrimStruct
		if useCond {
			fmt.Fprintf(&b, "\tif %s {\n", jsonNonEmptyCond(valExpr, f.Kind))
			indent = "\t\t"
		}
		if needWrote && i > 0 {
			fmt.Fprintf(&b, "%sif __wrote {\n%s\t__b = append(__b, ',')\n%s}\n", indent, indent, indent)
		}
		prefix := escapeJSONString(f.JSONName) + ":"
		fmt.Fprintf(&b, "%s__b = append(__b, %s...)\n", indent, strconv.Quote(prefix))
		emitJSONMarshalValue(&b, valExpr, f.Type, indent, 0, structCanErr)
		if needWrote && i < len(spec.Fields)-1 {
			fmt.Fprintf(&b, "%s__wrote = true\n", indent)
		}
		if useCond {
			b.WriteString("\t}\n")
		}
	}
	if canErr {
		b.WriteString("\treturn append(__b, '}'), nil\n}\n")
	} else {
		b.WriteString("\treturn append(__b, '}')\n}\n")
	}
	return b.String()
}

func jsonNonEmptyCond(valExpr string, kind JSONPrimitiveKind) string {
	switch kind {
	case JSONPrimString:
		return valExpr + ` != ""`
	case JSONPrimBool:
		return valExpr
	case JSONPrimInt, JSONPrimUint, JSONPrimFloat:
		return valExpr + " != 0"
	case JSONPrimSlice:
		return "len(" + valExpr + ") != 0"
	default:
		return "true"
	}
}

func emitJSONMarshalValue(
	b *strings.Builder,
	valExpr string,
	typ JSONTypeSpec,
	indent string,
	depth int,
	structCanErr map[string]bool,
) {
	switch typ.Kind {
	case JSONPrimString:
		fmt.Fprintf(b, "%s__b = %s(__b, %s)\n", indent, helperJSONAppendStr, valExpr)
	case JSONPrimInt:
		fmt.Fprintf(b, "%s__b = %s(__b, int64(%s))\n", indent, helperJSONAppendInt, valExpr)
	case JSONPrimUint:
		fmt.Fprintf(b, "%s__b = %s(__b, uint64(%s))\n", indent, helperJSONAppendUint, valExpr)
	case JSONPrimBool:
		fmt.Fprintf(b, "%s__b = %s(__b, %s)\n", indent, helperJSONAppendBool, valExpr)
	case JSONPrimFloat:
		bits := 64
		if typ.Prim == primFloat32 {
			bits = 32
		}
		fmt.Fprintf(b, "%s__b, __err = %s(__b, float64(%s), %d)\n", indent, helperJSONAppendFloat, valExpr, bits)
		fmt.Fprintf(b, "%sif __err != nil {\n%s\treturn nil, __err\n%s}\n", indent, indent, indent)
	case JSONPrimStruct:
		appendName := jsonAppendStructHelperName(typ.StructName)
		if structCanErr[typ.StructName] {
			fmt.Fprintf(b, "%s__b, __err = %s(__b, &%s)\n", indent, appendName, valExpr)
			fmt.Fprintf(b, "%sif __err != nil {\n%s\treturn nil, __err\n%s}\n", indent, indent, indent)
		} else {
			fmt.Fprintf(b, "%s__b = %s(__b, &%s)\n", indent, appendName, valExpr)
		}
	case JSONPrimSlice:
		idxVar := fmt.Sprintf("__i%d", depth)
		fmt.Fprintf(b, "%sif %s == nil {\n%s\t__b = append(__b, \"null\"...)\n%s} else {\n", indent, valExpr, indent, indent)
		fmt.Fprintf(b, "%s\t__b = append(__b, '[')\n", indent)
		fmt.Fprintf(b, "%s\tfor %s := range %s {\n", indent, idxVar, valExpr)
		fmt.Fprintf(b, "%s\t\tif %s > 0 {\n%s\t\t\t__b = append(__b, ',')\n%s\t\t}\n", indent, idxVar, indent, indent)
		emitJSONMarshalValue(b, fmt.Sprintf("%s[%s]", valExpr, idxVar), *typ.Elem, indent+"\t\t", depth+1, structCanErr)
		fmt.Fprintf(b, "%s\t}\n", indent)
		fmt.Fprintf(b, "%s\t__b = append(__b, ']')\n", indent)
		fmt.Fprintf(b, "%s}\n", indent)
	}
}

func (c *pkgContext) registerJSONErrHelper() {
	c.helpers.add(helperJSONErrType, `type __llgo_spec_json_err string

func (e __llgo_spec_json_err) Error() string {
	return string(e)
}
`)
}

func (c *pkgContext) registerJSONAppendStringHelper() {
	c.helpers.add(helperJSONAppendStr, `func __llgo_spec_json_append_string(buf []byte, s string) []byte {
	const hex = "0123456789abcdef"
	buf = append(buf, '"')
	i := 0
	for i < len(s) {
		c := s[i]
		if c < 0x20 || c >= 0x80 || c == '"' || c == '\\' || c == '<' || c == '>' || c == '&' {
			break
		}
		i++
	}
	if i == len(s) {
		buf = append(buf, s...)
		return append(buf, '"')
	}
	if i > 0 {
		buf = append(buf, s[:i]...)
	}
	start := i
	for off, r := range s[i:] {
		pos := i + off
		if r < 0x80 {
			c := byte(r)
			if c >= 0x20 && c != '"' && c != '\\' && c != '<' && c != '>' && c != '&' {
				continue
			}
			if start < pos {
				buf = append(buf, s[start:pos]...)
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
			start = pos + 1
			continue
		}
		if r == '\u2028' || r == '\u2029' {
			if start < pos {
				buf = append(buf, s[start:pos]...)
			}
			if r == '\u2028' {
				buf = append(buf, '\\', 'u', '2', '0', '2', '8')
			} else {
				buf = append(buf, '\\', 'u', '2', '0', '2', '9')
			}
			start = pos + 3
			continue
		}
		if r == '\ufffd' && (pos+3 > len(s) || s[pos] != 0xef || s[pos+1] != 0xbf || s[pos+2] != 0xbd) {
			if start < pos {
				buf = append(buf, s[start:pos]...)
			}
			buf = append(buf, '\\', 'u', 'f', 'f', 'f', 'd')
			start = pos + 1
		}
	}
	if start < len(s) {
		buf = append(buf, s[start:]...)
	}
	return append(buf, '"')
}
`)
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
`)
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
`)
}

func (c *pkgContext) registerJSONAppendBoolHelper() {
	c.helpers.add(helperJSONAppendBool, `func __llgo_spec_json_append_bool(buf []byte, v bool) []byte {
	if v {
		return append(buf, "true"...)
	}
	return append(buf, "false"...)
}
`)
}

func (c *pkgContext) registerJSONAppendFloatHelper() {
	c.helpers.addImport(helperStrconvAlias, pkgPathStrconv)
	c.helpers.add(helperJSONAppendFloat, `func __llgo_spec_json_append_float(buf []byte, f float64, bits int) ([]byte, error) {
	if f != f || f-f != 0 {
		return nil, __llgo_spec_json_err("json: unsupported float value")
	}
	abs := f
	if abs < 0 {
		abs = -abs
	}
	fmtCh := byte('f')
	if abs != 0 {
		if bits == 64 && (abs < 1e-6 || abs >= 1e21) || bits == 32 && (float32(abs) < 1e-6 || float32(abs) >= 1e21) {
			fmtCh = 'e'
		}
	}
	buf = __llgo_spec_strconv.AppendFloat(buf, f, fmtCh, -1, bits)
	if fmtCh == 'e' {
		n := len(buf)
		if n >= 4 && buf[n-4] == 'e' && buf[n-3] == '-' && buf[n-2] == '0' {
			buf[n-2] = buf[n-1]
			buf = buf[:n-1]
		}
	}
	return buf, nil
}
`)
}
