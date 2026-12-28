package toolcompile

import (
	"errors"
	"fmt"
	"go/ast"
	"go/scanner"
	"go/token"
	"strings"
	"unicode"
	"unicode/utf8"
)

// isContinuableParseDiagnostics reports whether every parse diagnostic in diags
// is an AST-intact semantic check emitted by go/parser (missing 3-index slice
// indices or >2 range iteration variables) so go/types can still run on the AST.
func isContinuableParseDiagnostics(diags []Diagnostic) bool {
	if len(diags) == 0 {
		return false
	}
	for _, d := range diags {
		switch d.Message {
		case "middle index required in 3-index slice",
			"final index required in 3-index slice",
			"expected at most 2 expressions",
			"range clause permits at most two iteration variables":
		default:
			return false
		}
	}
	return true
}

func normalizeContinuableParseDiagnostics(diags []Diagnostic) []Diagnostic {
	out := make([]Diagnostic, len(diags))
	for i, d := range diags {
		if d.Message == "expected at most 2 expressions" {
			d.Message = "range clause permits at most two iteration variables"
		}
		out[i] = d
	}
	return out
}

// mergeContinuableParseDiagnostics merges AST-intact parse diagnostics with
// subsequent typechecker diagnostics, suppressing redundant range-clause count
// errors only when go/types already reported a stricter single-variable range
// error within the same range statement span.
func mergeContinuableParseDiagnostics(
	fset *token.FileSet,
	files []*ast.File,
	parseDiags, typeDiags []Diagnostic,
) []Diagnostic {
	type stmtSpan struct {
		file  string
		start token.Position
		end   token.Position
	}
	var chanRangeSpans []stmtSpan
	for _, d := range typeDiags {
		if strings.HasPrefix(d.Message, "range over ") && strings.HasSuffix(d.Message, " permits only one iteration variable") {
			if start, end, ok := findRangeStmtSpanAt(fset, files, d.File, d.Line, d.Col); ok {
				chanRangeSpans = append(chanRangeSpans, stmtSpan{file: d.File, start: start, end: end})
			}
		}
	}
	out := make([]Diagnostic, 0, len(parseDiags)+len(typeDiags))
	for _, d := range parseDiags {
		if d.Message == "range clause permits at most two iteration variables" {
			suppressed := false
			for _, sp := range chanRangeSpans {
				if sp.file == d.File && posInSpan(d.Line, d.Col, sp.start, sp.end) {
					suppressed = true
					break
				}
			}
			if suppressed {
				continue
			}
		}
		out = append(out, d)
	}
	out = append(out, typeDiags...)
	return out
}

func findRangeStmtSpanAt(
	fset *token.FileSet,
	files []*ast.File,
	file string,
	line, col int,
) (token.Position, token.Position, bool) {
	if fset == nil {
		return token.Position{}, token.Position{}, false
	}
	var bestStart, bestEnd token.Position
	var bestWidth int
	found := false
	for _, af := range files {
		if af == nil {
			continue
		}
		ast.Inspect(af, func(n ast.Node) bool {
			if n == nil {
				return false
			}
			switch x := n.(type) {
			case *ast.RangeStmt, *ast.BadStmt:
				start := fset.Position(x.Pos())
				end := fset.Position(x.End())
				if start.Filename == file && posInSpan(line, col, start, end) {
					width := int(x.End() - x.Pos())
					if !found || width < bestWidth {
						bestStart = start
						bestEnd = end
						bestWidth = width
						found = true
					}
				}
			}
			return true
		})
	}
	return bestStart, bestEnd, found
}

type fileLineKey struct {
	file string
	line int
}

