package specialize

import (
	"fmt"
	"go/ast"
	"strconv"
	"strings"
)

const (
	helperJSONSkipWS     = "__llgo_spec_json_skip_ws"
	helperJSONHex4       = "__llgo_spec_json_hex4"
	helperJSONAppendRune = "__llgo_spec_json_append_rune"
	helperJSONParseStrB  = "__llgo_spec_json_parse_string_bytes"
	helperJSONSkipStr    = "__llgo_spec_json_skip_string"
	helperJSONScanNum    = "__llgo_spec_json_scan_number"
	helperJSONSkipVal    = "__llgo_spec_json_skip_value"
	helperJSONEqFold     = "__llgo_spec_json_eq_fold"
	helperJSONParseStr   = "__llgo_spec_json_parse_string"
	helperJSONParseBool  = "__llgo_spec_json_parse_bool"
	helperJSONParseInt   = "__llgo_spec_json_parse_int"
	helperJSONParseUint  = "__llgo_spec_json_parse_uint"
	helperJSONParseFloat = "__llgo_spec_json_parse_float"
)

func jsonDecodeStructHelperName(structName string) string {
	return "__llgo_spec_json_decode_struct_" + structName
}

func (c *pkgContext) tryRewriteJSONUnmarshal(call *ast.CallExpr, sc *scope) (ast.Expr, bool) {
	if len(call.Args) != 2 || call.Ellipsis.IsValid() {
		return nil, false
	}

	// Arg 0 must be provably []byte (or unshadowed untyped nil).
	arg0Type := c.inferExprType(call.Args[0], sc)
	arg0OK := arg0Type.isByteSlice
	if !arg0OK {
		if id, ok := call.Args[0].(*ast.Ident); ok && id.Name == "nil" && !sc.isShadowed("nil") {
			arg0OK = true
		}
	}
	if !arg0OK {
		return nil, false
	}

	// Arg 1 must be a pointer to an eligible package-local struct (*T).
	arg1Type := c.inferExprType(call.Args[1], sc)
	if arg1Type.structName == "" || !arg1Type.isPtr {
		return nil, false
	}
	spec, ok := c.jsonStructSpec(arg1Type.structName)
	if !ok {
		return nil, false
	}

	caps := c.collectJSONCaps(spec)
	if caps.hasFloat && !c.strconvAvailable {
		return nil, false
	}
	// Conservatively fall back when JSON tag names contain non-ASCII runes
	// (encoding/json uses Unicode case folding for struct field matching).
	if caps.hasNonASCIIKey {
		return nil, false
	}

	helperName := "__llgo_spec_json_unmarshal_" + spec.Name
	if sc.isShadowed(helperName) || c.pkgBuiltinShadowed(
		"byte", "int", "int32", "string", "bool", "error", "nil", "true", "false",
		"len", "make", "append",
		helperName, helperJSONErrType, helperJSONSkipWS, helperJSONHex4,
		helperJSONAppendRune, helperJSONParseStrB, helperJSONSkipStr,
		helperJSONScanNum, helperJSONSkipVal,
	) {
		return nil, false
	}
	for gt := range caps.goTypes {
		if c.pkgBuiltinShadowed(gt) {
			return nil, false
		}
	}
	if caps.hasASCIIAlpha && c.pkgBuiltinShadowed(helperJSONEqFold) {
		return nil, false
	}
	if caps.hasStr && c.pkgBuiltinShadowed(helperJSONParseStr) {
		return nil, false
	}
	if caps.hasBool && c.pkgBuiltinShadowed(helperJSONParseBool) {
		return nil, false
	}
	if caps.hasInt && c.pkgBuiltinShadowed("int64", "uint64", "uint", helperJSONParseInt) {
		return nil, false
	}
	if caps.hasUint && c.pkgBuiltinShadowed("uint64", "uint", "uintptr", helperJSONParseUint) {
		return nil, false
	}
	if caps.hasFloat && c.pkgBuiltinShadowed("float64", "float32", helperStrconvAlias, helperJSONParseFloat) {
		return nil, false
	}
	for _, st := range caps.structs {
		if c.pkgBuiltinShadowed(jsonDecodeStructHelperName(st.Name)) {
			return nil, false
		}
	}

	// All safety checks passed; register runtime and struct decode helpers.
	c.registerJSONErrHelper()
	c.registerJSONUnmarshalCoreHelpers()
	if caps.hasASCIIAlpha {
		c.registerJSONEqFoldHelper()
	}
	if caps.hasStr {
		c.registerJSONParseStringHelper()
	}
	if caps.hasBool {
		c.registerJSONParseBoolHelper()
	}
	if caps.hasInt {
		c.registerJSONParseIntHelper()
	}
	if caps.hasUint {
		c.registerJSONParseUintHelper()
	}
	if caps.hasFloat {
		c.registerJSONParseFloatHelper()
	}
	for _, st := range caps.structs {
		decName := jsonDecodeStructHelperName(st.Name)
		c.helpers.add(decName, buildJSONDecodeStructHelper(decName, st))
	}

	c.helpers.add(helperName, buildJSONUnmarshalEntryHelper(helperName, spec), unknownExprType())
	return &ast.CallExpr{
		Fun:  ast.NewIdent(helperName),
		Args: call.Args,
	}, true
}

