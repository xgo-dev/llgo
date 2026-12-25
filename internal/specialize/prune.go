package specialize

import (
	"fmt"
	"go/ast"
	"go/format"
	"go/parser"
	"go/token"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/xgo-dev/llgo/packages"
)

// walkWithScope visits every SelectorExpr in f with an accurate lexical scope
// so shadowed local bindings are distinguished from file-scope imports.
func walkWithScope(
	f *ast.File,
	fi *fileImportInfo,
	pkgDecls map[string]bool,
	visitSel func(sel *ast.SelectorExpr, sc *scope),
) {
	fileSc := &scope{
		parent:   &scope{pkgDecls: pkgDecls},
		fileImp:  fi,
		pkgDecls: pkgDecls,
	}

	var walk func(n ast.Node, sc *scope)

	bindFieldLists := func(sc *scope, lists ...*ast.FieldList) {
		for _, fl := range lists {
			if fl == nil {
				continue
			}
			for _, field := range fl.List {
				walk(field.Type, sc)
			}
		}
		for _, fl := range lists {
			if fl == nil {
				continue
			}
			for _, field := range fl.List {
				for _, name := range field.Names {
					if name != nil && name.Name != "_" {
						sc.defineShadow(name.Name)
					}
				}
			}
		}
	}

	walkBlock := func(b *ast.BlockStmt, sc *scope) {
		if b == nil {
			return
		}
		for _, st := range b.List {
			walk(st, sc)
		}
	}

	walk = func(root ast.Node, sc *scope) {
		if root == nil {
			return
		}
		ast.Inspect(root, func(n ast.Node) bool {
			if n == nil {
				return false
			}
			switch x := n.(type) {
			case *ast.SelectorExpr:
				visitSel(x, sc)
				return true
			case *ast.FuncDecl:
				fsc := sc.push()
				bindTypeParamNames(x.Recv, fsc)
				if x.Type != nil {
					bindFieldLists(fsc, x.Type.TypeParams)
					bindFieldLists(fsc, x.Recv, x.Type.Params, x.Type.Results)
				} else {
					bindFieldLists(fsc, x.Recv)
				}
				walkBlock(x.Body, fsc)
				return false
			case *ast.FuncLit:
				fsc := sc.push()
				if x.Type != nil {
					bindFieldLists(fsc, x.Type.Params, x.Type.Results)
				}
				walkBlock(x.Body, fsc)
				return false
			case *ast.BlockStmt:
				walkBlock(x, sc.push())
				return false
			case *ast.DeclStmt:
				if gd, ok := x.Decl.(*ast.GenDecl); ok {
					for _, spec := range gd.Specs {
						switch s := spec.(type) {
						case *ast.ValueSpec:
							walk(s.Type, sc)
							for _, v := range s.Values {
								walk(v, sc)
							}
							for _, name := range s.Names {
								if name != nil && name.Name != "_" {
									sc.defineShadow(name.Name)
								}
							}
						case *ast.TypeSpec:
							walk(s, sc)
							if s.Name != nil && s.Name.Name != "_" {
								sc.defineShadow(s.Name.Name)
							}
						}
					}
				}
				return false
			case *ast.TypeSpec:
				if x.TypeParams != nil {
					tsc := sc.push()
					bindFieldLists(tsc, x.TypeParams)
					walk(x.Type, tsc)
					return false
				}
				return true
			case *ast.AssignStmt:
				for _, rhs := range x.Rhs {
					walk(rhs, sc)
				}
				if x.Tok == token.DEFINE {
					for _, lhs := range x.Lhs {
						if id, ok := lhs.(*ast.Ident); ok && id.Name != "_" {
							sc.defineShadow(id.Name)
						}
					}
				} else {
					for _, lhs := range x.Lhs {
						walk(lhs, sc)
					}
				}
				return false
			case *ast.IfStmt:
				isc := sc.push()
				walk(x.Init, isc)
				walk(x.Cond, isc)
				walkBlock(x.Body, isc.push())
				walk(x.Else, isc)
				return false
			case *ast.ForStmt:
				fsc := sc.push()
				walk(x.Init, fsc)
				walk(x.Cond, fsc)
				walk(x.Post, fsc)
				walkBlock(x.Body, fsc.push())
				return false
			case *ast.RangeStmt:
				rsc := sc.push()
				walk(x.X, rsc)
				if x.Tok == token.DEFINE {
					if id, ok := x.Key.(*ast.Ident); ok && id.Name != "_" {
						rsc.defineShadow(id.Name)
					}
					if id, ok := x.Value.(*ast.Ident); ok && id.Name != "_" {
						rsc.defineShadow(id.Name)
					}
				} else {
					walk(x.Key, rsc)
					walk(x.Value, rsc)
				}
				walkBlock(x.Body, rsc.push())
				return false
			case *ast.SwitchStmt:
				ssc := sc.push()
				walk(x.Init, ssc)
				walk(x.Tag, ssc)
				if x.Body != nil {
					for _, cl := range x.Body.List {
						if cc, ok := cl.(*ast.CaseClause); ok {
							for _, e := range cc.List {
								walk(e, ssc)
							}
							csc := ssc.push()
							for _, st := range cc.Body {
								walk(st, csc)
							}
						}
					}
				}
				return false
			case *ast.TypeSwitchStmt:
				tsc := sc.push()
				walk(x.Init, tsc)
				walk(x.Assign, tsc)
				if x.Body != nil {
					for _, cl := range x.Body.List {
						if cc, ok := cl.(*ast.CaseClause); ok {
							for _, e := range cc.List {
								walk(e, tsc)
							}
							csc := tsc.push()
							for _, st := range cc.Body {
								walk(st, csc)
							}
						}
					}
				}
				return false
			case *ast.SelectStmt:
				if x.Body != nil {
					for _, cl := range x.Body.List {
						if cc, ok := cl.(*ast.CommClause); ok {
							csc := sc.push()
							walk(cc.Comm, csc)
							for _, st := range cc.Body {
								walk(st, csc)
							}
						}
					}
				}
				return false
			case *ast.GenDecl:
				if x.Tok == token.IMPORT {
					return false
				}
				return true
			}
			return true
		})
	}

	for _, decl := range f.Decls {
		walk(decl, fileSc)
	}
}