// refineFileParseDiagnostics converts raw go/scanner and go/parser errors for
// one source file into clean Go compiler diagnostics:
//   - deduplicates repeated parser errors at the same position,
//   - refines generic lexical messages ("illegal character", "illegal rune literal",
//     "illegal byte order mark") using the source bytes and suppresses same-line
//     `found 'ILLEGAL'` parser follow-ons,
//   - suppresses meaningless follow-up EOF unwind diagnostics once an earlier
//     non-EOF parse error has been recorded (matching cmd/compile), and
//   - formats go/parser "expected X, found Y" messages in standard Go syntax
//     error form.
func refineFileParseDiagnostics(src []byte, perr error) []Diagnostic {
	var rawErrs scanner.ErrorList
	if errors.As(perr, &rawErrs) {
		return refineScannerErrorList(src, rawErrs)
	}
	var se *scanner.Error
	if errors.As(perr, &se) {
		return refineScannerErrorList(src, scanner.ErrorList{se})
	}
	return []Diagnostic{{Message: perr.Error()}}
}

func refineScannerErrorList(src []byte, rawErrs scanner.ErrorList) []Diagnostic {
	if len(rawErrs) == 0 {
		return nil
	}

	// Pass 1: exact deduplication + lexical refinement.
	type dedupKey struct {
		file string
		line int
		col  int
		msg  string
	}
	type entry struct {
		err   scanner.Error
		isLex bool
	}
	seen := make(map[dedupKey]bool, len(rawErrs))
	lexicalLines := make(map[fileLineKey]bool)
	unterminatedLitLines := make(map[fileLineKey]bool)
	hasEOFUnterminated := false
	entries := make([]entry, 0, len(rawErrs))

	for _, e := range rawErrs {
		if e == nil {
			continue
		}
		k := dedupKey{file: e.Pos.Filename, line: e.Pos.Line, col: e.Pos.Column, msg: e.Msg}
		if seen[k] {
			continue
		}
		seen[k] = true

		refined, isLex := refineLexicalError(src, e.Pos.Offset, e.Msg)
		fl := fileLineKey{file: e.Pos.Filename, line: e.Pos.Line}
		if isLex {
			lexicalLines[fl] = true
			if isUnterminatedLiteralError(e.Msg) {
				unterminatedLitLines[fl] = true
				if e.Msg == "raw string literal not terminated" || e.Msg == "comment not terminated" {
					hasEOFUnterminated = true
				}
			}
		}
		entries = append(entries, entry{
			err:   scanner.Error{Pos: e.Pos, Msg: refined},
			isLex: isLex,
		})
	}

	// Pass 2: drop same-line `found 'ILLEGAL'` parser cascades after a lexical
	// error, then compute hasNonEOFParserErr strictly from retained diagnostics.
	filtered := make([]scanner.Error, 0, len(entries))
	hasNonEOFParserErr := false
	droppedIllegal := false
	for _, ent := range entries {
		e := ent.err
		if lexicalLines[fileLineKey{file: e.Pos.Filename, line: e.Pos.Line}] && strings.Contains(e.Msg, "found 'ILLEGAL'") {
			droppedIllegal = true
			continue
		}
		if !ent.isLex && !isParserEOFCascade(src, e) {
			hasNonEOFParserErr = true
		}
		filtered = append(filtered, e)
	}

	// Pass 3: suppress follow-up EOF unwind diagnostics when an earlier retained
	// non-EOF parser error ran recovery, an unterminated literal consumed EOF,
	// or a dropped ILLEGAL cascade caused go/parser to skip past balanced
	// delimiters. Preserve independent EOF errors (such as an unclosed block
	// after a terminated lexical error or invalid character).
	if hasNonEOFParserErr {
		kept := filtered[:0]
		for _, e := range filtered {
			if isParserEOFCascade(src, e) {
				continue
			}
			kept = append(kept, e)
		}
		filtered = kept
	} else {
		suppressBalancedIllegalEOF := hasEOFUnterminated || (droppedIllegal && !hasUnclosedDelimiter(src))
		var nonEOF []scanner.Error
		var eofErrs []scanner.Error
		for _, e := range filtered {
			if isParserEOFCascade(src, e) {
				if !suppressBalancedIllegalEOF && !unterminatedLitLines[fileLineKey{file: e.Pos.Filename, line: e.Pos.Line}] {
					eofErrs = append(eofErrs, e)
				}
				continue
			}
			nonEOF = append(nonEOF, e)
		}
		if len(eofErrs) > 0 {
			nonEOF = append(nonEOF, pickPrimaryEOFError(eofErrs))
		}
		filtered = nonEOF
	}

	// Pass 4: suppress known same-line go/parser recovery follow-ons under AllErrors
	// and format parser syntax errors into standard Go compiler phrasing.
	dropSameLineAfter := make(map[fileLineKey]bool)
	out := make([]Diagnostic, 0, len(filtered))
	for _, e := range filtered {
		fl := fileLineKey{file: e.Pos.Filename, line: e.Pos.Line}
		if dropSameLineAfter[fl] && isSameLineRecoveryFollowOn(e.Msg) {
			continue
		}
		msg, suppressLine := formatParserSyntaxError(src, e)
		if suppressLine {
			dropSameLineAfter[fl] = true
		}
		out = append(out, Diagnostic{
			File:    e.Pos.Filename,
			Line:    e.Pos.Line,
			Col:     e.Pos.Column,
			Message: msg,
		})
	}
	return out
}