func buildJSONUnmarshalEntryHelper(helperName string, spec *JSONStructSpec) string {
	decName := jsonDecodeStructHelperName(spec.Name)
	return fmt.Sprintf(`func %s(__data []byte, __dst *%s) error {
	if __dst == nil {
		return %s("json: Unmarshal(nil)")
	}
	__pos, __err := %s(__data, 0, __dst)
	if __err != nil {
		return __err
	}
	__pos = %s(__data, __pos)
	if __pos != len(__data) {
		return %s("json: trailing data after top-level value")
	}
	return nil
}
`, helperName, spec.Name, helperJSONErrType, decName, helperJSONSkipWS, helperJSONErrType)
}

func buildJSONDecodeStructHelper(helperName string, spec *JSONStructSpec) string {
	var b strings.Builder
	fmt.Fprintf(&b, `func %s(__data []byte, __pos int, __dst *%s) (int, error) {
	__pos = %s(__data, __pos)
	if __pos >= len(__data) {
		return __pos, %s("json: unexpected EOF")
	}
	if __data[__pos] == 'n' {
		if __pos+4 <= len(__data) && __data[__pos+1] == 'u' && __data[__pos+2] == 'l' && __data[__pos+3] == 'l' {
			return __pos + 4, nil
		}
		return __pos, %s("json: invalid literal")
	}
	if __data[__pos] != '{' {
		return __pos, %s("json: expected object")
	}
	__pos++
	__pos = %s(__data, __pos)
	if __pos < len(__data) && __data[__pos] == '}' {
		return __pos + 1, nil
	}
	for {
		__pos = %s(__data, __pos)
`, helperName, spec.Name, helperJSONSkipWS, helperJSONErrType, helperJSONErrType, helperJSONErrType, helperJSONSkipWS, helperJSONSkipWS)

	if len(spec.Fields) == 0 {
		fmt.Fprintf(&b, `		var __err error
		__pos, __err = %s(__data, __pos)
		if __err != nil {
			return __pos, __err
		}
		__pos = %s(__data, __pos)
		if __pos >= len(__data) || __data[__pos] != ':' {
			return __pos, %s("json: expected ':'")
		}
		__pos++
		__pos, __err = %s(__data, __pos, 0)
		if __err != nil {
			return __pos, __err
		}
`, helperJSONSkipStr, helperJSONSkipWS, helperJSONErrType, helperJSONSkipVal)
	} else {
		fmt.Fprintf(&b, `		__key, __next, __err := %s(__data, __pos)
		if __err != nil {
			return __next, __err
		}
		__pos = %s(__data, __next)
		if __pos >= len(__data) || __data[__pos] != ':' {
			return __pos, %s("json: expected ':'")
		}
		__pos++
		__fidx := -1
		switch string(__key) {
`, helperJSONParseStrB, helperJSONSkipWS, helperJSONErrType)

		for i, f := range spec.Fields {
			fmt.Fprintf(&b, "\t\tcase %s:\n\t\t\t__fidx = %d\n", strconv.Quote(f.JSONName), i)
		}

		// Case-insensitive fallback (first-field precedence, matching encoding/json).
		seenFold := make(map[string]bool)
		var foldIndices []int
		for i, f := range spec.Fields {
			if !hasASCIIAlpha(f.JSONName) {
				continue
			}
			low := strings.ToLower(f.JSONName)
			if seenFold[low] {
				continue
			}
			seenFold[low] = true
			foldIndices = append(foldIndices, i)
		}
		if len(foldIndices) > 0 {
			b.WriteString("\t\tdefault:\n\t\t\tswitch {\n")
			for _, idx := range foldIndices {
				fmt.Fprintf(&b, "\t\t\tcase %s(__key, %s):\n\t\t\t\t__fidx = %d\n",
					helperJSONEqFold, strconv.Quote(spec.Fields[idx].JSONName), idx)
			}
			b.WriteString("\t\t\t}\n")
		}
		b.WriteString("\t\t}\n")

		b.WriteString("\t\tswitch __fidx {\n")
		for i, f := range spec.Fields {
			fmt.Fprintf(&b, "\t\tcase %d:\n", i)
			emitJSONDecodeValue(&b, "__dst."+f.GoName, f.Type, "\t\t\t", 0)
		}
		fmt.Fprintf(&b, "\t\tdefault:\n\t\t\t__pos, __err = %s(__data, __pos, 0)\n\t\t\tif __err != nil {\n\t\t\t\treturn __pos, __err\n\t\t\t}\n\t\t}\n",
			helperJSONSkipVal)
	}

	fmt.Fprintf(&b, `		__pos = %s(__data, __pos)
		if __pos >= len(__data) {
			return __pos, %s("json: unexpected EOF in object")
		}
		if __data[__pos] == ',' {
			__pos++
			continue
		}
		if __data[__pos] == '}' {
			return __pos + 1, nil
		}
		return __pos, %s("json: expected ',' or '}'")
	}
}
`, helperJSONSkipWS, helperJSONErrType, helperJSONErrType)
	return b.String()
}

