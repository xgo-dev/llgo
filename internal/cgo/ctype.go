package cgo

import (
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/xgo-dev/llgo/target"
)

// DataModel classifies C integer/pointer ABI widths for a target.
type DataModel uint8

const (
	DataModelLP64  DataModel = iota // 64-bit Unix/Linux/Darwin: int=32, long=64, ptr=64
	DataModelLLP64                  // 64-bit Windows: int=32, long=32, longlong=64, ptr=64
	DataModelILP32                  // 32-bit targets (386/arm/wasm32/riscv32): int=32, long=32, ptr=32
	DataModelLP32                   // 16-bit targets (AVR): int=16, long=32, ptr=16
)

func (m DataModel) String() string {
	switch m {
	case DataModelLP64:
		return "LP64"
	case DataModelLLP64:
		return "LLP64"
	case DataModelILP32:
		return "ILP32"
	case DataModelLP32:
		return "LP32"
	default:
		return "unknown"
	}
}

// DataModelForTarget derives the C ABI data model from a target specification.
func DataModelForTarget(spec *target.Spec) DataModel {
	if spec == nil {
		return DataModelLP64
	}
	switch spec.PtrSize() {
	case 2:
		return DataModelLP32
	case 4:
		return DataModelILP32
	default:
		if spec.IsWindows() {
			return DataModelLLP64
		}
		return DataModelLP64
	}
}

func isUnsignedCharTarget(spec *target.Spec) bool {
	if spec == nil || spec.IsDarwin() || spec.IsWindows() {
		return false
	}
	switch spec.GOARCH {
	case "arm64", "arm", "riscv64":
		return true
	}
	caps := spec.Caps()
	return caps.Has(target.CapAArch64) || caps.Has(target.CapThumb) || caps.Has(target.CapRISCV32)
}

var fixedPrimitiveGoTypes = map[string]string{
	"schar": "int8", "uchar": "uint8", "short": "int16", "ushort": "uint16",
	"longlong": "int64", "ulonglong": "uint64",
	"float": "float32", "complexfloat": "complex64",
	"bool": "bool", "_Bool": "bool", "void": "[0]byte",
	"int8_t": "int8", "uint8_t": "uint8",
	"int16_t": "int16", "uint16_t": "uint16",
	"int32_t": "int32", "uint32_t": "uint32",
	"int64_t": "int64", "uint64_t": "uint64",
}

// PrimitiveGoType resolves a CGo primitive name (`C.<name>`) to its target-accurate Go type.
func PrimitiveGoType(cName string, spec *target.Spec) (string, bool) {
	if g, ok := fixedPrimitiveGoTypes[cName]; ok {
		return g, true
	}
	dm := DataModelForTarget(spec)
	switch cName {
	case "char":
		if isUnsignedCharTarget(spec) {
			return "uint8", true
		}
		return "int8", true
	case "int":
		if dm == DataModelLP32 {
			return "int16", true
		}
		return "int32", true
	case "uint":
		if dm == DataModelLP32 {
			return "uint16", true
		}
		return "uint32", true
	case "long":
		if dm == DataModelLP64 {
			return "int64", true
		}
		return "int32", true
	case "ulong":
		if dm == DataModelLP64 {
			return "uint64", true
		}
		return "uint32", true
	case "double":
		if dm == DataModelLP32 {
			return "float32", true
		}
		return "float64", true
	case "complexdouble":
		if dm == DataModelLP32 {
			return "complex64", true
		}
		return "complex128", true
	case "uintptr_t":
		if dm == DataModelLP32 {
			return "uint16", true
		}
		return "uintptr", true
	case "size_t":
		if dm == DataModelLP32 {
			return "uint16", true
		}
		if dm == DataModelILP32 {
			return "uint32", true
		}
		return "uint64", true
	case "ssize_t", "ptrdiff_t", "intptr_t":
		if dm == DataModelLP32 {
			return "int16", true
		}
		if dm == DataModelILP32 {
			return "int32", true
		}
		return "int64", true
	case "off_t", "time_t":
		if dm == DataModelLP64 || dm == DataModelLLP64 {
			return "int64", true
		}
		return "int32", true
	case "wchar_t":
		if dm == DataModelLP32 {
			return "int16", true
		}
		if spec != nil && spec.IsWindows() {
			return "uint16", true
		}
		return "int32", true
	}
	return "", false
}

