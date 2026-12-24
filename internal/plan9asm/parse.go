package plan9asm

import (
	"fmt"
	"math"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/xgo-dev/llgo/diag"
)

// Parse preprocesses and parses one or more Plan 9 assembly source files.
func Parse(cfg Config, files []SourceFile) (*Unit, error) {
	var bag diag.Bag
	unit := &Unit{Files: make([]string, len(files))}
	baseMacros := initialMacros(cfg)
	headers := initialHeaders(cfg)

	for fi, sf := range files {
		name := sf.Name
		if name == "" {
			name = fmt.Sprintf("<asm-%d>.s", fi)
		}
		unit.Files[fi] = name

		macros := make(map[string]macroDef, len(baseMacros)+16)
		for k, v := range baseMacros {
			macros[k] = v
		}
		lines := preprocessFile(name, sf.Data, macros, headers, nil, &bag)
		parsePreprocessedFile(fi, cfg.PkgPath, lines, unit, &bag)
	}
	if bag.HasErrors() {
		return nil, newDiagError(&bag)
	}
	return unit, nil
}

// --- Statement & Instruction Parser ---

func parsePreprocessedFile(fileIdx int, pkgPath string, lines []ppLine, unit *Unit, bag *diag.Bag) {
	var curFn *TextFunc
	for _, ln := range lines {
		span := diag.Span{File: ln.file, Line: ln.line}
		stmts, err := splitTopLevel(ln.text, ';')
		if err != nil {
			addErr(bag, "PLAN9022", span, "%v", err)
			continue
		}
		for _, rawStmt := range stmts {
			stmt := strings.TrimSpace(rawStmt)
			for stmt != "" {
				lbl, rest, ok := cutLabel(stmt)
				if !ok {
					break
				}
				if curFn == nil {
					addErr(bag, "PLAN9020", span, "label %q outside TEXT function", lbl)
				} else {
					curFn.Stmts = append(curFn.Stmts, Stmt{Kind: StmtLabel, Span: span, Label: lbl})
				}
				stmt = strings.TrimSpace(rest)
			}
			if stmt == "" {
				continue
			}

			op, argStr := splitWord(stmt)
			switch op {
			case "TEXT":
				if fn, ok := parseTextHeader(fileIdx, pkgPath, span, argStr, bag); ok {
					curFn = fn
					unit.Funcs = append(unit.Funcs, fn)
				} else {
					curFn = nil
				}
			case "DATA":
				curFn = nil
				if d, ok := parseDataStmt(fileIdx, pkgPath, span, argStr, bag); ok {
					unit.Data = append(unit.Data, d)
				}
			case "GLOBL":
				curFn = nil
				if g, ok := parseGloblStmt(fileIdx, pkgPath, span, argStr, bag); ok {
					unit.Globls = append(unit.Globls, g)
				}
			default:
				if curFn == nil {
					addErr(bag, "PLAN9021", span, "instruction %q outside TEXT function", op)
					continue
				}
				if ins, ok := parseInstr(span, op, argStr, bag); ok {
					curFn.Stmts = append(curFn.Stmts, Stmt{Kind: StmtInstr, Span: span, Instr: ins})
				}
			}
		}
	}
}

func cutLabel(stmt string) (label, rest string, ok bool) {
	if stmt == "" || stmt[0] == '"' || stmt[0] == '\'' {
		return "", stmt, false
	}
	for i := 0; i < len(stmt); {
		r, sz := utf8.DecodeRuneInString(stmt[i:])
		if r == ':' && i > 0 {
			return stmt[:i], stmt[i+1:], true
		}
		if !(r == '_' || r == '.' || r == '\u00b7' || unicode.IsLetter(r) || (i > 0 && unicode.IsDigit(r))) {
			return "", stmt, false
		}
		i += sz
	}
	return "", stmt, false
}

func splitTopLevel(s string, sep byte) ([]string, error) {
	var parts []string
	var stack []byte
	start := 0
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if ch == '"' || ch == '\'' {
			end, closed := scanQuoted(s, i)
			if !closed {
				return nil, fmt.Errorf("unclosed %c literal", ch)
			}
			i = end - 1
			continue
		}
		switch ch {
		case '(', '[', '{':
			stack = append(stack, ch)
		case ')', ']', '}':
			if len(stack) == 0 {
				return nil, fmt.Errorf("unexpected closing %q", ch)
			}
			open := stack[len(stack)-1]
			if !((open == '(' && ch == ')') || (open == '[' && ch == ']') || (open == '{' && ch == '}')) {
				return nil, fmt.Errorf("mismatched delimiter %q closed by %q", open, ch)
			}
			stack = stack[:len(stack)-1]
		default:
			if ch == sep && len(stack) == 0 {
				parts = append(parts, s[start:i])
				start = i + 1
			}
		}
	}
	if len(stack) > 0 {
		return nil, fmt.Errorf("missing closing delimiter for %q", stack[len(stack)-1])
	}
	return append(parts, s[start:]), nil
}

