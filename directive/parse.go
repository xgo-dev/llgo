package directive

import (
	"fmt"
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
								Message:  "legacy LLGoPackage is retired in LLGo NewGen (#3337): use #cgo / #cgo llgo directives inside an import \"C\" preamble instead",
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
								Message:  "legacy LLGoFiles is retired in LLGo NewGen (#3337): place native source files (.c, .cc, .cpp, .S, .m, .mm) directly alongside Go files in the package directory",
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
				parseGoDirective(fset, c.Pos(), text, att, isAttached, inBody, cgoGenerated, declByName, scope, ensureCgo, addDirective, &bag)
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
	if lib == "" || lib[0] == '-' {
		return false
	}
	for i := range len(lib) {
		c := lib[i]
		if c <= 0x20 || c == 0x7f {
			return false
		}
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

func parseLLGoDirective(
	fset *token.FileSet,
	pos token.Pos,
	raw string,
	att docAttachment,
	isAttached bool,
	inBody bool,
	declByName map[string]ast.Node,
	scope PackageScope,
	add func(Directive),
	bag *diag.Bag,
) {
	body := strings.TrimPrefix(raw, "//llgo:")
	fields := strings.Fields(body)
	if len(fields) == 0 {
		bag.Add(diag.Diagnostic{
			Code:     "LLGO0101",
			Severity: diag.SeverityError,
			Span:     spanFromPos(fset, pos),
			Message:  "empty //llgo: directive",
		})
		return
	}
	name := fields[0]
	args := fields[1:]

	switch name {
	case "cdecl", "stdcall":
		kind := KindLLGoCdecl
		if name == "stdcall" {
			kind = KindLLGoStdcall
		}
		if len(args) != 0 {
			bag.Add(diag.Diagnostic{
				Code:     "LLGO0101",
				Severity: diag.SeverityError,
				Span:     spanFromPos(fset, pos),
				Message:  fmt.Sprintf("//llgo:%s takes no arguments", name),
			})
			return
		}
		d := Directive{
			Kind:   kind,
			prefix: PrefixLLGo,
			Pos:    pos,
			Raw:    raw,
		}
		if isAttached && !inBody && att.tok == token.TYPE {
			if ts, ok := att.node.(*ast.TypeSpec); ok {
				d.Target = ts
				d.LocalName = ts.Name.Name
				if !att.standalone {
					bag.Add(diag.Diagnostic{
						Code:     "LLGO0102",
						Severity: diag.SeverityError,
						Span:     spanFromPos(fset, pos),
						Message:  fmt.Sprintf("//llgo:%s is valid only on standalone `type Name func(...)` declarations (not inside a parenthesized type group)", name),
					})
				}
			} else {
				bag.Add(diag.Diagnostic{
					Code:     "LLGO0102",
					Severity: diag.SeverityError,
					Span:     spanFromPos(fset, pos),
					Message:  fmt.Sprintf("//llgo:%s is valid only on standalone `type Name func(...)` declarations", name),
				})
			}
		} else {
			bag.Add(diag.Diagnostic{
				Code:     "LLGO0102",
				Severity: diag.SeverityError,
				Span:     spanFromPos(fset, pos),
				Message:  fmt.Sprintf("//llgo:%s must immediately precede a standalone `type Name func(...)` declaration", name),
			})
		}
		add(d)

	case "link":
		if inBody {
			bag.Add(diag.Diagnostic{
				Code:     "LLGO0102",
				Severity: diag.SeverityError,
				Span:     spanFromPos(fset, pos),
				Message:  "//llgo:link is only allowed at package top level",
			})
			return
		}
		if len(args) != 2 {
			bag.Add(diag.Diagnostic{
				Code:     "LLGO0101",
				Severity: diag.SeverityError,
				Span:     spanFromPos(fset, pos),
				Message:  "//llgo:link requires exactly two arguments: `//llgo:link local target`",
			})
			return
		}
		d := Directive{
			Kind:      KindLLGoLink,
			prefix:    PrefixLLGo,
			Pos:       pos,
			Raw:       raw,
			LocalName: args[0],
			Target:    declByName[args[0]],
		}
		parseLinkTarget(fset, pos, args[1], scope, &d, bag)
		add(d)

	case "nonblocking":
		if len(args) != 0 {
			bag.Add(diag.Diagnostic{
				Code:     "LLGO0101",
				Severity: diag.SeverityError,
				Span:     spanFromPos(fset, pos),
				Message:  "//llgo:nonblocking takes no arguments",
			})
			return
		}
		d := Directive{
			Kind:   KindLLGoNonBlocking,
			prefix: PrefixLLGo,
			Pos:    pos,
			Raw:    raw,
		}
		if isAttached && !inBody && att.isFunc {
			fn := att.node.(*ast.FuncDecl)
			d.Target = fn
			if fn.Name != nil {
				d.LocalName = fn.Name.Name
			}
		} else {
			bag.Add(diag.Diagnostic{
				Code:     "LLGO0102",
				Severity: diag.SeverityError,
				Span:     spanFromPos(fset, pos),
				Message:  "//llgo:nonblocking must immediately precede a function or method declaration",
			})
		}
		add(d)

	case "tls", "gls":
		// Disjoint namespace rule: tls and gls belong exclusively to //llgointernal:*.
		bag.Add(diag.Diagnostic{
			Code:     "LLGO0104",
			Severity: diag.SeverityError,
			Span:     spanFromPos(fset, pos),
			Message:  fmt.Sprintf("//llgo:%s is invalid: %q belongs exclusively to the restricted //llgointernal:%s namespace (runtime and standard-library packages only)", name, name, name),
			FixHint:  fmt.Sprintf("use //llgointernal:%s inside a runtime or standard-library package", name),
		})

	case "export":
		emitDeprecated(fset, pos, raw, att, isAttached, "//llgo:export", "use `//export <name>`, `//go:wasmexport <name>`, or `//go:linkname <fn> C.<sym>` on a function with a body", add, bag)
	case "skip":
		emitDeprecated(fset, pos, raw, att, isAttached, "//llgo:skip", "use standard Go `//go:build` constraints", add, bag)
	case "skipall":
		emitDeprecated(fset, pos, raw, att, isAttached, "//llgo:skipall", "use standard Go `//go:build` constraints", add, bag)
	case "env":
		emitDeprecated(fset, pos, raw, att, isAttached, "//llgo:env", "use `//llgo:cdecl` / `//llgo:stdcall` or standard Go build configuration", add, bag)
	case "type":
		emitDeprecated(fset, pos, raw, att, isAttached, "//llgo:type", "use `//llgo:cdecl` or `//llgo:stdcall` on standalone named function types (`type T func(...)`)", add, bag)

	default:
		bag.Add(diag.Diagnostic{
			Code:     "LLGO0104",
			Severity: diag.SeverityError,
			Span:     spanFromPos(fset, pos),
			Message:  fmt.Sprintf("unknown directive //llgo:%s", name),
		})
	}
}

func emitDeprecated(
	fset *token.FileSet,
	pos token.Pos,
	raw string,
	att docAttachment,
	isAttached bool,
	legacy string,
	replacement string,
	add func(Directive),
	bag *diag.Bag,
) {
	d := Directive{
		Kind:   KindDeprecated,
		prefix: PrefixLLGo,
		Pos:    pos,
		Raw:    raw,
	}
	if isAttached {
		d.Target = att.node
	}
	add(d)
	bag.Add(diag.Diagnostic{
		Code:     "LLGO0105",
		Severity: diag.SeverityError,
		Span:     spanFromPos(fset, pos),
		Message:  fmt.Sprintf("legacy directive %s is retired in LLGo NewGen (#3337): %s", legacy, replacement),
		FixHint:  replacement,
	})
}

func parseLLGoInternalDirective(
	fset *token.FileSet,
	pos token.Pos,
	raw string,
	att docAttachment,
	isAttached bool,
	inBody bool,
	scope PackageScope,
	add func(Directive),
	bag *diag.Bag,
) {
	body := strings.TrimPrefix(raw, "//llgointernal:")
	fields := strings.Fields(body)
	if len(fields) == 0 {
		bag.Add(diag.Diagnostic{
			Code:     "LLGO0101",
			Severity: diag.SeverityError,
			Span:     spanFromPos(fset, pos),
			Message:  "empty //llgointernal: directive",
		})
		return
	}
	name := fields[0]
	args := fields[1:]

	switch name {
	case "tls", "gls":
		kind := KindLLGoInternalTLS
		if name == "gls" {
			kind = KindLLGoInternalGLS
		}
		d := Directive{
			Kind:   kind,
			prefix: PrefixLLGoInternal,
			Pos:    pos,
			Raw:    raw,
		}
		if !d.AllowedIn(scope) {
			bag.Add(diag.Diagnostic{
				Code:     "LLGO0103",
				Severity: diag.SeverityError,
				Span:     spanFromPos(fset, pos),
				Message:  fmt.Sprintf("//llgointernal:%s is restricted to runtime and standard-library packages and is forbidden in user packages", name),
			})
		}
		if len(args) != 0 {
			bag.Add(diag.Diagnostic{
				Code:     "LLGO0101",
				Severity: diag.SeverityError,
				Span:     spanFromPos(fset, pos),
				Message:  fmt.Sprintf("//llgointernal:%s takes no arguments", name),
			})
			add(d)
			return
		}
		if isAttached && !inBody && att.tok == token.VAR {
			if vs, ok := att.node.(*ast.ValueSpec); ok {
				d.Target = vs
				if len(vs.Names) == 1 {
					d.LocalName = vs.Names[0].Name
				} else {
					bag.Add(diag.Diagnostic{
						Code:     "LLGO0102",
						Severity: diag.SeverityError,
						Span:     spanFromPos(fset, pos),
						Message:  fmt.Sprintf("//llgointernal:%s must apply to a single package-level variable declaration", name),
					})
				}
			} else {
				bag.Add(diag.Diagnostic{
					Code:     "LLGO0102",
					Severity: diag.SeverityError,
					Span:     spanFromPos(fset, pos),
					Message:  fmt.Sprintf("//llgointernal:%s must immediately precede a package-level var declaration", name),
				})
			}
		} else {
			bag.Add(diag.Diagnostic{
				Code:     "LLGO0102",
				Severity: diag.SeverityError,
				Span:     spanFromPos(fset, pos),
				Message:  fmt.Sprintf("//llgointernal:%s is only allowed on package-level var declarations", name),
			})
		}
		add(d)

	case "cdecl", "stdcall", "link", "nonblocking":
		// Disjoint namespace rule: public directives must never use //llgointernal:*.
		bag.Add(diag.Diagnostic{
			Code:     "LLGO0104",
			Severity: diag.SeverityError,
			Span:     spanFromPos(fset, pos),
			Message:  fmt.Sprintf("//llgointernal:%s is invalid: %q belongs exclusively to the public //llgo:%s namespace", name, name, name),
			FixHint:  fmt.Sprintf("use //llgo:%s instead", name),
		})

	default:
		if !scope.AllowsInternal() {
			bag.Add(diag.Diagnostic{
				Code:     "LLGO0103",
				Severity: diag.SeverityError,
				Span:     spanFromPos(fset, pos),
				Message:  fmt.Sprintf("//llgointernal:%s is forbidden in user packages", name),
			})
		}
		bag.Add(diag.Diagnostic{
			Code:     "LLGO0104",
			Severity: diag.SeverityError,
			Span:     spanFromPos(fset, pos),
			Message:  fmt.Sprintf("unknown directive //llgointernal:%s", name),
		})
	}
}

func parseGoDirective(
	fset *token.FileSet,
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
	body := strings.TrimPrefix(raw, "//go:")
	fields := strings.Fields(body)
	if len(fields) == 0 {
		return
	}
	name := fields[0]
	args := fields[1:]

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
			bag.Add(diag.Diagnostic{
				Code:     "LLGO0102",
				Severity: diag.SeverityError,
				Span:     spanFromPos(fset, pos),
				Message:  "//go:embed is only allowed on package-level var declarations",
			})
		}
		add(d)

	case "noinline", "noescape", "nosplit", "uintptrescapes":
		var kind Kind
		switch name {
		case "noinline":
			kind = KindGoNoInline
		case "noescape":
			kind = KindGoNoEscape
		case "nosplit":
			kind = KindGoNoSplit
		case "uintptrescapes":
			kind = KindGoUintptrEscapes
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
			// Match Go's cmd/compile (e.g. GOROOT runtime/mfinal.go): a //go:noinline,
			// //go:nosplit, //go:noescape, or //go:uintptrescapes comment separated
			// from declarations by a blank line is ignored rather than rejected.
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
		if !scope.AllowsInternal() && !cgoGenerated {
			bag.Add(diag.Diagnostic{
				Code:     "LLGO0103",
				Severity: diag.SeverityError,
				Span:     spanFromPos(fset, pos),
				Message:  "//go:cgo_import_dynamic is only allowed in stdlib/runtime or cgo-generated files",
			})
			return
		}
		rest := strings.TrimSpace(strings.TrimPrefix(body, "cgo_import_dynamic"))
		toks, err := parseQuotedFields(rest)
		if err != nil || len(toks) < 1 || len(toks) > 3 {
			bag.Add(diag.Diagnostic{
				Code:     "LLGO0101",
				Severity: diag.SeverityError,
				Span:     spanFromPos(fset, pos),
				Message:  "invalid //go:cgo_import_dynamic directive: expected 1 to 3 arguments",
			})
			return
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
		if !scope.AllowsInternal() && !cgoGenerated {
			bag.Add(diag.Diagnostic{
				Code:     "LLGO0103",
				Severity: diag.SeverityError,
				Span:     spanFromPos(fset, pos),
				Message:  "//go:cgo_ldflag is only allowed in stdlib/runtime or cgo-generated files",
			})
			return
		}
		rest := strings.TrimSpace(strings.TrimPrefix(body, "cgo_ldflag"))
		toks, err := parseQuotedFields(rest)
		if err != nil || len(toks) == 0 {
			bag.Add(diag.Diagnostic{
				Code:     "LLGO0101",
				Severity: diag.SeverityError,
				Span:     spanFromPos(fset, pos),
				Message:  "invalid //go:cgo_ldflag directive: expected at least 1 flag argument",
			})
			return
		}
		add(Directive{
			Kind:     KindGoCgoLDFlag,
			prefix:   PrefixGo,
			Pos:      pos,
			Raw:      raw,
			Patterns: toks,
		})
	}
}

func parseExportDirective(
	fset *token.FileSet,
	pos token.Pos,
	raw string,
	att docAttachment,
	isAttached bool,
	inBody bool,
	add func(Directive),
	bag *diag.Bag,
) {
	rest := strings.TrimSpace(strings.TrimPrefix(raw, "//export"))
	fields := strings.Fields(rest)
	if len(fields) != 1 {
		bag.Add(diag.Diagnostic{
			Code:     "LLGO0101",
			Severity: diag.SeverityError,
			Span:     spanFromPos(fset, pos),
			Message:  "//export requires exactly one symbol name: `//export <name>`",
		})
		return
	}
	d := Directive{
		Kind:       KindGoExport,
		prefix:     PrefixGo,
		Pos:        pos,
		Raw:        raw,
		LinkOrigin: LinkOriginC,
		LinkTarget: fields[0],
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
				Message:  "//export is only allowed on top-level functions (not methods)",
			})
		}
	} else {
		bag.Add(diag.Diagnostic{
			Code:     "LLGO0102",
			Severity: diag.SeverityError,
			Span:     spanFromPos(fset, pos),
			Message:  "//export must immediately precede a top-level function declaration",
		})
	}
	add(d)
}