func isUnterminatedLiteralError(msg string) bool {
	return msg == "string literal not terminated" ||
		msg == "rune literal not terminated" ||
		msg == "raw string literal not terminated" ||
		msg == "comment not terminated"
}

func isParserEOFCascade(src []byte, e scanner.Error) bool {
	if strings.HasSuffix(e.Msg, ", found 'EOF'") {
		return true
	}
	if e.Pos.Offset >= len(src) && (e.Msg == "missing ',' in argument list" || e.Msg == "missing ',' in parameter list") {
		return true
	}
	return false
}

func pickPrimaryEOFError(errs []scanner.Error) scanner.Error {
	for _, e := range errs {
		if strings.HasPrefix(e.Msg, "expected ')'") ||
			strings.HasPrefix(e.Msg, "expected '}'") ||
			strings.HasPrefix(e.Msg, "expected ']'") {
			return e
		}
	}
	return errs[0]
}

func isSameLineRecoveryFollowOn(msg string) bool {
	return msg == "expected type, found ')'" ||
		msg == "expected type, found newline" ||
		strings.HasPrefix(msg, "expected ';', found ") ||
		strings.HasPrefix(msg, "expected '}', found ") ||
		strings.HasPrefix(msg, "expected operand, found ") ||
		strings.HasPrefix(msg, "expected '{', found ")
}

func refineLexicalError(src []byte, offset int, msg string) (string, bool) {
	switch {
	case msg == "illegal byte order mark":
		return "invalid BOM in the middle of the file", true
	case msg == "illegal rune literal":
		return refineIllegalRuneLiteral(src, offset), true
	case strings.HasPrefix(msg, "illegal character ") && !strings.Contains(msg, " in escape sequence"):
		return refineIllegalCharacter(src, offset, msg), true
	case msg == "string literal not terminated",
		msg == "rune literal not terminated",
		msg == "raw string literal not terminated",
		msg == "comment not terminated",
		strings.Contains(msg, " in escape sequence"),
		strings.HasPrefix(msg, "unknown escape"),
		strings.HasPrefix(msg, "escape sequence is invalid Unicode code point"),
		strings.HasPrefix(msg, "escape is invalid Unicode code point"),
		strings.HasPrefix(msg, "'_' must separate successive digits"),
		strings.Contains(msg, " literal has no digits"),
		strings.Contains(msg, "mantissa requires a 'p' exponent"):
		return msg, true
	}
	return msg, false
}

func refineIllegalRuneLiteral(src []byte, offset int) string {
	if offset < 0 || offset >= len(src) || src[offset] != '\'' {
		return "illegal rune literal"
	}
	if offset+1 < len(src) && src[offset+1] == '\'' {
		return "empty rune literal"
	}
	// Count characters before closing '\'' on the same line.
	i := offset + 1
	count := 0
	for i < len(src) && src[i] != '\n' {
		if src[i] == '\'' {
			if count == 0 {
				return "empty rune literal"
			}
			if count > 1 {
				return "more than one character in rune literal"
			}
			return "illegal rune literal"
		}
		if src[i] == '\\' && i+1 < len(src) {
			i += 2
			count++
			continue
		}
		_, sz := utf8.DecodeRune(src[i:])
		if sz <= 0 {
			break
		}
		i += sz
		count++
	}
	return "illegal rune literal"
}