func parseTextHeader(fileIdx int, pkgPath string, span diag.Span, argStr string, bag *diag.Bag) (*TextFunc, bool) {
	parts, err := splitTopLevel(argStr, ',')
	if err != nil || len(parts) < 2 || len(parts) > 3 {
		addErr(bag, "PLAN9023", span, "malformed TEXT directive (expected sym(SB), [flags,] $frame[-args]): %q", argStr)
		return nil, false
	}
	rawSym, off, ok := parseSBSymRef(strings.TrimSpace(parts[0]))
	if !ok || off != 0 {
		addErr(bag, "PLAN9023", span, "TEXT symbol must have form sym(SB), got %q", strings.TrimSpace(parts[0]))
		return nil, false
	}
	var flags Flag
	framePart := strings.TrimSpace(parts[1])
	if len(parts) == 3 {
		fv, ferr := evalConstInt(strings.TrimSpace(parts[1]))
		if ferr != nil {
			addErr(bag, "PLAN9023", span, "invalid TEXT flags %q: %v", strings.TrimSpace(parts[1]), ferr)
			return nil, false
		}
		flags, framePart = Flag(fv), strings.TrimSpace(parts[2])
	}
	frameSize, argSize, err := parseFrameArgSize(framePart)
	if err != nil {
		addErr(bag, "PLAN9023", span, "invalid TEXT frame/arg size %q: %v", framePart, err)
		return nil, false
	}
	sym, abi, fileLocal := CanonicalSym(pkgPath, rawSym)
	return &TextFunc{
		FileIdx: fileIdx, Span: span, RawSym: rawSym, Sym: sym,
		ABI: abi, FileLocal: fileLocal, Flags: flags, FrameSize: frameSize, ArgSize: argSize,
	}, true
}

func parseFrameArgSize(s string) (frameSize, argSize int64, err error) {
	if !strings.HasPrefix(s, "$") {
		return 0, -1, fmt.Errorf("expected '$' prefix")
	}
	expr := strings.TrimSpace(s[1:])
	depth, splitAt := 0, -1
	for i := 0; i < len(expr); i++ {
		switch expr[i] {
		case '(':
			depth++
		case ')':
			depth--
		case '-':
			if depth == 0 && i > 0 {
				splitAt = i
			}
		}
		if splitAt >= 0 {
			break
		}
	}
	if splitAt < 0 {
		fs, ferr := evalConstInt(expr)
		return fs, -1, ferr
	}
	fs, ferr := evalConstInt(expr[:splitAt])
	if ferr != nil {
		return 0, -1, ferr
	}
	as, aerr := evalConstInt(expr[splitAt+1:])
	if aerr != nil || as < 0 {
		return 0, -1, fmt.Errorf("invalid arg size in %q", s)
	}
	return fs, as, nil
}

func parseGloblStmt(fileIdx int, pkgPath string, span diag.Span, argStr string, bag *diag.Bag) (GloblStmt, bool) {
	parts, err := splitTopLevel(argStr, ',')
	if err != nil || len(parts) < 2 || len(parts) > 3 {
		addErr(bag, "PLAN9024", span, "malformed GLOBL directive (expected sym(SB), [flags,] $size): %q", argStr)
		return GloblStmt{}, false
	}
	rawSym, off, ok := parseSBSymRef(strings.TrimSpace(parts[0]))
	if !ok || off != 0 {
		addErr(bag, "PLAN9024", span, "GLOBL symbol must have form sym(SB), got %q", strings.TrimSpace(parts[0]))
		return GloblStmt{}, false
	}
	var flags Flag
	sizePart := strings.TrimSpace(parts[1])
	if len(parts) == 3 {
		fv, ferr := evalConstInt(strings.TrimSpace(parts[1]))
		if ferr != nil {
			addErr(bag, "PLAN9024", span, "invalid GLOBL flags %q: %v", strings.TrimSpace(parts[1]), ferr)
			return GloblStmt{}, false
		}
		flags, sizePart = Flag(fv), strings.TrimSpace(parts[2])
	}
	if !strings.HasPrefix(sizePart, "$") {
		addErr(bag, "PLAN9024", span, "GLOBL size must start with '$', got %q", sizePart)
		return GloblStmt{}, false
	}
	sz, serr := evalConstInt(sizePart[1:])
	if serr != nil || sz < 0 {
		addErr(bag, "PLAN9024", span, "invalid GLOBL size %q", sizePart)
		return GloblStmt{}, false
	}
	sym, _, fileLocal := CanonicalSym(pkgPath, rawSym)
	return GloblStmt{FileIdx: fileIdx, Span: span, RawSym: rawSym, Sym: sym, FileLocal: fileLocal, Flags: flags, Size: sz}, true
}

