package cgo

import (
	"context"
	"fmt"
	"go/ast"
	"go/token"
	"slices"
	"strings"

	"github.com/xgo-dev/llgo/diag"
	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/parser"
	"github.com/xgo-dev/llgo/target"
)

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
	CRefMacro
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
	CallConv   directive.CallConv
	Pos        token.Pos
	Params     []ExportParam
	Results    []ExportParam
}

// PackageAnalysis holds CGo analysis for a single package.
type PackageAnalysis struct {
	Mode            Mode
	DataModel       DataModel
	Target          *target.Spec
	Preamble        *PreambleDecls
	FilePreambles   []*FilePreamble
	ScopedStaticKey map[string]map[string]string
	StaticKeyOwner  map[string]*FilePreamble
	Refs            []CRef
	Exports         []ExportFunc
	Helpers         map[string]bool
	Funcs           map[string]*CFuncDecl
	FuncPtrs        map[string]bool
	ErrnoFuncs      map[string]bool
	Vars            map[string]*CVarDecl
	Types           map[string]CRefKind
	Consts          map[string]*CConstDecl
	Macros          map[string]*CMacroDecl
	Sizeofs         map[string]string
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
		Funcs: make(map[string]*CFuncDecl), FuncPtrs: make(map[string]bool), ErrnoFuncs: make(map[string]bool),
		Vars: make(map[string]*CVarDecl), Types: make(map[string]CRefKind),
		Consts: make(map[string]*CConstDecl), Macros: make(map[string]*CMacroDecl),
		Sizeofs: make(map[string]string),
	}
	if len(files) == 0 {
		return pa, nil
	}

	var bag diag.Bag
	ordered := sortedParsedFiles(files)

	var preambleSpan diag.Span
	fileSpans := make(map[string]diag.Span)
	for _, pf := range ordered {
		if pf == nil || pf.AST == nil {
			continue
		}
		if raw := ExtractPreambleText(pf.AST); raw != "" {
			sp := spanFromTokenPos(opts.Fset, pf.Filename, findImportCPreamble(pf.AST).Pos())
			fileSpans[pf.Filename] = sp
			if !preambleSpan.IsValid() {
				preambleSpan = sp
			}
			parsed := ParseCPreamble(raw)
			for _, perr := range parsed.Errors {
				bag.Add(diag.Diagnostic{Code: "LLGO0156", Severity: diag.SeverityError, Span: sp, Message: perr})
			}
			parsed.Errors = nil
			fp := &FilePreamble{
				File:            pf.Filename,
				UnitIndex:       len(pa.FilePreambles),
				Raw:             raw,
				Decls:           parsed,
				StaticFuncs:     make(map[string]*CFuncDecl),
				OwnObjectMacros: make(map[string]bool, len(parsed.ObjectMacros)),
				OwnTypedefs:     make(map[string]CType, len(parsed.Typedefs)),
			}
			for name, fn := range parsed.Funcs {
				if fn != nil && fn.IsStatic && fn.HasBody {
					cp := *fn
					cp.Params = slices.Clone(fn.Params)
					fp.StaticFuncs[name] = &cp
				}
			}
			for name := range parsed.ObjectMacros {
				fp.OwnObjectMacros[name] = true
			}
			for name, td := range parsed.Typedefs {
				fp.OwnTypedefs[name] = td
			}
			pa.FilePreambles = append(pa.FilePreambles, fp)
			pa.Preamble.merge(parsed)
		}
		if pf.HasCgo() {
			pa.Refs = append(pa.Refs, collectCRefs(pf.Filename, pf.AST)...)
		}
	}

	preambleDefined := make(map[string]bool)
	for name, fn := range pa.Preamble.Funcs {
		if fn != nil && fn.HasBody {
			preambleDefined[name] = true
		}
	}

	var probedPreprocessed string
	if len(pa.FilePreambles) > 1 {
		probeMultiFilePreambles(ctx, pa, opts, fileSpans, &bag)
		computeStaticScoping(pa)
		resolveObjectMacrosMulti(ctx, pa, opts)
	} else {
		needProbe := len(pa.Preamble.Includes) > 0 ||
			hasUnresolvedSymbol(pa.Refs, pa.Preamble, opts.Target) ||
			(len(preambleDefined) > 0 && preambleNeedsPreprocessing(pa.Preamble.RawPreamble, pa.Preamble.Consts))
		if opts.HeaderProbe != nil && needProbe {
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
					probedPreprocessed = res.PreprocessedSource
					probed := parseProbedPreprocessed(res.PreprocessedSource, syms)
					pa.Preamble.merge(probed)
				}
				if res.Decls != nil {
					probed := filterProbedDecls(res.Decls, syms)
					pa.Preamble.merge(probed)
				}
			}
		}
		computeStaticScoping(pa)
		resolveObjectMacros(ctx, pa, opts, probedPreprocessed)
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
				validateExportDirective(pf.Filename, d, pf.Directives, opts.Target, opts.Fset, pa.Preamble, seenExports, &pa.Exports, &bag)
			}
		}
	}
	if len(pa.FilePreambles) > 1 {
		inferInlineNonBlockingMulti(pa, opts.Flags)
	} else if len(preambleDefined) > 0 {
		inferInlineNonBlocking(pa, opts.Flags, preambleDefined, probedPreprocessed)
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
	if scopedKey := pa.scopedStaticKey(ref.File, name); scopedKey != "" {
		if fp := pa.StaticKeyOwner[scopedKey]; fp != nil {
			if fn, ok := fp.StaticFuncs[name]; ok {
				registerFuncRef(ref, scopedKey, fn, pa, emitted, reportedArr, span, bag)
				return
			}
		}
	}
	if fp := pa.filePreamble(ref.File); fp != nil {
		if fn, ok := fp.Decls.Funcs[name]; ok {
			registerFuncRef(ref, name, fn, pa, emitted, reportedArr, span, bag)
			return
		}
	}
	if fn, ok := pa.Preamble.Funcs[name]; ok && (!fn.IsStatic || !fn.HasBody) {
		registerFuncRef(ref, name, fn, pa, emitted, reportedArr, span, bag)
		return
	}
	if v, ok := pa.Preamble.Vars[name]; ok {
		ref.Kind = CRefVar
		pa.Vars[name] = v
		ensureCTypeEmitted(v.Type, pa, emitted, reportedArr, span, bag)
		return
	}
	if fn, ok := builtinStdlibFunc(name); ok {
		registerFuncRef(ref, name, fn, pa, emitted, reportedArr, span, bag)
		return
	}
	if ct, ok := pa.Preamble.ObjectMacroTypes[name]; ok {
		ref.Kind = CRefMacro
		pa.Macros[name] = &CMacroDecl{Name: name, Type: ct}
		ensureCTypeEmitted(ct, pa, emitted, reportedArr, span, bag)
		return
	}

	ref.Kind = CRefUnknown
	if !reported[name] {
		reported[name] = true
		msg := fmt.Sprintf("unresolved C symbol C.%s: add the required #include or declaration to the import \"C\" preamble", name)
		if fn, ok := pa.Preamble.Funcs[name]; ok && fn != nil && fn.IsStatic && fn.HasBody {
			msg = fmt.Sprintf("unresolved C symbol C.%s: static function defined in another file's import \"C\" preamble is not visible from %s", name, ref.File)
		}
		bag.Add(diag.Diagnostic{
			Code:     "LLGO0155",
			Severity: diag.SeverityError,
			Span:     span,
			Message:  msg,
		})
	}
}

func registerFuncRef(ref *CRef, key string, fn *CFuncDecl, pa *PackageAnalysis, emitted, reportedArr map[string]bool, span diag.Span, bag *diag.Bag) {
	ref.Kind = CRefFunc
	pa.Funcs[key] = fn
	if !fn.IsVoid {
		ensureCTypeEmitted(fn.Return, pa, emitted, reportedArr, span, bag)
	}
	for _, p := range fn.Params {
		ensureCTypeEmitted(p.Type, pa, emitted, reportedArr, span, bag)
	}
	if !ref.InCall {
		pa.FuncPtrs[key] = true
	}
	if fn.IsVoid && ref.InSingleAssign {
		ref.UsesErrno = true
	}
	if ref.UsesErrno {
		pa.ErrnoFuncs[key] = true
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
