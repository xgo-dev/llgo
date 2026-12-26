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

type parsedAuditFile struct {
	pkgPath   string
	name      string
	file      *ast.File
	imports   map[string]string
	linknames map[string]string
}

type auditGraphIndex struct {
	g                 *runtimeCallGraph
	pkgFuncs          map[string]map[string]bool
	pkgTypes          map[string]map[string]bool
	pkgTypeKind       map[string]string
	pkgVarIsFunc      map[string]bool
	pkgVarKind        map[string]string
	pkgConsts         map[string]map[string]int64
	funcRetType       map[string][2]string
	funcRetKind       map[string]string
	globalVarType     map[string][2]string
	structFieldType   map[string][2]string
	structFieldKind   map[string]string
	structFieldIsFunc map[string]bool
	ifaceTypes        map[string]bool
}

func buildRuntimeCallGraph(sources []auditSourceFile) (*runtimeCallGraph, error) {
	fset := token.NewFileSet()
	idx := &auditGraphIndex{
		g:                 newRuntimeCallGraph(),
		pkgFuncs:          make(map[string]map[string]bool),
		pkgTypes:          make(map[string]map[string]bool),
		pkgTypeKind:       make(map[string]string),
		pkgVarIsFunc:      make(map[string]bool),
		pkgVarKind:        make(map[string]string),
		pkgConsts:         make(map[string]map[string]int64),
		funcRetType:       make(map[string][2]string),
		funcRetKind:       make(map[string]string),
		globalVarType:     make(map[string][2]string),
		structFieldType:   make(map[string][2]string),
		structFieldKind:   make(map[string]string),
		structFieldIsFunc: make(map[string]bool),
		ifaceTypes:        make(map[string]bool),
	}
	parsed := make([]parsedAuditFile, 0, len(sources))

	for _, sf := range sources {
		f, err := parser.ParseFile(fset, sf.name, sf.src, parser.ParseComments)
		if err != nil {
			return nil, fmt.Errorf("parse %s: %w", sf.name, err)
		}
		imports := fileImportAliases(f)
		linknames := parseLinknameDirectives(f)
		parsed = append(parsed, parsedAuditFile{sf.pkgPath, sf.name, f, imports, linknames})
		idx.indexFileDecls(sf.pkgPath, f, imports, linknames)
	}

	for _, pf := range parsed {
		for _, decl := range pf.file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			idx.auditFuncBody(pf, fn)
		}
	}
	return idx.g, nil
}

func (idx *auditGraphIndex) indexFileDecls(pkgPath string, f *ast.File, imports, linknames map[string]string) {
	if idx.pkgFuncs[pkgPath] == nil {
		idx.pkgFuncs[pkgPath] = make(map[string]bool)
	}
	if idx.pkgTypes[pkgPath] == nil {
		idx.pkgTypes[pkgPath] = make(map[string]bool)
	}
	if idx.pkgConsts[pkgPath] == nil {
		idx.pkgConsts[pkgPath] = make(map[string]int64)
	}
	for _, decl := range f.Decls {
		switch d := decl.(type) {
		case *ast.FuncDecl:
			sym := canonicalFuncSym(pkgPath, d, imports)
			idx.g.declared[sym] = true
			if d.Recv == nil {
				idx.pkgFuncs[pkgPath][d.Name.Name] = true
				if remote, ok := linknames[d.Name.Name]; ok && remote != "" {
					if d.Body != nil {
						idx.g.defined[sym], idx.g.defined[remote], idx.g.declared[remote] = true, true, true
						idx.g.addEdge(remote, sym)
					} else {
						idx.g.addEdge(sym, remote)
					}
				} else if d.Body != nil {
					idx.g.defined[sym] = true
				}
			} else {
				if d.Body != nil {
					idx.g.defined[sym] = true
				}
				mk := pkgPath + ":" + d.Name.Name
				if !slices.Contains(idx.g.methodsByNm[mk], sym) {
					idx.g.methodsByNm[mk] = append(idx.g.methodsByNm[mk], sym)
				}
			}
			if d.Type.Results != nil && len(d.Type.Results.List) > 0 {
				rtExpr := d.Type.Results.List[0].Type
				if rp, rt := receiverTypeKey(rtExpr, imports, pkgPath); rt != "" {
					idx.funcRetType[sym] = [2]string{rp, rt}
				}
				if k := classifyASTTypeKind(rtExpr); k != "" {
					idx.funcRetKind[sym] = k
				}
			}
		case *ast.GenDecl:
			idx.indexGenDecl(pkgPath, d, imports)
		}
	}
}

