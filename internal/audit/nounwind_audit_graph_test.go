package audit_test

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

// hasDefinedBody reports whether start has a resolved Go function body directly
// or via //go:linkname edges, preventing vacuous passes on bodyless stubs when
// a build tag or linkname bridge failed to load the real implementation.
func (g *runtimeCallGraph) hasDefinedBody(start string) bool {
	if g.defined[start] {
		return true
	}
	visited := map[string]bool{start: true}
	queue := []string{start}
	for head := 0; head < len(queue); head++ {
		cur := queue[head]
		for next := range g.edges[cur] {
			if g.defined[next] {
				return true
			}
			if !visited[next] {
				visited[next] = true
				queue = append(queue, next)
			}
		}
	}
	return false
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
	g                   *runtimeCallGraph
	loadedPkgs          map[string]bool
	pkgFuncs            map[string]map[string]bool
	pkgTypes            map[string]map[string]bool
	pkgTypeKind         map[string]string
	pkgTypeUintWidth    map[string]int
	pkgVarIsFunc        map[string]bool
	pkgVarKind          map[string]string
	pkgVarUintWidth     map[string]int
	pkgArrayLen         map[string]int64
	pkgConsts           map[string]map[string]int64
	funcRetType         map[string][2]string
	funcRetKind         map[string]string
	funcRetArrayLen     map[string]int64
	globalVarType       map[string][2]string
	structFieldType     map[string][2]string
	structFieldKind     map[string]string
	structFieldArrayLen map[string]int64
	structFieldIsFunc   map[string]bool
	ifaceTypes          map[string]bool
	auditedLits         map[*ast.FuncLit]string
}

