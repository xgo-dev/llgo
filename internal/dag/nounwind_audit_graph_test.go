package dag_test

import (
	"fmt"
	"go/ast"
	"go/build/constraint"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/target"
)

type auditSourceFile struct {
	pkgPath string
	name    string
	src     []byte
}

type runtimeCallGraph struct {
	defined     map[string]bool
	declared    map[string]bool
	edges       map[string]map[string]bool
	methodsByNm map[string][]string // "pkg:MethodName" -> canonical method syms
}

func newRuntimeCallGraph() *runtimeCallGraph {
	return &runtimeCallGraph{
		defined:     make(map[string]bool),
		declared:    make(map[string]bool),
		edges:       make(map[string]map[string]bool),
		methodsByNm: make(map[string][]string),
	}
}

func (g *runtimeCallGraph) addEdge(from, to string) {
	if from == "" || to == "" || from == to {
		return
	}
	if g.edges[from] == nil {
		g.edges[from] = make(map[string]bool)
	}
	g.edges[from][to] = true
}

func (g *runtimeCallGraph) findUnwindPath(start string) []string {
	if unwindSinks[start] {
		return []string{start}
	}
	type item struct {
		sym  string
		path []string
	}
	visited := map[string]bool{start: true}
	queue := []item{{sym: start, path: []string{start}}}
	for head := 0; head < len(queue); head++ {
		cur := queue[head]
		callees := make([]string, 0, len(g.edges[cur.sym]))
		for next := range g.edges[cur.sym] {
			callees = append(callees, next)
		}
		slices.Sort(callees)
		for _, next := range callees {
			if visited[next] {
				continue
			}
			nextPath := make([]string, len(cur.path)+1)
			copy(nextPath, cur.path)
			nextPath[len(cur.path)] = next
			if unwindSinks[next] {
				return nextPath
			}
			visited[next] = true
			queue = append(queue, item{sym: next, path: nextPath})
		}
	}
	return nil
}

func parseLinknameDirectives(file *ast.File) map[string]string {
	out := make(map[string]string)
	for _, cg := range file.Comments {
		for _, c := range cg.List {
			text := strings.TrimSpace(c.Text)
			if !strings.HasPrefix(text, "//go:linkname ") {
				continue
			}
			if fields := strings.Fields(text); len(fields) >= 3 {
				out[fields[1]] = fields[2]
			}
		}
	}
	return out
}

func receiverTypeKey(expr ast.Expr, imports map[string]string, curPkg string) (pkgPath, typeName string) {
	for {
		switch x := expr.(type) {
		case *ast.ParenExpr:
			expr = x.X
		case *ast.StarExpr:
			expr = x.X
		case *ast.IndexExpr:
			expr = x.X
		case *ast.IndexListExpr:
			expr = x.X
		case *ast.Ident:
			return curPkg, x.Name
		case *ast.SelectorExpr:
			if id, ok := x.X.(*ast.Ident); ok {
				if ip, found := imports[id.Name]; found {
					return ip, x.Sel.Name
				}
			}
			return "", x.Sel.Name
		default:
			return "", ""
		}
	}
}

func canonicalFuncSym(pkgPath string, fn *ast.FuncDecl, imports map[string]string) string {
	if fn.Recv == nil || len(fn.Recv.List) == 0 {
		return pkgPath + "." + fn.Name.Name
	}
	rPkg, rType := receiverTypeKey(fn.Recv.List[0].Type, imports, pkgPath)
	if rPkg == "" {
		rPkg = pkgPath
	}
	return fmt.Sprintf("%s.(%s).%s", rPkg, rType, fn.Name.Name)
}

func fileImportAliases(f *ast.File) map[string]string {
	aliases := make(map[string]string, len(f.Imports))
	for _, imp := range f.Imports {
		p, err := strconv.Unquote(imp.Path.Value)
		if err != nil {
			continue
		}
		name := p[strings.LastIndexByte(p, '/')+1:]
		if imp.Name != nil {
			name = imp.Name.Name
		}
		if name != "" && name != "_" && name != "." {
			aliases[name] = p
		}
	}
	return aliases
}

type parsedAuditFile struct {
	pkgPath   string
	name      string
	file      *ast.File
	imports   map[string]string
	linknames map[string]string
}

