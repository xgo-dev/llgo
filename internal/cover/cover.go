package cover

import (
	"bytes"
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"go/ast"
	"go/parser"
	"go/scanner"
	"go/token"
	"slices"
	"strings"
)

const (
	atomicImportAlias = "_cover_atomic_"
	atomicImportPath  = "sync/atomic"
)

// Block describes a single instrumented basic block using 1-based line and
// byte-column positions matching Go's cover profile format.
type Block struct {
	StartLine uint32
	StartCol  uint32
	EndLine   uint32
	EndCol    uint32
	NumStmt   uint16
}

// FileResult describes the instrumented output for a single Go source file.
type FileResult struct {
	PkgPath  string
	FileName string // Profile display path (e.g. "example.com/pkg/file.go")
	VarName  string // Exported package-level counter struct identifier
	Blocks   []Block
	Source   []byte
	Changed  bool
}

// VarNameForFile returns a deterministic, exported, Go-valid counter variable
// name for (pkgPath, displayName).
func VarNameForFile(pkgPath, displayName string) string {
	h := sha256.Sum256([]byte(pkgPath + "\x00" + displayName))
	return "GoCover_" + hex.EncodeToString(h[:6])
}

type editOp struct {
	offset int
	seq    int
	text   string
}

type editBuffer struct {
	orig []byte
	ops  []editOp
}

func (b *editBuffer) insert(offset int, text string) {
	if offset < 0 {
		offset = 0
	}
	if offset > len(b.orig) {
		offset = len(b.orig)
	}
	b.ops = append(b.ops, editOp{
		offset: offset,
		seq:    len(b.ops),
		text:   text,
	})
}

func (b *editBuffer) bytes() []byte {
	if len(b.ops) == 0 {
		return slices.Clone(b.orig)
	}
	ops := slices.Clone(b.ops)
	slices.SortFunc(ops, func(a, c editOp) int {
		if a.offset != c.offset {
			return cmp.Compare(a.offset, c.offset)
		}
		return cmp.Compare(a.seq, c.seq)
	})
	extra := 0
	for _, op := range ops {
		extra += len(op.text)
	}
	out := make([]byte, 0, len(b.orig)+extra)
	prev := 0
	for _, op := range ops {
		out = append(out, b.orig[prev:op.offset]...)
		out = append(out, op.text...)
		prev = op.offset
	}
	out = append(out, b.orig[prev:]...)
	return out
}

type rawBlock struct {
	start   token.Pos
	end     token.Pos
	numStmt int
}

type codeRange struct {
	pos     token.Pos
	end     token.Pos
	numStmt int
}

type fileInstrumenter struct {
	fset    *token.FileSet
	pkgPath string
	varName string
	mode    Mode
	content []byte
	astFile *ast.File
	edit    editBuffer
	blocks  []rawBlock
}