func parseDataStmt(fileIdx int, pkgPath string, span diag.Span, argStr string, bag *diag.Bag) (DataStmt, bool) {
	parts, err := splitTopLevel(argStr, ',')
	if err != nil || len(parts) != 2 {
		addErr(bag, "PLAN9025", span, "malformed DATA directive (expected sym+off(SB)/width, $val): %q", argStr)
		return DataStmt{}, false
	}
	lhs := strings.TrimSpace(parts[0])
	slashIdx := strings.LastIndexByte(lhs, '/')
	if slashIdx < 0 {
		addErr(bag, "PLAN9025", span, "DATA target missing '/width': %q", lhs)
		return DataStmt{}, false
	}
	rawSym, off, ok := parseSBSymRef(strings.TrimSpace(lhs[:slashIdx]))
	if !ok {
		addErr(bag, "PLAN9025", span, "DATA target must have form sym[+off](SB)/width, got %q", lhs)
		return DataStmt{}, false
	}
	width, werr := evalConstInt(strings.TrimSpace(lhs[slashIdx+1:]))
	if werr != nil || width <= 0 {
		addErr(bag, "PLAN9025", span, "invalid DATA width in %q", lhs)
		return DataStmt{}, false
	}
	rhs := strings.TrimSpace(parts[1])
	if !strings.HasPrefix(rhs, "$") {
		addErr(bag, "PLAN9025", span, "DATA value must start with '$', got %q", rhs)
		return DataStmt{}, false
	}
	valExpr := strings.TrimSpace(rhs[1:])
	sym, _, fileLocal := CanonicalSym(pkgPath, rawSym)
	d := DataStmt{FileIdx: fileIdx, Span: span, RawSym: rawSym, Sym: sym, FileLocal: fileLocal, Offset: off, Width: width}

	if strings.HasPrefix(valExpr, `"`) {
		unq, uerr := strconv.Unquote(valExpr)
		if uerr != nil {
			addErr(bag, "PLAN9025", span, "invalid DATA string literal %s: %v", valExpr, uerr)
			return DataStmt{}, false
		}
		d.Kind, d.StrVal = DataString, unq
		return d, true
	}
	if tRaw, tOff, isSB := parseSBSymRef(valExpr); isSB {
		tSym, _, tLoc := CanonicalSym(pkgPath, tRaw)
		d.Kind, d.TargetRaw, d.TargetSym, d.TargetOff, d.TargetLoc = DataSymAddr, tRaw, tSym, tOff, tLoc
		return d, true
	}
	if u, uerr := evalConstUint64(valExpr); uerr == nil {
		d.Kind, d.IntVal = DataInt, u
		return d, true
	}
	if f, ferr := strconv.ParseFloat(valExpr, 64); ferr == nil && !math.IsNaN(f) {
		d.Kind, d.FloatVal = DataFloat, f
		return d, true
	}
	addErr(bag, "PLAN9025", span, "invalid DATA initializer value %q", rhs)
	return DataStmt{}, false
}

func parseInstr(span diag.Span, op, argStr string, bag *diag.Bag) (Instr, bool) {
	ins := Instr{Op: op}
	if strings.TrimSpace(argStr) == "" {
		return ins, true
	}
	parts, err := splitTopLevel(argStr, ',')
	if err != nil {
		addErr(bag, "PLAN9022", span, "malformed operands for %s: %v", op, err)
		return Instr{}, false
	}
	ins.Operands = make([]Operand, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		operand, oerr := parseOperand(p)
		if oerr != nil {
			addErr(bag, "PLAN9022", span, "invalid operand %q in %s: %v", p, op, oerr)
			return Instr{}, false
		}
		ins.Operands = append(ins.Operands, operand)
	}
	return ins, true
}
