package directive

import (
	"go/ast"
	"go/token"
	"slices"
	"strconv"
	"strings"

	"github.com/xgo-dev/llgo/diag"
)

type docAttachment struct {
	node       ast.Node
	tok        token.Token // token.TYPE | token.VAR | token.CONST | token.IMPORT (0 for FuncDecl)
	isFunc     bool
	standalone bool
}

type posRange struct {
	start token.Pos
	end   token.Pos
}

func spanFromPos(fset *token.FileSet, pos token.Pos) diag.Span {
	if fset == nil || !pos.IsValid() {
		return diag.Span{}
	}
	p := fset.Position(pos)
	if !p.IsValid() {
		return diag.Span{}
	}
	return diag.Span{
		File: p.Filename,
		Line: p.Line,
		Col:  p.Column,
	}
}

func parseFile(fset *token.FileSet, file *ast.File, goos, goarch string, scope PackageScope) *FileDirectives {
	fd := &FileDirectives{
		byNode: make(map[ast.Node][]int),
	}
	if file == nil {
		return fd
	}

	var bag diag.Bag
	docTarget := make(map[*ast.CommentGroup]docAttachment)
	importCPreambles := make(map[*ast.CommentGroup]*ast.ImportSpec)
	declByName := make(map[string]ast.Node)
	var funcBodies []posRange
	var cImportIdent string
	hasImportC := false
	var cgoFlags *CgoFlags
	ensureCgo := func() *CgoFlags {
		if cgoFlags == nil {
			cgoFlags = &CgoFlags{}
		}
		return cgoFlags
	}

	addDirective := func(d Directive) {
		idx := len(fd.all)
		fd.all = append(fd.all, d)
		if d.Target != nil {
			fd.byNode[d.Target] = append(fd.byNode[d.Target], idx)
		}
	}

	// Pass 1: index top-level declarations, doc comment attachments, import "C"
	// preambles, function body ranges, and legacy LLGoPackage/LLGoFiles decls.
	for _, decl := range file.Decls {
		switch d := decl.(type) {
		case *ast.FuncDecl:
			if d.Doc != nil {
				docTarget[d.Doc] = docAttachment{node: d, isFunc: true, standalone: true}
			}
			if d.Body != nil {
				funcBodies = append(funcBodies, posRange{start: d.Body.Lbrace, end: d.Body.Rbrace})
			}
			if d.Recv == nil {
				if d.Name != nil && d.Name.Name != "_" && d.Name.Name != "init" {
					declByName[d.Name.Name] = d
				}
			} else if d.Name != nil {
				for _, key := range methodDeclKeys(d) {
					declByName[key] = d
				}
			}

		case *ast.GenDecl:
			standalone := d.Lparen == token.NoPos && len(d.Specs) == 1
			if d.Doc != nil {
				if standalone {
					docTarget[d.Doc] = docAttachment{
						node:       d.Specs[0],
						tok:        d.Tok,
						standalone: true,
					}
				} else {
					docTarget[d.Doc] = docAttachment{
						node:       d,
						tok:        d.Tok,
						standalone: false,
					}
				}
			}
			for _, sp := range d.Specs {
				switch s := sp.(type) {
				case *ast.ImportSpec:
					if s.Doc != nil {
						docTarget[s.Doc] = docAttachment{
							node:       s,
							tok:        token.IMPORT,
							standalone: standalone,
						}
					}
					impPath, err := strconv.Unquote(s.Path.Value)
					if err == nil && impPath == "C" {
						hasImportC = true
						if s.Name != nil {
							cImportIdent = s.Name.Name
							bag.Add(diag.Diagnostic{
								Code:     "LLGO0110",
								Severity: diag.SeverityError,
								Span:     spanFromPos(fset, s.Name.Pos()),
								Message:  "cannot rename import \"C\"",
							})
						} else {
							cImportIdent = "C"
						}
						if s.Doc != nil {
							importCPreambles[s.Doc] = s
						} else if standalone && d.Doc != nil {
							importCPreambles[d.Doc] = s
						}
					}
				case *ast.TypeSpec:
					if s.Doc != nil {
						docTarget[s.Doc] = docAttachment{
							node:       s,
							tok:        token.TYPE,
							standalone: standalone,
						}
					}
				case *ast.ValueSpec:
					if s.Doc != nil {
						docTarget[s.Doc] = docAttachment{
							node:       s,
							tok:        d.Tok,
							standalone: standalone,
						}
					}
					for _, ident := range s.Names {
						if d.Tok == token.VAR && ident.Name != "_" {
							declByName[ident.Name] = s
						}
						switch ident.Name {
						case "LLGoPackage":
							addDirective(Directive{
								Kind:      KindDeprecated,
								prefix:    PrefixLLGo,
								Pos:       ident.Pos(),
								Raw:       "LLGoPackage",
								Target:    s,
								LocalName: "LLGoPackage",
							})
							bag.Add(diag.Diagnostic{
								Code:     "LLGO0105",
								Severity: diag.SeverityError,
								Span:     spanFromPos(fset, ident.Pos()),
								Message:  "legacy LLGoPackage is retired in LLGo (#3337): use #cgo / #cgo llgo directives inside an import \"C\" preamble instead",
								FixHint:  "replace LLGoPackage with `#cgo` or `#cgo llgo` inside an `import \"C\"` preamble",
							})
						case "LLGoFiles":
							addDirective(Directive{
								Kind:      KindDeprecated,
								prefix:    PrefixLLGo,
								Pos:       ident.Pos(),
								Raw:       "LLGoFiles",
								Target:    s,
								LocalName: "LLGoFiles",
							})
							bag.Add(diag.Diagnostic{
								Code:     "LLGO0105",
								Severity: diag.SeverityError,
								Span:     spanFromPos(fset, ident.Pos()),
								Message:  "legacy LLGoFiles is retired in LLGo (#3337): place native source files (.c, .cc, .cpp, .S, .m, .mm) directly alongside Go files in the package directory",
								FixHint:  "remove LLGoFiles and keep sibling native files in the package directory",
							})
						}
					}
				}
			}
		}
	}

	// Parse import "C" preambles.
	if hasImportC {
		cf := ensureCgo()
		for _, cg := range file.Comments {
			if _, ok := importCPreambles[cg]; ok {
				parseCgoPreamble(fset, cg, goos, goarch, cf, &bag)
			}
		}
		if hasUnshadowedCReference(file, cImportIdent) {
			cf.hasCReferences = true
		}
	}

	// Pass 2: scan all comment groups in source order for directives.
	cgoGenerated := isCgoGeneratedFile(file)
	for _, cg := range file.Comments {
		if _, isCgoPreamble := importCPreambles[cg]; isCgoPreamble {
			continue
		}
		att, isAttached := docTarget[cg]
		inBody := posInRanges(cg.Pos(), funcBodies)
		for _, c := range cg.List {
			if !strings.HasPrefix(c.Text, "//") {
				continue
			}
			text := c.Text
			switch {
			case strings.HasPrefix(text, "//llgo:"):
				parseLLGoDirective(fset, c.Pos(), text, att, isAttached, inBody, declByName, scope, addDirective, &bag)
			case strings.HasPrefix(text, "//llgointernal:"):
				parseLLGoInternalDirective(fset, c.Pos(), text, att, isAttached, inBody, scope, addDirective, &bag)
			case strings.HasPrefix(text, "//go:"):
				parseGoDirective(fset, file, c.Pos(), text, att, isAttached, inBody, cgoGenerated, declByName, scope, ensureCgo, addDirective, &bag)
			case text == "//export" || strings.HasPrefix(text, "//export ") || strings.HasPrefix(text, "//export\t"):
				parseExportDirective(fset, c.Pos(), text, att, isAttached, inBody, addDirective, &bag)
			default:
				// Detect misplaced `#cgo llgo` / `#cgo ... llvm-config:` directives outside an import "C" preamble.
				trimmed := strings.TrimSpace(strings.TrimPrefix(text, "//"))
				if isCgoDirectiveLine(trimmed) && strings.ContainsRune(trimmed, ':') {
					header, _, _ := strings.Cut(strings.TrimSpace(trimmed[4:]), ":")
					hf := strings.Fields(header)
					if len(hf) >= 1 && (hf[len(hf)-1] == "llvm-config" || hasLLGoOnEveryClause(hf[:len(hf)-1])) {
						bag.Add(diag.Diagnostic{
							Code:     "LLGO0110",
							Severity: diag.SeverityError,
							Span:     spanFromPos(fset, c.Pos()),
							Message:  "#cgo llgo directive must reside immediately inside an `import \"C\"` preamble",
							FixHint:  "move this #cgo directive directly above `import \"C\"` with no intervening blank line",
						})
					}
				}
			}
		}
	}

	fd.cgo = cgoFlags
	fd.diags = bag.All()
	return fd
}