// findSurvivingImportRefs collects local import names that still appear as
// unshadowed package prefixes in f after specialization rewrites.
func findSurvivingImportRefs(f *ast.File, fi *fileImportInfo, pkgDecls map[string]bool) map[string]bool {
	used := make(map[string]bool)
	walkWithScope(f, fi, pkgDecls, func(sel *ast.SelectorExpr, sc *scope) {
		id, ok := sel.X.(*ast.Ident)
		if !ok {
			return
		}
		if _, ok := sc.resolveImportPath(id.Name); ok {
			used[id.Name] = true
		}
	})
	return used
}

// pruneFileImports removes dead target import specs from rewritten files and
// computes the sorted list of target imports removed from the entire package,
// alongside the set of all imports remaining across the package's files.
func pruneFileImports(c *pkgContext, rewrittenTargets map[string]bool) (prunedImports []string, remainingPkgImports map[string]bool) {
	originalPkgImports := make(map[string]bool)
	remainingPkgImports = make(map[string]bool)

	for i, f := range c.files {
		fi := c.fileImports[i]
		for p := range fi.allPaths {
			originalPkgImports[p] = true
		}

		// Skip scope walking for files that do not import any rewritten target.
		hasRewrittenTarget := false
		for _, b := range fi.bindings {
			if rewrittenTargets[b.path] && !c.blockedPkgs[b.path] && !fi.hasBlank[b.path] && !fi.hasDot[b.path] {
				hasRewrittenTarget = true
				break
			}
		}
		if !hasRewrittenTarget {
			for p := range fi.allPaths {
				remainingPkgImports[p] = true
			}
			continue
		}

		usedLocals := findSurvivingImportRefs(f, fi, c.pkgDecls)
		deadSpecs := make(map[*ast.ImportSpec]bool)

		for _, b := range fi.bindings {
			if rewrittenTargets[b.path] && !c.blockedPkgs[b.path] && !fi.hasBlank[b.path] && !fi.hasDot[b.path] && !usedLocals[b.localName] {
				deadSpecs[b.spec] = true
				continue
			}
			remainingPkgImports[b.path] = true
		}
		for p := range fi.hasBlank {
			remainingPkgImports[p] = true
		}
		for p := range fi.hasDot {
			remainingPkgImports[p] = true
		}

		if len(deadSpecs) > 0 {
			removeImportSpecsFromFile(c, i, f, deadSpecs)
		}
	}

	for p := range rewrittenTargets {
		if originalPkgImports[p] && !remainingPkgImports[p] && !c.blockedPkgs[p] {
			prunedImports = append(prunedImports, p)
		}
	}
	slices.Sort(prunedImports)
	return prunedImports, remainingPkgImports
}

