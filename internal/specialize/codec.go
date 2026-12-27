package specialize

import (
	"fmt"
	"go/ast"
	"reflect"
	"slices"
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
		walkWithScope(f, fi, c.schema.pkgDecls, func(sel *ast.SelectorExpr, sc *scope) {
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

// --- Fixed-Schema encoding/json Schema Analysis ---

// JSONPrimitiveKind classifies a field or slice element type supported by
// JSON specialization.
type JSONPrimitiveKind uint8

const (
	JSONPrimString JSONPrimitiveKind = iota + 1
	JSONPrimInt
	JSONPrimUint
	JSONPrimBool
	JSONPrimFloat
	JSONPrimSlice
	JSONPrimStruct
)

// JSONTypeSpec describes a supported JSON field or slice element type recursively.
type JSONTypeSpec struct {
	Kind       JSONPrimitiveKind
	Prim       primKind
	GoType     string
	Elem       *JSONTypeSpec
	StructName string
}

// JSONFieldSpec describes one exported field of an eligible JSON struct.
type JSONFieldSpec struct {
	GoName    string
	JSONName  string
	Kind      JSONPrimitiveKind
	Type      JSONTypeSpec
	OmitEmpty bool
}

// JSONStructSpec describes a struct eligible for zero-reflection JSON
// Marshal and Unmarshal specialization.
type JSONStructSpec struct {
	Name   string
	Fields []JSONFieldSpec
}

var jsonForbiddenMethods = map[string]bool{
	"MarshalJSON":       true,
	"UnmarshalJSON":     true,
	"MarshalText":       true,
	"UnmarshalText":     true,
	"AppendText":        true,
	"MarshalJSONTo":     true,
	"UnmarshalJSONFrom": true,
}

type jsonSchemaEnv struct {
	pkgDecls      map[string]bool
	structTypes   map[string]*ast.StructType
	structDupes   map[string]bool
	structMethods map[string]map[string]bool
	specs         map[string]*JSONStructSpec
	checked       map[string]bool
}

func newJSONSchemaEnv() jsonSchemaEnv {
	return jsonSchemaEnv{
		pkgDecls:      make(map[string]bool),
		structTypes:   make(map[string]*ast.StructType),
		structDupes:   make(map[string]bool),
		structMethods: make(map[string]map[string]bool),
		specs:         make(map[string]*JSONStructSpec),
		checked:       make(map[string]bool),
	}
}

func (e *jsonSchemaEnv) indexDecls(
	files []*ast.File,
	funcDecls map[string]*ast.FuncType,
	funcDupes map[string]bool,
) {
	for _, f := range files {
		if f == nil {
			continue
		}
		for _, decl := range f.Decls {
			switch d := decl.(type) {
			case *ast.FuncDecl:
				if d.Recv == nil {
					if d.Name != nil && d.Name.Name != "_" && d.Name.Name != "init" {
						e.pkgDecls[d.Name.Name] = true
						if funcDecls != nil {
							if d.Type != nil && (d.Type.TypeParams == nil || len(d.Type.TypeParams.List) == 0) {
								if _, exists := funcDecls[d.Name.Name]; exists {
									funcDupes[d.Name.Name] = true
								} else {
									funcDecls[d.Name.Name] = d.Type
								}
							} else {
								funcDupes[d.Name.Name] = true
							}
						}
					}
					continue
				}
				if recvName := receiverBaseTypeName(d.Recv); recvName != "" && d.Name != nil {
					if e.structMethods[recvName] == nil {
						e.structMethods[recvName] = make(map[string]bool)
					}
					e.structMethods[recvName][d.Name.Name] = true
				}
			case *ast.GenDecl:
				for _, spec := range d.Specs {
					switch s := spec.(type) {
					case *ast.TypeSpec:
						if s.Name == nil || s.Name.Name == "_" {
							continue
						}
						e.pkgDecls[s.Name.Name] = true
						if st, ok := s.Type.(*ast.StructType); ok && !s.Assign.IsValid() &&
							(s.TypeParams == nil || len(s.TypeParams.List) == 0) {
							if _, exists := e.structTypes[s.Name.Name]; exists {
								e.structDupes[s.Name.Name] = true
							} else {
								e.structTypes[s.Name.Name] = st
							}
						} else {
							e.structDupes[s.Name.Name] = true
						}
					case *ast.ValueSpec:
						for _, n := range s.Names {
							if n != nil && n.Name != "_" {
								e.pkgDecls[n.Name] = true
							}
						}
					}
				}
			}
		}
	}
}

// CanSpecializeJSONStruct reports whether structName declared in files is
// eligible for zero-reflection JSON Marshal/Unmarshal specialization.
// Eligible structs contain exported fields of primitive types (string, bool,
// int*, uint*, float32, float64), non-byte slices of eligible types, or
// non-recursive package-local eligible structs, without custom JSON/Text
// marshaler/unmarshaler methods, embedded fields, pointers, maps, interfaces,
// unsupported tag options, or shadowed predeclared type names.
func CanSpecializeJSONStruct(files []*ast.File, structName string) (*JSONStructSpec, bool) {
	if structName == "" || len(files) == 0 {
		return nil, false
	}

	env := newJSONSchemaEnv()
	env.indexDecls(files, nil, nil)
	return env.analyzeStruct(structName, make(map[string]bool))
}

func (e *jsonSchemaEnv) analyzeStruct(structName string, visiting map[string]bool) (*JSONStructSpec, bool) {
	if structName == "" || strings.HasPrefix(structName, "__") {
		return nil, false
	}
	if visiting[structName] {
		// Recursive or mutually recursive struct types are rejected conservatively.
		return nil, false
	}
	if e.checked[structName] {
		sp := e.specs[structName]
		return sp, sp != nil
	}
	if e.structDupes[structName] {
		e.checked[structName] = true
		return nil, false
	}
	st, ok := e.structTypes[structName]
	if !ok || st == nil {
		e.checked[structName] = true
		return nil, false
	}
	if methods := e.structMethods[structName]; methods != nil {
		for m := range methods {
			if jsonForbiddenMethods[m] {
				e.checked[structName] = true
				return nil, false
			}
		}
	}

	visiting[structName] = true
	spec, ok := e.analyzeStructFields(structName, st, visiting)
	delete(visiting, structName)

	e.checked[structName] = true
	if !ok {
		return nil, false
	}
	e.specs[structName] = spec
	return spec, true
}

func (e *jsonSchemaEnv) analyzeStructFields(
	structName string,
	st *ast.StructType,
	visiting map[string]bool,
) (*JSONStructSpec, bool) {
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
			omitEmpty := false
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
					switch opt {
					case "":
					case "omitempty":
						omitEmpty = true
					default:
						// Conservatively reject string, omitzero, or unknown options.
						return nil, false
					}
				}
			}

			ft, ok := e.classifyFieldType(field.Type, visiting)
			if !ok {
				return nil, false
			}
			if seenJSONNames[jsonName] {
				return nil, false
			}
			seenJSONNames[jsonName] = true
			spec.Fields = append(spec.Fields, JSONFieldSpec{
				GoName:    name.Name,
				JSONName:  jsonName,
				Kind:      ft.Kind,
				Type:      ft,
				OmitEmpty: omitEmpty,
			})
		}
	}

	return spec, true
}

