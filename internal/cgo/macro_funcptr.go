package cgo

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"

	"github.com/xgo-dev/llgo/target"
)

const macroTypeProbePrefix = "__llgo_macro_type_"

// CMacroDecl represents a referenced non-constant object-like C macro whose
// value is fetched through a generated companion C getter function.
type CMacroDecl struct {
	Name string
	Type CType
}

// MacroTypeProber resolves the C types of referenced non-constant object-like
// C macros (e.g. `#define TEST_OBJECT (&macro_object)`).
type MacroTypeProber interface {
	ProbeMacroTypes(ctx context.Context, req HeaderProbeRequest, macros []string) (map[string]CType, error)
}

func isFuncPtrCallConvToken(tok string) bool {
	switch tok {
	case "__cdecl", "_cdecl", "__stdcall", "_stdcall",
		"__fastcall", "_fastcall", "__thiscall", "__vectorcall",
		"WINAPI", "APIENTRY", "CALLBACK":
		return true
	}
	return false
}

// parseFuncPtrDeclarator parses a C function-pointer declarator starting at `(`
// such as `(*callback_t)(int)`, `(**cb_pp)(int)`, `(*cb_arr[4])(int)`, or an
// unnamed parameter declarator `(*)(int)`. When allowUnnamed is false, a
// declarator identifier is required.
func (p *cDeclParser) parseFuncPtrDeclarator(allowUnnamed, isParam bool) (name string, ct CType, ok bool) {
	if p.peek() != "(" {
		return "", CType{}, false
	}
	save := p.pos
	p.next() // '('

	var ptrs int
	for !p.eof() && p.peek() != ")" {
		if p.peek() == "*" {
			ptrs++
			p.next()
			continue
		}
		if isCTypeQualifier(p.peek()) || isFuncPtrCallConvToken(p.peek()) {
			p.next()
			continue
		}
		if p.peek() == "__attribute__" || p.peek() == "__attribute" || p.peek() == "__declspec" {
			p.skipAttributes()
			continue
		}
		break
	}
	if ptrs == 0 {
		p.pos = save
		return "", CType{}, false
	}

	if !p.eof() && p.peek() != ")" && p.peek() != "[" {
		if !isCIdentStart(p.peek()[0]) {
			p.pos = save
			return "", CType{}, false
		}
		name = p.next()
	}
	if !allowUnnamed && name == "" {
		p.pos = save
		return "", CType{}, false
	}

	var dims []int64
	var unresolved string
	if p.peek() == "[" {
		dims, unresolved = p.parseArrayDims(name, isParam)
		if isParam {
			dims = nil
			ptrs++
		}
	}
	p.skipAttributes()
	if p.peek() != ")" {
		p.pos = save
		return "", CType{}, false
	}
	p.next() // ')'
	if p.peek() != "(" {
		p.pos = save
		return "", CType{}, false
	}
	p.skipBalanced("(", ")")
	p.skipAttributes()

	return name, CType{
		IsFuncPtr:           true,
		Pointer:             ptrs,
		ArrayDims:           dims,
		UnresolvedArrayExpr: unresolved,
	}, true
}

// handleTopFuncPtrDecl handles a top-level function-pointer typedef or variable
// declarator starting at `(`. It returns (matched, continueCommaList).
func (p *cDeclParser) handleTopFuncPtrDecl(isTypedef, isExtern bool) (bool, bool) {
	name, fp, ok := p.parseFuncPtrDeclarator(false, false)
	if !ok {
		return false, false
	}
	if isTypedef {
		p.out.Typedefs[name] = fp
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
		p.out.Vars[name] = &CVarDecl{Name: name, Type: fp, IsExtern: isExtern}
	}
	if p.peek() == "," {
		p.next()
		return true, true
	}
	if p.peek() == ";" {
		p.next()
	}
	return true, false
}

func (p *cDeclParser) parseParamFuncPtr() (string, CType) {
	if name, fp, ok := p.parseFuncPtrDeclarator(true, true); ok {
		return name, fp
	}
	p.skipBalanced("(", ")")
	p.skipBalanced("(", ")")
	return "", CType{IsFuncPtr: true, Pointer: 1}
}