func removeImportSpecsFromFile(c *pkgContext, fileIdx int, f *ast.File, deadSpecs map[*ast.ImportSpec]bool) {
	dropComments := make(map[*ast.CommentGroup]bool)
	for sp := range deadSpecs {
		if sp.Doc != nil {
			dropComments[sp.Doc] = true
		}
		if sp.Comment != nil {
			dropComments[sp.Comment] = true
		}
	}

	newImports := make([]*ast.ImportSpec, 0, len(f.Imports))
	for _, imp := range f.Imports {
		if !deadSpecs[imp] {
			newImports = append(newImports, imp)
		}
	}
	f.Imports = newImports

	newDecls := make([]ast.Decl, 0, len(f.Decls))
	for _, decl := range f.Decls {
		gd, ok := decl.(*ast.GenDecl)
		if !ok || gd.Tok != token.IMPORT {
			newDecls = append(newDecls, decl)
			continue
		}
		keptSpecs := make([]ast.Spec, 0, len(gd.Specs))
		for _, spec := range gd.Specs {
			if ispec, ok := spec.(*ast.ImportSpec); ok && deadSpecs[ispec] {
				continue
			}
			keptSpecs = append(keptSpecs, spec)
		}
		if len(keptSpecs) == 0 {
			startPos := gd.Pos()
			if gd.Doc != nil && gd.Doc != f.Doc {
				dropComments[gd.Doc] = true
				startPos = gd.Doc.Pos()
			}
			endPos := gd.End()
			if gd.Rparen == token.NoPos && len(gd.Specs) == 1 {
				if ispec, ok := gd.Specs[0].(*ast.ImportSpec); ok && ispec.Comment != nil && ispec.Comment.End() > endPos {
					endPos = ispec.Comment.End()
				}
			}
			if c != nil && c.fset != nil {
				sOff := c.fset.Position(startPos).Offset
				eOff := c.fset.Position(endPos).Offset
				c.recordSourceEdit(fileIdx, sOff, eOff, "")
			}
			continue
		}
		if c != nil && c.fset != nil {
			for _, spec := range gd.Specs {
				ispec, ok := spec.(*ast.ImportSpec)
				if !ok || !deadSpecs[ispec] {
					continue
				}
				startPos := ispec.Pos()
				if ispec.Doc != nil {
					startPos = ispec.Doc.Pos()
				}
				endPos := ispec.End()
				if ispec.Comment != nil && ispec.Comment.End() > endPos {
					endPos = ispec.Comment.End()
				}
				sOff := c.fset.Position(startPos).Offset
				eOff := c.fset.Position(endPos).Offset
				c.recordSourceEdit(fileIdx, sOff, eOff, "")
			}
		}
		gd.Specs = keptSpecs
		newDecls = append(newDecls, gd)
	}
	f.Decls = newDecls

	if len(dropComments) > 0 && len(f.Comments) > 0 {
		keptComments := make([]*ast.CommentGroup, 0, len(f.Comments))
		for _, cg := range f.Comments {
			if !dropComments[cg] {
				keptComments = append(keptComments, cg)
			}
		}
		f.Comments = keptComments
	}
}

func chooseHelperPath(dir string, filePaths []string, root *packages.GraphNode) string {
	existing := make(map[string]bool, len(filePaths))
	for _, p := range filePaths {
		existing[filepath.Clean(p)] = true
	}
	if root != nil {
		for _, p := range root.GoFiles {
			existing[filepath.Clean(p)] = true
		}
	}
	for i := 0; ; i++ {
		name := "zz_llgo_specialize_gen.go"
		if i > 0 {
			name = fmt.Sprintf("zz_llgo_specialize_gen_%d.go", i)
		}
		candidate := name
		if dir != "" {
			candidate = filepath.Join(dir, name)
		}
		if !existing[filepath.Clean(candidate)] {
			return candidate
		}
	}
}