func (e *jsonSchemaEnv) classifyFieldType(expr ast.Expr, visiting map[string]bool) (JSONTypeSpec, bool) {
	switch t := unwrapParens(expr).(type) {
	case *ast.ArrayType:
		// Reject fixed-size arrays; accept slices of eligible non-byte elements.
		if t.Len != nil {
			return JSONTypeSpec{}, false
		}
		elem, ok := e.classifyFieldType(t.Elt, visiting)
		if !ok {
			return JSONTypeSpec{}, false
		}
		// Conservatively reject []byte / []uint8 because encoding/json base64-encodes them.
		if elem.Kind == JSONPrimUint && elem.Prim == primUint8 {
			return JSONTypeSpec{}, false
		}
		elemCopy := elem
		return JSONTypeSpec{
			Kind:   JSONPrimSlice,
			GoType: "[]" + elem.GoType,
			Elem:   &elemCopy,
		}, true
	case *ast.Ident:
		if pk := lookupPredeclaredPrim(t.Name); pk != primUnknown {
			goType := pk.goTypeName()
			if e.pkgDecls[t.Name] || e.pkgDecls[goType] {
				return JSONTypeSpec{}, false
			}
			switch {
			case pk == primString:
				return JSONTypeSpec{Kind: JSONPrimString, Prim: pk, GoType: goType}, true
			case pk == primBool:
				return JSONTypeSpec{Kind: JSONPrimBool, Prim: pk, GoType: goType}, true
			case pk.isSignedInt() && pk != primUntypedInt:
				return JSONTypeSpec{Kind: JSONPrimInt, Prim: pk, GoType: goType}, true
			case pk.isUnsignedInt():
				return JSONTypeSpec{Kind: JSONPrimUint, Prim: pk, GoType: goType}, true
			case pk.isFloat():
				return JSONTypeSpec{Kind: JSONPrimFloat, Prim: pk, GoType: goType}, true
			default:
				return JSONTypeSpec{}, false
			}
		}
		if _, ok := e.analyzeStruct(t.Name, visiting); ok {
			return JSONTypeSpec{
				Kind:       JSONPrimStruct,
				GoType:     t.Name,
				StructName: t.Name,
			}, true
		}
		return JSONTypeSpec{}, false
	default:
		return JSONTypeSpec{}, false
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
	return c.schema.analyzeStruct(structName, make(map[string]bool))
}

type jsonStructCaps struct {
	hasStr         bool
	hasInt         bool
	hasUint        bool
	hasBool        bool
	hasFloat       bool
	hasSlice       bool
	hasASCIIAlpha  bool
	hasNonASCIIKey bool
	structs        []*JSONStructSpec
	structCanErr   map[string]bool
	goTypes        map[string]bool
}

func (c *pkgContext) collectJSONCaps(root *JSONStructSpec) jsonStructCaps {
	caps := jsonStructCaps{
		structCanErr: make(map[string]bool),
		goTypes:      make(map[string]bool),
	}
	seen := make(map[string]bool)

	var scanType func(t JSONTypeSpec) bool
	var scanStruct func(sp *JSONStructSpec) bool

	scanType = func(t JSONTypeSpec) bool {
		switch t.Kind {
		case JSONPrimString:
			caps.hasStr = true
			caps.goTypes["string"] = true
			return false
		case JSONPrimInt:
			caps.hasInt = true
			caps.goTypes[t.GoType] = true
			return false
		case JSONPrimUint:
			caps.hasUint = true
			caps.goTypes[t.GoType] = true
			return false
		case JSONPrimBool:
			caps.hasBool = true
			caps.goTypes["bool"] = true
			return false
		case JSONPrimFloat:
			caps.hasFloat = true
			caps.goTypes[t.GoType] = true
			return true
		case JSONPrimSlice:
			caps.hasSlice = true
			if t.Elem != nil {
				return scanType(*t.Elem)
			}
			return false
		case JSONPrimStruct:
			if sub, ok := c.jsonStructSpec(t.StructName); ok {
				return scanStruct(sub)
			}
			return false
		default:
			return false
		}
	}

	scanStruct = func(sp *JSONStructSpec) bool {
		if sp == nil {
			return false
		}
		if seen[sp.Name] {
			return caps.structCanErr[sp.Name]
		}
		seen[sp.Name] = true
		canErr := false
		for _, f := range sp.Fields {
			if hasASCIIAlpha(f.JSONName) {
				caps.hasASCIIAlpha = true
			}
			if !isASCIIString(f.JSONName) {
				caps.hasNonASCIIKey = true
			}
			if scanType(f.Type) {
				canErr = true
			}
		}
		caps.structCanErr[sp.Name] = canErr
		caps.structs = append(caps.structs, sp)
		return canErr
	}

	scanStruct(root)
	slices.SortFunc(caps.structs, func(a, b *JSONStructSpec) int {
		return strings.Compare(a.Name, b.Name)
	})
	return caps
}

func hasASCIIAlpha(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') {
			return true
		}
	}
	return false
}

func isASCIIString(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			return false
		}
	}
	return true
}

func (c *pkgContext) tryRewriteJSONCall(call *ast.CallExpr, sc *scope, fnName string) (ast.Expr, bool) {
	switch fnName {
	case "Marshal":
		return c.tryRewriteJSONMarshal(call, sc)
	case "Unmarshal":
		return c.tryRewriteJSONUnmarshal(call, sc)
	default:
		return nil, false
	}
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