func nextTopLevelFuncForComment(fset *token.FileSet, file *ast.File, pos token.Pos) *ast.FuncDecl {
	if fset == nil || file == nil || pos < file.Package {
		return nil
	}
	cLine := fset.PositionFor(pos, false).Line
	if cLine == fset.PositionFor(file.Package, false).Line ||
		(file.Name != nil && cLine == fset.PositionFor(file.Name.End(), false).Line) {
		return nil
	}
	for _, decl := range file.Decls {
		if pos >= decl.Pos() && pos <= decl.End() {
			return nil
		}
		if decl.End() < pos {
			if fset.PositionFor(decl.End(), false).Line == cLine {
				// Inline trailing comment on the same physical line as a previous declaration.
				return nil
			}
			continue
		}
		fn, ok := decl.(*ast.FuncDecl)
		if ok {
			return fn
		}
		return nil
	}
	return nil
}

func isCgoGeneratedFile(file *ast.File) bool {
	if file == nil {
		return false
	}
	for _, cg := range file.Comments {
		if cg.Pos() > file.Package {
			break
		}
		for _, c := range cg.List {
			if strings.HasPrefix(c.Text, "// Code generated by cmd/cgo;") && strings.HasSuffix(c.Text, "DO NOT EDIT.") {
				return true
			}
		}
	}
	return false
}