func synthesizeHelperFile(fset *token.FileSet, pkgName, helperPath string, helpers *helperSet) (*ast.File, []byte, error) {
	if pkgName == "" {
		pkgName = "main"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "// Code generated by llgo Stage 1.5 specialization; DO NOT EDIT.\n\npackage %s\n\n", pkgName)
	if imps := helpers.sortedImports(); len(imps) > 0 {
		b.WriteString("import (\n")
		for _, imp := range imps {
			if imp.alias != "" {
				fmt.Fprintf(&b, "\t%s %s\n", imp.alias, strconv.Quote(imp.path))
			} else {
				fmt.Fprintf(&b, "\t%s\n", strconv.Quote(imp.path))
			}
		}
		b.WriteString(")\n\n")
	}
	for _, entry := range helpers.sortedEntries() {
		b.WriteString(entry.src)
		if !strings.HasSuffix(entry.src, "\n") {
			b.WriteByte('\n')
		}
		b.WriteByte('\n')
	}
	formatted, err := format.Source([]byte(b.String()))
	if err != nil {
		return nil, nil, fmt.Errorf("format generated helpers: %w", err)
	}
	parsed, err := parser.ParseFile(fset, helperPath, formatted, parser.ParseComments)
	if err != nil {
		return nil, nil, err
	}
	return parsed, formatted, nil
}

func findPkgNodeID(g *packages.Graph, pkgPath string) string {
	if g == nil || pkgPath == "" {
		return ""
	}
	if n := g.Nodes[pkgPath]; n != nil {
		return n.ID
	}
	var matches []string
	for id, n := range g.Nodes {
		if n != nil && n.PkgPath == pkgPath {
			matches = append(matches, id)
		}
	}
	if len(matches) == 1 {
		return matches[0]
	}
	return ""
}

func findEntryRoot(g *packages.Graph, entryPkgPath string) *packages.GraphNode {
	if g == nil || entryPkgPath == "" {
		return nil
	}
	for _, root := range g.Roots {
		if root != nil && root.ID == entryPkgPath {
			return root
		}
	}
	var match *packages.GraphNode
	for _, root := range g.Roots {
		if root != nil && root.PkgPath == entryPkgPath {
			if match != nil {
				// Ambiguous PkgPath across multiple roots (e.g. base + test); require exact ID.
				return nil
			}
			match = root
		}
	}
	return match
}

func cloneGraphNode(n *packages.GraphNode) packages.GraphNode {
	cp := *n
	cp.GoFiles = slices.Clone(n.GoFiles)
	cp.AsmFiles = slices.Clone(n.AsmFiles)
	cp.NativeFiles = slices.Clone(n.NativeFiles)
	cp.HeaderFiles = slices.Clone(n.HeaderFiles)
	cp.EmbedFiles = slices.Clone(n.EmbedFiles)
	cp.AsmGlobalDefs = slices.Clone(n.AsmGlobalDefs)
	cp.DarwinFramework = slices.Clone(n.DarwinFramework)
	cp.Imports = slices.Clone(n.Imports)
	if n.SourceOverlay != nil {
		cp.SourceOverlay = make(map[string][]byte, len(n.SourceOverlay))
		for k, v := range n.SourceOverlay {
			cp.SourceOverlay[k] = slices.Clone(v)
		}
	}
	return cp
}

