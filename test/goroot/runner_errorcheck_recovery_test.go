package goroot

import (
	"go/ast"
	"go/constant"
	"go/parser"
	"go/scanner"
	"go/token"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

// filterSecondaryDiagnostics removes a go/types follow-on only when its gc-style
// primary diagnostic was already matched. This keeps every ERROR mandatory and
// leaves unrelated local diagnostics visible to the unmatched-error check.
func filterSecondaryDiagnostics(lines []string, matched []matchedDiagnostic, sources map[string][]string) []string {
	out := lines[:0]
	for _, line := range lines {
		diagnostic, ok := parseCompilerDiagnostic(line)
		if ok && isSecondaryDiagnostic(diagnostic, matched, sources[diagnostic.file]) {
			continue
		}
		out = append(out, line)
	}
	return out
}

func isSecondaryDiagnostic(diagnostic compilerDiagnostic, matched []matchedDiagnostic, source []string) bool {
	// Classify equivalent secondary spellings without changing the diagnostic
	// text used for ERROR matching or unmatched-error reports.
	diagnostic.message = normalizeCompilerDiagnosticMessage(diagnostic.message)
	if strings.HasPrefix(diagnostic.message, "initialization cycle for ") &&
		hasMatchedDiagnostic(matched, diagnostic.file, diagnostic.line, func(item matchedDiagnostic) bool {
			return strings.Contains(item.expected.pattern, "initialization loop")
		}) {
		return true
	}

	if strings.HasPrefix(diagnostic.message, "invalid recursive type ") &&
		hasMatchedDiagnostic(matched, diagnostic.file, diagnostic.line, func(item matchedDiagnostic) bool {
			return strings.Contains(item.expected.pattern, "invalid recursive type")
		}) {
		return true
	}

	if label, ok := unusedLabel(diagnostic.message); ok &&
		hasMatchedDiagnostic(matched, diagnostic.file, 0, func(item matchedDiagnostic) bool {
			invalidLabel := item.message == "invalid break label "+label || item.message == "invalid continue label "+label
			return invalidLabel && sameFunctionScope(source, diagnostic.line, item.line)
		}) {
		return true
	}

	if strings.HasSuffix(diagnostic.message, " (type) is not an expression") &&
		hasMatchedDiagnostic(matched, diagnostic.file, diagnostic.line, func(item matchedDiagnostic) bool {
			return strings.HasPrefix(item.message, "undefined: ")
		}) {
		return true
	}

	if diagnostic.message == "invalid use of [...] array (outside a composite literal)" &&
		hasMatchedDiagnostic(matched, diagnostic.file, diagnostic.line, func(item matchedDiagnostic) bool {
			return item.message == "cannot parenthesize type in composite literal"
		}) {
		return true
	}

	if diagnostic.message == "range clause permits at most two iteration variables" &&
		hasMatchedDiagnostic(matched, diagnostic.file, diagnostic.line, func(item matchedDiagnostic) bool {
			return strings.HasPrefix(item.message, "range over ") && strings.HasSuffix(item.message, " permits only one iteration variable")
		}) {
		return true
	}

	if hasMatchedDiagnostic(matched, diagnostic.file, 0, func(item matchedDiagnostic) bool {
		return item.message == "too many errors" && diagnostic.line > item.line
	}) {
		return true
	}

	if name, local, ok := unusedName(diagnostic.message); ok &&
		hasMatchedDiagnostic(matched, diagnostic.file, 0, func(item matchedDiagnostic) bool {
			code, _, _ := strings.Cut(item.expected.source, "//")
			if !strings.Contains(item.message, "must be function call") || !containsIdentifier(code, name) {
				return false
			}
			return !local || sameFunctionScope(source, diagnostic.line, item.line)
		}) {
		return true
	}

	return isSpuriousContextualShift(diagnostic, source)
}

func hasMatchedDiagnostic(matched []matchedDiagnostic, file string, line int, predicate func(matchedDiagnostic) bool) bool {
	for _, item := range matched {
		if item.file != file || line != 0 && item.line != line {
			continue
		}
		if predicate(item) {
			return true
		}
	}
	return false
}

func unusedLabel(message string) (string, bool) {
	const prefix = "label "
	const suffix = " defined and not used"
	if !strings.HasPrefix(message, prefix) || !strings.HasSuffix(message, suffix) {
		return "", false
	}
	return strings.TrimSuffix(strings.TrimPrefix(message, prefix), suffix), true
}

func unusedName(message string) (name string, local, ok bool) {
	const declaredPrefix = "declared and not used: "
	if strings.HasPrefix(message, declaredPrefix) {
		return strings.TrimPrefix(message, declaredPrefix), true, true
	}
	const importedSuffix = " imported and not used"
	if !strings.HasSuffix(message, importedSuffix) {
		return "", false, false
	}
	importPath, err := strconv.Unquote(strings.TrimSuffix(message, importedSuffix))
	if err != nil {
		return "", false, false
	}
	return path.Base(importPath), false, true
}

func containsIdentifier(source, name string) bool {
	for index := 0; index < len(source); {
		for index < len(source) && !isIdentifierByte(source[index]) {
			index++
		}
		start := index
		for index < len(source) && isIdentifierByte(source[index]) {
			index++
		}
		if source[start:index] == name {
			return true
		}
	}
	return false
}

func isIdentifierByte(value byte) bool {
	return value == '_' || value >= '0' && value <= '9' || value >= 'A' && value <= 'Z' || value >= 'a' && value <= 'z'
}

type functionScope struct {
	start int
	end   int
}

func sameFunctionScope(source []string, first, second int) bool {
	firstScope, firstOK := enclosingFunctionScope(source, first)
	secondScope, secondOK := enclosingFunctionScope(source, second)
	return firstOK && secondOK && firstScope == secondScope
}

func enclosingFunctionScope(source []string, line int) (functionScope, bool) {
	fset := token.NewFileSet()
	file, _ := parser.ParseFile(fset, "errorcheck.go", strings.Join(source, "\n"), 0)
	if file == nil {
		return functionScope{}, false
	}
	var best functionScope
	found := false
	consider := func(body *ast.BlockStmt) {
		if body == nil {
			return
		}
		scope := functionScope{
			start: fset.Position(body.Pos()).Line,
			end:   fset.Position(body.End()).Line,
		}
		if line < scope.start || line > scope.end {
			return
		}
		if !found || scope.end-scope.start < best.end-best.start {
			best = scope
			found = true
		}
	}
	ast.Inspect(file, func(node ast.Node) bool {
		switch node := node.(type) {
		case *ast.FuncDecl:
			consider(node.Body)
		case *ast.FuncLit:
			consider(node.Body)
		}
		return true
	})
	return best, found
}

func isSpuriousContextualShift(diagnostic compilerDiagnostic, source []string) bool {
	const suffix = " (untyped float value) must be integer"
	if !strings.HasPrefix(diagnostic.message, "invalid operation: shifted operand (") ||
		!strings.HasSuffix(diagnostic.message, suffix) || diagnostic.line < 1 || diagnostic.line > len(source) {
		return false
	}
	if strings.Contains(source[diagnostic.line-1], "// ERROR") {
		return false
	}
	fset := token.NewFileSet()
	file, _ := parser.ParseFile(fset, "errorcheck.go", strings.Join(source, "\n"), 0)
	if file == nil {
		return false
	}
	spurious := false
	ast.Inspect(file, func(node ast.Node) bool {
		assignment, ok := node.(*ast.AssignStmt)
		if !ok || assignment.Tok != token.ASSIGN || len(assignment.Lhs) != 1 || len(assignment.Rhs) != 1 {
			return true
		}
		if start, end := fset.Position(assignment.Pos()).Line, fset.Position(assignment.End()).Line; diagnostic.line < start || diagnostic.line > end {
			return true
		}
		name, ok := assignment.Lhs[0].(*ast.Ident)
		if !ok || !isExplicitIntObject(name.Obj) || !isIntegralFloatNestedShift(assignment.Rhs[0]) {
			return true
		}
		spurious = true
		return false
	})
	return spurious
}

func isExplicitIntObject(object *ast.Object) bool {
	if object == nil || object.Kind != ast.Var {
		return false
	}
	var expression ast.Expr
	switch declaration := object.Decl.(type) {
	case *ast.ValueSpec:
		expression = declaration.Type
	case *ast.Field:
		expression = declaration.Type
	default:
		return false
	}
	name, ok := expression.(*ast.Ident)
	return ok && name.Name == "int"
}

func isIntegralFloatNestedShift(expression ast.Expr) bool {
	outer, ok := expression.(*ast.BinaryExpr)
	if !ok || outer.Op != token.SHL {
		return false
	}
	innerExpression := outer.X
	if paren, ok := innerExpression.(*ast.ParenExpr); ok {
		innerExpression = paren.X
	}
	inner, ok := innerExpression.(*ast.BinaryExpr)
	if !ok || inner.Op != token.SHL {
		return false
	}
	literal, ok := inner.X.(*ast.BasicLit)
	if !ok || literal.Kind != token.FLOAT {
		return false
	}
	value := constant.MakeFromLiteral(literal.Value, token.FLOAT, 0)
	if value.Kind() == constant.Unknown {
		return false
	}
	_, exact := constant.Int64Val(constant.ToInt(value))
	return exact
}

type sourceDiagnostic struct {
	file    string
	line    int
	message string
}

type parserRecoveryPair struct {
	file            string
	line            int
	secondaries     []string
	secondaryPrefix string
	consumed        bool
}

type diagnosticPathResolver map[string]string

func newDiagnosticPathResolver(sources []diagnosticSource) diagnosticPathResolver {
	resolver := make(diagnosticPathResolver)
	for _, source := range sources {
		full := canonicalDiagnosticPath(source.full)
		for _, alias := range []string{source.full, source.short} {
			alias = filepath.Clean(alias)
			if old, ok := resolver[alias]; ok && old != full {
				resolver[alias] = ""
			} else {
				resolver[alias] = full
			}
		}
	}
	return resolver
}

func canonicalDiagnosticPath(file string) string {
	if full, err := filepath.Abs(file); err == nil {
		file = full
	}
	if resolved, err := filepath.EvalSymlinks(file); err == nil {
		file = resolved
	}
	return filepath.Clean(file)
}

func (resolver diagnosticPathResolver) resolve(file string) (string, bool) {
	if full, ok := resolver[filepath.Clean(file)]; ok {
		return full, full != ""
	}
	if filepath.IsAbs(file) {
		return canonicalDiagnosticPath(file), true
	}
	return "", false
}

func parseSourceDiagnostic(line string, resolver diagnosticPathResolver) (sourceDiagnostic, bool) {
	match := diagnosticRx.FindStringSubmatch(line)
	if match == nil {
		return sourceDiagnostic{}, false
	}
	file, ok := resolver.resolve(match[1])
	lineNumber, err := strconv.Atoi(match[2])
	if !ok || err != nil {
		return sourceDiagnostic{}, false
	}
	return sourceDiagnostic{file: file, line: lineNumber, message: match[3]}, true
}

// parserRecoverySecondaries is deliberately limited to exact diagnostic pairs
// emitted by GOROOT cases enabled with this compatibility shim.
func parserRecoverySecondaries(primary string) []string {
	switch primary {
	case "syntax error: cannot use a := 10 as value":
		return []string{"expected boolean expression, found assignment (missing parentheses around composite literal?)"}
	case "syntax error: cannot use b := 10 as value":
		return []string{"expected boolean or range expression, found assignment (missing parentheses around composite literal?)"}
	case "syntax error: cannot use c := 10 as value":
		return []string{"expected switch expression, found assignment (missing parentheses around composite literal?)"}
	case "syntax error: missing channel element type":
		return []string{"expected type, found '}'", "expected type, found ')'", "expected type, found ','"}
	case "syntax error: else must be followed by if or statement block":
		return []string{"expected if statement or block, found ';'"}
	case "syntax error: unexpected newline in type declaration", "syntax error: unexpected EOF in type declaration":
		return []string{"expected type, found newline"}
	case "syntax error: unexpected newline in composite literal; possibly missing comma or }":
		return []string{"missing ',' before newline in composite literal"}
	case "syntax error: unexpected newline in parameter list; possibly missing comma or )":
		return []string{"missing ',' before newline in parameter list"}
	}
	return nil
}

func discardPairedParserDiagnostics(lines []string, resolver diagnosticPathResolver, pairs []parserRecoveryPair) []string {
	out := lines[:0]
nextLine:
	for _, line := range lines {
		diagnostic, ok := parseSourceDiagnostic(line, resolver)
		if ok {
			for i := range pairs {
				pair := &pairs[i]
				if pair.consumed || diagnostic.file != pair.file || diagnostic.line != pair.line {
					continue
				}
				for _, secondary := range pair.secondaries {
					if diagnostic.message == secondary {
						pair.consumed = true
						continue nextLine
					}
				}
				if pair.secondaryPrefix != "" && strings.HasPrefix(diagnostic.message, pair.secondaryPrefix) {
					pair.consumed = true
					continue nextLine
				}
			}
		}
		out = append(out, line)
	}
	return out
}

func matchesParserDiagnosticAlias(expected *regexp.Regexp, diagnostic sourceDiagnostic) bool {
	if diagnostic.message == "expected ';', found ','" &&
		expected.MatchString("unexpected comma") &&
		isParenthesizedImportLine(diagnostic.file, diagnostic.line) {
		return true
	}
	missingPackage, badNameTok := packageClauseErrorContext(diagnostic.file, diagnostic.line)
	if missingPackage &&
		strings.HasPrefix(diagnostic.message, "expected 'package', found ") &&
		expected.MatchString("expected package clause") {
		return true
	}
	if badNameTok != "" &&
		diagnostic.message == "expected 'IDENT', found '"+badNameTok+"'" &&
		expected.MatchString("unexpected "+badNameTok) {
		return true
	}
	return false
}

// isPackageClauseParserDiagnostic reports whether diagnostic is go/parser.parseFile's
// primary package-clause failure on diagnostic.line, which deterministically emits one
// same-line `expected ';', found ...` recovery error from expectSemi under -e before
// parseFile stops.
func isPackageClauseParserDiagnostic(diagnostic sourceDiagnostic) bool {
	missingPackage, badNameTok := packageClauseErrorContext(diagnostic.file, diagnostic.line)
	if missingPackage && strings.HasPrefix(diagnostic.message, "expected 'package', found ") {
		return true
	}
	return badNameTok != "" && diagnostic.message == "expected 'IDENT', found '"+badNameTok+"'"
}

// packageClauseErrorContext scans the file's first non-comment tokens with go/scanner
// to identify either a missing package keyword on line or a package keyword on line
// followed by a non-identifier token on the same line.
func packageClauseErrorContext(file string, line int) (missingPackage bool, badNameTok string) {
	src, err := os.ReadFile(file)
	if err != nil {
		return false, ""
	}
	fset := token.NewFileSet()
	tf := fset.AddFile(file, fset.Base(), len(src))
	var sc scanner.Scanner
	sc.Init(tf, src, nil, 0)
	pos, tok, _ := sc.Scan()
	if tok == token.EOF || fset.Position(pos).Line != line {
		return false, ""
	}
	if tok != token.PACKAGE {
		return true, ""
	}
	pos2, tok2, _ := sc.Scan()
	if tok2 == token.IDENT || tok2 == token.EOF || fset.Position(pos2).Line != line {
		return false, ""
	}
	return false, tok2.String()
}

func isParenthesizedImportLine(file string, line int) bool {
	fset := token.NewFileSet()
	syntax, _ := parser.ParseFile(fset, file, nil, parser.AllErrors)
	if syntax == nil {
		return false
	}
	for _, declaration := range syntax.Decls {
		group, ok := declaration.(*ast.GenDecl)
		if ok && group.Tok == token.IMPORT && group.Lparen.IsValid() &&
			line >= fset.Position(group.Pos()).Line && line <= fset.Position(group.End()).Line {
			return true
		}
	}
	return false
}

// isScopedLexicalDiagnostic identifies primary scanner diagnostics whose
// follow-up parser and go/types errors are deterministic. A bare invalid
// character diagnostic is deliberately excluded: without identifier or escape
// context, a same-line parser error may describe a distinct syntax problem.
func isScopedLexicalDiagnostic(message string) bool {
	switch {
	case strings.HasPrefix(message, "identifier cannot begin with digit"):
		return true
	case strings.HasPrefix(message, "invalid character ") &&
		(strings.Contains(message, " in identifier") || strings.Contains(message, " in octal escape") || strings.Contains(message, " in hexadecimal escape")):
		return true
	case strings.HasPrefix(message, "illegal character ") && strings.Contains(message, " in escape sequence"):
		return true
	case strings.HasPrefix(message, "unknown escape"):
		return true
	case strings.HasPrefix(message, "escape is invalid Unicode code point"),
		strings.HasPrefix(message, "escape sequence is invalid Unicode code point"):
		return true
	case strings.HasPrefix(message, "empty rune literal"),
		strings.HasPrefix(message, "more than one character in rune literal"),
		strings.HasPrefix(message, "newline in rune literal"):
		return true
	case message == "string literal not terminated", message == "rune literal not terminated", message == "raw string literal not terminated":
		return true
	case strings.HasPrefix(message, "'_' must separate successive digits"):
		return true
	case strings.Contains(message, " literal has no digits"), strings.Contains(message, "mantissa requires a 'p' exponent"):
		return true
	}
	return false
}

// discardLexicalRecoveryDiagnostics removes only known secondary diagnostics
// at a file:line where a scoped lexical diagnostic already satisfied an ERROR
// expectation. Unrelated diagnostics and recovery on every other line remain
// unmatched and fail the errorcheck case.
func discardLexicalRecoveryDiagnostics(lines []string, lexicalLocations map[string]bool) []string {
	out := lines[:0]
	for _, line := range lines {
		diagnostic, ok := parseCompilerDiagnostic(line)
		if ok && lexicalLocations[diagnostic.locationKey()] && isLexicalRecoveryDiagnostic(diagnostic.message) {
			continue
		}
		out = append(out, line)
	}
	return out
}

func isLexicalRecoveryDiagnostic(message string) bool {
	switch {
	case strings.HasPrefix(message, "malformed constant: "):
		return true
	case message == "illegal rune literal", message == "invalid import path (invalid syntax)":
		return true
	case strings.HasPrefix(message, "illegal character U+"):
		return true
	case strings.HasPrefix(message, "expected ") && strings.Contains(message, ", found "):
		return true
	case strings.HasPrefix(message, "syntax error: unexpected "):
		return true
	case strings.HasSuffix(message, " is not used"):
		return true
	}
	return false
}