// CType represents a parsed C type specifier from a preamble or header probe.
type CType struct {
	Base                string
	Pointer             int
	ArrayDims           []int64 // Outer-to-inner array dimensions (e.g. int a[2][3] -> [2, 3])
	UnresolvedArrayExpr string  // Non-empty when an array dimension could not be resolved
	IsConst             bool
	IsUnsigned          bool
	IsStruct            bool
	IsUnion             bool
	IsEnum              bool
	IsFuncPtr           bool
	Tag                 string
}

var cBaseToCgoMap = map[string]string{
	"signed char": "schar", "unsigned char": "uchar",
	"short int": "short", "signed short": "short", "signed short int": "short",
	"unsigned short": "ushort", "unsigned short int": "ushort",
	"signed": "int", "__signed": "int", "__signed__": "int",
	"signed int": "int", "unsigned": "uint", "__unsigned": "uint", "__unsigned__": "uint", "unsigned int": "uint",
	"long int": "long", "signed long": "long", "signed long int": "long",
	"unsigned long": "ulong", "unsigned long int": "ulong",
	"long long": "longlong", "long long int": "longlong",
	"signed long long": "longlong", "signed long long int": "longlong",
	"unsigned long long": "ulonglong", "unsigned long long int": "ulonglong",
	"__int8": "int8_t", "signed __int8": "int8_t", "unsigned __int8": "uint8_t",
	"__int16": "int16_t", "signed __int16": "int16_t", "unsigned __int16": "uint16_t",
	"__int32": "int32_t", "signed __int32": "int32_t", "unsigned __int32": "uint32_t",
	"__int64": "int64_t", "signed __int64": "int64_t", "unsigned __int64": "uint64_t",
	"long double": "double", "float _Complex": "complexfloat", "double _Complex": "complexdouble",
	"pid_t": "int", "uid_t": "int", "gid_t": "int", "mode_t": "int",
}

// canonicalizeCBaseType normalizes arbitrary valid C arithmetic type-specifier
// word permutations (e.g. "long unsigned int" from Apple <sys/_types.h>,
// "int long long unsigned", "_Complex double") into their canonical CGo name.
func canonicalizeCBaseType(base string) string {
	if m, ok := cBaseToCgoMap[base]; ok {
		return m
	}
	if !strings.ContainsRune(base, ' ') {
		return base
	}
	var nSigned, nUnsigned, nShort, nLong, nInt, nChar, nFloat, nDouble, nComplex, nVoid, nBool, fixedBits int
	for _, w := range strings.Fields(base) {
		switch w {
		case "signed", "__signed", "__signed__":
			nSigned++
		case "unsigned", "__unsigned", "__unsigned__":
			nUnsigned++
		case "short":
			nShort++
		case "long":
			nLong++
		case "int":
			nInt++
		case "char":
			nChar++
		case "float":
			nFloat++
		case "double":
			nDouble++
		case "_Complex", "__complex", "__complex__":
			nComplex++
		case "void":
			nVoid++
		case "bool", "_Bool":
			nBool++
		case "__int8":
			fixedBits = 8
		case "__int16":
			fixedBits = 16
		case "__int32":
			fixedBits = 32
		case "__int64":
			fixedBits = 64
		default:
			return base
		}
	}
	if fixedBits > 0 {
		prefix := "int"
		if nUnsigned > 0 {
			prefix = "uint"
		}
		return fmt.Sprintf("%s%d_t", prefix, fixedBits)
	}
	switch {
	case nVoid > 0:
		return "void"
	case nBool > 0:
		return "bool"
	case nChar > 0:
		if nUnsigned > 0 {
			return "uchar"
		}
		if nSigned > 0 {
			return "schar"
		}
		return "char"
	case nFloat > 0:
		if nComplex > 0 {
			return "complexfloat"
		}
		return "float"
	case nDouble > 0:
		if nComplex > 0 {
			return "complexdouble"
		}
		return "double"
	case nShort > 0:
		if nUnsigned > 0 {
			return "ushort"
		}
		return "short"
	case nLong >= 2:
		if nUnsigned > 0 {
			return "ulonglong"
		}
		return "longlong"
	case nLong == 1:
		if nUnsigned > 0 {
			return "ulong"
		}
		return "long"
	case nUnsigned > 0:
		return "uint"
	case nSigned > 0 || nInt > 0:
		return "int"
	default:
		return base
	}
}