func buildRuntimeCallGraph(sources []auditSourceFile) (*runtimeCallGraph, error) {
	fset := token.NewFileSet()
	g := newRuntimeCallGraph()
	parsed := make([]parsedAuditFile, 0, len(sources))
	pkgFuncs := make(map[string]map[string]bool)
	funcRetType := make(map[string][2]string)
	globalVarType := make(map[string][2]string)
	structFieldType := make(map[string][2]string)

	for _, sf := range sources {
		f, err := parser.ParseFile(fset, sf.name, sf.src, parser.ParseComments)
		if err != nil {
			return nil, fmt.Errorf("parse %s: %w", sf.name, err)
		}
		imports := fileImportAliases(f)
		linknames := parseLinknameDirectives(f)
		parsed = append(parsed, parsedAuditFile{sf.pkgPath, sf.name, f, imports, linknames})
		if pkgFuncs[sf.pkgPath] == nil {
			pkgFuncs[sf.pkgPath] = make(map[string]bool)
		}
		for _, decl := range f.Decls {
			switch d := decl.(type) {
			case *ast.FuncDecl:
				sym := canonicalFuncSym(sf.pkgPath, d, imports)
				g.declared[sym] = true
				if d.Recv == nil {
					pkgFuncs[sf.pkgPath][d.Name.Name] = true
					if remote, ok := linknames[d.Name.Name]; ok && remote != "" {
						if d.Body != nil {
							g.defined[sym], g.defined[remote], g.declared[remote] = true, true, true
							g.addEdge(remote, sym)
						} else {
							g.addEdge(sym, remote)
						}
					} else if d.Body != nil {
						g.defined[sym] = true
					}
				} else {
					if d.Body != nil {
						g.defined[sym] = true
					}
					mk := sf.pkgPath + ":" + d.Name.Name
					if !slices.Contains(g.methodsByNm[mk], sym) {
						g.methodsByNm[mk] = append(g.methodsByNm[mk], sym)
					}
				}
				if d.Type.Results != nil && len(d.Type.Results.List) > 0 {
					if rp, rt := receiverTypeKey(d.Type.Results.List[0].Type, imports, sf.pkgPath); rt != "" {
						funcRetType[sym] = [2]string{rp, rt}
					}
				}
			case *ast.GenDecl:
				for _, spec := range d.Specs {
					switch s := spec.(type) {
					case *ast.TypeSpec:
						st, ok := s.Type.(*ast.StructType)
						if !ok || st.Fields == nil {
							continue
						}
						for _, fld := range st.Fields.List {
							if fp, ft := receiverTypeKey(fld.Type, imports, sf.pkgPath); ft != "" {
								for _, id := range fld.Names {
									structFieldType[sf.pkgPath+"."+s.Name.Name+"."+id.Name] = [2]string{fp, ft}
								}
							}
						}
					case *ast.ValueSpec:
						if d.Tok != token.VAR || s.Type == nil {
							continue
						}
						if vp, vt := receiverTypeKey(s.Type, imports, sf.pkgPath); vt != "" {
							for _, id := range s.Names {
								globalVarType[sf.pkgPath+"."+id.Name] = [2]string{vp, vt}
							}
						}
					}
				}
			}
		}
	}

	for _, pf := range parsed {
		for _, decl := range pf.file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			callerSym := canonicalFuncSym(pf.pkgPath, fn, pf.imports)
			localTypes := make(map[string][2]string)
			localNames := make(map[string]bool)
			recordFieldList := func(fl *ast.FieldList) {
				if fl == nil {
					return
				}
				for _, field := range fl.List {
					tp, tn := receiverTypeKey(field.Type, pf.imports, pf.pkgPath)
					for _, id := range field.Names {
						localNames[id.Name] = true
						if tn != "" {
							localTypes[id.Name] = [2]string{tp, tn}
						}
					}
				}
			}
			recordFieldList(fn.Recv)
			recordFieldList(fn.Type.Params)
			recordFieldList(fn.Type.Results)

			var resolveExprType func(ast.Expr) (string, string)
			resolveExprType = func(e ast.Expr) (string, string) {
				switch x := e.(type) {
				case *ast.ParenExpr:
					return resolveExprType(x.X)
				case *ast.UnaryExpr:
					return resolveExprType(x.X)
				case *ast.StarExpr:
					return resolveExprType(x.X)
				case *ast.Ident:
					if t, ok := localTypes[x.Name]; ok {
						return t[0], t[1]
					}
					if t, ok := globalVarType[pf.pkgPath+"."+x.Name]; ok {
						return t[0], t[1]
					}
				case *ast.CompositeLit:
					if x.Type != nil {
						return receiverTypeKey(x.Type, pf.imports, pf.pkgPath)
					}
				case *ast.SelectorExpr:
					if bp, bt := resolveExprType(x.X); bt != "" {
						if t, ok := structFieldType[bp+"."+bt+"."+x.Sel.Name]; ok {
							return t[0], t[1]
						}
					}
				case *ast.CallExpr:
					if len(x.Args) == 1 {
						tp, tn := receiverTypeKey(x.Fun, pf.imports, pf.pkgPath)
						if tn != "" && (tp != pf.pkgPath || !pkgFuncs[pf.pkgPath][tn]) {
							return tp, tn
						}
					}
					switch fun := x.Fun.(type) {
					case *ast.Ident:
						if t, ok := funcRetType[pf.pkgPath+"."+fun.Name]; ok {
							return t[0], t[1]
						}
					case *ast.SelectorExpr:
						if id, ok := fun.X.(*ast.Ident); ok {
							if ip, found := pf.imports[id.Name]; found {
								if t, ok := funcRetType[ip+"."+fun.Sel.Name]; ok {
									return t[0], t[1]
								}
							}
						}
						if bp, bt := resolveExprType(fun.X); bt != "" {
							if t, ok := funcRetType[fmt.Sprintf("%s.(%s).%s", bp, bt, fun.Sel.Name)]; ok {
								return t[0], t[1]
							}
						}
					}
				}
				return "", ""
			}

			ast.Inspect(fn.Body, func(n ast.Node) bool {
				switch x := n.(type) {
				case *ast.AssignStmt:
					if x.Tok == token.DEFINE && len(x.Lhs) == len(x.Rhs) {
						for i := range x.Lhs {
							id, ok := x.Lhs[i].(*ast.Ident)
							if !ok || id.Name == "_" {
								continue
							}
							localNames[id.Name] = true
							if tp, tn := resolveExprType(x.Rhs[i]); tn != "" {
								localTypes[id.Name] = [2]string{tp, tn}
							}
						}
					}
				case *ast.ValueSpec:
					tp, tn := "", ""
					if x.Type != nil {
						tp, tn = receiverTypeKey(x.Type, pf.imports, pf.pkgPath)
					}
					for i, id := range x.Names {
						if id.Name == "_" {
							continue
						}
						localNames[id.Name] = true
						if tn != "" {
							localTypes[id.Name] = [2]string{tp, tn}
						} else if i < len(x.Values) {
							if vp, vn := resolveExprType(x.Values[i]); vn != "" {
								localTypes[id.Name] = [2]string{vp, vn}
							}
						}
					}
				case *ast.CallExpr:
					switch fun := x.Fun.(type) {
					case *ast.Ident:
						if fun.Name == "panic" && !localNames["panic"] && !pkgFuncs[pf.pkgPath]["panic"] {
							g.addEdge(callerSym, builtinPanicSink)
							return true
						}
						cand := pf.pkgPath + "." + fun.Name
						if !localNames[fun.Name] && (pkgFuncs[pf.pkgPath][fun.Name] || unwindSinks[cand]) {
							g.addEdge(callerSym, cand)
						}
					case *ast.SelectorExpr:
						if id, ok := fun.X.(*ast.Ident); ok && !localNames[id.Name] {
							if ip, found := pf.imports[id.Name]; found {
								g.addEdge(callerSym, ip+"."+fun.Sel.Name)
								return true
							}
						}
						if rp, rt := resolveExprType(fun.X); rt != "" {
							msym := fmt.Sprintf("%s.(%s).%s", rp, rt, fun.Sel.Name)
							if g.declared[msym] {
								g.addEdge(callerSym, msym)
								return true
							}
						}
						for _, cand := range g.methodsByNm[pf.pkgPath+":"+fun.Sel.Name] {
							g.addEdge(callerSym, cand)
						}
						for _, ip := range pf.imports {
							for _, cand := range g.methodsByNm[ip+":"+fun.Sel.Name] {
								g.addEdge(callerSym, cand)
							}
						}
					}
				}
				return true
			})
		}
	}
	return g, nil
}

