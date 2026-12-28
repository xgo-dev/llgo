package toolcompile

import (
	"errors"
	"fmt"
	"go/scanner"
	"go/token"
	"strconv"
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
// errors when go/types already reported a stricter single-variable channel range.
func mergeContinuableParseDiagnostics(parseDiags, typeDiags []Diagnostic) []Diagnostic {
	chanRangeLines := make(map[fileLineKey]bool)
	for _, d := range typeDiags {
		if strings.HasPrefix(d.Message, "range over ") && strings.HasSuffix(d.Message, " permits only one iteration variable") {
			chanRangeLines[fileLineKey{file: d.File, line: d.Line}] = true
		}
	}
	out := make([]Diagnostic, 0, len(parseDiags)+len(typeDiags))
	for _, d := range parseDiags {
		if d.Message == "range clause permits at most two iteration variables" &&
			chanRangeLines[fileLineKey{file: d.File, line: d.Line}] {
			continue
		}
		out = append(out, d)
	}
	out = append(out, typeDiags...)
	return out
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
	seen := make(map[dedupKey]bool, len(rawErrs))
	lexicalLines := make(map[fileLineKey]bool)
	unterminatedLitLines := make(map[fileLineKey]bool)
	entries := make([]scanner.Error, 0, len(rawErrs))
	hasNonEOFParserErr := false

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
			}
		} else if !isParserEOFCascade(src, *e) {
			hasNonEOFParserErr = true
		}
		entries = append(entries, scanner.Error{Pos: e.Pos, Msg: refined})
	}

	// Pass 2: drop same-line `found 'ILLEGAL'` parser cascades after a lexical error.
	filtered := make([]scanner.Error, 0, len(entries))
	for _, e := range entries {
		if lexicalLines[fileLineKey{file: e.Pos.Filename, line: e.Pos.Line}] && strings.Contains(e.Msg, "found 'ILLEGAL'") {
			continue
		}
		filtered = append(filtered, e)
	}

	// Pass 3: suppress follow-up EOF unwind diagnostics when an earlier non-EOF
	// parser error ran recovery or an unterminated literal consumed EOF; when
	// independent EOF errors remain (e.g. terminated lexical error followed by
	// an unclosed block), preserve non-EOF errors plus the single primary EOF.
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
		var nonEOF []scanner.Error
		var eofErrs []scanner.Error
		for _, e := range filtered {
			if isParserEOFCascade(src, e) {
				if !unterminatedLitLines[fileLineKey{file: e.Pos.Filename, line: e.Pos.Line}] {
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

func lineBounds(src []byte, offset int) (start, end int) {
	if offset < 0 {
		offset = 0
	}
	if offset > len(src) {
		offset = len(src)
	}
	start = offset
	for start > 0 && src[start-1] != '\n' {
		start--
	}
	end = offset
	for end < len(src) && src[end] != '\n' {
		end++
	}
	return start, end
}

type scannedTok struct {
	tok token.Token
	lit string
	off int
}

func scanFirstTokens(data []byte, limit int) []scannedTok {
	if len(data) == 0 || limit <= 0 {
		return nil
	}
	fset := token.NewFileSet()
	tf := fset.AddFile("", 1, len(data))
	var sc scanner.Scanner
	sc.Init(tf, data, func(token.Position, string) {}, 0)
	out := make([]scannedTok, 0, min(limit, 8))
	for len(out) < limit {
		pos, tok, lit := sc.Scan()
		if tok == token.EOF {
			break
		}
		out = append(out, scannedTok{tok: tok, lit: lit, off: tf.Offset(pos)})
	}
	return out
}

func scanLineTokens(line []byte) []scannedTok {
	if len(line) == 0 {
		return nil
	}
	fset := token.NewFileSet()
	tf := fset.AddFile("", 1, len(line))
	var sc scanner.Scanner
	sc.Init(tf, line, func(token.Position, string) {}, 0)
	var out []scannedTok
	for {
		pos, tok, lit := sc.Scan()
		if tok == token.EOF {
			break
		}
		out = append(out, scannedTok{tok: tok, lit: lit, off: tf.Offset(pos)})
	}
	return out
}

func scanTokenDescAt(src []byte, offset int) string {
	if offset < 0 || offset >= len(src) {
		return ""
	}
	toks := scanFirstTokens(src[offset:], 1)
	if len(toks) == 0 {
		return ""
	}
	if toks[0].lit != "" {
		return toks[0].lit
	}
	return toks[0].tok.String()
}

func scanTokenAfterArrowAt(src []byte, offset int) string {
	if offset < 0 || offset >= len(src) {
		return ""
	}
	toks := scanFirstTokens(src[offset:], 2)
	idx := 0
	if len(toks) > 1 && toks[0].tok == token.ARROW {
		idx = 1
	}
	if idx >= len(toks) {
		return ""
	}
	if toks[idx].lit != "" {
		return toks[idx].lit
	}
	return toks[idx].tok.String()
}

func prevTokenIsChan(src []byte, offset int) bool {
	if offset <= 0 || offset > len(src) {
		return false
	}
	// Scan prefix of file (last 256 bytes is plenty to find preceding token across newlines/comments).
	start := max(0, offset-256)
	for start > 0 && src[start-1] != '\n' {
		start--
	}
	toks := scanLineTokens(src[start:offset])
	for i := len(toks) - 1; i >= 0; i-- {
		if toks[i].tok == token.SEMICOLON && toks[i].lit == "\n" {
			continue
		}
		return toks[i].tok == token.CHAN
	}
	return false
}

func prevTokenKeywordOnLine(src []byte, offset int) string {
	if offset < 0 {
		offset = 0
	}
	if offset > len(src) {
		offset = len(src)
	}
	start, _ := lineBounds(src, offset)
	if offset <= start {
		return ""
	}
	toks := scanLineTokens(src[start:offset])
	for i := len(toks) - 1; i >= 0; i-- {
		if toks[i].tok == token.SEMICOLON {
			continue
		}
		if toks[i].tok.IsKeyword() {
			return toks[i].tok.String()
		}
		return ""
	}
	return ""
}

func firstKeywordOnLine(src []byte, offset int) string {
	start, end := lineBounds(src, offset)
	toks := scanLineTokens(src[start:end])
	if len(toks) > 0 && toks[0].tok.IsKeyword() {
		return toks[0].tok.String()
	}
	return ""
}

func extractClauseHeaderExpr(src []byte, offset int) string {
	start, end := lineBounds(src, offset)
	line := string(src[start:end])
	trimmed := strings.TrimSpace(line)
	for _, kw := range []string{"if ", "if\t", "for ", "for\t", "switch ", "switch\t"} {
		if rest, ok := strings.CutPrefix(trimmed, kw); ok {
			if before, _, ok := strings.Cut(rest, "{"); ok {
				return strings.TrimSpace(before)
			}
		}
	}
	return ""
}

func isIncompleteTypeDeclLine(src []byte, offset int) bool {
	start, end := lineBounds(src, offset)
	toks := scanLineTokens(src[start:end])
	// Drop implicit trailing newline semicolon.
	if len(toks) > 0 && toks[len(toks)-1].tok == token.SEMICOLON && toks[len(toks)-1].lit == "\n" {
		toks = toks[:len(toks)-1]
	}
	return len(toks) == 2 && toks[0].tok == token.TYPE && toks[1].tok == token.IDENT
}

func isOnlyCommentsOrSpaceToEOF(src []byte, offset int) bool {
	if offset < 0 {
		offset = 0
	}
	if offset >= len(src) {
		return true
	}
	toks := scanFirstTokens(src[offset:], 16)
	for _, tk := range toks {
		if tk.tok != token.SEMICOLON || tk.lit != "\n" {
			return false
		}
	}
	// If all scanned tokens were implicit newlines and more might follow, scan remaining.
	if len(toks) == 16 {
		for _, tk := range scanLineTokens(src[offset:]) {
			if tk.tok != token.SEMICOLON || tk.lit != "\n" {
				return false
			}
		}
	}
	return true
}

func isAfterForHeaderNewline(src []byte, offset int) bool {
	start, _ := lineBounds(src, offset)
	if start == 0 {
		return false
	}
	prevEnd := start - 1
	prevStart, _ := lineBounds(src, prevEnd)
	toks := scanLineTokens(src[prevStart:prevEnd])
	return len(toks) >= 2 && toks[0].tok == token.FOR
}

func isDirectlyInsideSwitchHeader(src []byte, offset int) bool {
	start, _ := lineBounds(src, offset)
	if start == 0 {
		return false
	}
	// Walk backward across preceding non-empty lines to check if the opening line is `switch ... {`.
	pos := start
	for pos > 0 {
		prevEnd := pos - 1
		prevStart, _ := lineBounds(src, prevEnd)
		toks := scanLineTokens(src[prevStart:prevEnd])
		if len(toks) == 0 || (len(toks) == 1 && toks[0].tok == token.SEMICOLON) {
			pos = prevStart
			continue
		}
		return toks[0].tok == token.SWITCH || toks[0].tok == token.SELECT
	}
	return false
}

// isBlankBeforeOnLine reports whether only horizontal whitespace precedes
// offset on its source line.
func isBlankBeforeOnLine(src []byte, offset int) bool {
	if offset < 0 || offset > len(src) {
		return true
	}
	for i := offset - 1; i >= 0 && src[i] != '\n'; i-- {
		if src[i] != ' ' && src[i] != '\t' && src[i] != '\r' {
			return false
		}
	}
	return true
}

// parseDiagnosticKey returns a canonical dedup key for (file, line, message).
func parseDiagnosticKey(file string, line int, msg string) string {
	return file + ":" + strconv.Itoa(line) + ":" + msg
}
