package directive

import (
	"fmt"
	"go/ast"
	"go/token"
	"go/version"
	"runtime"
	"slices"
	"strings"

	"github.com/xgo-dev/llgo/diag"
)

// parseCgoPreamble extracts #cgo / #cgo llgo directives and detects non-directive
// C source code in an `import "C"` comment group.
func parseCgoPreamble(
	fset *token.FileSet,
	cg *ast.CommentGroup,
	goos, goarch string,
	out *CgoFlags,
	bag *diag.Bag,
) {
	if cg == nil {
		return
	}
	inBlockComment := false
	for _, c := range cg.List {
		if strings.HasPrefix(c.Text, "//") {
			rawLine := strings.TrimPrefix(c.Text, "//")
			processCgoPreambleLine(fset, c.Pos(), rawLine, goos, goarch, &inBlockComment, out, bag)
			continue
		}
		if strings.HasPrefix(c.Text, "/*") && strings.HasSuffix(c.Text, "*/") {
			body := c.Text[2 : len(c.Text)-2]
			offset := 2
			for {
				nl := strings.IndexByte(body, '\n')
				var rawLine string
				if nl >= 0 {
					rawLine = body[:nl]
				} else {
					rawLine = body
				}
				linePos := c.Pos() + token.Pos(offset)
				processCgoPreambleLine(fset, linePos, rawLine, goos, goarch, &inBlockComment, out, bag)
				if nl < 0 {
					break
				}
				offset += nl + 1
				body = body[nl+1:]
			}
		}
	}
}

func processCgoPreambleLine(
	fset *token.FileSet,
	pos token.Pos,
	rawLine string,
	goos, goarch string,
	inBlockComment *bool,
	out *CgoFlags,
	bag *diag.Bag,
) {
	trimmed := strings.TrimSpace(rawLine)
	if !*inBlockComment && isCgoDirectiveLine(trimmed) {
		parseCgoDirectiveLine(fset, pos, trimmed, goos, goarch, out, bag)
		return
	}
	if lineHasCCode(trimmed, inBlockComment) {
		out.hasCCode = true
	}
}

func isCgoDirectiveLine(trimmed string) bool {
	if len(trimmed) < 4 || trimmed[:4] != "#cgo" {
		return false
	}
	return len(trimmed) == 4 || trimmed[4] == ' ' || trimmed[4] == '\t'
}

// lineHasCCode reports whether a non-#cgo preamble line contains non-comment C tokens.
func lineHasCCode(line string, inBlock *bool) bool {
	i := 0
	for i < len(line) {
		if *inBlock {
			end := strings.Index(line[i:], "*/")
			if end < 0 {
				return false
			}
			*inBlock = false
			i += end + 2
			continue
		}
		ch := line[i]
		if ch == ' ' || ch == '\t' || ch == '\r' {
			i++
			continue
		}
		if ch == '/' && i+1 < len(line) {
			if line[i+1] == '/' {
				return false
			}
			if line[i+1] == '*' {
				*inBlock = true
				i += 2
				continue
			}
		}
		return true
	}
	return false
}

