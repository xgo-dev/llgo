package directive

import (
	"fmt"
	"go/ast"
	"go/token"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/xgo-dev/llgo/diag"
)

// ParseGoCommentDirective extracts the directive name from a raw `//go:<name>`
// comment line matching Go's cmd/compile pragma boundaries: the name must begin
// immediately after `//go:` with no intervening whitespace and terminates only
// at ASCII space `' '` or end of line (so `//go:noinline\textra` is ignored).
func ParseGoCommentDirective(commentText string) (string, bool) {
	body, ok := strings.CutPrefix(commentText, "//go:")
	if !ok || body == "" {
		return "", false
	}
	if r, _ := utf8.DecodeRuneInString(body); r == utf8.RuneError || unicode.IsSpace(r) {
		return "", false
	}
	name := body
	if i := strings.IndexByte(body, ' '); i >= 0 {
		name = body[:i]
	}
	if name == "" {
		return "", false
	}
	return name, true
}

// IsGoFuncPragma reports whether name is a Go function-level compiler pragma.
// The `nointerface` pragma is active only when GOEXPERIMENT=fieldtrack is set.
func IsGoFuncPragma(name string, fieldtrack bool) bool {
	switch name {
	case "nointerface":
		return fieldtrack
	case "noinline", "noescape", "nosplit", "norace", "nocheckptr", "registerparams",
		"nowritebarrier", "nowritebarrierrec", "yeswritebarrierrec",
		"systemstack", "uintptrescapes", "uintptrkeepalive":
		return true
	}
	return false
}

// IsRuntimeOnlyGoPragma reports whether name is a Go compiler pragma allowed
// only when compiling runtime packages.
func IsRuntimeOnlyGoPragma(name string) bool {
	switch name {
	case "nowritebarrier", "nowritebarrierrec", "yeswritebarrierrec", "systemstack":
		return true
	}
	return false
}

// GoFuncPragmaPlacementDiag reports whether d is a directive-layer LLGO0102
// function-pragma placement diagnostic and returns the pragma name.
func GoFuncPragmaPlacementDiag(d diag.Diagnostic) (string, bool) {
	if d.Code != "LLGO0102" {
		return "", false
	}
	rest, ok := strings.CutPrefix(d.Message, "//go:")
	if !ok {
		return "", false
	}
	name, ok := strings.CutSuffix(rest, " must immediately precede a function declaration")
	if !ok || name == "" {
		return "", false
	}
	return name, true
}

// IsUndeclaredLinknameDiag reports whether d is a diagnostic for an ineffectual
// //go:linkname targeting an undeclared or non-func/non-var local symbol
// (which Go versions prior to 1.18 ignore).
func IsUndeclaredLinknameDiag(d diag.Diagnostic) bool {
	return strings.HasPrefix(d.Message, "link directive references undeclared") ||
		strings.HasPrefix(d.Message, "link directive target ") ||
		d.Message == "//go:linkname must refer to declared function or variable"
}