func resolveTypedefChain(ct CType, typedefs map[string]CType) CType {
	cur := ct
	cur.ArrayDims = slices.Clone(ct.ArrayDims)
	for depth := 0; depth < 8 && !cur.IsStruct && !cur.IsUnion && !cur.IsEnum && !cur.IsFuncPtr; depth++ {
		if _, isPrim := PrimitiveGoType(cur.Base, nil); isPrim {
			break
		}
		td, ok := typedefs[cur.Base]
		if !ok {
			break
		}
		cur.Base, cur.Pointer = td.Base, cur.Pointer+td.Pointer
		cur.IsStruct, cur.IsUnion, cur.IsEnum, cur.Tag = td.IsStruct, td.IsUnion, td.IsEnum, td.Tag
		cur.IsFuncPtr = cur.IsFuncPtr || td.IsFuncPtr
		if len(td.ArrayDims) > 0 {
			cur.ArrayDims = append(cur.ArrayDims, td.ArrayDims...)
		}
		if cur.UnresolvedArrayExpr == "" && td.UnresolvedArrayExpr != "" {
			cur.UnresolvedArrayExpr = td.UnresolvedArrayExpr
		}
	}
	return cur
}

func formatArrayDimsPrefix(dims []int64) string {
	if len(dims) == 0 {
		return ""
	}
	var b strings.Builder
	for _, d := range dims {
		fmt.Fprintf(&b, "[%d]", d)
	}
	return b.String()
}

// UsesUnsafe reports whether the Go representation of ct requires package unsafe.
func (ct CType) UsesUnsafe(typedefs map[string]CType) bool {
	cur := resolveTypedefChain(ct, typedefs)
	if cur.IsFuncPtr {
		return false
	}
	return cur.Base == "void" && cur.Pointer >= 1
}

// GoType converts a parsed CType into a target-accurate Go type expression.
func (ct CType) GoType(spec *target.Spec, typedefs map[string]CType) string {
	cur := resolveTypedefChain(ct, typedefs)
	dimPrefix := formatArrayDimsPrefix(cur.ArrayDims)
	if cur.IsFuncPtr {
		return dimPrefix + strings.Repeat("*", cur.Pointer) + "*[0]byte"
	}
	if cur.Base == "void" && cur.Pointer >= 1 {
		return dimPrefix + strings.Repeat("*", cur.Pointer-1) + "unsafe.Pointer"
	}
	var baseGo string
	switch {
	case cur.IsStruct:
		baseGo = "_Ctype_struct_" + cur.Tag
	case cur.IsUnion:
		baseGo = "_Ctype_union_" + cur.Tag
	case cur.IsEnum:
		baseGo = "int32"
		if DataModelForTarget(spec) == DataModelLP32 {
			baseGo = "int16"
		}
		if cur.Tag != "" {
			baseGo = "_Ctype_enum_" + cur.Tag
		}
	default:
		mapped := canonicalizeCBaseType(cur.Base)
		if g, ok := PrimitiveGoType(mapped, spec); ok {
			baseGo = g
		} else if cur.Base != "" {
			baseGo = "_Ctype_" + cur.Base
		} else {
			baseGo = "int32"
		}
	}
	return dimPrefix + strings.Repeat("*", cur.Pointer) + baseGo
}

// CString formats a CType back into C syntax for header/wrapper generation.
func (ct CType) CString() string {
	if ct.IsFuncPtr {
		return "void " + strings.Repeat("*", ct.Pointer+1)
	}
	var b strings.Builder
	if ct.IsConst && ct.Pointer > 0 {
		b.WriteString("const ")
	}
	switch {
	case ct.IsStruct:
		b.WriteString("struct ")
		b.WriteString(ct.Tag)
	case ct.IsUnion:
		b.WriteString("union ")
		b.WriteString(ct.Tag)
	case ct.IsEnum:
		b.WriteString("enum ")
		b.WriteString(ct.Tag)
	default:
		b.WriteString(ct.Base)
	}
	if ct.Pointer > 0 {
		b.WriteByte(' ')
		b.WriteString(strings.Repeat("*", ct.Pointer))
	}
	return b.String()
}

type CParam struct {
	Name string
	Type CType
}

type CFuncDecl struct {
	Name                string
	Return              CType
	Params              []CParam
	Variadic            bool
	IsStatic            bool
	HasBody             bool
	IsVoid              bool
	InferredNonBlocking bool
}

type CVarDecl struct {
	Name     string
	Type     CType
	IsExtern bool
}

type CField struct {
	Name string
	Type CType
}

type CStructDecl struct {
	Name    string
	IsUnion bool
	Fields  []CField
}