func refineIllegalCharacter(src []byte, offset int, msg string) string {
	if offset >= 0 && offset < len(src) {
		r, sz := utf8.DecodeRune(src[offset:])
		if r != utf8.RuneError && sz > 0 {
			if r > 0x7f && unicode.IsDigit(r) && !hasIdentRuneImmediatelyBefore(src, offset) {
				return "identifier cannot begin with digit"
			}
			if isInsideIdentifierContext(src, offset, sz) {
				return "invalid character " + strings.TrimPrefix(msg, "illegal character ") + " in identifier"
			}
		}
	}
	return "invalid character " + strings.TrimPrefix(msg, "illegal character ")
}

func hasIdentRuneImmediatelyBefore(src []byte, offset int) bool {
	if offset <= 0 || offset > len(src) {
		return false
	}
	r, _ := utf8.DecodeLastRune(src[:offset])
	return r == '_' || unicode.IsLetter(r) || unicode.IsDigit(r)
}

func isInsideIdentifierContext(src []byte, offset, sz int) bool {
	// Check word immediately before offset: must be a non-keyword identifier.
	if hasIdentRuneImmediatelyBefore(src, offset) {
		start := offset
		for start > 0 {
			r, rsz := utf8.DecodeLastRune(src[:start])
			if r != '_' && !unicode.IsLetter(r) && !unicode.IsDigit(r) {
				break
			}
			start -= rsz
		}
		word := string(src[start:offset])
		if word != "" && !token.Lookup(word).IsKeyword() {
			return true
		}
	}
	return false
}