func parseCgoDirectiveLine(
	fset *token.FileSet,
	pos token.Pos,
	line string,
	goos, goarch string,
	out *CgoFlags,
	bag *diag.Bag,
) {
	rest := strings.TrimSpace(line[4:])
	if rest == "" {
		bag.Add(diag.Diagnostic{
			Code:     "LLGO0110",
			Severity: diag.SeverityError,
			Span:     spanFromPos(fset, pos),
			Message:  "invalid #cgo directive: missing arguments",
		})
		return
	}

	// Standard Go 1.21+ colon-less `#cgo noescape <fn>` and `#cgo nocallback <fn>`.
	if !strings.ContainsRune(rest, ':') {
		fields := strings.Fields(rest)
		if len(fields) >= 1 && (fields[0] == "noescape" || fields[0] == "nocallback") {
			if len(fields) != 2 {
				bag.Add(diag.Diagnostic{
					Code:     "LLGO0110",
					Severity: diag.SeverityError,
					Span:     spanFromPos(fset, pos),
					Message:  fmt.Sprintf("invalid #cgo %s directive: expected exactly one function name", fields[0]),
				})
				return
			}
			if fields[0] == "noescape" {
				if out.noEscape == nil {
					out.noEscape = make(map[string]bool)
				}
				out.noEscape[fields[1]] = true
			} else {
				if out.noCallback == nil {
					out.noCallback = make(map[string]bool)
				}
				out.noCallback[fields[1]] = true
			}
			return
		}
		bag.Add(diag.Diagnostic{
			Code:     "LLGO0110",
			Severity: diag.SeverityError,
			Span:     spanFromPos(fset, pos),
			Message:  fmt.Sprintf("invalid #cgo directive %q: missing ':'", line),
		})
		return
	}

	header, argstr, _ := strings.Cut(rest, ":")
	headerFields := strings.Fields(header)
	if len(headerFields) < 1 {
		bag.Add(diag.Diagnostic{
			Code:     "LLGO0110",
			Severity: diag.SeverityError,
			Span:     spanFromPos(fset, pos),
			Message:  fmt.Sprintf("invalid #cgo directive %q: missing verb before ':'", line),
		})
		return
	}
	conds := headerFields[:len(headerFields)-1]
	verb := headerFields[len(headerFields)-1]

	switch verb {
	case "CFLAGS", "CPPFLAGS", "CXXFLAGS", "FFLAGS", "LDFLAGS", "pkg-config", "llvm-config":
	default:
		bag.Add(diag.Diagnostic{
			Code:     "LLGO0110",
			Severity: diag.SeverityError,
			Span:     spanFromPos(fset, pos),
			Message:  fmt.Sprintf("invalid #cgo verb %q", verb),
		})
		return
	}

	// Tokenize arguments while keeping balanced ${...} expansions intact.
	tokens, err := tokenizeCgoArgs(argstr)
	if err != nil {
		bag.Add(diag.Diagnostic{
			Code:     "LLGO0110",
			Severity: diag.SeverityError,
			Span:     spanFromPos(fset, pos),
			Message:  fmt.Sprintf("invalid #cgo arguments: %v", err),
		})
		return
	}

	hasLLGoConstraint := hasLLGoOnEveryClause(conds)

	// Structured `#cgo llgo[,constraints] llvm-config: [--link-shared | --link-static] [component ...]`
	if verb == "llvm-config" {
		if !hasLLGoConstraint {
			bag.Add(diag.Diagnostic{
				Code:     "LLGO0110",
				Severity: diag.SeverityError,
				Span:     spanFromPos(fset, pos),
				Message:  "#cgo llvm-config requires the 'llgo' build constraint on every OR-clause for stock go build compatibility",
				FixHint:  "add 'llgo' to every constraint clause (e.g. '#cgo llgo,darwin llgo,linux llvm-config: ...')",
			})
			return
		}
		var linkMode string
		var args []string
		for _, tok := range tokens {
			if tok.isExpansion {
				bag.Add(diag.Diagnostic{
					Code:     "LLGO0110",
					Severity: diag.SeverityError,
					Span:     spanFromPos(fset, pos),
					Message:  "nested ${...} expansion is not allowed inside #cgo llvm-config:",
				})
				return
			}
			if tok.text == "--link-shared" || tok.text == "--link-static" {
				if linkMode != "" && linkMode != tok.text {
					bag.Add(diag.Diagnostic{
						Code:     "LLGO0110",
						Severity: diag.SeverityError,
						Span:     spanFromPos(fset, pos),
						Message:  "conflicting --link-shared and --link-static flags in #cgo llvm-config:",
					})
					return
				}
				linkMode = tok.text
				continue
			}
			args = append(args, tok.text)
		}
		if matchCgoConstraints(conds, goos, goarch) {
			out.LLVMConfigCalls = append(out.LLVMConfigCalls, LLVMConfigReq{
				Pos:      pos,
				FlagKind: "llvm-config",
				LinkMode: linkMode,
				Args:     args,
			})
		}
		return
	}

	// Validate every ${...} expansion in tokens against the strict whitelist
	// (`llvm-config` and `pkg-config` only, plus standard Go `${SRCDIR}`).
	var literalArgs []string
	var llvmReqs []LLVMConfigReq
	for _, tok := range tokens {
		if !tok.isExpansion {
			// Also validate any embedded ${...} inside a literal token (e.g. -I${SRCDIR}/inc).
			if err := validateEmbeddedExpansions(tok.text); err != nil {
				bag.Add(diag.Diagnostic{
					Code:     "LLGO0110",
					Severity: diag.SeverityError,
					Span:     spanFromPos(fset, pos),
					Message:  err.Error(),
				})
				return
			}
			literalArgs = append(literalArgs, tok.text)
			continue
		}

		expr := strings.TrimSpace(tok.text)
		if expr == "SRCDIR" {
			literalArgs = append(literalArgs, "${SRCDIR}")
			continue
		}

		subArgs, err := splitCgoQuoted(expr)
		if err != nil || len(subArgs) == 0 {
			bag.Add(diag.Diagnostic{
				Code:     "LLGO0110",
				Severity: diag.SeverityError,
				Span:     spanFromPos(fset, pos),
				Message:  fmt.Sprintf("malformed ${...} expansion %q in #cgo %s", "${"+tok.text+"}", verb),
			})
			return
		}
		cmd := subArgs[0]
		if cmd != "llvm-config" && cmd != "pkg-config" {
			bag.Add(diag.Diagnostic{
				Code:     "LLGO0110",
				Severity: diag.SeverityError,
				Span:     spanFromPos(fset, pos),
				Message:  fmt.Sprintf("disallowed #cgo expansion command %q: only 'llvm-config' and 'pkg-config' are whitelisted", cmd),
			})
			return
		}
		if !hasLLGoConstraint {
			bag.Add(diag.Diagnostic{
				Code:     "LLGO0110",
				Severity: diag.SeverityError,
				Span:     spanFromPos(fset, pos),
				Message:  fmt.Sprintf("#cgo %s ${%s ...} requires the 'llgo' build constraint on every OR-clause for stock go build compatibility", verb, cmd),
				FixHint:  "add 'llgo' to every constraint clause (e.g. '#cgo llgo,linux CFLAGS: ...')",
			})
			return
		}
		if cmd == "llvm-config" {
			var linkMode string
			for _, a := range subArgs[1:] {
				if a == "--link-shared" || a == "--link-static" {
					if linkMode != "" && linkMode != a {
						bag.Add(diag.Diagnostic{
							Code:     "LLGO0110",
							Severity: diag.SeverityError,
							Span:     spanFromPos(fset, pos),
							Message:  "conflicting --link-shared and --link-static flags in ${llvm-config ...}",
						})
						return
					}
					linkMode = a
				}
			}
			llvmReqs = append(llvmReqs, LLVMConfigReq{
				Pos:      pos,
				FlagKind: verb,
				LinkMode: linkMode,
				Args:     slices.Clone(subArgs[1:]),
			})
		} else {
			// Whitelisted `${pkg-config ...}` expansion preserved for downstream execution.
			literalArgs = append(literalArgs, "${"+expr+"}")
		}
	}

	if !matchCgoConstraints(conds, goos, goarch) {
		return
	}

	switch verb {
	case "CFLAGS":
		out.CFLAGS = append(out.CFLAGS, literalArgs...)
	case "CPPFLAGS":
		out.CPPFLAGS = append(out.CPPFLAGS, literalArgs...)
	case "CXXFLAGS":
		out.CXXFLAGS = append(out.CXXFLAGS, literalArgs...)
	case "FFLAGS":
		out.FFLAGS = append(out.FFLAGS, literalArgs...)
	case "LDFLAGS":
		out.LDFLAGS = append(out.LDFLAGS, literalArgs...)
	case "pkg-config":
		out.PkgConfig = append(out.PkgConfig, literalArgs...)
	}
	out.LLVMConfigCalls = append(out.LLVMConfigCalls, llvmReqs...)
}

