package cgo

import (
	"context"
	"fmt"
	"go/ast"
	"go/token"
	"os"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/xgo-dev/llgo/diag"
	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/parser"
	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/toolchain"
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
	"float": "float32", "double": "float64",
	"complexfloat": "complex64", "complexdouble": "complex128",
	"bool": "bool", "_Bool": "bool", "void": "[0]byte",
	"int8_t": "int8", "uint8_t": "uint8",
	"int16_t": "int16", "uint16_t": "uint16",
	"int32_t": "int32", "uint32_t": "uint32",
	"int64_t": "int64", "uint64_t": "uint64",
	"uintptr_t": "uintptr",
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
	Tag                 string
}

var cBaseToCgoMap = map[string]string{
	"signed char": "schar", "unsigned char": "uchar",
	"short int": "short", "signed short": "short", "signed short int": "short",
	"unsigned short": "ushort", "unsigned short int": "ushort",
	"signed": "int", "signed int": "int", "unsigned": "uint", "unsigned int": "uint",
	"long int": "long", "signed long": "long", "signed long int": "long",
	"unsigned long": "ulong", "unsigned long int": "ulong",
	"long long": "longlong", "long long int": "longlong",
	"signed long long": "longlong", "signed long long int": "longlong",
	"unsigned long long": "ulonglong", "unsigned long long int": "ulonglong",
	"long double": "double", "float _Complex": "complexfloat", "double _Complex": "complexdouble",
	"pid_t": "int", "uid_t": "int", "gid_t": "int", "mode_t": "int",
}