func loadGOROOTPkgSources(t *testing.T, goroot, pkgPath string, spec *target.Spec, goMinor int) []auditSourceFile {
	t.Helper()
	if goroot == "" {
		return nil
	}
	dir := filepath.Join(goroot, "src", filepath.FromSlash(pkgPath))
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var out []auditSourceFile
	for _, ent := range entries {
		name := ent.Name()
		if ent.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		if !matchFileGOOSGOARCH(name, spec.GOOS, spec.GOARCH) {
			continue
		}
		full := filepath.Join(dir, name)
		data, err := os.ReadFile(full)
		if err != nil {
			t.Fatalf("read %s: %v", full, err)
		}
		if !matchGoBuildConstraint(data, spec.GOOS, spec.GOARCH, goMinor) {
			continue
		}
		out = append(out, auditSourceFile{pkgPath: pkgPath, name: full, src: data})
	}
	return out
}

func matchFileGOOSGOARCH(filename, goos, goarch string) bool {
	parts := strings.Split(strings.TrimSuffix(filename, ".go"), "_")
	if len(parts) < 2 {
		return true
	}
	knownOS := map[string]bool{
		"aix": true, "android": true, "darwin": true, "dragonfly": true, "freebsd": true,
		"hurd": true, "illumos": true, "ios": true, "js": true, "linux": true, "netbsd": true,
		"openbsd": true, "plan9": true, "solaris": true, "wasip1": true, "windows": true,
	}
	knownArch := map[string]bool{
		"386": true, "amd64": true, "arm": true, "arm64": true, "loong64": true,
		"mips": true, "mips64": true, "mips64le": true, "mipsle": true, "ppc64": true,
		"ppc64le": true, "riscv64": true, "s390x": true, "wasm": true,
	}
	last := parts[len(parts)-1]
	if knownArch[last] {
		if last != goarch {
			return false
		}
		if len(parts) >= 3 && knownOS[parts[len(parts)-2]] && parts[len(parts)-2] != goos {
			return false
		}
		return true
	}
	return !knownOS[last] || last == goos
}