// InstrumentFile instruments a single Go source file for code coverage using
// Go's basic-block counter semantics. Files with no executable blocks or CGo
// imports are returned unchanged with Changed == false.
func InstrumentFile(pkgPath, filePath, displayName string, src []byte, mode Mode) (*FileResult, error) {
	if _, err := ParseMode(string(mode)); err != nil {
		return nil, err
	}
	fset := token.NewFileSet()
	af, err := parser.ParseFile(fset, filePath, src, parser.ParseComments)
	if err != nil {
		return nil, fmt.Errorf("cover: parse %s: %w", filePath, err)
	}
	if displayName == "" {
		displayName = filePath
	}
	if fileImportsCGo(af) {
		return &FileResult{
			PkgPath:  pkgPath,
			FileName: displayName,
			Source:   slices.Clone(src),
			Changed:  false,
		}, nil
	}

	varName := VarNameForFile(pkgPath, displayName)
	inst := &fileInstrumenter{
		fset:    fset,
		pkgPath: pkgPath,
		varName: varName,
		mode:    mode,
		content: src,
		astFile: af,
		edit:    editBuffer{orig: src},
	}

	ast.Walk(inst, af)
	if len(inst.blocks) == 0 {
		return &FileResult{
			PkgPath:  pkgPath,
			FileName: displayName,
			VarName:  varName,
			Source:   slices.Clone(src),
			Changed:  false,
		}, nil
	}

	if mode == ModeAtomic && pkgPath != atomicImportPath {
		inst.edit.insert(inst.offset(af.Name.End()), fmt.Sprintf("; import %s %q", atomicImportAlias, atomicImportPath))
	}

	blocks := make([]Block, len(inst.blocks))
	for i, rb := range inst.blocks {
		st := inst.position(rb.start)
		en := inst.position(rb.end)
		if en.Line < st.Line || (en.Line == st.Line && en.Column < st.Column) {
			en = st
		}
		blocks[i] = Block{
			StartLine: uint32(st.Line),
			StartCol:  uint32(st.Column),
			EndLine:   uint32(en.Line),
			EndCol:    uint32(en.Column),
			NumStmt:   uint16(min(rb.numStmt, 0xffff)),
		}
	}

	var out bytes.Buffer
	out.Write(inst.edit.bytes())
	if out.Len() > 0 && out.Bytes()[out.Len()-1] != '\n' {
		out.WriteByte('\n')
	}
	writeCoverVarDecl(&out, varName, blocks, mode, pkgPath)

	return &FileResult{
		PkgPath:  pkgPath,
		FileName: displayName,
		VarName:  varName,
		Blocks:   blocks,
		Source:   out.Bytes(),
		Changed:  true,
	}, nil
}

func fileImportsCGo(af *ast.File) bool {
	for _, imp := range af.Imports {
		if imp.Path != nil && imp.Path.Value == `"C"` {
			return true
		}
	}
	return false
}

func writeCoverVarDecl(w *bytes.Buffer, varName string, blocks []Block, mode Mode, pkgPath string) {
	n := len(blocks)
	fmt.Fprintf(w, "\nvar %s = struct {\n", varName)
	fmt.Fprintf(w, "\tCount   [%d]uint32\n", n)
	fmt.Fprintf(w, "\tPos     [%d]uint32\n", 4*n)
	fmt.Fprintf(w, "\tNumStmt [%d]uint16\n", n)
	w.WriteString("}{\n")
	fmt.Fprintf(w, "\tPos: [%d]uint32{\n", 4*n)
	for _, b := range blocks {
		fmt.Fprintf(w, "\t\t%d, %d, %d, %d,\n", b.StartLine, b.StartCol, b.EndLine, b.EndCol)
	}
	w.WriteString("\t},\n")
	fmt.Fprintf(w, "\tNumStmt: [%d]uint16{\n", n)
	for _, b := range blocks {
		fmt.Fprintf(w, "\t\t%d,\n", b.NumStmt)
	}
	w.WriteString("\t},\n}\n")
	if mode == ModeAtomic && pkgPath != atomicImportPath {
		fmt.Fprintf(w, "var _ = %s.LoadUint32\n", atomicImportAlias)
	}
}

func (f *fileInstrumenter) position(pos token.Pos) token.Position {
	return f.fset.PositionFor(pos, false)
}

func (f *fileInstrumenter) offset(pos token.Pos) int {
	return f.position(pos).Offset
}

func (f *fileInstrumenter) atomicPrefix() string {
	if f.pkgPath == atomicImportPath {
		return ""
	}
	return atomicImportAlias + "."
}

func (f *fileInstrumenter) newCounter(start, end token.Pos, numStmt int) string {
	idx := len(f.blocks)
	f.blocks = append(f.blocks, rawBlock{start: start, end: end, numStmt: numStmt})
	slot := fmt.Sprintf("%s.Count[%d]", f.varName, idx)
	switch f.mode {
	case ModeSet:
		return slot + " = 1"
	case ModeCount:
		return slot + "++"
	case ModeAtomic:
		return fmt.Sprintf("%sAddUint32(&%s, 1)", f.atomicPrefix(), slot)
	default:
		return slot + " = 1"
	}
}