type cgoToken struct {
	text        string
	isExpansion bool // true for standalone `${...}` command/var expansion
}

// tokenizeCgoArgs splits a #cgo argument list into quoted/unquoted tokens while
// preserving balanced `${...}` expressions intact.
func tokenizeCgoArgs(s string) ([]cgoToken, error) {
	var out []cgoToken
	i := 0
	for i < len(s) {
		for i < len(s) && (s[i] == ' ' || s[i] == '\t' || s[i] == '\r') {
			i++
		}
		if i >= len(s) {
			break
		}
		if s[i] == '$' && i+1 < len(s) && s[i+1] == '{' {
			expr, next, err := scanBraceExpansion(s, i)
			if err != nil {
				return nil, err
			}
			// If immediately followed by non-whitespace (e.g. ${SRCDIR}/include),
			// scan the rest as a single literal token containing the embedded ${...}.
			if next < len(s) && s[next] != ' ' && s[next] != '\t' && s[next] != '\r' {
				lit, end, err := scanLiteralToken(s, i)
				if err != nil {
					return nil, err
				}
				out = append(out, cgoToken{text: lit})
				i = end
				continue
			}
			out = append(out, cgoToken{text: expr, isExpansion: true})
			i = next
			continue
		}
		lit, next, err := scanLiteralToken(s, i)
		if err != nil {
			return nil, err
		}
		out = append(out, cgoToken{text: lit})
		i = next
	}
	return out, nil
}