func matchGoBuildConstraint(src []byte, goos, goarch string, goMinor int) bool {
	for _, line := range strings.Split(string(src), "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "package ") {
			break
		}
		if strings.HasPrefix(trimmed, "//go:build ") {
			expr, err := constraint.Parse(trimmed)
			if err != nil {
				return true
			}
			return expr.Eval(func(tag string) bool {
				if tag == goos || tag == goarch || tag == "gc" || (tag == "unix" && (goos == "linux" || goos == "darwin")) {
					return true
				}
				if strings.HasPrefix(tag, "go1.") {
					n, err := strconv.Atoi(strings.TrimPrefix(tag, "go1."))
					return err == nil && n <= goMinor
				}
				return false
			})
		}
	}
	return true
}

// collectDirectLowerNoUnwindRuntimeCalls scans production Go sources in
// internal/lower for direct `AddValue(..., lir.OpCall, ..., "runtime.X")`
// calls immediately tagged with `AddFlags(lir.FlagNoUnwind)` so hardcoded
// emitter call sites cannot drift out of sync with the formal audit.
func collectDirectLowerNoUnwindRuntimeCalls(t *testing.T) []string {
	t.Helper()
	lowerDir := filepath.Join("..", "lower")
	entries, err := os.ReadDir(lowerDir)
	if err != nil {
		t.Fatalf("read internal/lower: %v", err)
	}
	fset := token.NewFileSet()
	found := make(map[string]bool)
	for _, ent := range entries {
		name := ent.Name()
		if ent.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, filepath.Join(lowerDir, name), nil, 0)
		if err != nil {
			t.Fatalf("parse internal/lower/%s: %v", name, err)
		}
		for _, decl := range f.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			varSyms := make(map[string]string)
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				switch x := n.(type) {
				case *ast.AssignStmt:
					if len(x.Lhs) == 1 && len(x.Rhs) == 1 {
						if id, ok := x.Lhs[0].(*ast.Ident); ok {
							if sym := extractOpCallRuntimeSym(x.Rhs[0]); sym != "" {
								varSyms[id.Name] = sym
							}
						}
					}
				case *ast.CallExpr:
					sel, ok := x.Fun.(*ast.SelectorExpr)
					if !ok || sel.Sel.Name != "AddFlags" || len(x.Args) == 0 || !exprMentionsFlagNoUnwind(x.Args[0]) {
						return true
					}
					if valCall, ok := sel.X.(*ast.CallExpr); ok && len(valCall.Args) == 1 {
						if id, ok := valCall.Args[0].(*ast.Ident); ok {
							if sym := varSyms[id.Name]; sym != "" {
								found[sym] = true
							}
						}
					}
				}
				return true
			})
		}
	}
	syms := make([]string, 0, len(found))
	for s := range found {
		syms = append(syms, s)
	}
	slices.Sort(syms)
	return syms
}

func extractOpCallRuntimeSym(expr ast.Expr) string {
	call, ok := expr.(*ast.CallExpr)
	if !ok || len(call.Args) < 5 {
		return ""
	}
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != "AddValue" {
		return ""
	}
	opSel, ok := call.Args[1].(*ast.SelectorExpr)
	if !ok || opSel.Sel.Name != "OpCall" {
		return ""
	}
	lit, ok := call.Args[4].(*ast.BasicLit)
	if !ok || lit.Kind != token.STRING {
		return ""
	}
	sym, err := strconv.Unquote(lit.Value)
	if err != nil {
		return ""
	}
	if strings.HasPrefix(sym, "runtime.") || strings.HasPrefix(sym, "__llgo_") {
		return sym
	}
	return ""
}

func exprMentionsFlagNoUnwind(expr ast.Expr) bool {
	hit := false
	ast.Inspect(expr, func(n ast.Node) bool {
		if sel, ok := n.(*ast.SelectorExpr); ok && sel.Sel.Name == "FlagNoUnwind" {
			hit = true
			return false
		}
		return true
	})
	return hit
}
