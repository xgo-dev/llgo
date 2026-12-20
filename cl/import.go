/*
 * Copyright (c) 2024 The XGo Authors (xgo.dev). All rights reserved.
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

package cl

import (
	"bytes"
	"fmt"
	"go/ast"
	"go/constant"
	"go/token"
	"go/types"
	"os"
	"strings"

	"golang.org/x/tools/go/ssa"

	"github.com/xgo-dev/llgo/cl/ssawrap"
	"github.com/xgo-dev/llgo/internal/directive"
	"github.com/xgo-dev/llgo/internal/env"
	"github.com/xgo-dev/llgo/internal/genmethod"
	"github.com/xgo-dev/llgo/internal/locality"
	llssa "github.com/xgo-dev/llgo/ssa"
)

// -----------------------------------------------------------------------------

type symInfo struct {
	file     string
	fullName string
	isVar    bool
}

type pkgSymInfo struct {
	files map[string][]byte  // file => content
	syms  map[string]symInfo // name => isVar
}

func newPkgSymInfo() *pkgSymInfo {
	return &pkgSymInfo{
		files: make(map[string][]byte),
		syms:  make(map[string]symInfo),
	}
}

func (p *pkgSymInfo) addSym(fset *token.FileSet, pos token.Pos, fullName, inPkgName string, isVar bool) {
	f := fset.File(pos)
	if fp := f.Position(pos); fp.Line > 2 {
		file := fp.Filename
		if _, ok := p.files[file]; !ok {
			b, err := os.ReadFile(file)
			if err == nil {
				p.files[file] = b
			}
		}
		p.syms[inPkgName] = symInfo{file, fullName, isVar}
		if alias := parenthesizedMethodName(inPkgName); alias != "" {
			p.syms[alias] = symInfo{file, fullName, isVar}
		}
	}
}

func (p *pkgSymInfo) initLinknames(ctx *context) {
	sep := []byte{'\n'}
	commentPrefix := []byte{'/', '/'}
	for file, b := range p.files {
		lines := bytes.Split(b, sep)
		for _, line := range lines {
			if bytes.HasPrefix(line, commentPrefix) {
				ctx.initLinkname(string(line), true, func(inPkgName string, isExport bool) (fullName string, isVar, ok bool) {
					if sym, ok := p.syms[inPkgName]; ok && file == sym.file {
						return sym.fullName, sym.isVar, true
					}
					return
				})
			}
		}
	}
}

// IsCPackage reports whether name selects LLGo's package C export convention.
// This depends on the declared package name, not its import path.
func IsCPackage(name string) bool {
	return name == "C"
}

// PkgKindOf returns the kind of a package.
func PkgKindOf(pkg *types.Package) (int, string) {
	scope := pkg.Scope()
	kind, param := pkgKindByScope(scope)
	if kind == PkgNormal {
		kind = pkgKindByPath(pkg.Path())
	}
	return kind, param
}

// PkgSkipsInit reports whether packages of kind are excluded from Go package
// initialization.
func PkgSkipsInit(kind int) bool {
	return kind >= PkgNoInit
}

// decl: a package that only contains declarations
// noinit: a package that does not need to be initialized
func pkgKind(v string) (int, string) {
	switch v {
	case "link":
		return PkgLinkIR, ""
	case "decl":
		return PkgDeclOnly, ""
	case "noinit":
		return PkgNoInit, ""
	default:
		// case "link:bc":
		//	return PkgLinkBitCode
		if strings.HasPrefix(v, "link:") { // "link: <libpath>"
			return PkgLinkExtern, v[5:]
		} else if strings.HasPrefix(v, "py.") { // "py.<module>"
			return PkgPyModule, v[3:]
		} else if strings.HasPrefix(v, "decl:") { // "decl: <param>"
			return PkgDeclOnly, v[5:]
		}
	}
	return PkgLLGo, ""
}

func pkgKindByScope(scope *types.Scope) (int, string) {
	if v, ok := scope.Lookup("LLGoPackage").(*types.Const); ok {
		if v := v.Val(); v.Kind() == constant.String {
			return pkgKind(constant.StringVal(v))
		}
		return PkgLLGo, ""
	}
	return PkgNormal, ""
}

func (p *context) importPkg(pkg *types.Package, i *pkgInfo) {
	pkgPath := llssa.PathOf(pkg)
	scope := pkg.Scope()
	kind, _ := pkgKindByScope(scope)
	if kind == PkgNormal {
		if patch, ok := p.patches[pkgPath]; ok {
			pkg = patch.Alt.Pkg
			scope = pkg.Scope()
			if kind, _ = pkgKindByScope(scope); kind != PkgNormal {
				goto start
			}
		}
		return
	}
start:
	i.kind = kind
	if p.options.PreloadedSyntax {
		return
	}
	fset := p.fset
	names := scope.Names()
	syms := newPkgSymInfo()
	for _, name := range names {
		obj := scope.Lookup(name)
		switch obj := obj.(type) {
		case *types.Func:
			if pos := obj.Pos(); pos != token.NoPos {
				fullName, inPkgName := typesFuncName(pkgPath, obj)
				syms.addSym(fset, pos, fullName, inPkgName, false)
			}
		case *types.TypeName:
			if !obj.IsAlias() {
				if t, ok := obj.Type().(*types.Named); ok {
					for i, n := 0, t.NumMethods(); i < n; i++ {
						fn := t.Method(i)
						fullName, inPkgName := typesFuncName(pkgPath, fn)
						syms.addSym(fset, fn.Pos(), fullName, inPkgName, false)
					}
				}
			}
		case *types.Var:
			if pos := obj.Pos(); pos != token.NoPos {
				syms.addSym(fset, pos, pkgPath+"."+name, name, true)
			}
		}
	}
	syms.initLinknames(p)
}

func (p *context) initFiles(pkgPath string, files []*ast.File, cPkg bool) {
	preloaded := p.options.PreloadedSyntax
	aliases := receiverAliases(files)
	for _, file := range files {
		for _, decl := range file.Decls {
			switch decl := decl.(type) {
			case *ast.FuncDecl:
				fullName, inPkgName, ok := astFuncName(pkgPath, decl, aliases)
				if !ok {
					continue
				}
				if preloaded {
					if exportName, ok := p.prog.PackageExport(fullName); ok {
						p.pkg.SetExport(fullName, exportName)
					}
					continue
				}
				p.processNoInterfaceByDoc(decl.Doc, fullName)
				if !p.processLinknameByDoc(decl.Doc, fullName, inPkgName, false, true) && cPkg {
					// package C (https://github.com/xgo-dev/llgo/issues/1165)
					if decl.Recv == nil && token.IsExported(inPkgName) {
						exportName := strings.TrimPrefix(inPkgName, "X")
						p.prog.SetLinkname(fullName, exportName)
						p.pkg.SetExport(fullName, exportName)
					}
				}
			case *ast.GenDecl:
				switch decl.Tok {
				case token.VAR:
					if len(decl.Specs) == 1 {
						if names := decl.Specs[0].(*ast.ValueSpec).Names; len(names) == 1 {
							inPkgName := names[0].Name
							fullName := pkgPath + "." + inPkgName
							if preloaded {
								if exportName, ok := p.prog.PackageExport(fullName); ok {
									p.pkg.SetExport(fullName, exportName)
								}
							} else {
								p.processLinknameByDoc(decl.Doc, fullName, inPkgName, true, true)
							}
						}
					}
				case token.CONST:
					fallthrough
				case token.TYPE:
					p.collectSkipNamesByDoc(decl.Doc)
				case token.IMPORT:
					if doc := decl.Doc; doc != nil {
						if n := len(doc.List); n > 0 {
							line := doc.List[n-1].Text
							if p.collectSkipNames(line) {
								// Deprecate on import since conflict with cgo
								fmt.Fprintf(os.Stderr, "DEPRECATED: llgo:skip on import is deprecated %v\n", line)
							}
						}
					}
				}
			}
		}
	}
}

// Collect skip names and skip other annotations, such as go: and llgo:
// llgo:skip symbol1 symbol2 ...
// llgo:skipall
func (p *context) collectSkipNames(line string) bool {
	const (
		llgo1   = "//llgo:"
		llgo2   = "// llgo:"
		go1     = "//go:"
		skip    = "skip"
		skipAll = "skipall"
	)
	if strings.HasPrefix(line, go1) {
		return true
	}
	var skipLine string
	if strings.HasPrefix(line, llgo1) {
		skipLine = line[len(llgo1):]
	} else if strings.HasPrefix(line, llgo2) {
		skipLine = line[len(llgo2):]
	} else {
		return false
	}
	if strings.HasPrefix(skipLine, skip) {
		p.collectSkip(skipLine, len(skip))
	}
	return true
}

func (p *context) collectSkipNamesByDoc(doc *ast.CommentGroup) {
	if doc != nil {
		for n := len(doc.List) - 1; n >= 0; n-- {
			line := doc.List[n].Text
			if !p.collectSkipNames(line) {
				break
			}
		}
	}
}

func (p *context) collectSkip(line string, prefix int) {
	line = line[prefix:]
	if line == "all" {
		p.skipall = true
		return
	}
	if len(line) == 0 || line[0] != ' ' {
		return
	}
	names := strings.Split(line[1:], " ")
	for _, name := range names {
		if name != "" {
			p.skips[name] = none{}
		}
	}
}

// collectDeclarationDirectives caches source metadata needed after the syntax
// pass. funcPos is token.NoPos for non-function declarations.
func collectDeclarationDirectives(prog llssa.Program, fset *token.FileSet, doc *ast.CommentGroup, fullName, inPkgName string, funcPos token.Pos) {
	_, _ = collectDeclarationDirectivesWithOptions(prog, fset, doc, fullName, inPkgName, funcPos, Options{})
}

func collectDeclarationDirectivesWithOptions(prog llssa.Program, fset *token.FileSet, doc *ast.CommentGroup, fullName, inPkgName string, funcPos token.Pos, options Options) (bool, error) {
	directives := directive.ParseGroup(doc)
	linkCollected := false
	hasClosureEnv := false
	wasmImportSeen := false
	for n := len(directives) - 1; n >= 0; n-- {
		item := directives[n]
		switch item.Name {
		case "go:linkname", "llgo:link":
			local, target := directive.ParseLinknameArgs(item.Args)
			if item.Name == "llgo:link" {
				if target == "" {
					return false, fmt.Errorf("%s: //llgo:link requires a local name and a target", fset.Position(item.Pos))
				}
				if local != inPkgName && local != parenthesizedMethodName(inPkgName) {
					return false, fmt.Errorf("%s: //llgo:link local name %q does not match declaration %q", fset.Position(item.Pos), local, inPkgName)
				}
			}
			if linkCollected {
				continue
			}
			if target != "" && (local == inPkgName || local == parenthesizedMethodName(inPkgName)) {
				prog.SetLinkname(fullName, target)
				linkCollected = true
			}
		case "export":
			if linkCollected || item.Args == "" {
				continue
			}
			if item.Args != inPkgName && !options.ExportRename {
				return false, fmt.Errorf("export comment has wrong name %q", item.Args)
			}
			prog.SetLinkname(fullName, item.Args)
			prog.SetPackageExport(fullName, item.Args)
			linkCollected = true
		case "llgo:env":
			if funcPos.IsValid() {
				hasClosureEnv = true
			}
		case "go:wasmimport":
			if !funcPos.IsValid() || wasmImportSeen {
				continue
			}
			wasmImportSeen = true
			fields := strings.Fields(item.Args)
			if len(fields) == 2 {
				prog.SetWasmImport(fullName, fields[0], fields[1])
			}
		}
	}
	if hasClosureEnv {
		prog.SetClosureEnvDirective(fset, fullName, funcPos)
	}
	return linkCollected, nil
}

// A value receiver can be written either T.M or (T).M in a link directive.
// This also applies when T is an alias for a pointer type.
func parenthesizedMethodName(name string) string {
	if i := strings.IndexByte(name, '.'); i > 0 && name[0] != '(' {
		return "(" + name[:i] + ")" + name[i:]
	}
	return ""
}

// collectPackageLinknames follows cmd/compile's package-scoped go:linkname
// behavior and diagnoses method names that would otherwise be silently ignored.
func collectPackageLinknames(prog llssa.Program, fset *token.FileSet, files []*ast.File, syms map[string]string, linkDocs map[*ast.CommentGroup]bool) error {
	type coroLink struct {
		impl, target string
		pos          token.Pos
	}
	var coroLinks []coroLink
	for _, file := range files {
		importsUnsafe := false
		for _, imp := range file.Imports {
			if imp.Path.Value == `"unsafe"` {
				importsUnsafe = true
				break
			}
		}
		decls := file.Decls
		for _, group := range file.Comments {
			for _, item := range directive.ParseGroup(group) {
				if item.Name == "llgo:coro" || item.Name == "llgo:nocoro" {
					// Both lists are in source order. For "//llgo:coro read" the
					// following declaration supplies the omitted implementation name.
					for len(decls) > 0 && decls[0].Pos() < group.End() {
						decls = decls[1:]
					}
					var fn *ast.FuncDecl
					if len(decls) > 0 {
						fn, _ = decls[0].(*ast.FuncDecl)
					}
					if fn == nil || fn.Doc != group {
						return fmt.Errorf("%s: //%s must be attached to a function declaration", fset.Position(item.Pos), item.Name)
					}
					if item.Name == "llgo:nocoro" {
						if item.Args != "" {
							return fmt.Errorf("%s: //llgo:nocoro takes no arguments", fset.Position(item.Pos))
						}
						if fn.Body == nil {
							return fmt.Errorf("%s: //llgo:nocoro requires a function body", fset.Position(item.Pos))
						}
						continue
					}
					args := strings.Fields(item.Args)
					if len(args) == 0 || len(args) > 2 || !token.IsIdentifier(args[0]) || args[0] == "_" || args[0] == "init" {
						return fmt.Errorf("%s: expected //llgo:coro target [implementation] with a same-package function name", fset.Position(item.Pos))
					}
					impl := fn.Name.Name
					if len(args) == 2 && args[1] != impl {
						return fmt.Errorf("%s: //llgo:coro implementation %s does not match declaration %s", fset.Position(item.Pos), args[1], impl)
					}
					if fn.Recv != nil || fn.Type.TypeParams != nil || fn.Body == nil || impl == "_" || impl == "init" || impl == args[0] {
						return fmt.Errorf("%s: //llgo:coro implementation must be a separate non-generic top-level function with a body", fset.Position(item.Pos))
					}
					if _, ok := syms[args[0]]; !ok {
						return fmt.Errorf("%s: //llgo:coro target %s not found", fset.Position(item.Pos), args[0])
					}
					coroLinks = append(coroLinks, coroLink{impl, args[0], item.Pos})
					continue
				}
				if item.Name != "llgo:link" && (item.Name != "go:linkname" || !importsUnsafe) {
					continue
				}
				local, target := directive.ParseLinknameArgs(item.Args)
				if item.Name == "llgo:link" {
					// LLGo links must be attached to the declaration they name.
					// Declaration scanning above has already validated and stored them.
					if target == "" {
						return fmt.Errorf("%s: //llgo:link requires a local name and a target", fset.Position(item.Pos))
					}
					if linkDocs[group] {
						continue
					}
					return fmt.Errorf("%s: //llgo:link local name %q is not attached to a declaration", fset.Position(item.Pos), local)
				}
				if target == "" {
					continue // Single-name go:linkname is a valid export annotation.
				}
				if fullName, ok := syms[local]; ok {
					prog.SetLinkname(fullName, target)
				} else if strings.Contains(local, ".") {
					return fmt.Errorf("%s: //go:linkname local method %q not found", fset.Position(item.Pos), local)
				}
			}
		}
	}
	// A later go:linkname can rename read to p.ioRead. Its paired
	// implementation then gets p.ioRead$coro, including across source files.
	seen := make(map[string]bool)
	for _, link := range coroLinks {
		target := syms[link.target]
		if name, ok := prog.Linkname(target); ok {
			target = name
		}
		if seen[target] {
			return fmt.Errorf("%s: //llgo:coro target %s already has an implementation", fset.Position(link.pos), link.target)
		}
		seen[target] = true
		impl := syms[link.impl]
		target += "$coro"
		if name, ok := prog.Linkname(impl); ok && name != target {
			return fmt.Errorf("%s: //llgo:coro implementation %s already linked to %s", fset.Position(link.pos), link.impl, name)
		}
		prog.SetLinkname(impl, target)
	}
	return nil
}

func (p *context) processLinknameByDoc(doc *ast.CommentGroup, fullName, inPkgName string, isVar, allowExport bool) bool {
	if doc != nil {
		for n := len(doc.List) - 1; n >= 0; n-- {
			line := doc.List[n].Text
			ret := p.initLinkname(line, allowExport, func(name string, isExport bool) (_ string, _, ok bool) {
				return fullName, isVar, name == inPkgName || (isExport && p.options.ExportRename)
			})
			if ret != unknownDirective {
				return ret == hasLinkname
			}
		}
	}
	return false
}

func (p *context) processNoInterfaceByDoc(doc *ast.CommentGroup, fullName string) {
	if doc == nil {
		return
	}
	for n := len(doc.List) - 1; n >= 0; n-- {
		line := doc.List[n].Text
		if line == "//go:nointerface" {
			p.prog.SetNoInterfaceMethod(fullName)
			return
		}
		if !strings.HasPrefix(line, "//go:") {
			return
		}
	}
}

const (
	noDirective = iota
	hasLinkname
	unknownDirective = -1
)

func (p *context) initLinkname(line string, allowExport bool, f func(inPkgName string, isExport bool) (fullName string, isVar, ok bool)) int {
	if item, ok := directive.Parse(&ast.Comment{Text: line}); ok {
		switch item.Name {
		case "go:linkname", "llgo:link":
			p.initLink(item, false, f)
			return hasLinkname
		case "export":
			if allowExport {
				// An export's local and target names are the same.
				item.Args += " " + item.Args
				p.initLink(item, true, f)
				return hasLinkname
			}
		}
	}
	if strings.HasPrefix(line, "//go:") {
		// skip unknown annotation but continue to parse the next annotation
		return unknownDirective
	}
	return noDirective
}

func (p *context) initLink(item directive.Directive, export bool, f func(inPkgName string, isExport bool) (fullName string, isVar, ok bool)) {
	inPkgName, link := directive.ParseLinknameArgs(item.Args)
	if link != "" {
		if fullName, _, ok := f(inPkgName, export); ok {
			p.prog.SetLinkname(fullName, link)
			if export {
				p.pkg.SetExport(fullName, link)
			}
		} else {
			// Export with different names already processed by initLinknameByDoc
			if export && p.options.ExportRename {
				return
			}
			if export {
				panic(fmt.Sprintf("export comment has wrong name %q", inPkgName))
			}
			fmt.Fprintln(os.Stderr, "==>", item.Raw)
			fmt.Fprintf(os.Stderr, "llgo: linkname %s not found and ignored\n", inPkgName)
		}
	}
}

// recvTypeName extracts the named base and pointer form from receiver syntax
// that can denote a locally declared type. Other syntax is left to the type
// checker to report. The pointer result is meaningful only when ok is true.
func recvTypeName(typ ast.Expr) (name string, pointer, ok bool) {
	switch t := typ.(type) {
	case *ast.Ident:
		return t.Name, false, true
	case *ast.IndexExpr:
		return recvTypeName(t.X)
	case *ast.IndexListExpr:
		return recvTypeName(t.X)
	case *ast.ParenExpr:
		return recvTypeName(t.X)
	case *ast.StarExpr:
		name, nestedPointer, ok := recvTypeName(t.X)
		if !ok || nestedPointer {
			return "", false, false
		}
		return name, true, true
	}
	return "", false, false
}

// inPkgName:
// - func: name
// - method: T.name, (*T).name
// fullName:
// - func: pkg.name
// - method: pkg.(T).name, pkg.(*T).name
// Invalid receiver syntax returns ok=false so declaration metadata collection
// does not mask the type-checking diagnostic with an internal panic.
func astFuncName(pkgPath string, fn *ast.FuncDecl, aliases map[string]ast.Expr) (fullName, inPkgName string, ok bool) {
	name := fn.Name.Name
	if recv := fn.Recv; recv != nil {
		if len(recv.List) != 1 {
			return "", "", false
		}
		recvName, pointer, recvOK := recvTypeName(recv.List[0].Type)
		if !recvOK {
			return "", "", false
		}
		canonical := recvName
		canonicalPtr := pointer
		// Preloading runs before type checking. Resolve local receiver aliases
		// from syntax, including forward and cross-file references. Bound the
		// walk so invalid alias cycles are left for go/types to diagnose.
		for n := 0; n < len(aliases); n++ {
			rhs, ok := aliases[canonical]
			if !ok {
				break
			}
			rhs = ast.Unparen(rhs)
			ptr, isPtr := rhs.(*ast.StarExpr)
			if isPtr {
				rhs = ast.Unparen(ptr.X)
			}
			ident, ok := rhs.(*ast.Ident)
			if !ok {
				break // Stop local alias resolution; go/types handles this type.
			}
			canonical, canonicalPtr = ident.Name, canonicalPtr || isPtr
		}
		if pointer {
			recvName = "(*" + recvName + ")"
		}
		if canonicalPtr {
			canonical = "(*" + canonical + ")"
		}
		return pkgPath + "." + canonical + "." + name, recvName + "." + name, true
	}
	return pkgPath + "." + name, name, true
}

func receiverAliases(files []*ast.File) map[string]ast.Expr {
	aliases := make(map[string]ast.Expr)
	for _, file := range files {
		for _, decl := range file.Decls {
			if decl, ok := decl.(*ast.GenDecl); ok && decl.Tok == token.TYPE {
				for _, spec := range decl.Specs {
					if spec := spec.(*ast.TypeSpec); spec.Assign.IsValid() {
						aliases[spec.Name.Name] = spec.Type
					}
				}
			}
		}
	}
	return aliases
}

// Keep the source receiver spelling for matching directives, but register them
// under the unaliased receiver used by SSA and the linker.
func typesRecvName(typ types.Type) (canonical, source string) {
	switch t := typ.(type) {
	case *types.Alias:
		canonical, _ = typesRecvName(types.Unalias(t))
		return canonical, t.Obj().Name()
	case *types.Pointer:
		canonical, source = typesRecvName(t.Elem())
		return "(*" + canonical + ")", "(*" + source + ")"
	case *types.Named:
		return t.Obj().Name(), t.Obj().Name()
	}
	panic(fmt.Errorf("invalid recv type: %v", typ))
}

func typesFuncName(pkgPath string, fn *types.Func) (fullName, inPkgName string) {
	sig := fn.Type().(*types.Signature)
	name := fn.Name()
	if recv := sig.Recv(); recv != nil {
		canonical, source := typesRecvName(recv.Type())
		return pkgPath + "." + canonical + "." + name, source + "." + name
	}
	return pkgPath + "." + name, name
}

// An SSA function with declaration syntax may lack a types.Func object. Use
// its receiver type when available so an alias still has its canonical name.
func declarationFuncName(pkgPath string, decl *ast.FuncDecl, obj types.Object, recv *types.Var) string {
	if fn, ok := obj.(*types.Func); ok {
		fullName, _ := typesFuncName(pkgPath, fn)
		return fullName
	}
	if recv != nil && recvNamedOk(recv.Type()) != nil {
		canonical, _ := typesRecvName(recv.Type())
		return pkgPath + "." + canonical + "." + decl.Name.Name
	}
	// SSA lowering follows go/types validation, so this receiver is valid.
	fullName, _, _ := astFuncName(pkgPath, decl, nil)
	return fullName
}

// TODO(xsw): may can use typesFuncName
// fullName:
// - func: pkg.name
// - method: pkg.(T).name, pkg.(*T).name
func funcName(pkg *types.Package, fn *ssa.Function, org bool) string {
	// Closures in methods can be nested (closure inside closure inside method).
	// Walking only one Parent() loses the receiver for deeper nests, producing
	// names like "pkg.marshal$1$1" that can collide across receiver types.
	// Walk parents until we find a receiver.
	var recv *types.Var
	for f := fn; f != nil; f = f.Parent() {
		recv = f.Signature.Recv()
		if recv != nil {
			break
		}
	}
	// For wrappers, fall back to metadata available on fn itself.
	name := fn.Name()
	if recv == nil && strings.HasSuffix(name, "$thunk") {
		// For thunks, extract receiver from first parameter.
		if params := fn.Signature.Params(); params.Len() > 0 {
			recv = params.At(0)
		}
	} else if recv == nil && strings.HasSuffix(name, "$bound") && len(fn.FreeVars) == 1 {
		// For bound method wrappers, synthesize receiver var from free var type.
		recv = types.NewVar(token.NoPos, nil, "", fn.FreeVars[0].Type())
	}
	var fnName string
	if org := fn.Origin(); org != nil {
		fnName = org.Name()
		if fn.Signature.Recv() == nil {
			fnName += llssa.TypeArgs(fn.TypeArgs())
		}
	} else {
		fnName = fn.Name()
	}
	if recv != nil {
		// Keep ordinary methods and interface metadata on the same symbol,
		// including the declaring package of promoted unexported methods.
		if method, ok := fn.Object().(*types.Func); ok {
			fnName = llssa.MethodSymbolName(pkg, method, fnName)
			if genmethod.SupportsGenericMethods && genmethod.IsGenericMethod(method.Type()) {
				if targs := fn.TypeArgs(); len(targs) > 0 {
					fnName += llssa.TypeArgs(targs)
				}
			}
		}
		// Bound methods and thunks can be emitted in the consuming package.
		// Preserve the receiver's package when imported types share a name.
		if strings.HasSuffix(name, "$bound") || strings.HasSuffix(name, "$thunk") {
			if named := recvNamedOk(recv.Type()); named != nil && named.Obj().Pkg() != nil {
				recvPath := llssa.PathOf(named.Obj().Pkg())
				if recvPath != llssa.PathOf(pkg) {
					prefix := recvPath + "."
					if !strings.HasPrefix(fnName, prefix) {
						fnName = prefix + fnName
					}
				}
			}
		}
	}
	return llssa.FuncName(pkg, fnName, recv, org)
}

func checkCgo(fnName string) bool {
	return len(fnName) > 4 && fnName[0] == '_' && fnName[2] == 'g' && fnName[3] == 'o' &&
		(fnName[1] == 'C' || fnName[1] == 'c') &&
		(fnName[4] == '_' || strings.HasPrefix(fnName[4:], "Check"))
}

var cgoIgnoredNames = map[string]none{
	"_Cgo_ptr":        {},
	"_Cgo_use":        {},
	"_cgoCheckResult": {},
	"cgoCheckResult":  {},
}

func cgoIgnored(fnName string) bool {
	_, ok := cgoIgnoredNames[fnName]
	return ok
}

const (
	ignoredFunc   = iota
	goFunc        = int(llssa.GoDecl)
	cFunc         = int(llssa.CDecl)
	pyFunc        = int(llssa.PyDecl)
	stdcallFunc   = int(llssa.Stdcall)
	llgoInstr     = -1
	llvmIntrinsic = -2

	llgoInstrBase   = 0x80
	llgoUnreachable = llgoInstrBase + 0
	llgoCstr        = llgoInstrBase + 1
	llgoAlloca      = llgoInstrBase + 2
	llgoAllocaCStr  = llgoInstrBase + 3
	llgoAllocaCStrs = llgoInstrBase + 4
	llgoAllocCStr   = llgoInstrBase + 5
	llgoAdvance     = llgoInstrBase + 6
	llgoIndex       = llgoInstrBase + 7
	llgoStringData  = llgoInstrBase + 8
	llgoString      = llgoInstrBase + 9
	llgoDeferData   = llgoInstrBase + 0xa

	llgoSigjmpbuf  = llgoInstrBase + 0xb
	llgoSigsetjmp  = llgoInstrBase + 0xc
	llgoSiglongjmp = llgoInstrBase + 0xd
	llgoFuncAddr   = llgoInstrBase + 0xe
	llgoSetjmp     = llgoInstrBase + 0x13
	llgoLongjmp    = llgoInstrBase + 0x14

	llgoPyList  = llgoInstrBase + 0x10
	llgoPyStr   = llgoInstrBase + 0x11
	llgoPyTuple = llgoInstrBase + 0x12

	llgoAtomicLoad    = llgoInstrBase + 0x1d
	llgoAtomicStore   = llgoInstrBase + 0x1e
	llgoAtomicCmpXchg = llgoInstrBase + 0x1f
	llgoAtomicOpBase  = llgoInstrBase + 0x20

	llgoAtomicXchg = int(llgoAtomicOpBase + llssa.OpXchg)
	llgoAtomicAdd  = int(llgoAtomicOpBase + llssa.OpAdd)
	llgoAtomicSub  = int(llgoAtomicOpBase + llssa.OpSub)
	llgoAtomicAnd  = int(llgoAtomicOpBase + llssa.OpAnd)
	llgoAtomicNand = int(llgoAtomicOpBase + llssa.OpNand)
	llgoAtomicOr   = int(llgoAtomicOpBase + llssa.OpOr)
	llgoAtomicXor  = int(llgoAtomicOpBase + llssa.OpXor)
	llgoAtomicMax  = int(llgoAtomicOpBase + llssa.OpMax)
	llgoAtomicMin  = int(llgoAtomicOpBase + llssa.OpMin)
	llgoAtomicUMax = int(llgoAtomicOpBase + llssa.OpUMax)
	llgoAtomicUMin = int(llgoAtomicOpBase + llssa.OpUMin)

	llgoCgoBase         = llgoInstrBase + 0x30
	llgoCgoCString      = llgoCgoBase + 0x0
	llgoCgoCBytes       = llgoCgoBase + 0x1
	llgoCgoGoString     = llgoCgoBase + 0x2
	llgoCgoGoStringN    = llgoCgoBase + 0x3
	llgoCgoGoBytes      = llgoCgoBase + 0x4
	llgoCgoCMalloc      = llgoCgoBase + 0x5
	llgoCgoCheckPointer = llgoCgoBase + 0x6
	llgoCgoCgocall      = llgoCgoBase + 0x7

	llgoAsm                  = llgoInstrBase + 0x40
	llgoStackSave            = llgoInstrBase + 0x41
	llgoFuncPCABI0           = llgoInstrBase + 0x42
	llgoSkip                 = llgoInstrBase + 0x43
	llgoSyscall              = llgoInstrBase + 0x44
	llgoAtomicCmpXchgOK      = llgoInstrBase + 0x45
	llgoAtomicAddReturnNew   = llgoInstrBase + 0x46
	llgoBoolToUint8          = llgoInstrBase + 0x47
	llgoClosureEnv           = llgoInstrBase + 0x48
	llgoFloat32FromBits      = llgoInstrBase + 0x49
	llgoFloat32Bits          = llgoInstrBase + 0x4a
	llgoFloat64FromBits      = llgoInstrBase + 0x4b
	llgoFloat64Bits          = llgoInstrBase + 0x4c
	llgoUMulOverflow         = llgoInstrBase + 0x4d
	llgoSIMD                 = llgoInstrBase + 0x4e
	llgoInterfaceKindUsed    = llgoInstrBase + 0x4f
	llgoAtomicStoreUnordered = llgoInstrBase + 0x50
	llgoAESRound             = llgoInstrBase + 0x51
	llgoAESSubWord           = llgoInstrBase + 0x52
	llgoAESAlloca            = llgoInstrBase + 0x53
	llgoKeepAlive            = llgoInstrBase + 0x54
	llgoNoEscape             = llgoInstrBase + 0x55
	llgoAtomicAddRelaxed     = llgoInstrBase + 0x56
	llgoPark                 = llgoInstrBase + 0x57

	llgoAtomicOpLast = llgoAtomicOpBase + int(llssa.OpUMin)
)

func recvNamed(typ types.Type) *types.Named {
	if named := recvNamedOk(typ); named != nil {
		return named
	}
	panic(fmt.Errorf("invalid recv type: %v", typ))
}

func recvNamedOk(typ types.Type) *types.Named {
retry:
	switch t := types.Unalias(typ).(type) {
	case *types.Named:
		return t
	case *types.Pointer:
		typ = t.Elem()
		goto retry
	}
	return nil
}

func hasTypeArgs(named *types.Named) bool {
	targs := named.TypeArgs()
	return targs != nil && targs.Len() > 0
}

// extractTrampolineCName extracts the C function name from a trampoline function name.
// Handles patterns:
//   - "libc_XXX_trampoline" -> "XXX"
//   - "XXX_trampoline" -> "XXX"
//
// Returns empty string if name does not match the trampoline pattern.
func extractTrampolineCName(name string) string {
	if !strings.HasSuffix(name, "_trampoline") {
		return ""
	}
	base := strings.TrimSuffix(name, "_trampoline")
	base = strings.TrimPrefix(base, "libc_")
	return base
}

func (p *context) funcName(fn *ssa.Function) (*types.Package, string, int) {
	if fn.Synthetic == ssawrap.CallWrapper {
		pkg := p.goTyps
		if fn.Pkg != nil {
			pkg = fn.Pkg.Pkg
		}
		return pkg, funcName(pkg, fn, false), goFunc
	}
	var pkg *types.Package
	var orgName string
	if origin := fn.Origin(); origin != nil {
		pkg = origin.Pkg.Pkg
		p.ensureLoaded(pkg)
		orgName = funcName(pkg, origin, true)
	} else {
		fname := fn.Name()
		if checkCgo(fname) && !cgoIgnored(fname) {
			return nil, fname, llgoInstr
		}
		if strings.HasPrefix(fname, "_cgoexp_") {
			return nil, fname, ignoredFunc
		}
		if isCgoExternSymbol(fn) {
			if _, ok := llgoInstrs[fname]; ok {
				return nil, fname, llgoInstr
			}
		}
		if fnPkg := fn.Pkg; fnPkg != nil {
			pkg = fnPkg.Pkg
		} else if recv := fn.Type().(*types.Signature).Recv(); recv != nil {
			if named := recvNamedOk(recv.Type()); named != nil && named.Obj().Pkg() != nil && (hasTypeArgs(named) || p.needsLinkOnce(fn)) {
				pkg = named.Obj().Pkg()
			} else {
				pkg = p.goTyps
			}
		} else {
			pkg = p.goTyps
		}
		p.ensureLoaded(pkg)
		orgName = funcName(pkg, fn, false)
	}
	if v, ok := p.prog.Linkname(orgName); ok {
		if p.options.CExportWrappers {
			if export, ok := p.pkg.ExportFuncs()[orgName]; ok && export == v {
				return pkg, funcName(pkg, fn, false), goFunc
			}
		}
		if strings.HasPrefix(v, "C.") {
			return nil, v[2:], cFunc
		}
		if strings.HasPrefix(v, "stdcall.") {
			return nil, v[len("stdcall."):], stdcallFunc
		}
		if strings.HasPrefix(v, "py.") {
			return pkg, v[3:], pyFunc
		}
		if strings.HasPrefix(v, "llgo.") {
			return nil, v[5:], llgoInstr
		}
		if strings.HasPrefix(v, "llvm.") {
			return nil, v, llvmIntrinsic
		}
		return pkg, v, goFunc
	}
	if _, ok := p.inlineSIMDOperation(fn); ok {
		return nil, "simd", llgoInstr
	}
	// Stdlib compiler intrinsics that are defined as `panic("intrinsic")` in
	// source form. LLGo doesn't run Go escape analysis, so we can lower these to
	// a no-op.
	//
	// See: $(GOROOT)/src/hash/maphash/maphash.go: escapeForHash.
	if orgName == "hash/maphash.escapeForHash" {
		return nil, "skip", llgoInstr
	}
	// Lower bit conversions at the caller on every target. The pointer-based
	// library helpers otherwise allocate without escape analysis. On 386 this
	// also avoids x87 calls that would quiet signaling NaNs during conversion.
	switch orgName {
	case "math.Float32frombits":
		return nil, "float32FromBits", llgoInstr
	case "math.Float32bits":
		return nil, "float32Bits", llgoInstr
	case "math.Float64frombits":
		return nil, "float64FromBits", llgoInstr
	case "math.Float64bits":
		return nil, "float64Bits", llgoInstr
	}
	return pkg, funcName(pkg, fn, false), goFunc
}

const (
	ignoredVar = iota
	goVar      = int(llssa.GoDecl)
	cVar       = int(llssa.CDecl)
	pyVar      = int(llssa.PyDecl)
)

func (p *context) varName(pkg *types.Package, v *ssa.Global) (vName string, vtype int, define bool) {
	name := llssa.FullName(pkg, v.Name())
	// TODO(lijie): need a bettery way to process linkname (maybe alias)
	if !isCgoCfpvar(v.Name()) && !isCgoVar(v.Name()) {
		if v, ok := p.prog.Linkname(name); ok {
			if strings.HasPrefix(v, "C.") {
				return v[2:], cVar, false
			}
			if strings.HasPrefix(v, "stdcall.") {
				panic(fmt.Errorf("stdcall linkname namespace applies only to functions: %s", name))
			}
			if strings.HasPrefix(v, "llvm.") {
				panic(fmt.Errorf("llvm linkname namespace applies only to functions: %s", name))
			}
			if strings.HasPrefix(v, "go:") {
				if llssa.PathOf(pkg) == "runtime" {
					return v, goVar, true
				}
				return v, goVar, false
			}
			if pos := strings.IndexByte(v, '.'); pos >= 0 {
				if pos == 2 && v[0] == 'p' && v[1] == 'y' {
					return v[3:], pyVar, false
				}
				return replaceGoName(v, pos), goVar, false
			}
			return v, cVar, false
		}
	}
	return name, goVar, true
}

func (p *context) varOf(b llssa.Builder, v *ssa.Global) llssa.Expr {
	pkgTypes := p.ensureLoaded(v.Pkg.Pkg)
	pkg := p.pkg
	name, vtype, _ := p.varName(pkgTypes, v)
	if vtype == pyVar {
		if kind, mod := pkgKindByScope(pkgTypes.Scope()); kind == PkgPyModule {
			return b.PyNewVar(pysymPrefix+mod, name).Expr
		}
		panic("unreachable")
	}
	if local, ok := p.localVariableAddress(b, v, name); ok {
		return local
	}
	ret := pkg.VarOf(name)
	if ret == nil {
		ret = pkg.NewVar(name, p.patchType(v.Type()), llssa.CallConv(vtype))
	}
	return ret.Expr
}

func (p *context) ensureLoaded(pkgTypes *types.Package) *types.Package {
	if p.goTyps != pkgTypes {
		if _, ok := p.loaded[pkgTypes]; !ok {
			i := &pkgInfo{
				kind: pkgKindByPath(pkgTypes.Path()),
			}
			p.loaded[pkgTypes] = i
			p.importPkg(pkgTypes, i)
		}
	}
	return pkgTypes
}

// -----------------------------------------------------------------------------

const (
	pysymPrefix = "__llgo_py."
)

func (p *context) initPyModule() {
	if kind, mod := pkgKindByScope(p.goTyps.Scope()); kind == PkgPyModule {
		p.pyMod = mod
	}
}

// ParsePkgSyntax collects declaration directives in one syntax pass before SSA
// creation using default frontend options.
func ParsePkgSyntax(prog llssa.Program, fset *token.FileSet, pkg *types.Package, files []*ast.File) error {
	return ParsePkgSyntaxWithOptions(prog, fset, pkg, files, Options{})
}

// ParsePkgSyntaxWithOptions collects all Program-side declaration metadata.
// LLVM Package effects such as preserving //export symbols are applied later.
func ParsePkgSyntaxWithOptions(prog llssa.Program, fset *token.FileSet, pkg *types.Package, files []*ast.File, options Options) error {
	if pkg == nil {
		return nil
	}
	if prog.PackageSyntaxParsed(pkg) {
		return nil
	}
	if err := validateInternalDirectives(fset, pkg.Path(), files, options.AllowInternalDirectives); err != nil {
		return err
	}
	ctx := &context{prog: prog, options: options}
	pkgPath := llssa.PathOf(pkg)
	cPkg := IsCPackage(pkg.Name())
	aliases := receiverAliases(files)
	syms := make(map[string]string)
	linkDocs := make(map[*ast.CommentGroup]bool)
	for _, file := range files {
		for _, decl := range file.Decls {
			switch decl := decl.(type) {
			case *ast.FuncDecl:
				if err := locality.ValidateDoc(fset, decl.Doc); err != nil {
					return err
				}
				if err := locality.ValidateFuncBody(fset, decl.Body); err != nil {
					return err
				}
				fullName, inPkgName, ok := astFuncName(pkgPath, decl, aliases)
				if !ok {
					continue
				}
				syms[inPkgName] = fullName
				if alias := parenthesizedMethodName(inPkgName); alias != "" {
					syms[alias] = fullName
				}
				if decl.Doc != nil {
					linkDocs[decl.Doc] = true
				}
				hasLinkname, err := collectDeclarationDirectivesWithOptions(prog, fset, decl.Doc, fullName, inPkgName, decl.Pos(), options)
				if err != nil {
					return err
				}
				if !hasLinkname && cPkg && decl.Recv == nil && token.IsExported(inPkgName) {
					exportName := strings.TrimPrefix(inPkgName, "X")
					prog.SetLinkname(fullName, exportName)
					prog.SetPackageExport(fullName, exportName)
				}
				ctx.processNoInterfaceByDoc(decl.Doc, fullName)
			case *ast.GenDecl:
				if decl.Tok == token.VAR {
					for _, spec := range decl.Specs {
						for _, name := range spec.(*ast.ValueSpec).Names {
							syms[name.Name] = pkgPath + "." + name.Name
						}
					}
					if len(decl.Specs) == 1 {
						if names := decl.Specs[0].(*ast.ValueSpec).Names; len(names) == 1 {
							inPkgName := names[0].Name
							if decl.Doc != nil {
								linkDocs[decl.Doc] = true
							}
							if _, err := collectDeclarationDirectivesWithOptions(prog, fset, decl.Doc, pkgPath+"."+inPkgName, inPkgName, token.NoPos, options); err != nil {
								return err
							}
						}
					}
					vars, err := locality.ScanPackageVar(fset, decl)
					if err != nil {
						return err
					}
					for _, variable := range vars {
						prog.DeclareLocality(pkg, variable.Name, variable.Info)
					}
					continue
				}
				if err := locality.ValidateNonPackageVar(fset, decl); err != nil {
					return err
				}
				if decl.Tok == token.TYPE {
					if err := handleTypeDecl(prog, fset, pkg, decl); err != nil {
						return err
					}
				}
			}
		}
	}
	if err := collectPackageLinknames(prog, fset, files, syms, linkDocs); err != nil {
		return err
	}
	prog.MarkPackageSyntaxParsed(pkg)
	return nil
}

func validateInternalDirectives(fset *token.FileSet, pkgPath string, files []*ast.File, allow bool) error {
	if allow || pkgPath == env.LLGoRuntimePkg || strings.HasPrefix(pkgPath, env.LLGoRuntimePkg+"/") {
		return nil
	}
	for _, file := range files {
		for _, group := range file.Comments {
			for _, comment := range group.List {
				d, ok := directive.Parse(comment)
				if ok && strings.HasPrefix(d.Name, "llgointernal:") {
					return fmt.Errorf("%s: //%s is only allowed in the Go standard library or %s", fset.Position(d.Pos), d.Name, env.LLGoRuntimePkg)
				}
			}
		}
	}
	return nil
}

func handleTypeDecl(prog llssa.Program, fset *token.FileSet, pkg *types.Package, decl *ast.GenDecl) error {
	cc, err := typeCallConv(fset, decl.Doc)
	if err != nil {
		return err
	}
	if cc.bg == "" {
		return nil
	}
	if len(decl.Specs) != 1 {
		return fmt.Errorf("%s: %s applies to a single type declaration, not a grouped type block", fset.Position(cc.pos), cc.name)
	}
	spec, ok := decl.Specs[0].(*ast.TypeSpec)
	if !ok {
		return fmt.Errorf("%s: %s applies to a type declaration", fset.Position(cc.pos), cc.name)
	}
	// Emit the deprecation warning only after placement is validated, so an
	// invalid use of a deprecated directive reports the placement error without
	// also suggesting a replacement that would be equally invalid.
	if cc.replacement != "" {
		fmt.Fprintf(os.Stderr, "DEPRECATED: %s is deprecated at %s; use %s instead\n", cc.name, fset.Position(cc.pos), cc.replacement)
	}
	prog.SetNativeTypeDecl(pkg, spec.Name.Name, toCallConv(cc.bg))
	if st, ok := spec.Type.(*ast.StructType); ok {
		var positions []token.Pos
		for _, field := range st.Fields.List {
			if len(field.Names) == 0 {
				positions = append(positions, embeddedStructFieldPos(field.Type))
			}
			for _, name := range field.Names {
				positions = append(positions, name.Pos())
			}
		}
		prog.SetNativeStructFields(positions)
	}
	return nil
}

// go/types assigns an embedded field the position of its identifier, rather
// than the start of a pointer or qualified type expression.
func embeddedStructFieldPos(expr ast.Expr) token.Pos {
	switch expr := expr.(type) {
	case *ast.StarExpr:
		return embeddedStructFieldPos(expr.X)
	case *ast.SelectorExpr:
		return expr.Sel.Pos()
	case *ast.IndexExpr:
		return embeddedStructFieldPos(expr.X)
	case *ast.IndexListExpr:
		return embeddedStructFieldPos(expr.X)
	}
	return expr.Pos()
}

// Directive names, normalized by the directive package (the "//" / "// "
// prefix and any arguments are stripped). These identify directive spellings;
// they are distinct from the background values ("C" / "stdcall") they map to.
const (
	nameType    = "llgo:type"
	nameCdecl   = "llgo:cdecl"
	nameStdcall = "llgo:stdcall"
)

// callConv is the calling-convention directive resolved for a type declaration.
type callConv struct {
	bg          string    // normalized background value: "C", "stdcall", or ""
	name        string    // human-readable directive spelling for diagnostics
	pos         token.Pos // position of the directive comment
	replacement string    // non-empty when the directive is deprecated: the spelling to use instead
}

// typeCallConv scans doc for calling-convention directives on a type
// declaration. It recognizes the new //llgo:cdecl and //llgo:stdcall forms as
// well as the deprecated //llgo:type C / //llgo:type stdcall forms. For the
// deprecated forms it records the replacement spelling in the returned
// callConv; the caller emits the deprecation warning only once placement is
// validated. More than one calling-convention directive on the same
// declaration is reported as an error.
func typeCallConv(fset *token.FileSet, doc *ast.CommentGroup) (cc callConv, err error) {
	seen := false
	for _, d := range directive.ParseGroup(doc) {
		var bg, name, replacement string
		switch d.Name {
		case nameCdecl:
			if d.Args != "" {
				return cc, fmt.Errorf("%s: //llgo:cdecl does not accept arguments", fset.Position(d.Pos))
			}
			bg, name = "C", "//llgo:cdecl"
		case nameStdcall:
			if d.Args != "" {
				return cc, fmt.Errorf("%s: //llgo:stdcall does not accept arguments", fset.Position(d.Pos))
			}
			bg, name = "stdcall", "//llgo:stdcall"
		case nameType:
			// //llgo:type has other forms beyond the two calling-convention
			// values; only C and stdcall are affected by this task.
			switch d.Args {
			case "C":
				bg, name, replacement = "C", "//llgo:type C", "//llgo:cdecl"
			case "stdcall":
				bg, name, replacement = "stdcall", "//llgo:type stdcall", "//llgo:stdcall"
			default:
				continue
			}
		default:
			continue
		}
		if seen {
			return cc, fmt.Errorf("%s: conflicting calling-convention directives on one type: %s and %s", fset.Position(d.Pos), cc.name, name)
		}
		cc = callConv{bg: bg, name: name, pos: d.Pos, replacement: replacement}
		seen = true
	}
	return cc, nil
}

func toCallConv(cc string) llssa.CallConv {
	switch cc {
	case "C":
		return llssa.CDecl
	case "stdcall":
		return llssa.Stdcall
	}
	return llssa.GoDecl
}

// -----------------------------------------------------------------------------

func pkgKindByPath(pkgPath string) int {
	switch pkgPath {
	case "runtime/cgo", "unsafe":
		return PkgDeclOnly
	}
	return PkgNormal
}

func replaceGoName(v string, pos int) string {
	switch v[:pos] {
	case "runtime":
		return env.LLGoRuntimePkg + "/internal/runtime" + v[pos:]
	}
	return v
}

// -----------------------------------------------------------------------------