func parseLinkTarget(
	fset *token.FileSet,
	pos token.Pos,
	target string,
	scope PackageScope,
	d *Directive,
	bag *diag.Bag,
) {
	switch {
	case strings.HasPrefix(target, "C."):
		sym := strings.TrimPrefix(target, "C.")
		d.LinkOrigin = LinkOriginC
		d.LinkTarget = sym
		if sym == "" {
			bag.Add(diag.Diagnostic{
				Code:     "LLGO0106",
				Severity: diag.SeverityError,
				Span:     spanFromPos(fset, pos),
				Message:  "empty C symbol name in link target `C.`",
			})
		}

	case strings.HasPrefix(target, "stdcall."):
		sym := strings.TrimPrefix(target, "stdcall.")
		d.LinkOrigin = LinkOriginStdcall
		d.LinkTarget = sym
		if sym == "" {
			bag.Add(diag.Diagnostic{
				Code:     "LLGO0106",
				Severity: diag.SeverityError,
				Span:     spanFromPos(fset, pos),
				Message:  "empty stdcall symbol name in link target `stdcall.`",
			})
		}

	case strings.HasPrefix(target, "py."):
		d.LinkOrigin = LinkOriginPy
		d.LinkTarget = target
		rest := strings.TrimPrefix(target, "py.")
		dot := strings.IndexByte(rest, '.')
		if dot <= 0 || dot == len(rest)-1 || strings.Contains(rest, "..") {
			bag.Add(diag.Diagnostic{
				Code:     "LLGO0106",
				Severity: diag.SeverityError,
				Span:     spanFromPos(fset, pos),
				Message:  fmt.Sprintf("invalid Python link target %q: expected `py.<module>.<sym>`", target),
			})
		}

	case strings.HasPrefix(target, "llvm."):
		d.LinkOrigin = LinkOriginLLVM
		d.LinkTarget = target
		spec, err := parseLLVMIntrinsic(target)
		if err != nil {
			bag.Add(diag.Diagnostic{
				Code:     "LLGO0106",
				Severity: diag.SeverityError,
				Span:     spanFromPos(fset, pos),
				Message:  err.Error(),
			})
			return
		}
		d.LLVMIntrinsic = spec

	case strings.HasPrefix(target, "llgo."):
		d.LinkOrigin = LinkOriginLLGo
		d.LinkTarget = target
		op := strings.TrimPrefix(target, "llgo.")
		switch op {
		case "asm":
			d.Builtin = BuiltinAsm
		case "syscall":
			d.Builtin = BuiltinSyscall
		case "funcAddr", "funcPCABI0":
			bag.Add(diag.Diagnostic{
				Code:     "LLGO0104",
				Severity: diag.SeverityError,
				Span:     spanFromPos(fset, pos),
				Message:  fmt.Sprintf("builtin %q belongs exclusively to the restricted `llgointernal.` namespace (disjoint from `llgo.`)", op),
				FixHint:  fmt.Sprintf("use `llgointernal.%s` inside a runtime or standard-library package", op),
			})
		default:
			bag.Add(diag.Diagnostic{
				Code:     "LLGO0106",
				Severity: diag.SeverityError,
				Span:     spanFromPos(fset, pos),
				Message:  fmt.Sprintf("unknown public builtin link target %q (supported: llgo.asm, llgo.syscall)", target),
			})
		}

	case strings.HasPrefix(target, "llgointernal."):
		d.LinkOrigin = LinkOriginLLGoInternal
		d.LinkTarget = target
		op := strings.TrimPrefix(target, "llgointernal.")
		switch op {
		case "funcAddr":
			d.Builtin = BuiltinFuncAddr
		case "funcPCABI0":
			d.Builtin = BuiltinFuncPCABI0
		case "asm", "syscall":
			bag.Add(diag.Diagnostic{
				Code:     "LLGO0104",
				Severity: diag.SeverityError,
				Span:     spanFromPos(fset, pos),
				Message:  fmt.Sprintf("builtin %q belongs exclusively to the public `llgo.` namespace (disjoint from `llgointernal.`)", op),
				FixHint:  fmt.Sprintf("use `llgo.%s` instead", op),
			})
		default:
			bag.Add(diag.Diagnostic{
				Code:     "LLGO0106",
				Severity: diag.SeverityError,
				Span:     spanFromPos(fset, pos),
				Message:  fmt.Sprintf("unknown internal builtin link target %q (supported: llgointernal.funcAddr, llgointernal.funcPCABI0)", target),
			})
		}
		if !d.AllowedIn(scope) {
			bag.Add(diag.Diagnostic{
				Code:     "LLGO0103",
				Severity: diag.SeverityError,
				Span:     spanFromPos(fset, pos),
				Message:  fmt.Sprintf("internal link target %q is restricted to runtime and standard-library packages and is forbidden in user packages", target),
			})
		}

	default:
		d.LinkOrigin = LinkOriginGo
		d.LinkTarget = target
	}
}