func scanBraceExpansion(s string, start int) (expr string, next int, err error) {
	// s[start:start+2] == "${"
	i := start + 2
	depth := 1
	var quote byte
	for i < len(s) {
		ch := s[i]
		if quote != 0 {
			if ch == '\\' && quote == '"' && i+1 < len(s) {
				i += 2
				continue
			}
			if ch == quote {
				quote = 0
			}
			i++
			continue
		}
		switch ch {
		case '"', '\'':
			quote = ch
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				return s[start+2 : i], i + 1, nil
			}
		}
		i++
	}
	return "", i, fmt.Errorf("unclosed ${...} expansion")
}

func scanLiteralToken(s string, start int) (string, int, error) {
	var b strings.Builder
	i := start
	var quote byte
	for i < len(s) {
		ch := s[i]
		if quote != 0 {
			if ch == '\\' && quote == '"' {
				i++
				if i >= len(s) {
					return "", i, fmt.Errorf("unfinished escape in quoted argument")
				}
				b.WriteByte(s[i])
				i++
				continue
			}
			if ch == quote {
				quote = 0
				i++
				continue
			}
			b.WriteByte(ch)
			i++
			continue
		}
		if ch == ' ' || ch == '\t' || ch == '\r' {
			break
		}
		if ch == '"' || ch == '\'' {
			quote = ch
			i++
			continue
		}
		if ch == '\\' {
			i++
			if i >= len(s) {
				return "", i, fmt.Errorf("unfinished escape")
			}
			b.WriteByte(s[i])
			i++
			continue
		}
		if ch == '$' && i+1 < len(s) && s[i+1] == '{' {
			expr, next, err := scanBraceExpansion(s, i)
			if err != nil {
				return "", next, err
			}
			b.WriteString("${")
			b.WriteString(expr)
			b.WriteByte('}')
			i = next
			continue
		}
		b.WriteByte(ch)
		i++
	}
	if quote != 0 {
		return "", i, fmt.Errorf("unclosed quote %c", quote)
	}
	return b.String(), i, nil
}

func validateEmbeddedExpansions(lit string) error {
	for i := 0; i < len(lit); i++ {
		if lit[i] == '$' && i+1 < len(lit) && lit[i+1] == '{' {
			expr, next, err := scanBraceExpansion(lit, i)
			if err != nil {
				return err
			}
			if expr != "SRCDIR" {
				return fmt.Errorf("disallowed embedded #cgo expansion %q: only ${SRCDIR} may be embedded in a flag token", "${"+expr+"}")
			}
			i = next - 1
		}
	}
	return nil
}

func splitCgoQuoted(s string) ([]string, error) {
	var args []string
	i := 0
	for i < len(s) {
		for i < len(s) && (s[i] == ' ' || s[i] == '\t' || s[i] == '\r') {
			i++
		}
		if i >= len(s) {
			break
		}
		var b strings.Builder
		var quote byte
		for i < len(s) {
			ch := s[i]
			if quote != 0 {
				if ch == '\\' && quote == '"' {
					i++
					if i >= len(s) {
						return nil, fmt.Errorf("unfinished escape")
					}
					b.WriteByte(s[i])
					i++
					continue
				}
				if ch == quote {
					quote = 0
					i++
					continue
				}
				b.WriteByte(ch)
				i++
				continue
			}
			if ch == ' ' || ch == '\t' || ch == '\r' {
				break
			}
			if ch == '"' || ch == '\'' {
				quote = ch
				i++
				continue
			}
			if ch == '\\' {
				i++
				if i >= len(s) {
					return nil, fmt.Errorf("unfinished escape")
				}
				b.WriteByte(s[i])
				i++
				continue
			}
			b.WriteByte(ch)
			i++
		}
		if quote != 0 {
			return nil, fmt.Errorf("unclosed quote %c", quote)
		}
		args = append(args, b.String())
	}
	return args, nil
}