// parseCTypeString parses a standalone C type string (for example a Clang
// desugaredQualType such as "int *", "const struct Foo *", "int (*)(int)", or
// "int[4]") into a CType.
func parseCTypeString(typeStr string) (CType, bool) {
	s := strings.TrimSpace(typeStr)
	if s == "" {
		return CType{}, false
	}
	tmp := newPreambleDecls()
	p := &cDeclParser{toks: lexCTokens(s), out: tmp}
	base, ok := p.parseBaseType()
	if !ok {
		return CType{}, false
	}
	ct := base
	for p.peek() == "*" || isCTypeQualifier(p.peek()) {
		tok := p.next()
		if tok == "*" {
			ct.Pointer++
		} else if isCConstQualifier(tok) {
			ct.IsConst = true
		}
	}
	if p.peek() == "(" {
		if _, fp, fpOK := p.parseFuncPtrDeclarator(true, false); fpOK {
			return fp, true
		}
	}
	if p.peek() == "[" {
		dims, unres := p.parseArrayDims("", false)
		ct.ArrayDims = dims
		ct.UnresolvedArrayExpr = unres
	}
	return ct, true
}

type clangASTTypeNode struct {
	Kind string `json:"kind"`
	Name string `json:"name"`
	Type struct {
		QualType          string `json:"qualType"`
		DesugaredQualType string `json:"desugaredQualType"`
	} `json:"type"`
}