// pruneGraph clones the entry root node, updates its GoFiles, SourceOverlay,
// and Imports (dropping only dead pruned imports and preserving any helper
// dependencies), and calls graph.Prune to compute the new reachable subgraph
// closure without mutating graph.
func pruneGraph(
	graph *packages.Graph,
	entryPkgPath string,
	remainingPkgImports map[string]bool,
	prunedImports []string,
	helperImportPaths []string,
	filePaths []string,
	overlays map[string][]byte,
	helperPath string,
) (*packages.Graph, int, error) {
	origRoot := findEntryRoot(graph, entryPkgPath)
	if origRoot == nil {
		return graph, 0, nil
	}

	prunedSet := make(map[string]bool, len(prunedImports))
	for _, imp := range prunedImports {
		prunedSet[imp] = true
	}

	entryCopy := cloneGraphNode(origRoot)
	if entryCopy.SourceOverlay == nil {
		entryCopy.SourceOverlay = make(map[string][]byte, len(overlays))
	}

	// Map rewritten file overlays onto existing GoFiles entries when present.
	goFileLookup := make(map[string]string, len(entryCopy.GoFiles))
	baseLookup := make(map[string]string, len(entryCopy.GoFiles))
	baseCounts := make(map[string]int, len(entryCopy.GoFiles))
	for _, gf := range entryCopy.GoFiles {
		clean := filepath.Clean(gf)
		goFileLookup[clean] = gf
		base := filepath.Base(gf)
		baseLookup[base] = gf
		baseCounts[base]++
	}

	hasGoFiles := len(entryCopy.GoFiles) > 0
	for _, p := range filePaths {
		data := overlays[p]
		targetPath := p
		if hasGoFiles && p != helperPath {
			clean := filepath.Clean(p)
			if exact, ok := goFileLookup[clean]; ok {
				targetPath = exact
			} else if base := filepath.Base(p); baseCounts[base] == 1 {
				targetPath = baseLookup[base]
			}
		}
		entryCopy.SourceOverlay[targetPath] = slices.Clone(data)
		if !slices.Contains(entryCopy.GoFiles, targetPath) {
			entryCopy.GoFiles = append(entryCopy.GoFiles, targetPath)
		}
	}
	slices.Sort(entryCopy.GoFiles)

	// Drop only dead pruned imports; preserve every other import (including side-effect imports).
	newImports := make([]string, 0, len(entryCopy.Imports)+len(helperImportPaths))
	seenImport := make(map[string]bool, len(entryCopy.Imports)+len(helperImportPaths))
	for _, depID := range entryCopy.Imports {
		depPkgPath := depID
		if depNode := graph.Node(depID); depNode != nil && depNode.PkgPath != "" {
			depPkgPath = depNode.PkgPath
		}
		if (prunedSet[depID] || prunedSet[depPkgPath]) && !remainingPkgImports[depID] && !remainingPkgImports[depPkgPath] {
			continue
		}
		if !seenImport[depID] {
			seenImport[depID] = true
			newImports = append(newImports, depID)
		}
	}
	// Preserve any package imported by synthesized helper code (e.g. "os").
	for _, impPath := range helperImportPaths {
		depID := findPkgNodeID(graph, impPath)
		if depID == "" {
			if impPath == pkgPathUnsafe {
				continue
			}
			return nil, 0, fmt.Errorf("specialize: prune graph: helper import %q not present in graph", impPath)
		}
		if !seenImport[depID] {
			seenImport[depID] = true
			newImports = append(newImports, depID)
		}
	}
	slices.Sort(newImports)
	entryCopy.Imports = newImports

	pruned, err := graph.Prune(&entryCopy)
	if err != nil {
		return nil, 0, fmt.Errorf("specialize: prune graph: %w", err)
	}

	prunedCount := len(graph.Nodes) - len(pruned.Nodes)
	if prunedCount < 0 {
		prunedCount = 0
	}
	return pruned, prunedCount, nil
}

func collectFileImports(f *ast.File) *fileImportInfo {
	fi := &fileImportInfo{
		byLocal:  make(map[string]string),
		hasBlank: make(map[string]bool),
		hasDot:   make(map[string]bool),
		allPaths: make(map[string]bool),
	}
	for _, ispec := range f.Imports {
		if ispec == nil || ispec.Path == nil {
			continue
		}
		path, err := strconv.Unquote(ispec.Path.Value)
		if err != nil || path == "" {
			continue
		}
		fi.allPaths[path] = true
		if ispec.Name != nil {
			switch ispec.Name.Name {
			case "_":
				fi.hasBlank[path] = true
			case ".":
				fi.hasDot[path] = true
			default:
				local := ispec.Name.Name
				fi.byLocal[local] = path
				fi.bindings = append(fi.bindings, importBinding{localName: local, path: path, spec: ispec})
			}
		} else {
			local := defaultImportName(path)
			fi.byLocal[local] = path
			fi.bindings = append(fi.bindings, importBinding{localName: local, path: path, spec: ispec})
		}
	}
	return fi
}

func defaultImportName(importPath string) string {
	if idx := strings.LastIndexByte(importPath, '/'); idx >= 0 {
		return importPath[idx+1:]
	}
	return importPath
}

func scanLinknameBlockers(f *ast.File, blocked map[string]bool) {
	for _, cg := range f.Comments {
		for _, cm := range cg.List {
			txt := cm.Text
			if !strings.HasPrefix(txt, "//go:linkname ") && !strings.HasPrefix(txt, "//llgo:link ") {
				continue
			}
			fields := strings.Fields(txt)
			if len(fields) < 3 {
				continue
			}
			targetSym := fields[len(fields)-1]
			for _, p := range []string{pkgPathFmt, pkgPathBinary, pkgPathJSON} {
				if strings.HasPrefix(targetSym, p+".") {
					blocked[p] = true
				}
			}
		}
	}
}