var knownLLVMImmArgs = map[string][]int{
	"llvm.ctlz":          {1},
	"llvm.cttz":          {1},
	"llvm.abs":           {1},
	"llvm.memcpy":        {3},
	"llvm.memcpy.inline": {3},
	"llvm.memmove":       {3},
	"llvm.memset":        {3},
	"llvm.memset.inline": {3},
	"llvm.prefetch":      {1, 2, 3},
}

func parseLLVMIntrinsic(fullName string) (*LLVMIntrinsicSpec, error) {
	if !strings.HasPrefix(fullName, "llvm.") || len(fullName) <= len("llvm.") {
		return nil, fmt.Errorf("invalid LLVM intrinsic name %q", fullName)
	}
	segs := strings.Split(fullName, ".")
	for _, seg := range segs {
		if seg == "" {
			return nil, fmt.Errorf("invalid LLVM intrinsic name %q: empty segment", fullName)
		}
		for i := range len(seg) {
			c := seg[i]
			if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_') {
				return nil, fmt.Errorf("invalid character %q in LLVM intrinsic name %q", c, fullName)
			}
		}
	}

	end := len(segs)
	for end > 2 && isLLVMTypeOverloadSuffix(segs[end-1]) {
		end--
	}
	baseName := strings.Join(segs[:end], ".")
	return &LLVMIntrinsicSpec{
		FullName:  fullName,
		BaseName:  baseName,
		ImmArgIdx: slices.Clone(knownLLVMImmArgs[baseName]),
	}, nil
}