func formatParserSyntaxError(src []byte, e scanner.Error) (msg string, suppressSameLine bool) {
	raw := e.Msg
	switch raw {
	case "invalid use of ...":
		return raw, true
	case "unexpected newline, expecting { after if clause":
		return "unexpected newline, expected { after if clause", false
	case "missing ',' before newline in composite literal":
		return "syntax error: unexpected newline in composite literal; possibly missing comma or }", false
	case "missing ',' before newline in parameter list":
		return "syntax error: unexpected newline in parameter list; possibly missing comma or )", false
	case "missing ',' before newline in argument list":
		return "syntax error: unexpected newline in argument list; possibly missing comma or )", false
	case "expected 'chan'":
		tok := scanTokenDescAt(src, e.Pos.Offset)
		if tok != "" {
			return fmt.Sprintf("syntax error: unexpected %s, expected chan", tok), false
		}
		return raw, false
	case "expected channel type":
		tok := scanTokenAfterArrowAt(src, e.Pos.Offset)
		if tok != "" {
			return fmt.Sprintf("syntax error: unexpected %s, expected chan", tok), false
		}
		return raw, false
	}

	if strings.HasPrefix(raw, "expected 'package', found ") {
		return "syntax error: expected package clause", true
	}
	if strings.HasPrefix(raw, "expected 'IDENT', found ") && firstKeywordOnLine(src, e.Pos.Offset) == "package" {
		return raw, true
	}
	if strings.HasPrefix(raw, "expected if statement or block, found ") {
		return "syntax error: else must be followed by if or statement block", false
	}
	if strings.HasPrefix(raw, "expected boolean expression, found assignment ") ||
		strings.HasPrefix(raw, "expected boolean or range expression, found assignment ") ||
		strings.HasPrefix(raw, "expected switch expression, found assignment ") {
		if expr := extractClauseHeaderExpr(src, e.Pos.Offset); expr != "" {
			return fmt.Sprintf("syntax error: cannot use %s as value", expr), false
		}
		return raw, false
	}
	if strings.HasPrefix(raw, "expected boolean expression, found simple statement ") ||
		strings.HasPrefix(raw, "expected boolean or range expression, found simple statement ") ||
		strings.HasPrefix(raw, "expected switch expression, found simple statement ") {
		if expr := extractClauseHeaderExpr(src, e.Pos.Offset); strings.Contains(expr, "<-") {
			return fmt.Sprintf("syntax error: cannot use %s as value", expr), false
		}
		return raw, false
	}
	if found, ok := strings.CutPrefix(raw, "expected selector or type assertion, found "); ok {
		return fmt.Sprintf("syntax error: unexpected %s, expected name or (", formatFoundToken(found)), false
	}
	if raw == "expected '{', found 'var'" || raw == "expected operand, found 'var'" {
		if kw := prevTokenKeywordOnLine(src, e.Pos.Offset); kw == "switch" || kw == "for" {
			return fmt.Sprintf("syntax error: var declaration not allowed in %s initializer", kw), true
		}
	}
	if raw == "expected '{', found newline" {
		if kw := firstKeywordOnLine(src, e.Pos.Offset); kw == "if" || kw == "for" {
			return fmt.Sprintf("syntax error: unexpected newline, expected { after %s clause", kw), false
		} else if kw == "switch" {
			return "syntax error: unexpected newline, missing { after switch clause", false
		}
	}
	if raw == "expected operand, found '{'" && isAfterForHeaderNewline(src, e.Pos.Offset) {
		return "syntax error: unexpected {, expected for loop condition", false
	}
	if found, ok := strings.CutPrefix(raw, "expected type, found "); ok {
		if prevTokenIsChan(src, e.Pos.Offset) {
			return "syntax error: missing channel element type", false
		}
		if found == "newline" && isIncompleteTypeDeclLine(src, e.Pos.Offset) {
			if isOnlyCommentsOrSpaceToEOF(src, e.Pos.Offset) {
				return "syntax error: unexpected EOF in type declaration", false
			}
			return "syntax error: unexpected newline in type declaration", false
		}
	}
	if strings.HasPrefix(raw, "expected 'chan', found ") {
		return raw, true
	}
	if found, ok := strings.CutPrefix(raw, "expected '}', found "); ok && found != "'EOF'" {
		if isDirectlyInsideSwitchHeader(src, e.Pos.Offset) {
			return fmt.Sprintf("syntax error: unexpected %s, expected case or default or }", formatFoundToken(found)), true
		}
	}
	if raw == "expected statement, found 'else'" {
		return "syntax error: unexpected keyword else", false
	}

	// General "expected <want>, found <found>" formatting for clear Go compiler phrasing.
	if rest, ok := strings.CutPrefix(raw, "expected "); ok {
		if want, found, ok := strings.Cut(rest, ", found "); ok {
			if found == "'EOF'" {
				return fmt.Sprintf("syntax error: unexpected EOF, expected %s", unquoteExpectedTok(want)), false
			}
			switch want {
			case "';'":
				if found == "','" {
					return "syntax error: unexpected comma, expected ;", false
				}
				return fmt.Sprintf("syntax error: unexpected %s at end of statement", formatFoundToken(found)), false
			case "':'":
				return fmt.Sprintf("syntax error: unexpected %s, expected :", formatFoundToken(found)), false
			}
		}
	}
	return raw, false
}

func formatFoundToken(found string) string {
	switch found {
	case "newline":
		return "newline"
	case "'EOF'":
		return "EOF"
	case "','":
		return "comma"
	case "';'":
		return "semicolon"
	}
	if len(found) >= 2 && found[0] == '\'' && found[len(found)-1] == '\'' {
		inner := found[1 : len(found)-1]
		if token.Lookup(inner).IsKeyword() {
			return "keyword " + inner
		}
		return inner
	}
	if len(found) > 0 {
		c := found[0]
		if (c >= '0' && c <= '9') || c == '.' || c == '"' || c == '`' || c == '\'' {
			return "literal " + found
		}
		if token.IsIdentifier(found) {
			return "name " + found
		}
	}
	return found
}

func unquoteExpectedTok(want string) string {
	if len(want) >= 2 && want[0] == '\'' && want[len(want)-1] == '\'' {
		return want[1 : len(want)-1]
	}
	return want
}