func (f *fileInstrumenter) findText(pos token.Pos, text string) int {
	b := []byte(text)
	i := f.offset(pos)
	s := f.content
	for i < len(s) {
		if bytes.HasPrefix(s[i:], b) {
			return i
		}
		if i+2 <= len(s) && s[i] == '/' && s[i+1] == '/' {
			for i < len(s) && s[i] != '\n' {
				i++
			}
			continue
		}
		if i+2 <= len(s) && s[i] == '/' && s[i+1] == '*' {
			for i += 2; ; i++ {
				if i+2 > len(s) {
					return -1
				}
				if s[i] == '*' && s[i+1] == '/' {
					i += 2
					break
				}
			}
			continue
		}
		i++
	}
	return -1
}

// Visit implements ast.Visitor.
func (f *fileInstrumenter) Visit(node ast.Node) ast.Visitor {
	switch n := node.(type) {
	case *ast.FuncDecl:
		if n.Name == nil || n.Name.Name == "_" || n.Body == nil {
			return nil
		}
		if f.mode == ModeAtomic && f.pkgPath == atomicImportPath &&
			(n.Name.Name == "AddUint32" || n.Name.Name == "StoreUint32") {
			return nil
		}
		ast.Walk(f, n.Body)
		return nil

	case *ast.BlockStmt:
		if len(n.List) > 0 {
			switch n.List[0].(type) {
			case *ast.CaseClause:
				for _, item := range n.List {
					clause := item.(*ast.CaseClause)
					f.addCounters(clause.Colon+1, clause.Colon+1, clause.End(), clause.Body, false)
				}
				return f
			case *ast.CommClause:
				for _, item := range n.List {
					clause := item.(*ast.CommClause)
					f.addCounters(clause.Colon+1, clause.Colon+1, clause.End(), clause.Body, false)
				}
				return f
			}
		}
		f.addCounters(n.Lbrace, n.Lbrace+1, n.Rbrace+1, n.List, true)
		return f

	case *ast.IfStmt:
		if n.Init != nil {
			ast.Walk(f, n.Init)
		}
		ast.Walk(f, n.Cond)
		ast.Walk(f, n.Body)
		if n.Else == nil {
			return nil
		}
		if elseIf, ok := n.Else.(*ast.IfStmt); ok {
			elseOffset := f.findText(n.Body.End(), "else")
			if elseOffset >= 0 {
				f.edit.insert(elseOffset+4, "{")
				f.edit.insert(f.offset(elseIf.End()), "}")
				pos := f.fset.File(n.Body.End()).Pos(elseOffset + 4)
				f.addCounters(pos, pos, elseIf.End(), []ast.Stmt{elseIf}, true)
				ast.Walk(f, elseIf)
				return nil
			}
		}
		ast.Walk(f, n.Else)
		return nil

	case *ast.SelectStmt:
		if n.Body == nil || len(n.Body.List) == 0 {
			return nil
		}
	case *ast.SwitchStmt:
		if n.Body == nil || len(n.Body.List) == 0 {
			if n.Init != nil {
				ast.Walk(f, n.Init)
			}
			if n.Tag != nil {
				ast.Walk(f, n.Tag)
			}
			return nil
		}
	case *ast.TypeSwitchStmt:
		if n.Body == nil || len(n.Body.List) == 0 {
			if n.Init != nil {
				ast.Walk(f, n.Init)
			}
			ast.Walk(f, n.Assign)
			return nil
		}
	}
	return f
}

func (f *fileInstrumenter) addCounters(pos, insertPos, blockEnd token.Pos, list []ast.Stmt, extendToClosingBrace bool) {
	if len(list) == 0 {
		r := f.codeRanges(insertPos, blockEnd)[0]
		f.edit.insert(f.offset(r.pos), f.newCounter(r.pos, r.end, 0)+";")
		return
	}
	list = slices.Clone(list)
	for {
		var last int
		end := blockEnd
		for last = 0; last < len(list); last++ {
			stmt := list[last]
			end = f.statementBoundary(stmt)
			if f.endsBasicSourceBlock(stmt) {
				if label, isLabel := stmt.(*ast.LabeledStmt); isLabel && !isControlStmt(label.Stmt) {
					newLabel := *label
					newLabel.Stmt = &ast.EmptyStmt{
						Semicolon: label.Stmt.Pos(),
						Implicit:  true,
					}
					end = label.Pos()
					list[last] = &newLabel
					list = append(list, nil)
					copy(list[last+1:], list[last:])
					list[last+1] = label.Stmt
				}
				last++
				extendToClosingBrace = false
				break
			}
		}
		if extendToClosingBrace {
			end = blockEnd
		}
		if pos < end {
			ranges := mergeRangesWithinStatements(f.codeRanges(pos, end), list[:last])
			for i, r := range ranges {
				insertOffset := f.offset(r.pos)
				if i == 0 {
					insertOffset = f.offset(insertPos)
				}
				f.edit.insert(insertOffset, f.newCounter(r.pos, r.end, r.numStmt)+";")
			}
		}
		list = list[last:]
		if len(list) == 0 {
			break
		}
		pos = list[0].Pos()
		insertPos = pos
	}
}