func emitJSONDecodeValue(b *strings.Builder, targetExpr string, typ JSONTypeSpec, indent string, depth int) {
	switch typ.Kind {
	case JSONPrimString:
		fmt.Fprintf(b, "%s__pos, __err = %s(__data, __pos, &%s)\n", indent, helperJSONParseStr, targetExpr)
		fmt.Fprintf(b, "%sif __err != nil {\n%s\treturn __pos, __err\n%s}\n", indent, indent, indent)
	case JSONPrimBool:
		fmt.Fprintf(b, "%s__pos, __err = %s(__data, __pos, &%s)\n", indent, helperJSONParseBool, targetExpr)
		fmt.Fprintf(b, "%sif __err != nil {\n%s\treturn __pos, __err\n%s}\n", indent, indent, indent)
	case JSONPrimInt:
		minExpr, maxExpr := jsonSignedBounds(typ.Prim)
		fmt.Fprintf(b, "%s__iv, __ok, __next, __err := %s(__data, __pos, %s, %s)\n",
			indent, helperJSONParseInt, minExpr, maxExpr)
		fmt.Fprintf(b, "%sif __err != nil {\n%s\treturn __next, __err\n%s}\n", indent, indent, indent)
		fmt.Fprintf(b, "%sif __ok {\n%s\t%s = %s(__iv)\n%s}\n", indent, indent, targetExpr, typ.GoType, indent)
		fmt.Fprintf(b, "%s__pos = __next\n", indent)
	case JSONPrimUint:
		maxExpr := jsonUnsignedMax(typ.Prim)
		fmt.Fprintf(b, "%s__uv, __ok, __next, __err := %s(__data, __pos, %s)\n",
			indent, helperJSONParseUint, maxExpr)
		fmt.Fprintf(b, "%sif __err != nil {\n%s\treturn __next, __err\n%s}\n", indent, indent, indent)
		fmt.Fprintf(b, "%sif __ok {\n%s\t%s = %s(__uv)\n%s}\n", indent, indent, targetExpr, typ.GoType, indent)
		fmt.Fprintf(b, "%s__pos = __next\n", indent)
	case JSONPrimFloat:
		bits := 64
		if typ.Prim == primFloat32 {
			bits = 32
		}
		fmt.Fprintf(b, "%s__fv, __ok, __next, __err := %s(__data, __pos, %d)\n",
			indent, helperJSONParseFloat, bits)
		fmt.Fprintf(b, "%sif __err != nil {\n%s\treturn __next, __err\n%s}\n", indent, indent, indent)
		fmt.Fprintf(b, "%sif __ok {\n%s\t%s = %s(__fv)\n%s}\n", indent, indent, targetExpr, typ.GoType, indent)
		fmt.Fprintf(b, "%s__pos = __next\n", indent)
	case JSONPrimStruct:
		decName := jsonDecodeStructHelperName(typ.StructName)
		fmt.Fprintf(b, "%s__pos, __err = %s(__data, __pos, &%s)\n", indent, decName, targetExpr)
		fmt.Fprintf(b, "%sif __err != nil {\n%s\treturn __pos, __err\n%s}\n", indent, indent, indent)
	case JSONPrimSlice:
		slVar := fmt.Sprintf("__sl%d", depth)
		elVar := fmt.Sprintf("__el%d", depth)
		elemGo := typ.Elem.GoType
		fmt.Fprintf(b, "%s__pos = %s(__data, __pos)\n", indent, helperJSONSkipWS)
		fmt.Fprintf(b, "%sif __pos >= len(__data) {\n%s\treturn __pos, %s(\"json: unexpected EOF\")\n%s}\n",
			indent, indent, helperJSONErrType, indent)
		fmt.Fprintf(b, "%sif __data[__pos] == 'n' {\n", indent)
		fmt.Fprintf(b, "%s\tif __pos+4 <= len(__data) && __data[__pos+1] == 'u' && __data[__pos+2] == 'l' && __data[__pos+3] == 'l' {\n", indent)
		fmt.Fprintf(b, "%s\t\t%s = nil\n%s\t\t__pos += 4\n", indent, targetExpr, indent)
		fmt.Fprintf(b, "%s\t} else {\n%s\t\treturn __pos, %s(\"json: invalid literal\")\n%s\t}\n", indent, indent, helperJSONErrType, indent)
		fmt.Fprintf(b, "%s} else if __data[__pos] == '[' {\n", indent)
		fmt.Fprintf(b, "%s\t__pos++\n%s\t__pos = %s(__data, __pos)\n", indent, indent, helperJSONSkipWS)
		fmt.Fprintf(b, "%s\tif __pos < len(__data) && __data[__pos] == ']' {\n", indent)
		fmt.Fprintf(b, "%s\t\t%s = make(%s, 0)\n%s\t\t__pos++\n", indent, targetExpr, typ.GoType, indent)
		fmt.Fprintf(b, "%s\t} else {\n", indent)
		fmt.Fprintf(b, "%s\t\t%s := make(%s, 0, 4)\n", indent, slVar, typ.GoType)
		fmt.Fprintf(b, "%s\t\tfor {\n", indent)
		fmt.Fprintf(b, "%s\t\t\tvar %s %s\n", indent, elVar, elemGo)
		emitJSONDecodeValue(b, elVar, *typ.Elem, indent+"\t\t\t", depth+1)
		fmt.Fprintf(b, "%s\t\t\t%s = append(%s, %s)\n", indent, slVar, slVar, elVar)
		fmt.Fprintf(b, "%s\t\t\t__pos = %s(__data, __pos)\n", indent, helperJSONSkipWS)
		fmt.Fprintf(b, "%s\t\t\tif __pos >= len(__data) {\n%s\t\t\t\treturn __pos, %s(\"json: unexpected EOF in array\")\n%s\t\t\t}\n",
			indent, indent, helperJSONErrType, indent)
		fmt.Fprintf(b, "%s\t\t\tif __data[__pos] == ',' {\n%s\t\t\t\t__pos++\n%s\t\t\t\tcontinue\n%s\t\t\t}\n", indent, indent, indent, indent)
		fmt.Fprintf(b, "%s\t\t\tif __data[__pos] == ']' {\n%s\t\t\t\t__pos++\n%s\t\t\t\tbreak\n%s\t\t\t}\n", indent, indent, indent, indent)
		fmt.Fprintf(b, "%s\t\t\treturn __pos, %s(\"json: expected ',' or ']'\")\n", indent, helperJSONErrType)
		fmt.Fprintf(b, "%s\t\t}\n", indent)
		fmt.Fprintf(b, "%s\t\t%s = %s\n", indent, targetExpr, slVar)
		fmt.Fprintf(b, "%s\t}\n", indent)
		fmt.Fprintf(b, "%s} else {\n%s\treturn __pos, %s(\"json: expected array\")\n%s}\n", indent, indent, helperJSONErrType, indent)
	}
}

func jsonSignedBounds(pk primKind) (minExpr, maxExpr string) {
	switch pk {
	case primInt8:
		return "-128", "127"
	case primInt16:
		return "-32768", "32767"
	case primInt32:
		return "-2147483648", "2147483647"
	case primInt64:
		return "-1 << 63", "1<<63 - 1"
	default: // primInt: exact target word-size bounds without unsafe.
		return "^int64(^uint(0) >> 1)", "int64(^uint(0) >> 1)"
	}
}

func jsonUnsignedMax(pk primKind) string {
	switch pk {
	case primUint8:
		return "255"
	case primUint16:
		return "65535"
	case primUint32:
		return "4294967295"
	case primUint64:
		return "^uint64(0)"
	case primUintptr:
		return "uint64(^uintptr(0))"
	default: // primUint
		return "uint64(^uint(0))"
	}
}