func parseGoDirective(
	fset *token.FileSet,
	file *ast.File,
	pos token.Pos,
	raw string,
	att docAttachment,
	isAttached bool,
	inBody bool,
	cgoGenerated bool,
	declByName map[string]ast.Node,
	scope PackageScope,
	ensureCgo func() *CgoFlags,
	add func(Directive),
	bag *diag.Bag,
) {
	body, hasPrefix := strings.CutPrefix(raw, "//go:")
	if !hasPrefix || body == "" {
		return
	}
	if r, _ := utf8.DecodeRuneInString(body); r == utf8.RuneError || unicode.IsSpace(r) {
		return
	}
	// Go function pragmas and linkname/wasm directives terminate their verb only
	// at ASCII space ' ' or EOL (matching cmd/compile), whereas //go:embed and
	// //go:cgo_* also accept ASCII tab '\t' after the directive name (matching
	// packages/scan.go and cmd/compile's cgo_ prefix dispatch).
	spaceName := body
	if i := strings.IndexByte(body, ' '); i >= 0 {
		spaceName = body[:i]
	}
	name := spaceName
	if i := strings.IndexAny(body, " \t"); i >= 0 {
		wsName := body[:i]
		switch wsName {
		case "embed", "cgo_import_dynamic", "cgo_import_static", "cgo_ldflag":
			name = wsName
		}
	}
	if name == "" {
		return
	}
	args := strings.Fields(body[len(name):])

	switch name {
	case "linkname", "linknamestd":
		if name == "linknamestd" && scope != ScopeStdPatch && scope != ScopeRuntime {
			return
		}
		if inBody {
			bag.Add(diag.Diagnostic{
				Code:     "LLGO0102",
				Severity: diag.SeverityError,
				Span:     spanFromPos(fset, pos),
				Message:  "//go:linkname is only allowed at package top level",
			})
			return
		}
		if len(args) < 1 || len(args) > 2 {
			bag.Add(diag.Diagnostic{
				Code:     "LLGO0101",
				Severity: diag.SeverityError,
				Span:     spanFromPos(fset, pos),
				Message:  "//go:linkname requires one or two arguments: `//go:linkname local [target]`",
			})
			return
		}
		d := Directive{
			Kind:      KindGoLinkname,
			prefix:    PrefixGo,
			Pos:       pos,
			Raw:       raw,
			LocalName: args[0],
			Target:    declByName[args[0]],
		}
		if len(args) == 2 {
			parseLinkTarget(fset, pos, args[1], scope, &d, bag)
		}
		add(d)

	case "wasmexport":
		if len(args) != 1 {
			bag.Add(diag.Diagnostic{
				Code:     "LLGO0101",
				Severity: diag.SeverityError,
				Span:     spanFromPos(fset, pos),
				Message:  "//go:wasmexport requires exactly one argument: `//go:wasmexport <name>`",
			})
			return
		}
		d := Directive{
			Kind:     KindGoWasmExport,
			prefix:   PrefixGo,
			Pos:      pos,
			Raw:      raw,
			WasmName: args[0],
		}
		if isAttached && !inBody && att.isFunc {
			fn := att.node.(*ast.FuncDecl)
			d.Target = fn
			if fn.Name != nil {
				d.LocalName = fn.Name.Name
			}
			if fn.Recv != nil {
				bag.Add(diag.Diagnostic{
					Code:     "LLGO0102",
					Severity: diag.SeverityError,
					Span:     spanFromPos(fset, pos),
					Message:  "cannot use //go:wasmexport on a method",
				})
			}
		} else {
			bag.Add(diag.Diagnostic{
				Code:     "LLGO0102",
				Severity: diag.SeverityError,
				Span:     spanFromPos(fset, pos),
				Message:  "//go:wasmexport must immediately precede a function declaration",
			})
		}
		add(d)

	case "wasmimport":
		if len(args) != 2 {
			bag.Add(diag.Diagnostic{
				Code:     "LLGO0101",
				Severity: diag.SeverityError,
				Span:     spanFromPos(fset, pos),
				Message:  "//go:wasmimport requires two arguments: `//go:wasmimport <module> <name>`",
			})
			return
		}
		d := Directive{
			Kind:       KindGoWasmImport,
			prefix:     PrefixGo,
			Pos:        pos,
			Raw:        raw,
			WasmModule: args[0],
			WasmName:   args[1],
		}
		if isAttached && !inBody && att.isFunc {
			fn := att.node.(*ast.FuncDecl)
			d.Target = fn
			if fn.Name != nil {
				d.LocalName = fn.Name.Name
			}
			if fn.Recv != nil {
				bag.Add(diag.Diagnostic{
					Code:     "LLGO0102",
					Severity: diag.SeverityError,
					Span:     spanFromPos(fset, pos),
					Message:  "cannot use //go:wasmimport on a method",
				})
			}
		} else {
			bag.Add(diag.Diagnostic{
				Code:     "LLGO0102",
				Severity: diag.SeverityError,
				Span:     spanFromPos(fset, pos),
				Message:  "//go:wasmimport must immediately precede a function declaration",
			})
		}
		add(d)

	case "embed":
		rest := strings.TrimSpace(strings.TrimPrefix(body, "embed"))
		patterns, err := parseEmbedPatterns(rest)
		if err != nil || len(patterns) == 0 {
			msg := "//go:embed requires at least one pattern"
			if err != nil {
				msg = fmt.Sprintf("invalid //go:embed directive: %v", err)
			}
			bag.Add(diag.Diagnostic{
				Code:     "LLGO0101",
				Severity: diag.SeverityError,
				Span:     spanFromPos(fset, pos),
				Message:  msg,
			})
			return
		}
		d := Directive{
			Kind:     KindGoEmbed,
			prefix:   PrefixGo,
			Pos:      pos,
			Raw:      raw,
			Patterns: patterns,
		}
		if isAttached && !inBody && att.tok == token.VAR {
			if vs, ok := att.node.(*ast.ValueSpec); ok {
				d.Target = vs
				if len(vs.Names) == 1 {
					d.LocalName = vs.Names[0].Name
				}
			} else {
				bag.Add(diag.Diagnostic{
					Code:     "LLGO0102",
					Severity: diag.SeverityError,
					Span:     spanFromPos(fset, pos),
					Message:  "//go:embed must immediately precede a package-level var declaration",
				})
			}
		} else {
			msg := "//go:embed is only allowed on package-level var declarations"
			if inBody {
				msg = "go:embed cannot apply to var inside func"
			}
			bag.Add(diag.Diagnostic{
				Code:     "LLGO0102",
				Severity: diag.SeverityError,
				Span:     spanFromPos(fset, pos),
				Message:  msg,
			})
		}
		add(d)

	case "noinline", "noescape", "nosplit", "norace", "nointerface",
		"nowritebarrier", "nowritebarrierrec", "yeswritebarrierrec", "systemstack",
		"uintptrescapes", "uintptrkeepalive":
		var kind Kind
		switch name {
		case "noinline":
			kind = KindGoNoInline
		case "noescape":
			kind = KindGoNoEscape
		case "nosplit":
			kind = KindGoNoSplit
		case "norace":
			kind = KindGoNoRace
		case "nointerface":
			kind = KindGoNoInterface
		case "nowritebarrier":
			kind = KindGoNoWriteBarrier
		case "nowritebarrierrec":
			kind = KindGoNoWriteBarrierRec
		case "yeswritebarrierrec":
			kind = KindGoYesWriteBarrierRec
		case "systemstack":
			kind = KindGoSystemStack
		case "uintptrescapes":
			kind = KindGoUintptrEscapes
		case "uintptrkeepalive":
			kind = KindGoUintptrKeepAlive
		}
		d := Directive{
			Kind:   kind,
			prefix: PrefixGo,
			Pos:    pos,
			Raw:    raw,
		}
		if isAttached && !inBody && att.isFunc {
			fn := att.node.(*ast.FuncDecl)
			d.Target = fn
			if fn.Name != nil {
				d.LocalName = fn.Name.Name
			}
			add(d)
		} else if !isAttached && !inBody {
			// Match Go's cmd/compile (e.g. GOROOT runtime/mfinal.go and
			// test/directive2.go): a top-level function pragma on its own line
			// separated by blank lines or comments still binds to the following
			// function declaration.
			if fn := nextTopLevelFuncForComment(fset, file, pos); fn != nil {
				d.Target = fn
				if fn.Name != nil {
					d.LocalName = fn.Name.Name
				}
				add(d)
			}
			return
		} else {
			bag.Add(diag.Diagnostic{
				Code:     "LLGO0102",
				Severity: diag.SeverityError,
				Span:     spanFromPos(fset, pos),
				Message:  fmt.Sprintf("//go:%s must immediately precede a function declaration", name),
			})
			add(d)
		}

	case "cgo_import_dynamic":
		rest := strings.TrimSpace(strings.TrimPrefix(body, "cgo_import_dynamic"))
		toks, err := parseQuotedFields(rest)
		if err != nil || len(toks) < 1 || len(toks) > 3 {
			if !scope.AllowsInternal() && !cgoGenerated {
				bag.Add(diag.Diagnostic{
					Code:     "LLGO0103",
					Severity: diag.SeverityError,
					Span:     spanFromPos(fset, pos),
					Message:  "//go:cgo_import_dynamic is only allowed in stdlib/runtime or cgo-generated files",
				})
				return
			}
			bag.Add(diag.Diagnostic{
				Code:     "LLGO0101",
				Severity: diag.SeverityError,
				Span:     spanFromPos(fset, pos),
				Message:  "invalid //go:cgo_import_dynamic directive: expected 1 to 3 arguments",
			})
			return
		}
		// Match Go's cmd/compile (noder.go): 3-argument
		// `//go:cgo_import_dynamic local remote "library"` is permitted in
		// general packages (e.g. golang.org/x/sys/unix, golang.org/x/sys/cpu)
		// with a validated library name, whereas 1- and 2-argument forms
		// remain restricted to stdlib/runtime or cgo-generated files.
		if len(toks) < 3 && !scope.AllowsInternal() && !cgoGenerated {
			bag.Add(diag.Diagnostic{
				Code:     "LLGO0103",
				Severity: diag.SeverityError,
				Span:     spanFromPos(fset, pos),
				Message:  "//go:cgo_import_dynamic without library is only allowed in stdlib/runtime or cgo-generated files",
			})
			return
		}
		symEnd := min(len(toks), 2)
		for _, symName := range toks[:symEnd] {
			if strings.Contains(symName, ",") {
				bag.Add(diag.Diagnostic{
					Code:     "LLGO0101",
					Severity: diag.SeverityError,
					Span:     spanFromPos(fset, pos),
					Message:  fmt.Sprintf("invalid symbol name %q in //go:cgo_import_dynamic", symName),
				})
				return
			}
		}
		if len(toks) == 3 && !isValidCgoLibrary(toks[2]) {
			bag.Add(diag.Diagnostic{
				Code:     "LLGO0101",
				Severity: diag.SeverityError,
				Span:     spanFromPos(fset, pos),
				Message:  fmt.Sprintf("invalid library name %q in //go:cgo_import_dynamic", toks[2]),
			})
			return
		}
		d := Directive{
			Kind:      KindGoCgoImportDyn,
			prefix:    PrefixGo,
			Pos:       pos,
			Raw:       raw,
			LocalName: toks[0],
			Target:    declByName[toks[0]],
			Patterns:  toks,
		}
		if len(toks) >= 2 {
			d.LinkTarget = toks[1]
		}
		if len(toks) == 3 {
			if fw, ok := extractDarwinFramework(toks[2]); ok {
				cf := ensureCgo()
				if !slices.Contains(cf.DarwinFramework, fw) {
					cf.DarwinFramework = append(cf.DarwinFramework, fw)
				}
			}
		}
		add(d)

	case "cgo_import_static":
		if !scope.AllowsInternal() && !cgoGenerated {
			bag.Add(diag.Diagnostic{
				Code:     "LLGO0103",
				Severity: diag.SeverityError,
				Span:     spanFromPos(fset, pos),
				Message:  "//go:cgo_import_static is only allowed in stdlib/runtime or cgo-generated files",
			})
			return
		}
		rest := strings.TrimSpace(strings.TrimPrefix(body, "cgo_import_static"))
		toks, err := parseQuotedFields(rest)
		if err != nil || len(toks) != 1 {
			bag.Add(diag.Diagnostic{
				Code:     "LLGO0101",
				Severity: diag.SeverityError,
				Span:     spanFromPos(fset, pos),
				Message:  "invalid //go:cgo_import_static directive: expected 1 argument",
			})
			return
		}
		add(Directive{
			Kind:      KindGoCgoImportStatic,
			prefix:    PrefixGo,
			Pos:       pos,
			Raw:       raw,
			LocalName: toks[0],
			Target:    declByName[toks[0]],
		})

	case "cgo_ldflag":
		rest := strings.TrimSpace(strings.TrimPrefix(body, "cgo_ldflag"))
		arg, ok := parseSingleQuotedCgoArg(rest)
		if !ok {
			bag.Add(diag.Diagnostic{
				Code:     "LLGO0101",
				Severity: diag.SeverityError,
				Span:     spanFromPos(fset, pos),
				Message:  `usage: //go:cgo_ldflag "arg"`,
			})
			return
		}
		if !scope.AllowsInternal() && !cgoGenerated {
			bag.Add(diag.Diagnostic{
				Code:     "LLGO0103",
				Severity: diag.SeverityError,
				Span:     spanFromPos(fset, pos),
				Message:  "//go:cgo_ldflag is only allowed in stdlib/runtime or cgo-generated files",
			})
			return
		}
		add(Directive{
			Kind:     KindGoCgoLDFlag,
			prefix:   PrefixGo,
			Pos:      pos,
			Raw:      raw,
			Patterns: []string{arg},
		})
	}
}