func isLLVMTypeOverloadSuffix(seg string) bool {
	if seg == "" {
		return false
	}
	switch seg {
	case "f16", "bf16", "f32", "f64", "f80", "f128", "ppcf128", "isVoid", "metadata", "token":
		return true
	}
	// Integer overload: i1, i8, i16, i32, i64, i128, ...
	if seg[0] == 'i' && len(seg) > 1 && isAllDigits(seg[1:]) {
		return true
	}
	// Pointer overload: p0, p0i8, p1, ...
	if seg[0] == 'p' && len(seg) > 1 && seg[1] >= '0' && seg[1] <= '9' {
		j := 1
		for j < len(seg) && seg[j] >= '0' && seg[j] <= '9' {
			j++
		}
		return j == len(seg) || isLLVMTypeOverloadSuffix(seg[j:])
	}
	// Vector overload: v4i32, v2f64, nxv4i32, ...
	s := seg
	if strings.HasPrefix(s, "nx") {
		s = s[2:]
	}
	if len(s) > 2 && (s[0] == 'v' || s[0] == 'a') && s[1] >= '0' && s[1] <= '9' {
		j := 1
		for j < len(s) && s[j] >= '0' && s[j] <= '9' {
			j++
		}
		return j < len(s) && isLLVMTypeOverloadSuffix(s[j:])
	}
	// Literal struct overload: sl_...s
	if strings.HasPrefix(seg, "sl_") && strings.HasSuffix(seg, "s") {
		return true
	}
	return false
}

func isAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := range len(s) {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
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