// hasLLGoOnEveryClause reports whether conds is non-empty and every OR-clause
// contains a positive `llgo` term (never `!llgo`).
func hasLLGoOnEveryClause(conds []string) bool {
	if len(conds) == 0 {
		return false
	}
	for _, clause := range conds {
		found := false
		for _, term := range strings.Split(clause, ",") {
			if term == "llgo" {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

func matchCgoConstraints(conds []string, goos, goarch string) bool {
	if len(conds) == 0 {
		return true
	}
	for _, clause := range conds {
		if matchCgoClause(clause, goos, goarch) {
			return true
		}
	}
	return false
}

func matchCgoClause(clause, goos, goarch string) bool {
	for _, term := range strings.Split(clause, ",") {
		if term == "" {
			continue
		}
		neg := false
		if strings.HasPrefix(term, "!") {
			neg = true
			term = term[1:]
		}
		matched := matchTag(term, goos, goarch)
		if neg {
			matched = !matched
		}
		if !matched {
			return false
		}
	}
	return true
}

func hostGoLangVersion() string {
	v := runtime.Version()
	if strings.HasPrefix(v, "devel ") {
		if rest, ok := strings.CutPrefix(v, "devel "); ok {
			if idx := strings.IndexAny(rest, "- "); idx > 0 {
				v = rest[:idx]
			} else {
				v = rest
			}
		}
	}
	if lang := version.Lang(v); lang != "" {
		return lang
	}
	return "go1.27"
}

func matchTag(tag, goos, goarch string) bool {
	switch tag {
	case "llgo", "cgo":
		return true
	case "unix":
		return isUnixGOOS(goos)
	}
	if goos != "" && tag == goos {
		return true
	}
	if goarch != "" && tag == goarch {
		return true
	}
	if strings.HasPrefix(tag, "go1.") {
		minorStr := tag[4:]
		if len(minorStr) == 0 {
			return false
		}
		for i := range len(minorStr) {
			if minorStr[i] < '0' || minorStr[i] > '9' {
				return false
			}
		}
		if minorStr == "0" {
			return false
		}
		return version.IsValid(tag) && version.Compare(hostGoLangVersion(), tag) >= 0
	}
	return false
}

func isUnixGOOS(goos string) bool {
	switch goos {
	case "aix", "android", "darwin", "dragonfly", "freebsd", "hurd",
		"illumos", "ios", "linux", "netbsd", "openbsd", "solaris":
		return true
	}
	return false
}

// extractDarwinFramework extracts `<Name>` from a Darwin framework library path
// such as `/System/Library/Frameworks/Security.framework/Versions/A/Security`.
func extractDarwinFramework(libPath string) (string, bool) {
	const prefix = "/System/Library/Frameworks/"
	idx := strings.Index(libPath, prefix)
	if idx < 0 {
		return "", false
	}
	rest := libPath[idx+len(prefix):]
	fwEnd := strings.Index(rest, ".framework")
	if fwEnd <= 0 {
		return "", false
	}
	name := rest[:fwEnd]
	if strings.ContainsRune(name, '/') {
		return "", false
	}
	return name, true
}

// hasUnshadowedCReference scans file for any unshadowed selector `cIdent.<ident>`.
// For dot-imported `import . "C"`, conservatively returns true so the file is
// never misclassified as flag-only.
func hasUnshadowedCReference(file *ast.File, cIdent string) bool {
	if file == nil || cIdent == "" || cIdent == "_" {
		return false
	}
	if cIdent == "." {
		return true
	}
	topShadowed := make(map[string]bool)
	for _, decl := range file.Decls {
		switch d := decl.(type) {
		case *ast.FuncDecl:
			if d.Recv == nil && d.Name != nil {
				topShadowed[d.Name.Name] = true
			}
		case *ast.GenDecl:
			if d.Tok == token.IMPORT {
				continue
			}
			for _, s := range d.Specs {
				switch sp := s.(type) {
				case *ast.TypeSpec:
					if sp.Name != nil {
						topShadowed[sp.Name.Name] = true
					}
				case *ast.ValueSpec:
					for _, n := range sp.Names {
						topShadowed[n.Name] = true
					}
				}
			}
		}
	}
	if topShadowed[cIdent] {
		return false
	}

	scopes := []map[string]bool{topShadowed}
	isShadowed := func(name string) bool {
		for i := len(scopes) - 1; i >= 0; i-- {
			if scopes[i][name] {
				return true
			}
		}
		return false
	}
	pushScope := func() { scopes = append(scopes, make(map[string]bool)) }
	popScope := func() { scopes = scopes[:len(scopes)-1] }
	declare := func(name string) {
		if name != "" && name != "_" {
			scopes[len(scopes)-1][name] = true
		}
	}
	declareFieldList := func(fl *ast.FieldList) {
		if fl == nil {
			return
		}
		for _, f := range fl.List {
			for _, n := range f.Names {
				declare(n.Name)
			}
		}
	}

	found := false
	var walkExpr func(ast.Expr)
	var walkStmt func(ast.Stmt)
	var walkBlock func(*ast.BlockStmt)

	walkFieldTypes := func(fl *ast.FieldList) {
		if fl == nil || found {
			return
		}
		for _, f := range fl.List {
			walkExpr(f.Type)
		}
	}

	walkExpr = func(e ast.Expr) {
		if e == nil || found {
			return
		}
		switch x := e.(type) {
		case *ast.SelectorExpr:
			if id, ok := x.X.(*ast.Ident); ok && id.Name == cIdent && !isShadowed(cIdent) {
				found = true
				return
			}
			walkExpr(x.X)
		case *ast.ParenExpr:
			walkExpr(x.X)
		case *ast.StarExpr:
			walkExpr(x.X)
		case *ast.UnaryExpr:
			walkExpr(x.X)
		case *ast.BinaryExpr:
			walkExpr(x.X)
			walkExpr(x.Y)
		case *ast.IndexExpr:
			walkExpr(x.X)
			walkExpr(x.Index)
		case *ast.IndexListExpr:
			walkExpr(x.X)
			for _, idx := range x.Indices {
				walkExpr(idx)
			}
		case *ast.SliceExpr:
			walkExpr(x.X)
			walkExpr(x.Low)
			walkExpr(x.High)
			walkExpr(x.Max)
		case *ast.TypeAssertExpr:
			walkExpr(x.X)
			walkExpr(x.Type)
		case *ast.CallExpr:
			walkExpr(x.Fun)
			for _, a := range x.Args {
				walkExpr(a)
			}
		case *ast.CompositeLit:
			walkExpr(x.Type)
			for _, elt := range x.Elts {
				walkExpr(elt)
			}
		case *ast.KeyValueExpr:
			walkExpr(x.Key)
			walkExpr(x.Value)
		case *ast.ArrayType:
			walkExpr(x.Len)
			walkExpr(x.Elt)
		case *ast.StructType:
			walkFieldTypes(x.Fields)
		case *ast.InterfaceType:
			walkFieldTypes(x.Methods)
		case *ast.MapType:
			walkExpr(x.Key)
			walkExpr(x.Value)
		case *ast.ChanType:
			walkExpr(x.Value)
		case *ast.Ellipsis:
			walkExpr(x.Elt)
		case *ast.FuncType:
			walkFieldTypes(x.TypeParams)
			walkFieldTypes(x.Params)
			walkFieldTypes(x.Results)
		case *ast.FuncLit:
			pushScope()
			walkFieldTypes(x.Type.TypeParams)
			declareFieldList(x.Type.TypeParams)
			walkFieldTypes(x.Type.Params)
			declareFieldList(x.Type.Params)
			walkFieldTypes(x.Type.Results)
			declareFieldList(x.Type.Results)
			walkBlock(x.Body)
			popScope()
		}
	}

	walkBlock = func(b *ast.BlockStmt) {
		if b == nil || found {
			return
		}
		pushScope()
		for _, st := range b.List {
			walkStmt(st)
		}
		popScope()
	}

	walkStmt = func(s ast.Stmt) {
		if s == nil || found {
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
						walkExpr(v.Type)
						for _, val := range v.Values {
							walkExpr(val)
						}
						for _, n := range v.Names {
							declare(n.Name)
						}
					case *ast.TypeSpec:
						if v.Name != nil {
							declare(v.Name.Name)
						}
						walkExpr(v.Type)
					}
				}
			}
		case *ast.ExprStmt:
			walkExpr(st.X)
		case *ast.SendStmt:
			walkExpr(st.Chan)
			walkExpr(st.Value)
		case *ast.IncDecStmt:
			walkExpr(st.X)
		case *ast.AssignStmt:
			for _, rhs := range st.Rhs {
				walkExpr(rhs)
			}
			if st.Tok == token.DEFINE {
				for _, lhs := range st.Lhs {
					if id, ok := lhs.(*ast.Ident); ok {
						declare(id.Name)
					} else {
						walkExpr(lhs)
					}
				}
			} else {
				for _, lhs := range st.Lhs {
					walkExpr(lhs)
				}
			}
		case *ast.GoStmt:
			walkExpr(st.Call)
		case *ast.DeferStmt:
			walkExpr(st.Call)
		case *ast.ReturnStmt:
			for _, r := range st.Results {
				walkExpr(r)
			}
		case *ast.LabeledStmt:
			walkStmt(st.Stmt)
		case *ast.IfStmt:
			pushScope()
			walkStmt(st.Init)
			walkExpr(st.Cond)
			walkBlock(st.Body)
			walkStmt(st.Else)
			popScope()
		case *ast.SwitchStmt:
			pushScope()
			walkStmt(st.Init)
			walkExpr(st.Tag)
			walkBlock(st.Body)
			popScope()
		case *ast.TypeSwitchStmt:
			pushScope()
			walkStmt(st.Init)
			walkStmt(st.Assign)
			walkBlock(st.Body)
			popScope()
		case *ast.CaseClause:
			for _, e := range st.List {
				walkExpr(e)
			}
			pushScope()
			for _, b := range st.Body {
				walkStmt(b)
			}
			popScope()
		case *ast.SelectStmt:
			walkBlock(st.Body)
		case *ast.CommClause:
			pushScope()
			walkStmt(st.Comm)
			for _, b := range st.Body {
				walkStmt(b)
			}
			popScope()
		case *ast.ForStmt:
			pushScope()
			walkStmt(st.Init)
			walkExpr(st.Cond)
			walkStmt(st.Post)
			walkBlock(st.Body)
			popScope()
		case *ast.RangeStmt:
			pushScope()
			walkExpr(st.X)
			if st.Tok == token.DEFINE {
				if id, ok := st.Key.(*ast.Ident); ok {
					declare(id.Name)
				}
				if id, ok := st.Value.(*ast.Ident); ok {
					declare(id.Name)
				}
			} else {
				walkExpr(st.Key)
				walkExpr(st.Value)
			}
			walkBlock(st.Body)
			popScope()
		}
	}

	for _, decl := range file.Decls {
		if found {
			break
		}
		switch d := decl.(type) {
		case *ast.FuncDecl:
			pushScope()
			walkFieldTypes(d.Recv)
			declareFieldList(d.Recv)
			walkFieldTypes(d.Type.TypeParams)
			declareFieldList(d.Type.TypeParams)
			walkFieldTypes(d.Type.Params)
			declareFieldList(d.Type.Params)
			walkFieldTypes(d.Type.Results)
			declareFieldList(d.Type.Results)
			walkBlock(d.Body)
			popScope()
		case *ast.GenDecl:
			if d.Tok == token.IMPORT {
				continue
			}
			for _, sp := range d.Specs {
				switch v := sp.(type) {
				case *ast.TypeSpec:
					pushScope()
					walkFieldTypes(v.TypeParams)
					declareFieldList(v.TypeParams)
					walkExpr(v.Type)
					popScope()
				case *ast.ValueSpec:
					walkExpr(v.Type)
					for _, val := range v.Values {
						walkExpr(val)
					}
				}
			}
		}
	}
	return found
}