// ProbeMacroTypes invokes Clang syntax-only JSON AST dump filtered to
// synthetic `__typeof__(0 ? (M) : (M))` typedefs to determine the exact C type
// of every referenced non-constant object-like macro.
func (p *ClangHeaderProbe) ProbeMacroTypes(ctx context.Context, req HeaderProbeRequest, macros []string) (map[string]CType, error) {
	if len(macros) == 0 {
		return nil, nil
	}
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

	var src strings.Builder
	src.WriteString(buildProbeSource(req))
	src.WriteByte('\n')
	for _, name := range macros {
		fmt.Fprintf(&src, "typedef __typeof__(0 ? (%s) : (%s)) %s%s;\n", name, name, macroTypeProbePrefix, name)
	}

	args := []string{"-fsyntax-only", "-Xclang", "-ast-dump=json", "-Xclang", "-ast-dump-filter=" + macroTypeProbePrefix, "-x", "c"}
	if req.Target != nil {
		if req.Target.Triple != "" {
			args = append(args, "--target="+req.Target.Triple)
		}
		if cpu := strings.TrimSpace(req.Target.CPU); cpu != "" && !strings.EqualFold(cpu, "generic") &&
			strings.HasPrefix(strings.ToLower(strings.TrimSpace(req.Target.Triple)), "avr") {
			args = append(args, "-mmcu="+cpu)
		}
		if req.Target.IsBareMetal() {
			args = append(args, "-ffreestanding")
			if abi := strings.TrimSpace(req.Target.TargetABI); abi != "" {
				args = append(args, "-mabi="+abi)
			}
		}
	}
	if sdkPath != "" {
		args = append(args, "-isysroot", sdkPath)
	}
	args = append(append(append(args, req.CPPFLAGS...), req.CFLAGS...), "-")

	if _, isExec := runner.(ExecCommandRunner); isExec {
		f, err := os.CreateTemp("", "llgo-cgo-macro-*.c")
		if err != nil {
			return nil, fmt.Errorf("clang macro type probe temp file: %w", err)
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

	stdout, _, err := runner.Run(ctx, dir, nil, clangBin, args...)
	if err != nil && len(stdout) == 0 {
		return nil, err
	}
	return parseClangMacroTypesJSON(stdout), nil
}

func parseClangMacroTypesJSON(data []byte) map[string]CType {
	out := make(map[string]CType)
	dec := json.NewDecoder(bytes.NewReader(data))
	for {
		var node clangASTTypeNode
		if err := dec.Decode(&node); err != nil {
			break
		}
		if node.Kind != "TypedefDecl" {
			continue
		}
		macroName, ok := strings.CutPrefix(node.Name, macroTypeProbePrefix)
		if !ok || macroName == "" {
			continue
		}
		qtype := strings.TrimSpace(node.Type.DesugaredQualType)
		if qtype == "" || strings.HasPrefix(qtype, "typeof") {
			qtype = strings.TrimSpace(node.Type.QualType)
		}
		if strings.Contains(qtype, "<recovery-expr>") {
			continue
		}
		if ct, ok := parseCTypeString(qtype); ok {
			// Array expressions decay to element pointers on return from C getters.
			if len(ct.ArrayDims) > 0 {
				ct.ArrayDims = ct.ArrayDims[1:]
				ct.Pointer++
			}
			out[macroName] = ct
		}
	}
	return out
}

// inferObjectMacroType provides a lightweight pure-Go fallback when no Clang
// MacroTypeProber is configured (such as unit tests with mock/nil HeaderProbe).
func inferObjectMacroType(expr string, p *PreambleDecls, depth int) (CType, bool) {
	if p == nil || depth > 4 {
		return CType{}, false
	}
	s := stripOuterBalancedParens(strings.TrimSpace(expr))
	if s == "" {
		return CType{}, false
	}
	if strings.HasPrefix(s, "&") {
		inner := stripOuterBalancedParens(strings.TrimSpace(s[1:]))
		if v, ok := p.Vars[inner]; ok {
			ct := v.Type
			if len(ct.ArrayDims) > 0 {
				ct.ArrayDims = ct.ArrayDims[1:]
			}
			ct.Pointer++
			return ct, true
		}
		if _, ok := p.Funcs[inner]; ok {
			return CType{IsFuncPtr: true, Pointer: 1}, true
		}
	}
	if v, ok := p.Vars[s]; ok {
		ct := v.Type
		if len(ct.ArrayDims) > 0 {
			ct.ArrayDims = ct.ArrayDims[1:]
			ct.Pointer++
		}
		return ct, true
	}
	if _, ok := p.Funcs[s]; ok {
		return CType{IsFuncPtr: true, Pointer: 1}, true
	}
	if next, ok := p.ObjectMacros[s]; ok {
		return inferObjectMacroType(next, p, depth+1)
	}
	// Handle simple C casts like `((wrapped_object *)0)` or `(const int *)expr`.
	if strings.HasPrefix(s, "(") {
		if closeIdx := matchingParenIndex(s, 0); closeIdx > 1 && closeIdx < len(s)-1 {
			castSpec := strings.TrimSpace(s[1:closeIdx])
			if ct, ok := parseCTypeString(castSpec); ok {
				return ct, true
			}
		}
	}
	return CType{}, false
}

func stripOuterBalancedParens(s string) string {
	for len(s) >= 2 && s[0] == '(' && matchingParenIndex(s, 0) == len(s)-1 {
		s = strings.TrimSpace(s[1 : len(s)-1])
	}
	return s
}

func matchingParenIndex(s string, open int) int {
	depth := 0
	for i := open; i < len(s); i++ {
		switch s[i] {
		case '(':
			depth++
		case ')':
			depth--
			if depth == 0 {
				return i
			}
		}
	}
	return -1
}

// resolveObjectMacros resolves referenced non-constant object-like C macros
// before classifyCRef runs, using MacroTypeProber when available and falling
// back to static inference otherwise.
func resolveObjectMacros(ctx context.Context, pa *PackageAnalysis, opts AnalyzeOptions, probedPreprocessed string) {
	if pa == nil || pa.Preamble == nil || len(pa.Preamble.ObjectMacros) == 0 {
		return
	}
	var macroNames []string
	seen := make(map[string]bool)
	for _, r := range pa.Refs {
		name := r.Name
		if seen[name] || isResolvedBeforeMacro(name, pa, opts.Target) {
			continue
		}
		if _, ok := pa.Preamble.ObjectMacros[name]; ok {
			seen[name] = true
			macroNames = append(macroNames, name)
		}
	}
	if len(macroNames) == 0 {
		return
	}
	slices.Sort(macroNames)

	var probedTypes map[string]CType
	if mp, ok := opts.HeaderProbe.(MacroTypeProber); ok && mp != nil {
		req := HeaderProbeRequest{
			Target:   opts.Target,
			Includes: slices.Clone(pa.Preamble.Includes),
			Preamble: pa.Preamble.RawPreamble,
			Symbols:  macroNames,
		}
		if opts.Flags != nil {
			req.CFLAGS = slices.Clone(opts.Flags.CFLAGS)
			req.CPPFLAGS = slices.Clone(opts.Flags.CPPFLAGS)
		}
		if types, err := mp.ProbeMacroTypes(ctx, req, macroNames); err == nil {
			probedTypes = types
		}
	}

	var extraWanted []string
	for _, name := range macroNames {
		ct, ok := probedTypes[name]
		if !ok {
			ct, ok = inferObjectMacroType(pa.Preamble.ObjectMacros[name], pa.Preamble, 0)
		}
		if !ok {
			continue
		}
		pa.Preamble.ObjectMacroTypes[name] = ct
		if ct.IsStruct && ct.Tag != "" {
			if _, has := pa.Preamble.Structs[ct.Tag]; !has {
				extraWanted = append(extraWanted, "struct_"+ct.Tag)
			}
		} else if ct.IsUnion && ct.Tag != "" {
			if _, has := pa.Preamble.Unions[ct.Tag]; !has {
				extraWanted = append(extraWanted, "union_"+ct.Tag)
			}
		} else if ct.Base != "" {
			if _, isPrim := PrimitiveGoType(canonicalizeCBaseType(ct.Base), opts.Target); !isPrim {
				if _, has := pa.Preamble.Typedefs[ct.Base]; !has {
					extraWanted = append(extraWanted, ct.Base)
				}
			}
		}
	}
	if len(extraWanted) > 0 && probedPreprocessed != "" {
		pa.Preamble.merge(parseProbedPreprocessed(probedPreprocessed, extraWanted))
	}
}

func isResolvedBeforeMacro(name string, pa *PackageAnalysis, spec *target.Spec) bool {
	if isCgoHelper(name) || strings.HasPrefix(name, "sizeof_") ||
		strings.HasPrefix(name, "struct_") || strings.HasPrefix(name, "union_") || strings.HasPrefix(name, "enum_") {
		return true
	}
	if _, ok := PrimitiveGoType(name, spec); ok {
		return true
	}
	if _, ok := pa.Preamble.Typedefs[name]; ok {
		return true
	}
	if _, ok := pa.Preamble.Consts[name]; ok {
		return true
	}
	if _, ok := pa.Preamble.Funcs[name]; ok {
		return true
	}
	if _, ok := pa.Preamble.Vars[name]; ok {
		return true
	}
	if _, ok := builtinStdlibFunc(name); ok {
		return true
	}
	return false
}

// appendMacroAndFuncPtrCompanionC appends companion C definitions for C
// function-pointer value references (`_llgo_cgo_fp_<name>`) and non-constant
// object-like C macro getters (`_llgo_cgo_macro_<name>`) without modifying
// export.go.
func appendMacroAndFuncPtrCompanionC(base []byte, pa *PackageAnalysis, hasExportHeader bool) []byte {
	if pa == nil || (len(pa.FuncPtrs) == 0 && len(pa.Macros) == 0) {
		return base
	}
	var b strings.Builder
	if len(base) == 0 {
		b.WriteString("/* Code generated by llgo cgo; DO NOT EDIT. */\n\n")
		if hasExportHeader {
			b.WriteString("#include \"_cgo_export.h\"\n\n")
		}
		if pa.Preamble != nil && pa.Preamble.RawPreamble != "" {
			b.WriteString(pa.Preamble.RawPreamble)
			b.WriteString("\n\n")
		} else if pa.Preamble != nil {
			for _, inc := range pa.Preamble.Includes {
				fmt.Fprintf(&b, "#include %s\n", inc)
			}
			if len(pa.Preamble.Includes) > 0 {
				b.WriteByte('\n')
			}
		}
	} else {
		b.Write(base)
		if !bytes.HasSuffix(base, []byte("\n")) {
			b.WriteByte('\n')
		}
		// emitCompanionCSource omits RawPreamble when HasNonTrivialCode is false
		// (e.g. export-only header + #define macros or extern declarations).
		if pa.Preamble != nil && !pa.Preamble.HasNonTrivialCode && pa.Preamble.RawPreamble != "" {
			b.WriteString(pa.Preamble.RawPreamble)
			b.WriteString("\n\n")
		}
	}

	if len(pa.FuncPtrs) > 0 {
		b.WriteString("#include <stdint.h>\n")
		for _, name := range slices.Sorted(maps.Keys(pa.FuncPtrs)) {
			if pa.Preamble != nil && pa.Preamble.Funcs[name] == nil && len(pa.Preamble.Includes) == 0 {
				fmt.Fprintf(&b, "extern void %s(void);\n", name)
			}
			fmt.Fprintf(&b, "void *const _llgo_cgo_fp_%s = (void *)(uintptr_t)%s;\n", name, name)
		}
		b.WriteByte('\n')
	}

	for _, name := range slices.Sorted(maps.Keys(pa.Macros)) {
		fmt.Fprintf(&b, "__typeof__(0 ? (%s) : (%s)) _llgo_cgo_macro_%s(void) {\n\treturn (%s);\n}\n\n", name, name, name, name)
	}
	return []byte(b.String())
}
