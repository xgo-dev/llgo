package directive

import (
	"fmt"
	"go/ast"
	"go/token"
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