func parseSingleQuotedCgoArg(s string) (string, bool) {
	if len(s) < 2 || s[0] != '"' {
		return "", false
	}
	j := 1
	for j < len(s) {
		if s[j] == '\\' {
			j += 2
			continue
		}
		if s[j] == '"' {
			break
		}
		j++
	}
	if j >= len(s) {
		return "", false
	}
	u, err := strconv.Unquote(s[:j+1])
	if err != nil {
		return "", false
	}
	// Match Go's cmd/compile (and parseQuotedFields): allow at most one stray
	// immediately-adjacent '"' before EOF (e.g. //go:cgo_ldflag "-lm""), while
	// rejecting additional quoted arguments such as //go:cgo_ldflag "-lm""".
	rest := s[j+1:]
	if rest != "" && rest != `"` {
		return "", false
	}
	return u, true
}

// parseEmbedPatterns parses Go //go:embed arguments supporting unquoted tokens,
// double-quoted Go strings, and raw backtick strings.
func parseEmbedPatterns(s string) ([]string, error) {
	var out []string
	i := 0
	for i < len(s) {
		for i < len(s) && (s[i] == ' ' || s[i] == '\t') {
			i++
		}
		if i >= len(s) {
			break
		}
		switch s[i] {
		case '"':
			j := i + 1
			for j < len(s) {
				if s[j] == '\\' {
					j += 2
					continue
				}
				if s[j] == '"' {
					break
				}
				j++
			}
			if j >= len(s) {
				return nil, fmt.Errorf("unterminated quoted pattern")
			}
			u, err := strconv.Unquote(s[i : j+1])
			if err != nil {
				return nil, err
			}
			out = append(out, u)
			i = j + 1
		case '`':
			j := strings.IndexByte(s[i+1:], '`')
			if j < 0 {
				return nil, fmt.Errorf("unterminated raw quoted pattern")
			}
			out = append(out, s[i+1:i+1+j])
			i = i + 2 + j
		default:
			j := i
			for j < len(s) && s[j] != ' ' && s[j] != '\t' {
				j++
			}
			out = append(out, s[i:j])
			i = j
		}
		if i < len(s) && s[i] != ' ' && s[i] != '\t' {
			return nil, fmt.Errorf("unexpected character %q after pattern", s[i])
		}
	}
	return out, nil
}