func (f *fileInstrumenter) codeRanges(start, end token.Pos) []codeRange {
	startOffset := f.offset(start)
	endOffset := f.offset(end)
	if startOffset < 0 || endOffset <= startOffset || endOffset > len(f.content) {
		return []codeRange{{pos: start, end: start}}
	}
	src := f.content[startOffset:endOffset]
	origFile := f.fset.File(start)
	scanFile := token.NewFileSet().AddFile("", -1, len(src))

	var sc scanner.Scanner
	sc.Init(scanFile, src, nil, 0)

	var ranges []codeRange
	var codeStart token.Pos
	prevEndLine := 0

	for {
		pos, tok, lit := sc.Scan()
		if tok == token.EOF {
			break
		}
		if tok == token.LBRACE || tok == token.RBRACE {
			continue
		}
		if tok == token.SEMICOLON && lit == "\n" {
			continue
		}
		startLine := scanFile.PositionFor(pos, false).Line
		endLine := startLine
		if tok == token.STRING {
			endLine = scanFile.PositionFor(pos+token.Pos(len(lit)), false).Line
		}
		if prevEndLine == 0 {
			codeStart = origFile.Pos(startOffset + scanFile.Offset(pos))
		} else if startLine > prevEndLine+1 {
			codeEnd := origFile.Pos(startOffset + scanFile.Offset(scanFile.LineStart(prevEndLine+1)))
			ranges = append(ranges, codeRange{pos: codeStart, end: codeEnd})
			codeStart = origFile.Pos(startOffset + scanFile.Offset(pos))
		}
		if endLine > prevEndLine {
			prevEndLine = endLine
		}
	}

	if prevEndLine > 0 {
		if prevEndLine < scanFile.LineCount() {
			codeEnd := origFile.Pos(startOffset + scanFile.Offset(scanFile.LineStart(prevEndLine+1)))
			ranges = append(ranges, codeRange{pos: codeStart, end: codeEnd})
		} else {
			ranges = append(ranges, codeRange{pos: codeStart, end: end})
		}
	}
	if len(ranges) == 0 {
		return []codeRange{{pos: start, end: start}}
	}
	return ranges
}

func insideStatement(pos token.Pos, stmts []ast.Stmt) bool {
	i, _ := slices.BinarySearchFunc(stmts, pos, func(s ast.Stmt, p token.Pos) int {
		return cmp.Compare(s.Pos(), p)
	})
	return i > 0 && pos < stmts[i-1].End()
}

func mergeRangesWithinStatements(ranges []codeRange, stmts []ast.Stmt) []codeRange {
	// Filter out synthetic empty statements introduced by label splitting.
	realStmts := make([]ast.Stmt, 0, len(stmts))
	for _, s := range stmts {
		if ls, ok := s.(*ast.LabeledStmt); ok {
			if es, ok2 := ls.Stmt.(*ast.EmptyStmt); ok2 && es.Implicit {
				continue
			}
		}
		realStmts = append(realStmts, s)
	}
	merged := make([]codeRange, 0, len(ranges))
	for _, r := range ranges {
		first, _ := slices.BinarySearchFunc(realStmts, r.pos, func(s ast.Stmt, p token.Pos) int {
			return cmp.Compare(s.Pos(), p)
		})
		last, _ := slices.BinarySearchFunc(realStmts, r.end, func(s ast.Stmt, p token.Pos) int {
			return cmp.Compare(s.Pos(), p)
		})
		numStmt := last - first
		if len(merged) > 0 && insideStatement(r.pos, realStmts) {
			prev := &merged[len(merged)-1]
			prev.end = r.end
			prev.numStmt += numStmt
		} else {
			merged = append(merged, codeRange{pos: r.pos, end: r.end, numStmt: numStmt})
		}
	}
	return merged
}