func resolveTypedefChain(ct CType, typedefs map[string]CType) CType {
	cur := ct
	cur.ArrayDims = slices.Clone(ct.ArrayDims)
	for depth := 0; depth < 8 && !cur.IsStruct && !cur.IsUnion && !cur.IsEnum; depth++ {
		td, ok := typedefs[cur.Base]
		if !ok {
			break
		}
		cur.Base, cur.Pointer = td.Base, cur.Pointer+td.Pointer
		cur.IsStruct, cur.IsUnion, cur.IsEnum, cur.Tag = td.IsStruct, td.IsUnion, td.IsEnum, td.Tag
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
	return cur.Base == "void" && cur.Pointer >= 1
}

// GoType converts a parsed CType into a target-accurate Go type expression.
func (ct CType) GoType(spec *target.Spec, typedefs map[string]CType) string {
	cur := resolveTypedefChain(ct, typedefs)
	dimPrefix := formatArrayDimsPrefix(cur.ArrayDims)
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
		if cur.Tag != "" {
			baseGo = "_Ctype_enum_" + cur.Tag
		}
	default:
		mapped := cur.Base
		if m, ok := cBaseToCgoMap[mapped]; ok {
			mapped = m
		}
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
	var b strings.Builder
	if ct.IsConst && ct.Pointer > 0 {
		b.WriteString("const ")
	}
	switch {
	case ct.IsStruct:
		b.WriteString("struct " + ct.Tag)
	case ct.IsUnion:
		b.WriteString("union " + ct.Tag)
	case ct.IsEnum:
		b.WriteString("enum " + ct.Tag)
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
	Name     string
	Return   CType
	Params   []CParam
	Variadic bool
	IsStatic bool
	HasBody  bool
	IsVoid   bool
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
	Errors            []string
	HasNonTrivialCode bool
}

func newPreambleDecls() *PreambleDecls {
	return &PreambleDecls{
		Funcs: make(map[string]*CFuncDecl), Vars: make(map[string]*CVarDecl),
		Typedefs: make(map[string]CType), Structs: make(map[string]*CStructDecl),
		Unions: make(map[string]*CStructDecl), Enums: make(map[string]*CEnumDecl),
		Consts: make(map[string]*CConstDecl),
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
	p.Errors = append(p.Errors, other.Errors...)
	p.HasNonTrivialCode = p.HasNonTrivialCode || other.HasNonTrivialCode
}

// HeaderProbeRequest describes a request to resolve system or local C headers.
type HeaderProbeRequest struct {
	Target   *target.Spec
	Includes []string
	Preamble string
	CFLAGS   []string
	CPPFLAGS []string
	Symbols  []string
}

// HeaderProbeResult supplies C declarations discovered from headers.
type HeaderProbeResult struct {
	PreprocessedSource string
	Decls              *PreambleDecls
}

// HeaderProbe abstracts C header preprocessing (e.g. via clang -E) so unit
// tests can provide mock declarations without external subprocesses.
type HeaderProbe interface {
	Probe(ctx context.Context, req HeaderProbeRequest) (*HeaderProbeResult, error)
}

// ClangHeaderProbe invokes `clang -E -P -dD` for target system headers.
type ClangHeaderProbe struct {
	Native *toolchain.NativeToolchain
	Runner CommandRunner
	Dir    string
}

func (p *ClangHeaderProbe) Probe(ctx context.Context, req HeaderProbeRequest) (*HeaderProbeResult, error) {
	clangBin := "clang"
	var sdkPath, dir string
	var runner CommandRunner = ExecCommandRunner{}
	if p != nil {
		if p.Native != nil {
			if p.Native.Clang != "" {
				clangBin = p.Native.Clang
			}
			sdkPath = p.Native.SDKPath
		}
		if p.Runner != nil {
			runner = p.Runner
		}
		dir = p.Dir
	}

	args := []string{"-E", "-P", "-dD", "-x", "c"}
	if req.Target != nil && req.Target.Triple != "" {
		args = append(args, "--target="+req.Target.Triple)
	}
	if sdkPath != "" {
		args = append(args, "-isysroot", sdkPath)
	}
	args = append(append(append(args, req.CPPFLAGS...), req.CFLAGS...), "-")

	if _, isExec := runner.(ExecCommandRunner); isExec {
		var src strings.Builder
		for _, inc := range req.Includes {
			fmt.Fprintf(&src, "#include %s\n", inc)
		}
		if req.Preamble != "" {
			src.WriteString(req.Preamble + "\n")
		}
		f, err := os.CreateTemp("", "llgo-cgo-probe-*.c")
		if err != nil {
			return nil, fmt.Errorf("clang header probe temp file: %w", err)
		}
		tmpPath := f.Name()
		defer os.Remove(tmpPath)
		if _, err := f.WriteString(src.String()); err != nil {
			f.Close()
			return nil, err
		}
		if err := f.Close(); err != nil {
			return nil, err
		}
		args[len(args)-1] = tmpPath
	}

	stdout, stderr, err := runner.Run(ctx, dir, nil, clangBin, args...)
	if err != nil {
		msg := strings.TrimSpace(string(stderr))
		if msg == "" {
			msg = err.Error()
		}
		return nil, fmt.Errorf("clang header probe failed: %s", msg)
	}
	return &HeaderProbeResult{PreprocessedSource: string(stdout)}, nil
}

// CRefKind classifies a `C.<name>` reference in Go source.
type CRefKind uint8

const (
	CRefUnknown CRefKind = iota
	CRefHelper
	CRefPrimitiveType
	CRefStructType
	CRefUnionType
	CRefEnumType
	CRefTypedef
	CRefConst
	CRefVar
	CRefFunc
	CRefSizeof
)

// CRef records one unshadowed `C.<name>` reference in a Go AST.
type CRef struct {
	File           string
	Name           string
	Kind           CRefKind
	Pos            token.Pos
	InCall         bool
	UsesErrno      bool
	InSingleAssign bool
	IsPtrVoid      bool
}

type ExportParam struct {
	Name   string
	GoType string
	CType  string
}

type ExportFunc struct {
	File       string
	GoName     string
	ExportName string
	Pos        token.Pos
	Params     []ExportParam
	Results    []ExportParam
}

// PackageAnalysis holds Stage 1.5 analysis of a package's CGo usage.
type PackageAnalysis struct {
	Mode       Mode
	DataModel  DataModel
	Target     *target.Spec
	Preamble   *PreambleDecls
	Refs       []CRef
	Exports    []ExportFunc
	Helpers    map[string]bool
	Funcs      map[string]*CFuncDecl
	ErrnoFuncs map[string]bool
	Vars       map[string]*CVarDecl
	Types      map[string]CRefKind
	Consts     map[string]*CConstDecl
	Sizeofs    map[string]string
}

type AnalyzeOptions struct {
	Target      *target.Spec
	Flags       *ResolvedFlags
	HeaderProbe HeaderProbe
	Fset        *token.FileSet
}

// Analyze inspects all parsed files in a package: parsing C preambles,
// classifying all unshadowed C.<name> references (including two-result errno
// calls), probing optional headers, and validating all //export declarations.
func Analyze(ctx context.Context, files []*parser.ParsedFile, opts AnalyzeOptions) (*PackageAnalysis, []diag.Diagnostic) {
	pa := &PackageAnalysis{
		Mode: Classify(files), DataModel: DataModelForTarget(opts.Target), Target: opts.Target,
		Preamble: newPreambleDecls(), Helpers: make(map[string]bool),
		Funcs: make(map[string]*CFuncDecl), ErrnoFuncs: make(map[string]bool),
		Vars: make(map[string]*CVarDecl), Types: make(map[string]CRefKind),
		Consts: make(map[string]*CConstDecl), Sizeofs: make(map[string]string),
	}
	if len(files) == 0 {
		return pa, nil
	}

	var bag diag.Bag
	ordered := sortedParsedFiles(files)

	var preambleSpan diag.Span
	for _, pf := range ordered {
		if pf == nil || pf.AST == nil {
			continue
		}
		if raw := ExtractPreambleText(pf.AST); raw != "" {
			sp := spanFromTokenPos(opts.Fset, pf.Filename, findImportCPreamble(pf.AST).Pos())
			if !preambleSpan.IsValid() {
				preambleSpan = sp
			}
			parsed := ParseCPreamble(raw)
			for _, perr := range parsed.Errors {
				bag.Add(diag.Diagnostic{Code: "LLGO0156", Severity: diag.SeverityError, Span: sp, Message: perr})
			}
			parsed.Errors = nil
			pa.Preamble.merge(parsed)
		}
		if pf.HasCgo() {
			pa.Refs = append(pa.Refs, collectCRefs(pf.Filename, pf.AST)...)
		}
	}

	if opts.HeaderProbe != nil && (len(pa.Preamble.Includes) > 0 || hasUnresolvedSymbol(pa.Refs, pa.Preamble, opts.Target)) {
		seen := make(map[string]bool)
		var syms []string
		for _, r := range pa.Refs {
			if !seen[r.Name] {
				seen[r.Name] = true
				syms = append(syms, r.Name)
			}
		}
		slices.Sort(syms)
		req := HeaderProbeRequest{
			Target: opts.Target, Includes: slices.Clone(pa.Preamble.Includes),
			Preamble: pa.Preamble.RawPreamble, Symbols: syms,
		}
		if opts.Flags != nil {
			req.CFLAGS, req.CPPFLAGS = slices.Clone(opts.Flags.CFLAGS), slices.Clone(opts.Flags.CPPFLAGS)
		}
		if res, err := opts.HeaderProbe.Probe(ctx, req); err != nil {
			bag.Add(diag.Diagnostic{Code: "LLGO0154", Severity: diag.SeverityError, Span: preambleSpan, Message: fmt.Sprintf("header probe failed: %v", err)})
		} else if res != nil {
			if res.PreprocessedSource != "" {
				probed := parseProbedPreprocessed(res.PreprocessedSource, syms)
				pa.Preamble.merge(probed)
			}
			if res.Decls != nil {
				probed := filterProbedDecls(res.Decls, syms)
				pa.Preamble.merge(probed)
			}
		}
	}

	reportedUnknown := make(map[string]bool)
	emittedTypes := make(map[string]bool)
	reportedArrayErr := make(map[string]bool)
	for i := range pa.Refs {
		classifyCRef(&pa.Refs[i], pa, opts.Target, opts.Fset, reportedUnknown, emittedTypes, reportedArrayErr, &bag)
	}

	seenExports := make(map[string]diag.Span)
	for _, pf := range ordered {
		if pf == nil || pf.Directives == nil {
			continue
		}
		for _, d := range pf.Directives.All() {
			if d.Kind == directive.KindGoExport {
				validateExportDirective(pf.Filename, d, opts.Target, opts.Fset, pa.Preamble, seenExports, &pa.Exports, &bag)
			}
		}
	}
	return pa, bag.All()
}

func isCgoHelper(name string) bool {
	switch name {
	case "CString", "CBytes", "GoString", "GoStringN", "GoBytes", "_CMalloc":
		return true
	}
	return false
}

func hasUnresolvedSymbol(refs []CRef, p *PreambleDecls, spec *target.Spec) bool {
	for _, r := range refs {
		if isCgoHelper(r.Name) || strings.HasPrefix(r.Name, "sizeof_") {
			continue
		}
		if _, ok := PrimitiveGoType(r.Name, spec); ok {
			continue
		}
		if _, ok := p.Funcs[r.Name]; ok {
			continue
		}
		if _, ok := p.Vars[r.Name]; ok {
			continue
		}
		if _, ok := p.Typedefs[r.Name]; ok {
			continue
		}
		if _, ok := p.Consts[r.Name]; ok {
			continue
		}
		return true
	}
	return false
}

func classifyCRef(ref *CRef, pa *PackageAnalysis, spec *target.Spec, fset *token.FileSet, reported, emitted, reportedArr map[string]bool, bag *diag.Bag) {
	name := ref.Name
	span := spanFromTokenPos(fset, ref.File, ref.Pos)
	switch {
	case isCgoHelper(name):
		ref.Kind = CRefHelper
		pa.Helpers[name] = true
		return
	case strings.HasPrefix(name, "sizeof_"):
		ref.Kind = CRefSizeof
		targetType := strings.TrimPrefix(name, "sizeof_")
		pa.Sizeofs[name] = targetType
		switch {
		case strings.HasPrefix(targetType, "struct_"):
			ensureCTypeEmitted(CType{IsStruct: true, Tag: strings.TrimPrefix(targetType, "struct_")}, pa, emitted, reportedArr, span, bag)
		case strings.HasPrefix(targetType, "union_"):
			ensureCTypeEmitted(CType{IsUnion: true, Tag: strings.TrimPrefix(targetType, "union_")}, pa, emitted, reportedArr, span, bag)
		case strings.HasPrefix(targetType, "enum_"):
			ensureCTypeEmitted(CType{IsEnum: true, Tag: strings.TrimPrefix(targetType, "enum_")}, pa, emitted, reportedArr, span, bag)
		default:
			if _, ok := pa.Preamble.Typedefs[targetType]; ok {
				ensureCTypeEmitted(CType{Base: targetType}, pa, emitted, reportedArr, span, bag)
			}
		}
		return
	case strings.HasPrefix(name, "struct_"):
		ref.Kind = CRefStructType
		tag := strings.TrimPrefix(name, "struct_")
		ensureCTypeEmitted(CType{IsStruct: true, Tag: tag}, pa, emitted, reportedArr, span, bag)
		return
	case strings.HasPrefix(name, "union_"):
		ref.Kind = CRefUnionType
		tag := strings.TrimPrefix(name, "union_")
		ensureCTypeEmitted(CType{IsUnion: true, Tag: tag}, pa, emitted, reportedArr, span, bag)
		return
	case strings.HasPrefix(name, "enum_"):
		ref.Kind = CRefEnumType
		pa.Types[name] = CRefEnumType
		return
	}

	if _, ok := PrimitiveGoType(name, spec); ok {
		ref.Kind = CRefPrimitiveType
		return
	}
	if _, ok := pa.Preamble.Typedefs[name]; ok {
		ref.Kind = CRefTypedef
		ensureCTypeEmitted(CType{Base: name}, pa, emitted, reportedArr, span, bag)
		return
	}
	if c, ok := pa.Preamble.Consts[name]; ok {
		ref.Kind = CRefConst
		pa.Consts[name] = c
		return
	}
	if fn, ok := pa.Preamble.Funcs[name]; ok {
		registerFuncRef(ref, fn, pa, emitted, reportedArr, span, bag)
		return
	}
	if v, ok := pa.Preamble.Vars[name]; ok {
		ref.Kind = CRefVar
		pa.Vars[name] = v
		ensureCTypeEmitted(v.Type, pa, emitted, reportedArr, span, bag)
		return
	}
	if fn, ok := builtinStdlibFunc(name); ok {
		registerFuncRef(ref, fn, pa, emitted, reportedArr, span, bag)
		return
	}

	ref.Kind = CRefUnknown
	if !reported[name] {
		reported[name] = true
		bag.Add(diag.Diagnostic{
			Code:     "LLGO0155",
			Severity: diag.SeverityError,
			Span:     span,
			Message:  fmt.Sprintf("unresolved C symbol C.%s: add the required #include or declaration to the import \"C\" preamble", name),
		})
	}
}

func registerFuncRef(ref *CRef, fn *CFuncDecl, pa *PackageAnalysis, emitted, reportedArr map[string]bool, span diag.Span, bag *diag.Bag) {
	ref.Kind = CRefFunc
	pa.Funcs[ref.Name] = fn
	if !fn.IsVoid {
		ensureCTypeEmitted(fn.Return, pa, emitted, reportedArr, span, bag)
	}
	for _, p := range fn.Params {
		ensureCTypeEmitted(p.Type, pa, emitted, reportedArr, span, bag)
	}
	if fn.IsVoid && ref.InSingleAssign {
		ref.UsesErrno = true
	}
	if ref.UsesErrno {
		pa.ErrnoFuncs[ref.Name] = true
	}
}

func ensureCTypeEmitted(ct CType, pa *PackageAnalysis, emitted, reportedArr map[string]bool, span diag.Span, bag *diag.Bag) {
	if ct.UnresolvedArrayExpr != "" && bag != nil {
		key := ct.Base + ":" + ct.UnresolvedArrayExpr
		if !reportedArr[key] {
			reportedArr[key] = true
			bag.Add(diag.Diagnostic{
				Code:     "LLGO0156",
				Severity: diag.SeverityError,
				Span:     span,
				Message:  fmt.Sprintf("unresolved C array length [%s]", ct.UnresolvedArrayExpr),
			})
		}
	}
	switch {
	case ct.IsStruct && ct.Tag != "":
		key := "struct_" + ct.Tag
		if emitted[key] {
			return
		}
		emitted[key] = true
		pa.Types[key] = CRefStructType
		sd, ok := pa.Preamble.Structs[ct.Tag]
		if !ok {
			pa.Preamble.Structs[ct.Tag] = &CStructDecl{Name: ct.Tag}
			return
		}
		for _, f := range sd.Fields {
			ensureCTypeEmitted(f.Type, pa, emitted, reportedArr, span, bag)
		}
	case ct.IsUnion && ct.Tag != "":
		key := "union_" + ct.Tag
		if emitted[key] {
			return
		}
		emitted[key] = true
		pa.Types[key] = CRefUnionType
		ud, ok := pa.Preamble.Unions[ct.Tag]
		if !ok {
			pa.Preamble.Unions[ct.Tag] = &CStructDecl{Name: ct.Tag, IsUnion: true}
			return
		}
		for _, f := range ud.Fields {
			ensureCTypeEmitted(f.Type, pa, emitted, reportedArr, span, bag)
		}
	case ct.IsEnum && ct.Tag != "":
		key := "enum_" + ct.Tag
		if emitted[key] {
			return
		}
		emitted[key] = true
		pa.Types[key] = CRefEnumType
	default:
		if ct.Base != "" && !emitted["td:"+ct.Base] {
			if td, ok := pa.Preamble.Typedefs[ct.Base]; ok {
				emitted["td:"+ct.Base] = true
				pa.Types[ct.Base] = CRefTypedef
				ensureCTypeEmitted(td, pa, emitted, reportedArr, span, bag)
			}
		}
	}
}

// ExtractPreambleText returns the C source lines from an `import "C"` comment
// group with all `#cgo` directive lines stripped out.
func ExtractPreambleText(file *ast.File) string {
	cg := findImportCPreamble(file)
	if cg == nil {
		return ""
	}
	var out []string
	inBlock := false
	for _, rawLine := range commentGroupLines(cg) {
		trimmed := strings.TrimSpace(rawLine)
		if !inBlock && isCgoLine(trimmed) {
			continue
		}
		for i := 0; i < len(trimmed); i++ {
			if inBlock {
				if i+1 < len(trimmed) && trimmed[i] == '*' && trimmed[i+1] == '/' {
					inBlock = false
					i++
				}
			} else if i+1 < len(trimmed) && trimmed[i] == '/' && trimmed[i+1] == '/' {
				break
			} else if i+1 < len(trimmed) && trimmed[i] == '/' && trimmed[i+1] == '*' {
				inBlock = true
				i++
			}
		}
		out = append(out, rawLine)
	}
	return strings.TrimSpace(strings.Join(out, "\n"))
}

func isCgoLine(trimmed string) bool {
	return len(trimmed) >= 4 && trimmed[:4] == "#cgo" && (len(trimmed) == 4 || trimmed[4] == ' ' || trimmed[4] == '\t')
}

// ParseCPreamble parses simple C declarations (#include, #define constants,
// typedef, struct, union, enum, extern variables, function prototypes, and
// function definitions) from a C preamble or preprocessed header snippet.
func ParseCPreamble(src string) *PreambleDecls {
	out := newPreambleDecls()
	out.RawPreamble = strings.TrimSpace(src)
	if out.RawPreamble == "" {
		return out
	}

	cleaned := stripCCommentsAndJoinLines(src)
	var declLines []string
	for _, line := range strings.Split(cleaned, "\n") {
		if trimmed := strings.TrimSpace(line); strings.HasPrefix(trimmed, "#") {
			parsePreprocessorLine(trimmed, out)
		} else {
			declLines = append(declLines, line)
		}
	}
	p := &cDeclParser{toks: lexCTokens(strings.Join(declLines, "\n")), out: out}
	p.parseAll()
	return out
}

func stripCCommentsAndJoinLines(src string) string {
	src = strings.ReplaceAll(strings.ReplaceAll(src, "\\\r\n", ""), "\\\n", "")
	var b strings.Builder
	b.Grow(len(src))
	var quote byte
	for i := 0; i < len(src); {
		ch := src[i]
		if quote != 0 {
			b.WriteByte(ch)
			if ch == '\\' && i+1 < len(src) {
				i++
				b.WriteByte(src[i])
			} else if ch == quote {
				quote = 0
			}
			i++
			continue
		}
		if ch == '"' || ch == '\'' {
			quote = ch
			b.WriteByte(ch)
			i++
			continue
		}
		if ch == '/' && i+1 < len(src) && src[i+1] == '/' {
			for i < len(src) && src[i] != '\n' {
				i++
			}
			continue
		}
		if ch == '/' && i+1 < len(src) && src[i+1] == '*' {
			for i += 2; i+1 < len(src) && !(src[i] == '*' && src[i+1] == '/'); i++ {
				if src[i] == '\n' {
					b.WriteByte('\n')
				}
			}
			if i+1 < len(src) {
				i += 2
			}
			b.WriteByte(' ')
			continue
		}
		b.WriteByte(ch)
		i++
	}
	return b.String()
}

// parseProbedPreprocessed parses preprocessed header output returned by a
// HeaderProbe without polluting RawPreamble, HasNonTrivialCode, or Includes.
// Function bodies (such as static inline definitions in system headers) are
// skipped during lexing, and declarations are filtered to wanted symbols plus
// their transitive types.
func parseProbedPreprocessed(src string, wanted []string) *PreambleDecls {
	all := newPreambleDecls()
	cleaned := stripCCommentsAndJoinLines(src)
	var declLines []string
	for _, line := range strings.Split(cleaned, "\n") {
		if trimmed := strings.TrimSpace(line); strings.HasPrefix(trimmed, "#") {
			parsePreprocessorLine(trimmed, all)
		} else {
			declLines = append(declLines, line)
		}
	}
	p := &cDeclParser{toks: lexProbedTokens(strings.Join(declLines, "\n")), out: all}
	p.parseAll()
	return filterProbedDecls(all, wanted)
}

func filterProbedDecls(all *PreambleDecls, wanted []string) *PreambleDecls {
	out := newPreambleDecls()
	if all == nil {
		return out
	}
	want := make(map[string]bool, len(wanted)*2)
	for _, s := range wanted {
		want[s] = true
		for _, pfx := range []string{"sizeof_", "struct_", "union_", "enum_"} {
			if rest, ok := strings.CutPrefix(s, pfx); ok {
				want[rest] = true
				for _, pfx2 := range []string{"struct_", "union_", "enum_"} {
					if rest2, ok2 := strings.CutPrefix(rest, pfx2); ok2 {
						want[rest2] = true
					}
				}
			}
		}
	}

	// Keep transitive type dependencies of any retained symbol.
	seenType := make(map[string]bool)
	var keepType func(ct CType)
	keepType = func(ct CType) {
		switch {
		case ct.IsStruct && ct.Tag != "":
			key := "struct:" + ct.Tag
			if seenType[key] {
				return
			}
			seenType[key] = true
			if sd, ok := all.Structs[ct.Tag]; ok {
				cp := *sd
				cp.Fields = slices.Clone(sd.Fields)
				out.Structs[ct.Tag] = &cp
				for _, f := range sd.Fields {
					keepType(f.Type)
				}
			}
		case ct.IsUnion && ct.Tag != "":
			key := "union:" + ct.Tag
			if seenType[key] {
				return
			}
			seenType[key] = true
			if ud, ok := all.Unions[ct.Tag]; ok {
				cp := *ud
				cp.Fields = slices.Clone(ud.Fields)
				out.Unions[ct.Tag] = &cp
				for _, f := range ud.Fields {
					keepType(f.Type)
				}
			}
		case ct.IsEnum && ct.Tag != "":
			if ed, ok := all.Enums[ct.Tag]; ok {
				cp := *ed
				cp.Order = slices.Clone(ed.Order)
				cp.Values = make(map[string]int64, len(ed.Values))
				for ek, ev := range ed.Values {
					cp.Values[ek] = ev
				}
				out.Enums[ct.Tag] = &cp
			}
		default:
			if ct.Base != "" && !seenType["td:"+ct.Base] {
				if td, ok := all.Typedefs[ct.Base]; ok {
					seenType["td:"+ct.Base] = true
					out.Typedefs[ct.Base] = td
					keepType(td)
				}
			}
		}
	}

	for name, fn := range all.Funcs {
		if len(want) > 0 && !want[name] {
			continue
		}
		cp := *fn
		cp.Params = slices.Clone(fn.Params)
		// Probed declarations come from external headers and never synthesize
		// companion static wrappers in _llgo_cgo_preamble.c.
		cp.HasBody = false
		cp.IsStatic = false
		out.Funcs[name] = &cp
		if !cp.IsVoid {
			keepType(cp.Return)
		}
		for _, param := range cp.Params {
			keepType(param.Type)
		}
	}
	for name, v := range all.Vars {
		if len(want) > 0 && !want[name] {
			continue
		}
		cp := *v
		out.Vars[name] = &cp
		keepType(cp.Type)
	}
	for name, c := range all.Consts {
		if len(want) > 0 && !want[name] {
			continue
		}
		cp := *c
		out.Consts[name] = &cp
	}
	for name := range all.Typedefs {
		if len(want) == 0 || want[name] {
			keepType(CType{Base: name})
		}
	}
	for name := range all.Structs {
		if len(want) == 0 || want[name] {
			keepType(CType{IsStruct: true, Tag: name})
		}
	}
	for name := range all.Unions {
		if len(want) == 0 || want[name] {
			keepType(CType{IsUnion: true, Tag: name})
		}
	}
	for name := range all.Enums {
		if len(want) == 0 || want[name] {
			keepType(CType{IsEnum: true, Tag: name})
		}
	}
	return out
}

// lexProbedTokens tokenizes preprocessed header declarations while skipping
// function-body `{ ... }` blocks directly over raw bytes so huge static inline
// system headers do not allocate tokens for body statements.
func lexProbedTokens(src string) []string {
	var toks []string
	lastTok := ""
	expectTagBody := false
	for i := 0; i < len(src); {
		ch := src[i]
		if strings.IndexByte(" \t\r\n", ch) >= 0 {
			i++
			continue
		}
		if ch == '{' && lastTok == ")" && !expectTagBody {
			// Skip function body without tokenizing its statements.
			depth := 1
			var quote byte
			for i++; i < len(src) && depth > 0; i++ {
				c := src[i]
				if quote != 0 {
					if c == '\\' && i+1 < len(src) {
						i++
						continue
					}
					if c == quote {
						quote = 0
					}
					continue
				}
				switch c {
				case '"', '\'':
					quote = c
				case '{':
					depth++
				case '}':
					depth--
				}
			}
			toks = append(toks, "{", "}")
			lastTok = "}"
			continue
		}
		if ch == '"' || ch == '\'' {
			start := i
			for i++; i < len(src); i++ {
				if src[i] == '\\' && i+1 < len(src) {
					i++
					continue
				}
				if src[i] == ch {
					i++
					break
				}
			}
			t := src[start:i]
			toks = append(toks, t)
			lastTok = t
			continue
		}
		if ch == '.' && i+2 < len(src) && src[i+1] == '.' && src[i+2] == '.' {
			toks = append(toks, "...")
			lastTok = "..."
			i += 3
			continue
		}
		if isCIdentStart(ch) || (ch >= '0' && ch <= '9') {
			start := i
			for i++; i < len(src) && (isCIdentPart(src[i]) || (ch >= '0' && ch <= '9' && src[i] == '.')); i++ {
			}
			t := src[start:i]
			if t == "struct" || t == "union" || t == "enum" {
				expectTagBody = true
			}
			toks = append(toks, t)
			lastTok = t
			continue
		}
		t := string(ch)
		if t == "{" || t == ";" || t == "(" {
			if t != "(" || lastTok != "__attribute__" && lastTok != "__attribute" && lastTok != "__declspec" {
				if t == "{" || t == ";" {
					expectTagBody = false
				}
			}
		}
		toks = append(toks, t)
		lastTok = t
		i++
	}
	return toks
}

func parsePreprocessorLine(line string, out *PreambleDecls) {
	rest := strings.TrimSpace(line[1:])
	if inc, ok := strings.CutPrefix(rest, "include"); ok {
		if inc = strings.TrimSpace(inc); inc != "" && !slices.Contains(out.Includes, inc) {
			out.Includes = append(out.Includes, inc)
		}
		return
	}
	if body, ok := strings.CutPrefix(rest, "define"); ok {
		body = strings.TrimSpace(body)
		i := 0
		for i < len(body) && isCIdentPart(body[i]) {
			i++
		}
		if i == 0 || (i < len(body) && body[i] == '(') {
			return
		}
		name := body[:i]
		val := strings.TrimSpace(body[i:])
		if val == "" {
			return
		}
		if goExpr, ok := parseSimpleCConstExpr(val); ok {
			out.Consts[name] = &CConstDecl{Name: name, GoExpr: goExpr}
			return
		}
		if n, ok := evalCConstInt(lexCTokens(val), out.Consts); ok {
			out.Consts[name] = &CConstDecl{Name: name, GoExpr: strconv.FormatInt(n, 10)}
		}
	}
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

func parseSimpleCConstExpr(val string) (string, bool) {
	s := strings.TrimSpace(val)
	for strings.HasPrefix(s, "(") && strings.HasSuffix(s, ")") && balancedParens(s[1:len(s)-1]) {
		s = strings.TrimSpace(s[1 : len(s)-1])
	}
	if s == "" {
		return "", false
	}
	if len(s) >= 2 && s[0] == '"' && s[len(s)-1] == '"' {
		_, err := strconv.Unquote(s)
		return s, err == nil
	}
	if len(s) >= 3 && s[0] == '\'' && s[len(s)-1] == '\'' {
		return s, true
	}
	sign, num := "", s
	if num[0] == '+' || num[0] == '-' {
		sign, num = num[:1], strings.TrimSpace(num[1:])
	}
	if trimmed := strings.TrimRight(num, "uUlL"); trimmed != "" {
		if _, err := strconv.ParseUint(trimmed, 0, 64); err == nil {
			return sign + trimmed, true
		}
	}
	if trimmed := strings.TrimRight(num, "fFlL"); trimmed != "" && strings.ContainsAny(trimmed, ".eE") {
		if _, err := strconv.ParseFloat(trimmed, 64); err == nil {
			return sign + trimmed, true
		}
	}
	if left, right, ok := strings.Cut(s, "<<"); ok {
		if l, lok := parseSimpleCConstExpr(left); lok {
			if r, rok := parseSimpleCConstExpr(right); rok {
				return fmt.Sprintf("(%s << %s)", l, r), true
			}
		}
	}
	return "", false
}

func balancedParens(s string) bool {
	depth := 0
	for i := range len(s) {
		if s[i] == '(' {
			depth++
		} else if s[i] == ')' {
			if depth--; depth < 0 {
				return false
			}
		}
	}
	return depth == 0
}

func lexCTokens(src string) []string {
	var toks []string
	for i := 0; i < len(src); {
		ch := src[i]
		if strings.IndexByte(" \t\r\n", ch) >= 0 {
			i++
			continue
		}
		if ch == '"' || ch == '\'' {
			start := i
			for i++; i < len(src); i++ {
				if src[i] == '\\' && i+1 < len(src) {
					i++
					continue
				}
				if src[i] == ch {
					i++
					break
				}
			}
			toks = append(toks, src[start:i])
			continue
		}
		if ch == '.' && i+2 < len(src) && src[i+1] == '.' && src[i+2] == '.' {
			toks = append(toks, "...")
			i += 3
			continue
		}
		if isCIdentStart(ch) || (ch >= '0' && ch <= '9') {
			start := i
			for i++; i < len(src) && (isCIdentPart(src[i]) || (ch >= '0' && ch <= '9' && src[i] == '.')); i++ {
			}
			toks = append(toks, src[start:i])
			continue
		}
		toks = append(toks, string(ch))
		i++
	}
	return toks
}

func isCIdentStart(c byte) bool { return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_' }
func isCIdentPart(c byte) bool  { return isCIdentStart(c) || (c >= '0' && c <= '9') }

type cDeclParser struct {
	toks []string
	pos  int
	out  *PreambleDecls
}

func (p *cDeclParser) eof() bool { return p.pos >= len(p.toks) }
func (p *cDeclParser) peek() string {
	if p.eof() {
		return ""
	}
	return p.toks[p.pos]
}
func (p *cDeclParser) next() string {
	if p.eof() {
		return ""
	}
	t := p.toks[p.pos]
	p.pos++
	return t
}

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

func (p *cDeclParser) parseAll() {
	for !p.eof() {
		if p.peek() == ";" {
			p.next()
			continue
		}
		start := p.pos
		p.parseTopDecl()
		if p.pos == start {
			p.next()
		}
	}
}

func (p *cDeclParser) parseTopDecl() {
	p.skipAttributes()
	var isTypedef, isExtern, isStatic bool
	for !p.eof() {
		switch p.peek() {
		case "typedef":
			isTypedef = true
			p.next()
		case "extern":
			isExtern = true
			p.next()
			if strings.HasPrefix(p.peek(), "\"") {
				p.next()
				if p.peek() == "{" {
					p.next()
					for !p.eof() && p.peek() != "}" {
						before := p.pos
						p.parseTopDecl()
						if p.pos == before {
							p.next()
						}
					}
					if p.peek() == "}" {
						p.next()
					}
					return
				}
			}
		case "static":
			isStatic = true
			p.next()
		case "inline", "__inline", "__inline__", "register", "auto", "__extension__":
			p.next()
		default:
			goto doneSpec
		}
	}
doneSpec:
	base, ok := p.parseBaseType()
	if !ok {
		p.skipToSync()
		return
	}
	if p.peek() == ";" {
		p.next()
		return
	}

	for !p.eof() {
		ct := base
		for p.peek() == "*" || p.peek() == "const" || p.peek() == "volatile" || p.peek() == "restrict" || p.peek() == "__restrict" {
			if p.next() == "*" {
				ct.Pointer++
			}
		}
		p.skipAttributes()
		if p.peek() == "(" {
			p.skipBalanced("(", ")")
			p.skipBalanced("(", ")")
			p.skipToSync()
			return
		}
		if p.eof() || !isCIdentStart(p.peek()[0]) {
			p.skipToSync()
			return
		}
		name := p.next()
		if p.peek() == "[" {
			ct.ArrayDims, ct.UnresolvedArrayExpr = p.parseArrayDims(name, false)
		}
		if p.peek() == "(" {
			params, variadic := p.parseParamList()
			p.skipAttributes()
			hasBody := false
			if p.peek() == "{" {
				hasBody = true
				p.skipBalanced("{", "}")
				p.out.HasNonTrivialCode = true
			} else if p.peek() == ";" {
				p.next()
			}
			if !isTypedef {
				p.out.Funcs[name] = &CFuncDecl{
					Name: name, Return: ct, Params: params, Variadic: variadic,
					IsStatic: isStatic, HasBody: hasBody, IsVoid: ct.Base == "void" && ct.Pointer == 0,
				}
			}
			return
		}

		if isTypedef {
			p.out.Typedefs[name] = ct
		} else {
			if p.peek() == "=" {
				p.out.HasNonTrivialCode = true
				for !p.eof() && p.peek() != "," && p.peek() != ";" {
					if p.peek() == "{" {
						p.skipBalanced("{", "}")
					} else {
						p.next()
					}
				}
			}
			if !isExtern {
				p.out.HasNonTrivialCode = true
			}
			p.out.Vars[name] = &CVarDecl{Name: name, Type: ct, IsExtern: isExtern}
		}
		if p.peek() == "," {
			p.next()
			continue
		}
		if p.peek() == ";" {
			p.next()
		}
		return
	}
}

func (p *cDeclParser) parseBaseType() (CType, bool) {
	var ct CType
	for !p.eof() {
		switch p.peek() {
		case "const":
			ct.IsConst = true
			p.next()
		case "volatile", "restrict", "__restrict", "inline", "__inline", "__inline__":
			p.next()
		default:
			goto doneQual
		}
	}
doneQual:
	if p.eof() {
		return ct, false
	}
	switch p.peek() {
	case "struct", "union":
		isUnion := p.next() == "union"
		tag := ""
		if !p.eof() && isCIdentStart(p.peek()[0]) {
			tag = p.next()
		}
		if p.peek() == "{" {
			fields := p.parseStructFields()
			if tag == "" {
				tag = fmt.Sprintf("anon_%d", p.pos)
			}
			decl := &CStructDecl{Name: tag, IsUnion: isUnion, Fields: fields}
			if isUnion {
				p.out.Unions[tag] = decl
			} else {
				p.out.Structs[tag] = decl
			}
		}
		ct.IsStruct, ct.IsUnion, ct.Tag, ct.Base = !isUnion, isUnion, tag, tag
		return ct, true
	case "enum":
		p.next()
		tag := ""
		if !p.eof() && isCIdentStart(p.peek()[0]) {
			tag = p.next()
		}
		if p.peek() == "{" {
			ed := p.parseEnumBody(tag)
			if tag != "" {
				p.out.Enums[tag] = ed
			}
		}
		ct.IsEnum, ct.Tag, ct.Base = true, tag, tag
		return ct, true
	}

	var words []string
	for !p.eof() {
		tok := p.peek()
		switch tok {
		case "void", "bool", "_Bool", "char", "short", "int", "long", "signed", "unsigned", "float", "double", "_Complex":
			if tok == "unsigned" {
				ct.IsUnsigned = true
			}
			words = append(words, p.next())
		case "const":
			ct.IsConst = true
			p.next()
		case "volatile", "restrict", "__restrict":
			p.next()
		default:
			goto doneWords
		}
	}
doneWords:
	if len(words) > 0 {
		ct.Base = strings.Join(words, " ")
		return ct, true
	}
	tok := p.peek()
	if !p.eof() && isCIdentStart(tok[0]) && !isCStmtKeyword(tok) {
		ct.Base = p.next()
		for p.peek() == "const" || p.peek() == "volatile" {
			if p.next() == "const" {
				ct.IsConst = true
			}
		}
		return ct, true
	}
	return ct, false
}

func isCStmtKeyword(tok string) bool {
	switch tok {
	case "return", "if", "else", "for", "while", "do", "switch", "case", "default", "break", "continue", "goto":
		return true
	}
	return false
}

func (p *cDeclParser) parseStructFields() []CField {
	p.next() // '{'
	var fields []CField
	for !p.eof() && p.peek() != "}" {
		if p.peek() == ";" {
			p.next()
			continue
		}
		before := p.pos
		base, ok := p.parseBaseType()
		if !ok {
			for !p.eof() && p.peek() != ";" && p.peek() != "}" {
				p.next()
			}
			if p.peek() == ";" {
				p.next()
			}
			continue
		}
		for !p.eof() && p.peek() != ";" && p.peek() != "}" {
			ft := base
			for p.peek() == "*" || p.peek() == "const" || p.peek() == "volatile" {
				if p.next() == "*" {
					ft.Pointer++
				}
			}
			if !p.eof() && isCIdentStart(p.peek()[0]) {
				fname := p.next()
				if p.peek() == "[" {
					ft.ArrayDims, ft.UnresolvedArrayExpr = p.parseArrayDims(fname, false)
				}
				if p.peek() == ":" {
					p.next()
					p.next()
				}
				fields = append(fields, CField{Name: fname, Type: ft})
			}
			if p.peek() != "," {
				break
			}
			p.next()
		}
		if p.peek() == ";" {
			p.next()
		}
		if p.pos == before {
			p.next()
		}
	}
	if p.peek() == "}" {
		p.next()
	}
	return fields
}

func (p *cDeclParser) parseEnumBody(tag string) *CEnumDecl {
	ed := &CEnumDecl{Name: tag, Values: make(map[string]int64)}
	p.next() // '{'
	var nextVal int64
	for !p.eof() && p.peek() != "}" {
		if p.peek() == "," || !isCIdentStart(p.peek()[0]) {
			p.next()
			continue
		}
		name := p.next()
		val := nextVal
		if p.peek() == "=" {
			p.next()
			var parts []string
			for !p.eof() && p.peek() != "," && p.peek() != "}" {
				parts = append(parts, p.next())
			}
			if n, ok := evalCConstInt(parts, p.out.Consts); ok {
				val = n
			}
		}
		ed.Values[name] = val
		ed.Order = append(ed.Order, name)
		p.out.Consts[name] = &CConstDecl{Name: name, GoExpr: strconv.FormatInt(val, 10), IsEnum: true}
		nextVal = val + 1
	}
	if p.peek() == "}" {
		p.next()
	}
	return ed
}

func (p *cDeclParser) parseArrayDims(declName string, isParam bool) ([]int64, string) {
	var dims []int64
	var unresolved string
	for p.peek() == "[" {
		p.next() // '['
		var exprToks []string
		depth := 1
		for !p.eof() && depth > 0 {
			tok := p.next()
			if tok == "[" {
				depth++
				exprToks = append(exprToks, tok)
			} else if tok == "]" {
				depth--
				if depth > 0 {
					exprToks = append(exprToks, tok)
				}
			} else {
				exprToks = append(exprToks, tok)
			}
		}
		if isParam {
			dims = append(dims, 0)
			continue
		}
		if len(exprToks) == 0 {
			// C99 flexible array member `T data[]`.
			dims = append(dims, 0)
			continue
		}
		if v, ok := evalCConstInt(exprToks, p.out.Consts); ok && v > 0 {
			dims = append(dims, v)
		} else {
			exprStr := strings.Join(exprToks, " ")
			if unresolved == "" {
				unresolved = exprStr
			}
			p.out.Errors = append(p.out.Errors, fmt.Sprintf("unresolved or non-positive C array length [%s] on %s", exprStr, declName))
		}
	}
	return dims, unresolved
}

func (p *cDeclParser) parseParamList() ([]CParam, bool) {
	p.next() // '('
	var params []CParam
	variadic := false
	for !p.eof() && p.peek() != ")" {
		if p.peek() == "..." {
			variadic = true
			p.next()
			if p.peek() == "," {
				p.next()
			}
			continue
		}
		before := p.pos
		pt, ok := p.parseBaseType()
		if !ok {
			for !p.eof() && p.peek() != "," && p.peek() != ")" {
				p.next()
			}
			if p.peek() == "," {
				p.next()
			}
			continue
		}
		for p.peek() == "*" || p.peek() == "const" || p.peek() == "volatile" || p.peek() == "restrict" || p.peek() == "__restrict" {
			if p.next() == "*" {
				pt.Pointer++
			}
		}
		pname := ""
		if p.peek() == "(" {
			p.skipBalanced("(", ")")
			p.skipBalanced("(", ")")
			pt = CType{Base: "void", Pointer: 1}
		} else if !p.eof() && p.peek() != "," && p.peek() != ")" && isCIdentStart(p.peek()[0]) {
			pname = p.next()
		}
		if p.peek() == "[" {
			p.parseArrayDims(pname, true)
			pt.Pointer++
		}
		if len(params) == 0 && pt.Base == "void" && pt.Pointer == 0 && pname == "" && p.peek() == ")" {
			break
		}
		params = append(params, CParam{Name: pname, Type: pt})
		if p.peek() == "," {
			p.next()
		}
		if p.pos == before {
			p.next()
		}
	}
	if p.peek() == ")" {
		p.next()
	}
	return params, variadic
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

type stdSig struct {
	ret      CType
	params   []CType
	variadic bool
}

var builtinStdlibTable = func() map[string]stdSig {
	cInt, cUInt := CType{Base: "int"}, CType{Base: "unsigned int"}
	cLong, cLL := CType{Base: "long"}, CType{Base: "long long"}
	cSize, cSSize := CType{Base: "size_t"}, CType{Base: "ssize_t"}
	cDouble, cFloat, cVoid := CType{Base: "double"}, CType{Base: "float"}, CType{Base: "void"}
	cVP, cCVP := CType{Base: "void", Pointer: 1}, CType{Base: "void", Pointer: 1, IsConst: true}
	cCP, cCCP := CType{Base: "char", Pointer: 1}, CType{Base: "char", Pointer: 1, IsConst: true}
	cCPP := CType{Base: "char", Pointer: 2}

	m := map[string]stdSig{
		"puts": {cInt, []CType{cCCP}, false}, "putchar": {cInt, []CType{cInt}, false},
		"printf": {cInt, []CType{cCCP}, true}, "snprintf": {cInt, []CType{cCP, cSize, cCCP}, true},
		"fflush": {cInt, []CType{cVP}, false},
		"abs":    {cInt, []CType{cInt}, false}, "labs": {cLong, []CType{cLong}, false}, "llabs": {cLL, []CType{cLL}, false},
		"atoi": {cInt, []CType{cCCP}, false}, "atol": {cLong, []CType{cCCP}, false}, "atof": {cDouble, []CType{cCCP}, false},
		"malloc": {cVP, []CType{cSize}, false}, "calloc": {cVP, []CType{cSize, cSize}, false},
		"realloc": {cVP, []CType{cVP, cSize}, false}, "free": {cVoid, []CType{cVP}, false},
		"exit": {cVoid, []CType{cInt}, false}, "getenv": {cCP, []CType{cCCP}, false},
		"strtol": {cLong, []CType{cCCP, cCPP, cInt}, false}, "strtod": {cDouble, []CType{cCCP, cCPP}, false},
		"strlen": {cSize, []CType{cCCP}, false}, "strnlen": {cSize, []CType{cCCP, cSize}, false},
		"strcmp": {cInt, []CType{cCCP, cCCP}, false}, "strncmp": {cInt, []CType{cCCP, cCCP, cSize}, false},
		"memcpy": {cVP, []CType{cVP, cCVP, cSize}, false}, "memmove": {cVP, []CType{cVP, cCVP, cSize}, false},
		"memset": {cVP, []CType{cVP, cInt, cSize}, false}, "memcmp": {cInt, []CType{cCVP, cCVP, cSize}, false},
		"strdup": {cCP, []CType{cCCP}, false},
		"write":  {cSSize, []CType{cInt, cCVP, cSize}, false}, "read": {cSSize, []CType{cInt, cVP, cSize}, false},
		"close": {cInt, []CType{cInt}, false}, "getpid": {cInt, nil, false},
		"usleep": {cInt, []CType{cUInt}, false}, "sleep": {cUInt, []CType{cUInt}, false},
		"fma": {cDouble, []CType{cDouble, cDouble, cDouble}, false},
	}
	for _, fn := range []string{"sqrt", "sin", "cos", "tan", "fabs", "floor", "ceil", "exp", "log", "log10", "log2", "round", "trunc"} {
		m[fn] = stdSig{cDouble, []CType{cDouble}, false}
	}
	for _, fn := range []string{"sqrtf", "sinf", "cosf", "tanf", "fabsf", "floorf", "ceilf"} {
		m[fn] = stdSig{cFloat, []CType{cFloat}, false}
	}
	for _, fn := range []string{"pow", "atan2", "fmod", "hypot", "copysign"} {
		m[fn] = stdSig{cDouble, []CType{cDouble, cDouble}, false}
	}
	for _, fn := range []string{"isalnum", "isalpha", "isdigit", "isspace", "isupper", "islower", "tolower", "toupper"} {
		m[fn] = stdSig{cInt, []CType{cInt}, false}
	}
	return m
}()

func builtinStdlibFunc(name string) (*CFuncDecl, bool) {
	sig, ok := builtinStdlibTable[name]
	if !ok {
		return nil, false
	}
	ps := make([]CParam, len(sig.params))
	for i, t := range sig.params {
		ps[i] = CParam{Name: fmt.Sprintf("p%d", i), Type: t}
	}
	return &CFuncDecl{
		Name: name, Return: sig.ret, Params: ps, Variadic: sig.variadic,
		IsVoid: sig.ret.Base == "void" && sig.ret.Pointer == 0,
	}, true
}

// astWalkHook customizes walkScopedFile. Returning (repl, descend) lets callers
// either inspect read-only (return e, true) or rewrite subtrees in place.
type astWalkHook func(e ast.Expr, inCall bool, assignArity int, sc *scopeTracker) (ast.Expr, bool)

// walkScopedFile performs a single lexically-scoped walk of file, tracking
// variable shadowing and assignment/return arity for both read-only analysis
// (mutate=false) and AST rewriting (mutate=true).
func walkScopedFile(file *ast.File, mutate bool, hook astWalkHook) {
	if file == nil {
		return
	}
	sc := newScopeTracker(file)
	var retCounts []int
	curRet := func() int {
		if len(retCounts) == 0 {
			return 0
		}
		return retCounts[len(retCounts)-1]
	}

	var walkExpr func(ast.Expr, bool, int) ast.Expr
	var walkStmt func(ast.Stmt)
	var walkBlock func(*ast.BlockStmt)

	walkFields := func(fl *ast.FieldList) {
		if fl == nil {
			return
		}
		for _, f := range fl.List {
			r := walkExpr(f.Type, false, 0)
			if mutate {
				f.Type = r
			}
		}
	}

	setExpr := func(dst *ast.Expr, inCall bool, arity int) {
		r := walkExpr(*dst, inCall, arity)
		if mutate {
			*dst = r
		}
	}

	walkExpr = func(e ast.Expr, inCall bool, arity int) ast.Expr {
		if e == nil {
			return nil
		}
		repl, descend := hook(e, inCall, arity, sc)
		if mutate {
			e = repl
		}
		if !descend || e == nil {
			return e
		}
		switch x := e.(type) {
		case *ast.CallExpr:
			setExpr(&x.Fun, true, arity)
			for i := range x.Args {
				setExpr(&x.Args[i], false, 0)
			}
		case *ast.ParenExpr:
			setExpr(&x.X, inCall, arity)
		case *ast.StarExpr:
			setExpr(&x.X, false, 0)
		case *ast.SelectorExpr:
			setExpr(&x.X, false, 0)
		case *ast.UnaryExpr:
			setExpr(&x.X, false, 0)
		case *ast.BinaryExpr:
			setExpr(&x.X, false, 0)
			setExpr(&x.Y, false, 0)
		case *ast.IndexExpr:
			setExpr(&x.X, false, 0)
			setExpr(&x.Index, false, 0)
		case *ast.IndexListExpr:
			setExpr(&x.X, false, 0)
			for i := range x.Indices {
				setExpr(&x.Indices[i], false, 0)
			}
		case *ast.SliceExpr:
			setExpr(&x.X, false, 0)
			setExpr(&x.Low, false, 0)
			setExpr(&x.High, false, 0)
			setExpr(&x.Max, false, 0)
		case *ast.TypeAssertExpr:
			setExpr(&x.X, false, 0)
			setExpr(&x.Type, false, 0)
		case *ast.CompositeLit:
			setExpr(&x.Type, false, 0)
			for i := range x.Elts {
				setExpr(&x.Elts[i], false, 0)
			}
		case *ast.KeyValueExpr:
			setExpr(&x.Key, false, 0)
			setExpr(&x.Value, false, 0)
		case *ast.ArrayType:
			setExpr(&x.Len, false, 0)
			setExpr(&x.Elt, false, 0)
		case *ast.StructType:
			walkFields(x.Fields)
		case *ast.InterfaceType:
			walkFields(x.Methods)
		case *ast.MapType:
			setExpr(&x.Key, false, 0)
			setExpr(&x.Value, false, 0)
		case *ast.ChanType:
			setExpr(&x.Value, false, 0)
		case *ast.Ellipsis:
			setExpr(&x.Elt, false, 0)
		case *ast.FuncType:
			walkFields(x.TypeParams)
			walkFields(x.Params)
			walkFields(x.Results)
		case *ast.FuncLit:
			sc.push()
			walkFields(x.Type.TypeParams)
			sc.declareFieldList(x.Type.TypeParams)
			walkFields(x.Type.Params)
			sc.declareFieldList(x.Type.Params)
			walkFields(x.Type.Results)
			sc.declareFieldList(x.Type.Results)
			retCounts = append(retCounts, countFieldListResults(x.Type.Results))
			walkBlock(x.Body)
			retCounts = retCounts[:len(retCounts)-1]
			sc.pop()
		}
		return e
	}

	walkBlock = func(b *ast.BlockStmt) {
		if b == nil {
			return
		}
		sc.push()
		for _, st := range b.List {
			walkStmt(st)
		}
		sc.pop()
	}

	walkStmt = func(s ast.Stmt) {
		if s == nil {
			return
		}
		switch st := s.(type) {
		case *ast.BlockStmt:
			walkBlock(st)
		case *ast.DeclStmt:
			if gd, ok := st.Decl.(*ast.GenDecl); ok {
				for _, sp := range gd.Specs {
					switch v := sp.(type) {
					case *ast.ValueSpec:
						setExpr(&v.Type, false, 0)
						arity := 0
						if len(v.Values) == 1 && (len(v.Names) == 1 || len(v.Names) == 2) {
							arity = len(v.Names)
						}
						for i := range v.Values {
							setExpr(&v.Values[i], false, arity)
						}
						for _, n := range v.Names {
							sc.declare(n.Name)
						}
					case *ast.TypeSpec:
						if v.Name != nil {
							sc.declare(v.Name.Name)
						}
						setExpr(&v.Type, false, 0)
					}
				}
			}
		case *ast.ExprStmt:
			setExpr(&st.X, false, 0)
		case *ast.SendStmt:
			setExpr(&st.Chan, false, 0)
			setExpr(&st.Value, false, 0)
		case *ast.IncDecStmt:
			setExpr(&st.X, false, 0)
		case *ast.AssignStmt:
			arity := 0
			if len(st.Rhs) == 1 && (len(st.Lhs) == 1 || len(st.Lhs) == 2) {
				arity = len(st.Lhs)
			}
			for i := range st.Rhs {
				setExpr(&st.Rhs[i], false, arity)
			}
			for i, lhs := range st.Lhs {
				if st.Tok == token.DEFINE {
					if id, ok := lhs.(*ast.Ident); ok {
						sc.declare(id.Name)
						continue
					}
				}
				setExpr(&st.Lhs[i], false, 0)
			}
		case *ast.GoStmt:
			if r, ok := walkExpr(st.Call, false, 0).(*ast.CallExpr); ok && mutate {
				st.Call = r
			}
		case *ast.DeferStmt:
			if r, ok := walkExpr(st.Call, false, 0).(*ast.CallExpr); ok && mutate {
				st.Call = r
			}
		case *ast.ReturnStmt:
			arity := 0
			if len(st.Results) == 1 {
				if rc := curRet(); rc == 1 || rc == 2 {
					arity = rc
				}
			}
			for i := range st.Results {
				setExpr(&st.Results[i], false, arity)
			}
		case *ast.LabeledStmt:
			walkStmt(st.Stmt)
		case *ast.IfStmt:
			sc.push()
			walkStmt(st.Init)
			setExpr(&st.Cond, false, 0)
			walkBlock(st.Body)
			walkStmt(st.Else)
			sc.pop()
		case *ast.SwitchStmt:
			sc.push()
			walkStmt(st.Init)
			setExpr(&st.Tag, false, 0)
			walkBlock(st.Body)
			sc.pop()
		case *ast.TypeSwitchStmt:
			sc.push()
			walkStmt(st.Init)
			walkStmt(st.Assign)
			walkBlock(st.Body)
			sc.pop()
		case *ast.CaseClause:
			for i := range st.List {
				setExpr(&st.List[i], false, 0)
			}
			sc.push()
			for _, b := range st.Body {
				walkStmt(b)
			}
			sc.pop()
		case *ast.SelectStmt:
			walkBlock(st.Body)
		case *ast.CommClause:
			sc.push()
			walkStmt(st.Comm)
			for _, b := range st.Body {
				walkStmt(b)
			}
			sc.pop()
		case *ast.ForStmt:
			sc.push()
			walkStmt(st.Init)
			setExpr(&st.Cond, false, 0)
			walkStmt(st.Post)
			walkBlock(st.Body)
			sc.pop()
		case *ast.RangeStmt:
			sc.push()
			setExpr(&st.X, false, 0)
			if st.Tok == token.DEFINE {
				if id, ok := st.Key.(*ast.Ident); ok {
					sc.declare(id.Name)
				}
				if id, ok := st.Value.(*ast.Ident); ok {
					sc.declare(id.Name)
				}
			} else {
				setExpr(&st.Key, false, 0)
				setExpr(&st.Value, false, 0)
			}
			walkBlock(st.Body)
			sc.pop()
		}
	}

	for _, decl := range file.Decls {
		switch d := decl.(type) {
		case *ast.FuncDecl:
			sc.push()
			walkFields(d.Recv)
			sc.declareFieldList(d.Recv)
			walkFields(d.Type.TypeParams)
			sc.declareFieldList(d.Type.TypeParams)
			walkFields(d.Type.Params)
			sc.declareFieldList(d.Type.Params)
			walkFields(d.Type.Results)
			sc.declareFieldList(d.Type.Results)
			retCounts = append(retCounts, countFieldListResults(d.Type.Results))
			walkBlock(d.Body)
			retCounts = retCounts[:len(retCounts)-1]
			sc.pop()
		case *ast.GenDecl:
			if d.Tok == token.IMPORT {
				continue
			}
			for _, sp := range d.Specs {
				switch v := sp.(type) {
				case *ast.TypeSpec:
					sc.push()
					walkFields(v.TypeParams)
					sc.declareFieldList(v.TypeParams)
					setExpr(&v.Type, false, 0)
					sc.pop()
				case *ast.ValueSpec:
					setExpr(&v.Type, false, 0)
					for i := range v.Values {
						setExpr(&v.Values[i], false, 0)
					}
				}
			}
		}
	}
}

func collectCRefs(filename string, file *ast.File) []CRef {
	var refs []CRef
	walkScopedFile(file, false, func(e ast.Expr, inCall bool, arity int, sc *scopeTracker) (ast.Expr, bool) {
		if sc.isShadowed("C") {
			return e, true
		}
		switch x := e.(type) {
		case *ast.StarExpr:
			if sel, ok := x.X.(*ast.SelectorExpr); ok {
				if id, ok := sel.X.(*ast.Ident); ok && id.Name == "C" && sel.Sel.Name == "void" {
					refs = append(refs, CRef{File: filename, Name: "void", Pos: sel.Pos(), IsPtrVoid: true})
					return e, false
				}
			}
		case *ast.SelectorExpr:
			if id, ok := x.X.(*ast.Ident); ok && id.Name == "C" {
				refs = append(refs, CRef{
					File: filename, Name: x.Sel.Name, Pos: x.Pos(), InCall: inCall,
					UsesErrno: arity == 2 && inCall, InSingleAssign: arity == 1 && inCall,
				})
				return e, false
			}
		}
		return e, true
	})
	return refs
}

func countFieldListResults(fl *ast.FieldList) int {
	if fl == nil {
		return 0
	}
	n := 0
	for _, f := range fl.List {
		n += max(len(f.Names), 1)
	}
	return n
}

type scopeTracker struct{ scopes []map[string]bool }

func newScopeTracker(file *ast.File) *scopeTracker {
	top := make(map[string]bool)
	for _, decl := range file.Decls {
		switch d := decl.(type) {
		case *ast.FuncDecl:
			if d.Recv == nil && d.Name != nil {
				top[d.Name.Name] = true
			}
		case *ast.GenDecl:
			if d.Tok == token.IMPORT {
				continue
			}
			for _, s := range d.Specs {
				switch sp := s.(type) {
				case *ast.TypeSpec:
					if sp.Name != nil {
						top[sp.Name.Name] = true
					}
				case *ast.ValueSpec:
					for _, n := range sp.Names {
						top[n.Name] = true
					}
				}
			}
		}
	}
	return &scopeTracker{scopes: []map[string]bool{top}}
}

func (s *scopeTracker) push() { s.scopes = append(s.scopes, make(map[string]bool)) }
func (s *scopeTracker) pop()  { s.scopes = s.scopes[:len(s.scopes)-1] }
func (s *scopeTracker) declare(name string) {
	if name != "" && name != "_" {
		s.scopes[len(s.scopes)-1][name] = true
	}
}
func (s *scopeTracker) declareFieldList(fl *ast.FieldList) {
	if fl == nil {
		return
	}
	for _, f := range fl.List {
		for _, n := range f.Names {
			s.declare(n.Name)
		}
	}
}
func (s *scopeTracker) isShadowed(name string) bool {
	for i := len(s.scopes) - 1; i >= 0; i-- {
		if s.scopes[i][name] {
			return true
		}
	}
	return false
}

func validateExportDirective(
	filename string, d directive.Directive, spec *target.Spec, fset *token.FileSet,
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
	if !ast.IsExported(fn.Name.Name) {
		addErr("LLGO0163", span, fmt.Sprintf("cannot //export unexported Go function %s", fn.Name.Name),
			fmt.Sprintf("rename %s to an exported identifier", fn.Name.Name))
		return
	}
	if prev, dup := seenExports[d.LinkTarget]; dup {
		addErr("LLGO0164", span, fmt.Sprintf("duplicate //export symbol %q (previously declared at %s)", d.LinkTarget, prev), "")
		return
	}
	if fn.Body == nil {
		addErr("LLGO0165", span, fmt.Sprintf("//export function %s must have a body", fn.Name.Name), "")
		return
	}

	ef := ExportFunc{File: filename, GoName: fn.Name.Name, ExportName: d.LinkTarget, Pos: d.Pos}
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