type CEnumDecl struct {
	Name   string
	Values map[string]int64
	Order  []string
}

type CConstDecl struct {
	Name   string
	GoExpr string
	IsEnum bool
}

// PreambleDecls holds all C declarations extracted from import "C" preambles
// and optional header probes.
type PreambleDecls struct {
	RawPreamble       string
	Includes          []string
	Funcs             map[string]*CFuncDecl
	Vars              map[string]*CVarDecl
	Typedefs          map[string]CType
	Structs           map[string]*CStructDecl
	Unions            map[string]*CStructDecl
	Enums             map[string]*CEnumDecl
	Consts            map[string]*CConstDecl
	ObjectMacros      map[string]string
	ObjectMacroTypes  map[string]CType
	Errors            []string
	HasNonTrivialCode bool
}

func newPreambleDecls() *PreambleDecls {
	return &PreambleDecls{
		Funcs: make(map[string]*CFuncDecl), Vars: make(map[string]*CVarDecl),
		Typedefs: make(map[string]CType), Structs: make(map[string]*CStructDecl),
		Unions: make(map[string]*CStructDecl), Enums: make(map[string]*CEnumDecl),
		Consts: make(map[string]*CConstDecl), ObjectMacros: make(map[string]string),
		ObjectMacroTypes: make(map[string]CType),
	}
}

func (p *PreambleDecls) merge(other *PreambleDecls) {
	if other == nil {
		return
	}
	if other.RawPreamble != "" {
		if p.RawPreamble != "" {
			p.RawPreamble += "\n"
		}
		p.RawPreamble += other.RawPreamble
	}
	for _, inc := range other.Includes {
		if !slices.Contains(p.Includes, inc) {
			p.Includes = append(p.Includes, inc)
		}
	}
	for k, v := range other.Funcs {
		if ex, ok := p.Funcs[k]; !ok || (!ex.HasBody && v.HasBody) {
			cp := *v
			cp.Params = slices.Clone(v.Params)
			p.Funcs[k] = &cp
		}
	}
	for k, v := range other.Vars {
		cp := *v
		p.Vars[k] = &cp
	}
	for k, v := range other.Typedefs {
		p.Typedefs[k] = v
	}
	for k, v := range other.Structs {
		if ex, ok := p.Structs[k]; !ok || (len(ex.Fields) == 0 && len(v.Fields) > 0) {
			cp := *v
			cp.Fields = slices.Clone(v.Fields)
			p.Structs[k] = &cp
		}
	}
	for k, v := range other.Unions {
		if ex, ok := p.Unions[k]; !ok || (len(ex.Fields) == 0 && len(v.Fields) > 0) {
			cp := *v
			cp.Fields = slices.Clone(v.Fields)
			p.Unions[k] = &cp
		}
	}
	for k, v := range other.Enums {
		cp := *v
		cp.Order = slices.Clone(v.Order)
		cp.Values = make(map[string]int64, len(v.Values))
		for ek, ev := range v.Values {
			cp.Values[ek] = ev
		}
		p.Enums[k] = &cp
	}
	for k, v := range other.Consts {
		cp := *v
		p.Consts[k] = &cp
	}
	for k, v := range other.ObjectMacros {
		if _, exists := p.ObjectMacros[k]; !exists {
			p.ObjectMacros[k] = v
		}
	}
	for k, v := range other.ObjectMacroTypes {
		p.ObjectMacroTypes[k] = v
	}
	p.Errors = append(p.Errors, other.Errors...)
	p.HasNonTrivialCode = p.HasNonTrivialCode || other.HasNonTrivialCode
}

// evalCConstInt evaluates a C integer constant expression (supporting integer
// literals, #define/enum constants, parentheses, unary + - ~, and binary
// * / % + - << >> & ^ | operators).
func evalCConstInt(toks []string, consts map[string]*CConstDecl) (int64, bool) {
	return evalCConstIntDepth(toks, consts, 0)
}

func evalCConstIntDepth(toks []string, consts map[string]*CConstDecl, depth int) (int64, bool) {
	if len(toks) == 0 || depth > 8 {
		return 0, false
	}
	ep := &cConstEval{toks: toks, consts: consts, depth: depth}
	v, ok := ep.parseBitOr()
	if !ok || ep.pos != len(ep.toks) {
		return 0, false
	}
	return v, true
}

type cConstEval struct {
	toks   []string
	pos    int
	consts map[string]*CConstDecl
	depth  int
}