func buildRuntimeCallGraph(sources []auditSourceFile) (*runtimeCallGraph, error) {
	fset := token.NewFileSet()
	idx := &auditGraphIndex{
		g:                   newRuntimeCallGraph(),
		loadedPkgs:          make(map[string]bool),
		pkgFuncs:            make(map[string]map[string]bool),
		pkgTypes:            make(map[string]map[string]bool),
		pkgTypeKind:         make(map[string]string),
		pkgTypeUintWidth:    make(map[string]int),
		pkgVarIsFunc:        make(map[string]bool),
		pkgVarKind:          make(map[string]string),
		pkgVarUintWidth:     make(map[string]int),
		pkgArrayLen:         make(map[string]int64),
		pkgConsts:           make(map[string]map[string]int64),
		funcRetType:         make(map[string][2]string),
		funcRetKind:         make(map[string]string),
		funcRetArrayLen:     make(map[string]int64),
		globalVarType:       make(map[string][2]string),
		structFieldType:     make(map[string][2]string),
		structFieldKind:     make(map[string]string),
		structFieldArrayLen: make(map[string]int64),
		structFieldIsFunc:   make(map[string]bool),
		ifaceTypes:          make(map[string]bool),
		auditedLits:         make(map[*ast.FuncLit]string),
	}
	parsed := make([]parsedAuditFile, 0, len(sources))

	for _, sf := range sources {
		f, err := parser.ParseFile(fset, sf.name, sf.src, parser.ParseComments)
		if err != nil {
			return nil, fmt.Errorf("parse %s: %w", sf.name, err)
		}
		imports := fileImportAliases(f)
		linknames := parseLinknameDirectives(f, sf.pkgPath)
		parsed = append(parsed, parsedAuditFile{sf.pkgPath, sf.name, f, imports, linknames})
		idx.loadedPkgs[sf.pkgPath] = true
		if idx.pkgConsts[sf.pkgPath] == nil {
			idx.pkgConsts[sf.pkgPath] = make(map[string]int64)
		}
	}

	// Pass 1: resolve package constants (2 rounds handle cross-file and
	// cross-package constant expressions like `[abi.ZeroValSize]byte`).
	for round := 0; round < 2; round++ {
		for _, pf := range parsed {
			idx.indexFileConsts(pf.pkgPath, pf.file, pf.imports)
		}
	}

	// Pass 2: index functions, methods, types, struct fields, and globals.
	for _, pf := range parsed {
		idx.indexFileDecls(pf.pkgPath, pf.file, pf.imports, pf.linknames)
	}

	// Pass 3: audit function bodies.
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

func (idx *auditGraphIndex) indexFileConsts(pkgPath string, f *ast.File, imports map[string]string) {
	for _, decl := range f.Decls {
		gd, ok := decl.(*ast.GenDecl)
		if !ok || gd.Tok != token.CONST {
			continue
		}
		for _, spec := range gd.Specs {
			vs, ok := spec.(*ast.ValueSpec)
			if !ok {
				continue
			}
			for i, id := range vs.Names {
				if i < len(vs.Values) {
					if v, ok := idx.evalSimpleIntConst(vs.Values[i], idx.pkgConsts[pkgPath], imports); ok {
						idx.pkgConsts[pkgPath][id.Name] = v
					}
				}
			}
		}
	}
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
					} else if remote != sym {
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
				if n, ok := idx.evalArrayLen(rtExpr, idx.pkgConsts[pkgPath], imports); ok {
					idx.funcRetArrayLen[sym] = n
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
			if w := classifyUnsignedBitWidth(s.Type); w != 0 {
				idx.pkgTypeUintWidth[fullType] = w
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
				arrLen, hasArrLen := idx.evalArrayLen(fld.Type, idx.pkgConsts[pkgPath], imports)
				_, isFn := fld.Type.(*ast.FuncType)
				for _, id := range fld.Names {
					key := pkgPath + "." + s.Name.Name + "." + id.Name
					if ft != "" {
						idx.structFieldType[key] = [2]string{fp, ft}
					}
					if fk != "" {
						idx.structFieldKind[key] = fk
					}
					if hasArrLen {
						idx.structFieldArrayLen[key] = arrLen
					}
					if isFn {
						idx.structFieldIsFunc[key] = true
					}
				}
			}
		case *ast.ValueSpec:
			if d.Tok != token.VAR {
				continue
			}
			vp, vt, vk, isFn := "", "", "", false
			var uw int
			var arrLen int64
			var hasArrLen bool
			if s.Type != nil {
				vp, vt = receiverTypeKey(s.Type, imports, pkgPath)
				vk = classifyASTTypeKind(s.Type)
				uw = classifyUnsignedBitWidth(s.Type)
				arrLen, hasArrLen = idx.evalArrayLen(s.Type, idx.pkgConsts[pkgPath], imports)
				_, isFn = s.Type.(*ast.FuncType)
			}
			for i, id := range s.Names {
				key := pkgPath + "." + id.Name
				if vt != "" {
					idx.globalVarType[key] = [2]string{vp, vt}
				}
				if vk != "" {
					idx.pkgVarKind[key] = vk
				}
				if uw != 0 {
					idx.pkgVarUintWidth[key] = uw
				}
				if hasArrLen {
					idx.pkgArrayLen[key] = arrLen
				} else if i < len(s.Values) {
					if cl, ok := s.Values[i].(*ast.CompositeLit); ok && cl.Type != nil {
						if n, ok := idx.evalArrayLen(cl.Type, idx.pkgConsts[pkgPath], imports); ok {
							idx.pkgArrayLen[key] = n
							idx.pkgVarKind[key] = "array"
						}
					}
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
				if tag == goos || tag == goarch || tag == "gc" || tag == "goexperiment.swissmap" ||
					(tag == "unix" && (goos == "linux" || goos == "darwin")) {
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

// predeclaredNonPanicBuiltins excludes panic, make, append, close, delete, and
// clear (handled explicitly for their panic/map/slice semantics).
var predeclaredNonPanicBuiltins = map[string]bool{
	"cap": true, "complex": true, "copy": true,
	"imag": true, "len": true, "max": true, "min": true, "new": true,
	"print": true, "println": true, "real": true, "recover": true,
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
	case "runtime.gcCollectImpl", "runtime.gcCollectMultiM":
		return targetName == "gcPoolCleanup"
	case "runtime.rtInvokeOptionalHook",
		"runtime.rtInvokeOptionalHookWB",
		"runtime.rtInvokeOptionalBoolHook",
		"runtime.rtSyncProcPinSlow",
		"runtime.rtInvokeNetpollPollNonBlockHook",
		"runtime.rtInvokeNetpollPollDispatchHook",
		"runtime.rtInvokeTimersPollHook",
		"runtime.rtInvokeNextTimerDeadlineHook",
		"runtime.rtRunSchedLoop",
		"runtime.rtInvokeMutatorAssistHook",
		"runtime.rtInvokeDriveConcCycleHook",
		"runtime.rtInvokeChainCommitMultiMHook",
		"runtime.rtInvokeLockedMParkWaitFlagHook",
		"runtime.rtInvokeSelectReleaseExtraOSHook",
		"runtime.rtInvokeWaitForIdlePHook",
		"runtime.rtSynctestOnNewG",
		"runtime.rtSynctestOnExitG",
		"runtime.rtSynctestOnMakeChan",
		"runtime.rtSynctestCheckChan",
		"runtime.rtSynctestChanBlock",
		"runtime.rtSynctestSelectBlock",
		"runtime.rtSynctestWakeAndReady",
		"runtime.rtSynctestWakeOnly":
		return targetName == "fn"
	case "runtime.rtCallTimerFunc",
		"runtime.vdsoCallClockGettime",
		"runtime.vdsoCallGetrandom":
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

// isVerifiedNonPanicImportedCall matches exact, audited stdlib calls from
// unmodified GOROOT internal/runtime/maps that are guaranteed in-bounds by
// caller construction (e.g. byteorder.LEUint32 on (*[4]byte)(p)[:]).
func isVerifiedNonPanicImportedCall(callerSym, targetSym string) bool {
	switch callerSym {
	case "internal/runtime/maps.readUnaligned32":
		return targetSym == "internal/byteorder.LEUint32" || targetSym == "internal/byteorder.BEUint32"
	case "internal/runtime/maps.readUnaligned64":
		return targetSym == "internal/byteorder.LEUint64" || targetSym == "internal/byteorder.BEUint64"
	}
	return false
}

// parseLinknameDirectives handles both 2-argument (`//go:linkname local remote`,
// `//go:linknamestd local remote`) and 1-argument (`//go:linkname local`,
// linking to `<pkgPath>.<local>`) forms.
func parseLinknameDirectives(file *ast.File, pkgPath string) map[string]string {
	out := make(map[string]string)
	for _, cg := range file.Comments {
		for _, c := range cg.List {
			text := strings.TrimSpace(c.Text)
			if !strings.HasPrefix(text, "//go:linkname ") && !strings.HasPrefix(text, "//go:linknamestd ") {
				continue
			}
			fields := strings.Fields(text)
			switch {
			case len(fields) >= 3:
				out[fields[1]] = fields[2]
			case len(fields) == 2:
				out[fields[1]] = pkgPath + "." + fields[1]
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