func (f *fileInstrumenter) statementBoundary(s ast.Stmt) token.Pos {
	switch s := s.(type) {
	case *ast.BlockStmt:
		return s.Lbrace
	case *ast.IfStmt:
		if found, pos := hasFuncLiteral(s.Init); found {
			return pos
		}
		if found, pos := hasFuncLiteral(s.Cond); found {
			return pos
		}
		return s.Body.Lbrace
	case *ast.ForStmt:
		if found, pos := hasFuncLiteral(s.Init); found {
			return pos
		}
		if found, pos := hasFuncLiteral(s.Cond); found {
			return pos
		}
		if found, pos := hasFuncLiteral(s.Post); found {
			return pos
		}
		return s.Body.Lbrace
	case *ast.LabeledStmt:
		return f.statementBoundary(s.Stmt)
	case *ast.RangeStmt:
		if found, pos := hasFuncLiteral(s.X); found {
			return pos
		}
		return s.Body.Lbrace
	case *ast.SwitchStmt:
		if found, pos := hasFuncLiteral(s.Init); found {
			return pos
		}
		if found, pos := hasFuncLiteral(s.Tag); found {
			return pos
		}
		return s.Body.Lbrace
	case *ast.SelectStmt:
		return s.Body.Lbrace
	case *ast.TypeSwitchStmt:
		if found, pos := hasFuncLiteral(s.Init); found {
			return pos
		}
		return s.Body.Lbrace
	}
	if found, pos := hasFuncLiteral(s); found {
		return pos
	}
	return s.End()
}

func (f *fileInstrumenter) endsBasicSourceBlock(s ast.Stmt) bool {
	switch s := s.(type) {
	case *ast.BlockStmt, *ast.BranchStmt, *ast.ForStmt, *ast.IfStmt,
		*ast.LabeledStmt, *ast.RangeStmt, *ast.SwitchStmt, *ast.SelectStmt,
		*ast.TypeSwitchStmt, *ast.ReturnStmt:
		return true
	case *ast.ExprStmt:
		if call, ok := s.X.(*ast.CallExpr); ok {
			if ident, ok := call.Fun.(*ast.Ident); ok && ident.Name == "panic" && len(call.Args) == 1 {
				return true
			}
		}
	}
	found, _ := hasFuncLiteral(s)
	return found
}

func isControlStmt(s ast.Stmt) bool {
	switch s.(type) {
	case *ast.ForStmt, *ast.RangeStmt, *ast.SwitchStmt, *ast.SelectStmt, *ast.TypeSwitchStmt:
		return true
	}
	return false
}

type funcLitFinder token.Pos

func (f *funcLitFinder) Visit(node ast.Node) ast.Visitor {
	if token.Pos(*f) != token.NoPos {
		return nil
	}
	if fl, ok := node.(*ast.FuncLit); ok {
		*f = funcLitFinder(fl.Body.Lbrace)
		return nil
	}
	return f
}

func hasFuncLiteral(n ast.Node) (bool, token.Pos) {
	if n == nil {
		return false, token.NoPos
	}
	var finder funcLitFinder
	ast.Walk(&finder, n)
	return token.Pos(finder) != token.NoPos, token.Pos(finder)
}

// DisplayFileName formats the Go coverage profile filename for a source file in
// pkgPath ("pkgPath/base.go", or the slash-normalized filePath for ad-hoc
// command-line-arguments packages).
func DisplayFileName(pkgPath, filePath string) string {
	base := filePath
	if idx := strings.LastIndexAny(filePath, `/\`); idx >= 0 {
		base = filePath[idx+1:]
	}
	if pkgPath == "" || pkgPath == "command-line-arguments" {
		return strings.ReplaceAll(filePath, `\`, "/")
	}
	return pkgPath + "/" + base
}