// parseQuotedFields parses space-separated arguments where tokens may be
// double-quoted (as used by //go:cgo_import_dynamic and //go:cgo_ldflag).
func parseQuotedFields(s string) ([]string, error) {
	var out []string
	i := 0
	for i < len(s) {
		for i < len(s) && (s[i] == ' ' || s[i] == '\t') {
			i++
		}
		if i >= len(s) {
			break
		}
		if s[i] == '"' {
			j := i + 1
			for j < len(s) {
				if s[j] == '\\' {
					j += 2
					continue
				}
				if s[j] == '"' {
					break
				}
				j++
			}
			if j >= len(s) {
				return nil, fmt.Errorf("unterminated quoted argument")
			}
			u, err := strconv.Unquote(s[i : j+1])
			if err != nil {
				return nil, err
			}
			out = append(out, u)
			i = j + 1
			// Match Go's cmd/compile (e.g. GOROOT src/runtime/sys_darwin.go): consume
			// a stray immediately-adjacent '"' followed by whitespace or EOF.
			for i < len(s) && s[i] == '"' && (i+1 == len(s) || s[i+1] == ' ' || s[i+1] == '\t') {
				i++
			}
			continue
		}
		j := i
		for j < len(s) && s[j] != ' ' && s[j] != '\t' {
			j++
		}
		out = append(out, s[i:j])
		i = j
	}
	return out, nil
}