func isValidCgoLibrary(lib string) bool {
	if lib == "" {
		return false
	}
	var last byte
	for i := range len(lib) {
		c := lib[i]
		if c == '.' && last == '.' {
			return false
		}
		last = c
		if ('0' <= c && c <= '9') || ('A' <= c && c <= 'Z') || ('a' <= c && c <= 'z') ||
			c == '.' || c == '_' || c == '/' ||
			((c == '-' || c == '+') && i > 0) ||
			c == '@' || c >= 0x80 {
			continue
		}
		return false
	}
	return true
}

func posInRanges(pos token.Pos, ranges []posRange) bool {
	_, ok := slices.BinarySearchFunc(ranges, pos, func(r posRange, target token.Pos) int {
		if r.end < target {
			return -1
		}
		if r.start > target {
			return 1
		}
		return 0
	})
	return ok
}

func methodDeclKeys(fd *ast.FuncDecl) []string {
	if fd.Recv == nil || len(fd.Recv.List) == 0 || fd.Name == nil {
		return nil
	}
	recvType := fd.Recv.List[0].Type
	isPtr := false
	if star, ok := recvType.(*ast.StarExpr); ok {
		isPtr = true
		recvType = star.X
	}
	// Strip generic receiver type parameters `T[A]` / `T[A, B]`.
	switch x := recvType.(type) {
	case *ast.IndexExpr:
		recvType = x.X
	case *ast.IndexListExpr:
		recvType = x.X
	}
	ident, ok := recvType.(*ast.Ident)
	if !ok {
		return nil
	}
	m := fd.Name.Name
	if isPtr {
		return []string{"(*" + ident.Name + ")." + m}
	}
	return []string{ident.Name + "." + m, "(" + ident.Name + ")." + m}
}