func (idx *auditGraphIndex) indexGenDecl(pkgPath string, d *ast.GenDecl, imports map[string]string) {
	for _, spec := range d.Specs {
		switch s := spec.(type) {
		case *ast.TypeSpec:
			idx.pkgTypes[pkgPath][s.Name.Name] = true
			fullType := pkgPath + "." + s.Name.Name
			if k := classifyASTTypeKind(s.Type); k != "" {
				idx.pkgTypeKind[fullType] = k
			}
			if _, isIface := s.Type.(*ast.InterfaceType); isIface {
				idx.ifaceTypes[fullType] = true
			}
			st, ok := s.Type.(*ast.StructType)
			if !ok || st.Fields == nil {
				continue
			}
			for _, fld := range st.Fields.List {
				fp, ft := receiverTypeKey(fld.Type, imports, pkgPath)
				fk := classifyASTTypeKind(fld.Type)
				_, isFn := fld.Type.(*ast.FuncType)
				for _, id := range fld.Names {
					key := pkgPath + "." + s.Name.Name + "." + id.Name
					if ft != "" {
						idx.structFieldType[key] = [2]string{fp, ft}
					}
					if fk != "" {
						idx.structFieldKind[key] = fk
					}
					if isFn {
						idx.structFieldIsFunc[key] = true
					}
				}
			}
		case *ast.ValueSpec:
			if d.Tok == token.CONST {
				for i, id := range s.Names {
					if i < len(s.Values) {
						if v, ok := evalSimpleIntConst(s.Values[i], idx.pkgConsts[pkgPath], imports); ok {
							idx.pkgConsts[pkgPath][id.Name] = v
						}
					}
				}
				continue
			}
			if d.Tok != token.VAR {
				continue
			}
			vp, vt, vk, isFn := "", "", "", false
			if s.Type != nil {
				vp, vt = receiverTypeKey(s.Type, imports, pkgPath)
				vk = classifyASTTypeKind(s.Type)
				_, isFn = s.Type.(*ast.FuncType)
			}
			for _, id := range s.Names {
				key := pkgPath + "." + id.Name
				if vt != "" {
					idx.globalVarType[key] = [2]string{vp, vt}
				}
				if vk != "" {
					idx.pkgVarKind[key] = vk
				}
				if isFn {
					idx.pkgVarIsFunc[key] = true
				}
			}
		}
	}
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

var predeclaredTypes = map[string]bool{
	"any": true, "bool": true, "byte": true, "comparable": true,
	"complex64": true, "complex128": true, "error": true,
	"float32": true, "float64": true,
	"int": true, "int8": true, "int16": true, "int32": true, "int64": true,
	"rune": true, "string": true,
	"uint": true, "uint8": true, "uint16": true, "uint32": true, "uint64": true, "uintptr": true,
}

var predeclaredNonPanicBuiltins = map[string]bool{
	"cap": true, "clear": true, "complex": true, "copy": true, "delete": true,
	"imag": true, "len": true, "max": true, "min": true, "new": true,
	"print": true, "println": true, "real": true, "recover": true,
}

// knownExtIntConsts records compile-time constants from external stdlib
// packages referenced by GOROOT internal/runtime/maps.
var knownExtIntConsts = map[string]int64{
	"internal/abi.MapGroupSlots":     8,
	"internal/abi.MapGroupSlotsBits": 3,
}

// isVerifiedNonPanicIndirectCall matches ONLY the narrow, individually audited
// runtime-internal indirect call sites whose callback set is closed and
// verified panic-free:
//   - runtime.gcCollectImpl -> gcPoolCleanup (sync.poolCleanup: swaps pool slices)
//   - runtime.rtCallTimerFunc -> f (time.sendTime / time.goFunc)
//   - internal/runtime/maps Iter lookups -> Hasher / Equal on keys already stored
//     in the map (already validated comparable/hashable on insert).
func isVerifiedNonPanicIndirectCall(callerSym, targetName string) bool {
	switch callerSym {
	case "runtime.gcCollectImpl":
		return targetName == "gcPoolCleanup"
	case "runtime.rtCallTimerFunc":
		return targetName == "f"
	case "internal/runtime/maps.(Iter).Next",
		"internal/runtime/maps.(Iter).grownKeyElem",
		"internal/runtime/maps.(Map).getWithKey",
		"internal/runtime/maps.(Map).getWithKeySmall",
		"internal/runtime/maps.(table).getWithKey":
		return targetName == "Hasher" || targetName == "Equal"
	}
	return false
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

func hasGoNoSplitDirective(fn *ast.FuncDecl) bool {
	if fn == nil || fn.Doc == nil {
		return false
	}
	for _, c := range fn.Doc.List {
		if strings.TrimSpace(c.Text) == "//go:nosplit" {
			return true
		}
	}
	return false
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

func classifyASTTypeKind(e ast.Expr) string {
	switch x := e.(type) {
	case *ast.ParenExpr:
		return classifyASTTypeKind(x.X)
	case *ast.Ident:
		switch x.Name {
		case "string":
			return "string"
		case "float32", "float64", "complex64", "complex128":
			return "float"
		case "uint", "uint8", "uint16", "uint32", "uint64", "uintptr", "byte":
			return "unsigned"
		case "int", "int8", "int16", "int32", "int64", "rune":
			return "signed"
		case "any", "error":
			return "iface"
		}
	case *ast.ArrayType:
		if x.Len == nil {
			if id, ok := x.Elt.(*ast.Ident); ok && (id.Name == "rune" || id.Name == "int32") {
				return "[]rune"
			}
			return "slice"
		}
		return "array"
	case *ast.MapType:
		return "map"
	case *ast.FuncType:
		return "func"
	case *ast.InterfaceType:
		return "iface"
	case *ast.StarExpr:
		if at, ok := x.X.(*ast.ArrayType); ok && at.Len != nil {
			return "array"
		}
		return "ptr"
	}
	return ""
}

func evalSimpleIntConst(e ast.Expr, consts map[string]int64, imports map[string]string) (int64, bool) {
	switch x := e.(type) {
	case *ast.ParenExpr:
		return evalSimpleIntConst(x.X, consts, imports)
	case *ast.BasicLit:
		if x.Kind == token.INT {
			v, err := strconv.ParseInt(x.Value, 0, 64)
			if err == nil {
				return v, true
			}
			uv, uerr := strconv.ParseUint(x.Value, 0, 64)
			if uerr == nil && uv <= 1<<63-1 {
				return int64(uv), true
			}
		}
	case *ast.Ident:
		if v, ok := consts[x.Name]; ok {
			return v, true
		}
	case *ast.SelectorExpr:
		if id, ok := x.X.(*ast.Ident); ok {
			if ip, found := imports[id.Name]; found {
				if v, ok := knownExtIntConsts[ip+"."+x.Sel.Name]; ok {
					return v, true
				}
			}
		}
	case *ast.CallExpr:
		if len(x.Args) == 1 {
			if id, ok := x.Fun.(*ast.Ident); ok && predeclaredTypes[id.Name] {
				return evalSimpleIntConst(x.Args[0], consts, imports)
			}
		}
	case *ast.UnaryExpr:
		v, ok := evalSimpleIntConst(x.X, consts, imports)
		if !ok {
			return 0, false
		}
		switch x.Op {
		case token.ADD:
			return v, true
		case token.SUB:
			return -v, true
		case token.XOR:
			return ^v, true
		}
	case *ast.BinaryExpr:
		lv, lok := evalSimpleIntConst(x.X, consts, imports)
		rv, rok := evalSimpleIntConst(x.Y, consts, imports)
		if !lok || !rok {
			return 0, false
		}
		switch x.Op {
		case token.ADD:
			return lv + rv, true
		case token.SUB:
			return lv - rv, true
		case token.MUL:
			return lv * rv, true
		case token.QUO:
			if rv != 0 {
				return lv / rv, true
			}
		case token.SHL:
			if rv >= 0 && rv < 63 {
				return lv << uint(rv), true
			}
		case token.SHR:
			if rv >= 0 && rv < 63 {
				return lv >> uint(rv), true
			}
		}
	}
	return 0, false
}

func isUnsafeSizeOrAlignCall(e ast.Expr, imports map[string]string) bool {
	call, ok := e.(*ast.CallExpr)
	if !ok {
		return false
	}
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok {
		return false
	}
	id, ok := sel.X.(*ast.Ident)
	if !ok {
		return false
	}
	return imports[id.Name] == "unsafe" && (sel.Sel.Name == "Sizeof" || sel.Sel.Name == "Alignof")
}

func isKnownNonZeroDivExpr(e ast.Expr, consts map[string]int64, nonZeroVars map[string]bool, imports map[string]string) bool {
	if v, ok := evalSimpleIntConst(e, consts, imports); ok && v != 0 {
		return true
	}
	switch x := e.(type) {
	case *ast.ParenExpr:
		return isKnownNonZeroDivExpr(x.X, consts, nonZeroVars, imports)
	case *ast.CallExpr:
		if isUnsafeSizeOrAlignCall(x, imports) {
			return true
		}
		if len(x.Args) == 1 {
			if id, ok := x.Fun.(*ast.Ident); ok && predeclaredTypes[id.Name] {
				return isKnownNonZeroDivExpr(x.Args[0], consts, nonZeroVars, imports)
			}
		}
	case *ast.Ident:
		return nonZeroVars[x.Name]
	case *ast.SelectorExpr:
		if x.Sel.Name == "elemSize" {
			return true
		}
	}
	return false
}

func recordNonZeroGuardsInCond(cond ast.Expr, out map[string]bool) {
	ast.Inspect(cond, func(n ast.Node) bool {
		be, ok := n.(*ast.BinaryExpr)
		if !ok {
			return true
		}
		switch be.Op {
		case token.EQL, token.NEQ, token.LEQ, token.LSS, token.GTR, token.GEQ:
			if id, ok := be.X.(*ast.Ident); ok {
				if lit, ok := be.Y.(*ast.BasicLit); ok && lit.Kind == token.INT && (lit.Value == "0" || lit.Value == "1") {
					out[id.Name] = true
				}
			}
			if id, ok := be.Y.(*ast.Ident); ok {
				if lit, ok := be.X.(*ast.BasicLit); ok && lit.Kind == token.INT && (lit.Value == "0" || lit.Value == "1") {
					out[id.Name] = true
				}
			}
		}
		return true
	})
}

func isGuaranteedCatchBoundaryDefer(stmt ast.Stmt) string {
	ds, ok := stmt.(*ast.DeferStmt)
	if !ok || ds.Call == nil {
		return ""
	}
	id, ok := ds.Call.Fun.(*ast.Ident)
	if !ok || len(ds.Call.Args) != 0 {
		return ""
	}
	if id.Name == "ehCatchGoexit" || id.Name == "ehCatchStepResume" {
		return "runtime." + id.Name
	}
	return ""
}
