package toolcompile

import (
	"go/scanner"
	"go/token"
	"strconv"
	"strings"
)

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

// hasUnclosedDelimiterAfter reports whether src has an independent unclosed
// (), [], or {} token at EOF that was opened AFTER parsing recovered past
// minOffset (either because minOffset was at depth 0, or because a subsequent
// closing delimiter closed the delimiter scope containing minOffset). When
// minOffset < 0, any unclosed delimiter in src counts.
func hasUnclosedDelimiterAfter(src []byte, minOffset int) bool {
	if len(src) == 0 {
		return false
	}
	fset := token.NewFileSet()
	tf := fset.AddFile("", 1, len(src))
	var sc scanner.Scanner
	sc.Init(tf, src, func(token.Position, string) {}, 0)
	type openDelim struct {
		independent bool
	}
	var parens, bracks, braces []openDelim
	errDepth := -1
	recovered := minOffset < 0
	for {
		pos, tok, _ := sc.Scan()
		if tok == token.EOF {
			break
		}
		off := tf.Offset(pos)
		depth := len(parens) + len(bracks) + len(braces)
		if !recovered && off > minOffset {
			if errDepth < 0 {
				errDepth = depth
			}
			if errDepth == 0 {
				recovered = true
			}
		}
		switch tok {
		case token.LPAREN:
			parens = append(parens, openDelim{independent: recovered})
		case token.RPAREN:
			if len(parens) > 0 {
				parens = parens[:len(parens)-1]
			}
		case token.LBRACK:
			bracks = append(bracks, openDelim{independent: recovered})
		case token.RBRACK:
			if len(bracks) > 0 {
				bracks = bracks[:len(bracks)-1]
			}
		case token.LBRACE:
			braces = append(braces, openDelim{independent: recovered})
		case token.RBRACE:
			if len(braces) > 0 {
				braces = braces[:len(braces)-1]
			}
		}
		if !recovered && errDepth > 0 && len(parens)+len(bracks)+len(braces) < errDepth {
			recovered = true
		}
	}
	for _, list := range [][]openDelim{parens, bracks, braces} {
		for _, d := range list {
			if d.independent {
				return true
			}
		}
	}
	return false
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