func (e *cConstEval) peek() string {
	if e.pos >= len(e.toks) {
		return ""
	}
	return e.toks[e.pos]
}

func (e *cConstEval) match2(a, b string) bool {
	if e.pos+1 < len(e.toks) && e.toks[e.pos] == a && e.toks[e.pos+1] == b {
		e.pos += 2
		return true
	}
	return false
}

func (e *cConstEval) parseBitOr() (int64, bool) {
	v, ok := e.parseBitXor()
	for ok && e.peek() == "|" && (e.pos+1 >= len(e.toks) || e.toks[e.pos+1] != "|") {
		e.pos++
		r, rok := e.parseBitXor()
		if !rok {
			return 0, false
		}
		v |= r
	}
	return v, ok
}

func (e *cConstEval) parseBitXor() (int64, bool) {
	v, ok := e.parseBitAnd()
	for ok && e.peek() == "^" {
		e.pos++
		r, rok := e.parseBitAnd()
		if !rok {
			return 0, false
		}
		v ^= r
	}
	return v, ok
}

func (e *cConstEval) parseBitAnd() (int64, bool) {
	v, ok := e.parseShift()
	for ok && e.peek() == "&" && (e.pos+1 >= len(e.toks) || e.toks[e.pos+1] != "&") {
		e.pos++
		r, rok := e.parseShift()
		if !rok {
			return 0, false
		}
		v &= r
	}
	return v, ok
}

func (e *cConstEval) parseShift() (int64, bool) {
	v, ok := e.parseAdd()
	for ok {
		if e.match2("<", "<") {
			r, rok := e.parseAdd()
			if !rok || r < 0 || r >= 64 {
				return 0, false
			}
			v <<= uint(r)
		} else if e.match2(">", ">") {
			r, rok := e.parseAdd()
			if !rok || r < 0 || r >= 64 {
				return 0, false
			}
			v >>= uint(r)
		} else {
			break
		}
	}
	return v, ok
}

func (e *cConstEval) parseAdd() (int64, bool) {
	v, ok := e.parseMul()
	for ok && (e.peek() == "+" || e.peek() == "-") {
		op := e.toks[e.pos]
		e.pos++
		r, rok := e.parseMul()
		if !rok {
			return 0, false
		}
		if op == "+" {
			v += r
		} else {
			v -= r
		}
	}
	return v, ok
}

func (e *cConstEval) parseMul() (int64, bool) {
	v, ok := e.parseUnary()
	for ok && (e.peek() == "*" || e.peek() == "/" || e.peek() == "%") {
		op := e.toks[e.pos]
		e.pos++
		r, rok := e.parseUnary()
		if !rok {
			return 0, false
		}
		switch op {
		case "*":
			v *= r
		case "/":
			if r == 0 {
				return 0, false
			}
			v /= r
		case "%":
			if r == 0 {
				return 0, false
			}
			v %= r
		}
	}
	return v, ok
}

func (e *cConstEval) parseUnary() (int64, bool) {
	switch e.peek() {
	case "+":
		e.pos++
		return e.parseUnary()
	case "-":
		e.pos++
		v, ok := e.parseUnary()
		return -v, ok
	case "~":
		e.pos++
		v, ok := e.parseUnary()
		return ^v, ok
	}
	return e.parsePrimary()
}

func (e *cConstEval) parsePrimary() (int64, bool) {
	tok := e.peek()
	if tok == "" {
		return 0, false
	}
	if tok == "(" {
		e.pos++
		v, ok := e.parseBitOr()
		if !ok || e.peek() != ")" {
			return 0, false
		}
		e.pos++
		return v, true
	}
	e.pos++
	if len(tok) >= 3 && tok[0] == '\'' && tok[len(tok)-1] == '\'' {
		r, _, _, err := strconv.UnquoteChar(tok[1:len(tok)-1], '\'')
		if err == nil {
			return int64(r), true
		}
		return 0, false
	}
	if isCIdentStart(tok[0]) {
		c, ok := e.consts[tok]
		if !ok || c == nil {
			return 0, false
		}
		return evalCConstIntDepth(lexCTokens(c.GoExpr), e.consts, e.depth+1)
	}
	trimmed := strings.TrimRight(tok, "uUlL")
	if v, err := strconv.ParseInt(trimmed, 0, 64); err == nil {
		return v, true
	}
	if u, err := strconv.ParseUint(trimmed, 0, 64); err == nil {
		return int64(u), true
	}
	return 0, false
}
