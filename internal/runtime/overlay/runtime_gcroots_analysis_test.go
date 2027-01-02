package overlay_test

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"slices"
	"strings"
)

// unmanagedRuntimeStructNames identifies runtime structs whose instances live
// in unmanaged BSS/OS-mmap memory or are explicitly scanned by gcScanAllRoots()
// / gcScanSchedRoots() / gcScanSelectRoots(). Any RuntimeGCRootCompiler global
// must never directly reference one of these structs.
var unmanagedRuntimeStructNames = map[string]bool{
	"g":               true,
	"mState":          true,
	"pState":          true,
	"pollDesc":        true,
	"darwinKeventT":   true,
	"selectWaitState": true,
}

type rtGlobalDecl struct {
	name     string
	sym      string
	file     string
	line     int
	typeExpr ast.Expr
	isTLS    bool
	isGLS    bool
}

type rtGCScanFunc struct {
	name              string
	file              string
	decl              *ast.FuncDecl
	params            []string
	noRace            bool
	writesNonGoCState bool
	directCalls       map[string]bool
	hookInvokes       map[string]bool
	hookSets          map[string][]string
}

type gcRootsASTProgram struct {
	fset         *token.FileSet
	files        map[string]*ast.File
	typeDefs     map[string][]ast.Expr
	varsByName   map[string][]*rtGlobalDecl
	varsBySym    map[string][]*rtGlobalDecl
	symToVarName map[string]string
	funcs        map[string]*rtGCScanFunc
	hookImpls    map[string]map[string]bool

	// Lazy fixed-point caches computed on first shade-flow verification.
	flowReady     bool
	flowErr       error
	retFromParam  map[string]uint64
	retFromGlobal map[string]map[string]bool
	shadeParams   map[string]uint64
}

func isRuntimeAtomicWriteHelper(name string) bool {
	if strings.HasPrefix(name, "rtAtomic") {
		return !strings.HasPrefix(name, "rtAtomicLoad") && name != "rtAtomicFence" && name != "rtAtomicByteWord"
	}
	switch name {
	case "atomicStorePointer", "atomicSwapPointer", "atomicCompareAndSwapPointer",
		"internalAtomicStorePointer", "internalAtomicCasPointer",
		"rtStorePC", "rtSetOptionalHook":
		return true
	}
	return false
}

func isNonGoCStateIdent(name string) bool {
	switch name {
	case "mCStateIdle", "mCStateInC", "mCStateDetachedSTW", "mCStateDetachedSysmon", "mCStateDetachedBoth":
		return true
	}
	return false
}

func isNonQuiescentRootName(name string) bool {
	switch {
	case strings.HasPrefix(name, "rtSysmon"),
		strings.HasPrefix(name, "rtLockedPark"),
		strings.HasPrefix(name, "rtWorkerPark"),
		strings.HasPrefix(name, "rtEnterSyscall"),
		strings.HasPrefix(name, "rtExitSyscall"),
		strings.HasPrefix(name, "rtWaitForIdleP"):
		return true
	}
	switch name {
	case "entersyscall", "entersyscallblock", "exitsyscall", "exitsyscallSlow",
		"rtExitIdleM", "rtPublishIdleAfterSTWSave",
		"rtAttachForeignM", "cgocallbackEnter", "cgocallbackExit", "cgocallbackUnwind",
		"rtSigHandler", "rtProfSigHandler", "rtProfRecordSample",
		"rtDarwinFaultSigHandler", "rtDarwinIllSigHandler",
		"rtLinuxFaultSigHandler", "rtLinuxIllSigHandler",
		"rtWinVEHHandler", "winProfThreadEntry",
		"gcAfterForkInChild", "gcAfterCOWForkInChild":
		return true
	}
	return false
}

func parseLinknameTarget(cg *ast.CommentGroup, localName string) string {
	if cg == nil {
		return ""
	}
	for _, c := range cg.List {
		txt := strings.TrimSpace(strings.TrimPrefix(c.Text, "//"))
		if !strings.HasPrefix(txt, "go:linkname ") {
			continue
		}
		fields := strings.Fields(txt)
		if len(fields) >= 3 && fields[1] == localName {
			return fields[2]
		}
	}
	return ""
}

func commentGroupContains(cg *ast.CommentGroup, key string) bool {
	if cg == nil {
		return false
	}
	for _, c := range cg.List {
		if strings.Contains(c.Text, key) {
			return true
		}
	}
	return false
}

func extractAddrIdent(e ast.Expr) string {
	switch x := e.(type) {
	case *ast.ParenExpr:
		return extractAddrIdent(x.X)
	case *ast.UnaryExpr:
		if x.Op == token.AND {
			if id, ok := x.X.(*ast.Ident); ok {
				return id.Name
			}
		}
	case *ast.CallExpr:
		if len(x.Args) == 1 && isPointerConversionCall(x) {
			return extractAddrIdent(x.Args[0])
		}
	}
	return ""
}

func extractHookImplFunc(arg ast.Expr, localFnInits map[string]string) string {
	switch x := arg.(type) {
	case *ast.ParenExpr:
		return extractHookImplFunc(x.X, localFnInits)
	case *ast.Ident:
		if fn, ok := localFnInits[x.Name]; ok {
			return fn
		}
		return x.Name
	case *ast.StarExpr:
		return extractHookImplFunc(x.X, localFnInits)
	case *ast.UnaryExpr:
		if x.Op == token.AND {
			return extractHookImplFunc(x.X, localFnInits)
		}
	case *ast.CallExpr:
		if fn := callFuncIdent(x.Fun); strings.HasPrefix(fn, "rtFuncVal") && len(x.Args) == 1 {
			if id, ok := x.Args[0].(*ast.Ident); ok {
				return id.Name
			}
		}
		if len(x.Args) == 1 && isPointerConversionCall(x) {
			return extractHookImplFunc(x.Args[0], localFnInits)
		}
	}
	return ""
}

func parseGCRootsASTProgram(sources map[string]string) (*gcRootsASTProgram, error) {
	prog := &gcRootsASTProgram{
		fset:         token.NewFileSet(),
		files:        make(map[string]*ast.File, len(sources)),
		typeDefs:     make(map[string][]ast.Expr),
		varsByName:   make(map[string][]*rtGlobalDecl),
		varsBySym:    make(map[string][]*rtGlobalDecl),
		symToVarName: make(map[string]string),
		funcs:        make(map[string]*rtGCScanFunc),
		hookImpls:    make(map[string]map[string]bool),
	}
	names := make([]string, 0, len(sources))
	for name := range sources {
		names = append(names, name)
	}
	slices.Sort(names)

	for _, name := range names {
		f, err := parser.ParseFile(prog.fset, name, sources[name], parser.ParseComments)
		if err != nil {
			return nil, fmt.Errorf("parse %s: %w", name, err)
		}
		prog.files[name] = f
		for _, decl := range f.Decls {
			switch d := decl.(type) {
			case *ast.GenDecl:
				declTLS := commentGroupContains(d.Doc, "llgointernal:tls")
				declGLS := commentGroupContains(d.Doc, "llgointernal:gls")
				for _, spec := range d.Specs {
					switch s := spec.(type) {
					case *ast.TypeSpec:
						prog.typeDefs[s.Name.Name] = append(prog.typeDefs[s.Name.Name], s.Type)
					case *ast.ValueSpec:
						if d.Tok != token.VAR {
							continue
						}
						specTLS := declTLS || commentGroupContains(s.Doc, "llgointernal:tls")
						specGLS := declGLS || commentGroupContains(s.Doc, "llgointernal:gls")
						for i, id := range s.Names {
							if id.Name == "_" {
								continue
							}
							te := s.Type
							if te == nil && i < len(s.Values) {
								te = s.Values[i]
							}
							sym := parseLinknameTarget(s.Doc, id.Name)
							if sym == "" {
								sym = parseLinknameTarget(d.Doc, id.Name)
							}
							if sym == "" {
								sym = "runtime." + id.Name
							}
							gd := &rtGlobalDecl{
								name:     id.Name,
								sym:      sym,
								file:     name,
								line:     prog.fset.Position(id.Pos()).Line,
								typeExpr: te,
								isTLS:    specTLS,
								isGLS:    specGLS,
							}
							prog.varsByName[id.Name] = append(prog.varsByName[id.Name], gd)
							prog.varsBySym[sym] = append(prog.varsBySym[sym], gd)
							prog.symToVarName[sym] = id.Name
						}
					}
				}
			case *ast.FuncDecl:
				if d.Name == nil || d.Name.Name == "_" || d.Body == nil {
					continue
				}
				fnName := d.Name.Name
				if d.Recv != nil && len(d.Recv.List) > 0 {
					fnName = recvTypeName(d.Recv.List[0].Type) + "." + d.Name.Name
				}
				var params []string
				if d.Type != nil && d.Type.Params != nil {
					for _, fld := range d.Type.Params.List {
						if len(fld.Names) == 0 {
							params = append(params, "")
							continue
						}
						for _, pid := range fld.Names {
							params = append(params, pid.Name)
						}
					}
				}
				fi := &rtGCScanFunc{
					name:        fnName,
					file:        name,
					decl:        d,
					params:      params,
					noRace:      commentGroupContains(d.Doc, "go:norace"),
					directCalls: make(map[string]bool),
					hookInvokes: make(map[string]bool),
					hookSets:    make(map[string][]string),
				}
				localFnInits := make(map[string]string)
				ast.Inspect(d.Body, func(n ast.Node) bool {
					switch x := n.(type) {
					case *ast.AssignStmt:
						for i := 0; i < len(x.Lhs) && i < len(x.Rhs); i++ {
							if lid, ok := x.Lhs[i].(*ast.Ident); ok {
								if rid, ok := x.Rhs[i].(*ast.Ident); ok {
									localFnInits[lid.Name] = rid.Name
								}
							}
							if sel, ok := x.Lhs[i].(*ast.SelectorExpr); ok && sel.Sel.Name == "cState" {
								if rid, ok := x.Rhs[i].(*ast.Ident); ok && isNonGoCStateIdent(rid.Name) {
									fi.writesNonGoCState = true
								}
							}
						}
					case *ast.CallExpr:
						callee := callFuncIdent(x.Fun)
						if callee != "" {
							fi.directCalls[callee] = true
						}
						if callee == "rtPublishIdleAfterSTWSave" {
							fi.writesNonGoCState = true
						}
						if isRuntimeAtomicWriteHelper(callee) && len(x.Args) >= 2 && exprHasSelector(x.Args[0], "cState") {
							for _, a := range x.Args[1:] {
								ast.Inspect(a, func(sub ast.Node) bool {
									if id, ok := sub.(*ast.Ident); ok && isNonGoCStateIdent(id.Name) {
										fi.writesNonGoCState = true
									}
									return true
								})
							}
						}
						if callee == "rtSetOptionalHook" && len(x.Args) >= 2 {
							hookVar := extractAddrIdent(x.Args[0])
							impl := extractHookImplFunc(x.Args[1], localFnInits)
							if hookVar != "" && impl != "" {
								fi.hookSets[hookVar] = append(fi.hookSets[hookVar], impl)
								if prog.hookImpls[hookVar] == nil {
									prog.hookImpls[hookVar] = make(map[string]bool)
								}
								prog.hookImpls[hookVar][impl] = true
							}
						}
						if strings.HasPrefix(callee, "rtInvokeOptional") && len(x.Args) >= 1 {
							if hookVar := extractAddrIdent(x.Args[0]); strings.HasPrefix(hookVar, "gcHook") {
								fi.hookInvokes[hookVar] = true
							}
						}
					}
					return true
				})
				prog.funcs[fnName] = fi
			}
		}
	}
	return prog, nil
}

func (p *gcRootsASTProgram) reachableFrom(rootName string) map[string]bool {
	vis := make(map[string]bool)
	if p.funcs[rootName] == nil {
		return vis
	}
	vis[rootName] = true
	queue := []string{rootName}
	for head := 0; head < len(queue); head++ {
		fn := p.funcs[queue[head]]
		if fn == nil {
			continue
		}
		for callee := range fn.directCalls {
			if p.funcs[callee] != nil && !vis[callee] {
				vis[callee] = true
				queue = append(queue, callee)
			}
		}
		for hookVar := range fn.hookInvokes {
			for impl := range p.hookImpls[hookVar] {
				if p.funcs[impl] != nil && !vis[impl] {
					vis[impl] = true
					queue = append(queue, impl)
				}
			}
		}
	}
	return vis
}

// nonHeapOrAliasedStructFields lists fields inside mixed/unmanaged runtime
// struct globals whose values are non-Go-heap or already covered by another
// scanned field on the same struct (never requiring an independent gcShade).
var nonHeapOrAliasedStructFields = map[string]bool{
	"rtAllP.runnext":   true, // borrowed *g owned by rtAllG
	"rtAllP.m":         true, // unmanaged *mState
	"rtSemaTable.tail": true, // tail of head->next list walked from rtSemaTable.head
	"rtVirtPool.fn":    true, // static BSS &rtVirtFuncs[i] (name shaded via rtVirtFuncs)
}

func (p *gcRootsASTProgram) structGoHeapPtrFields(varName string) []string {
	var unwrapStruct func(e ast.Expr, seen map[string]bool) *ast.StructType
	unwrapStruct = func(e ast.Expr, seen map[string]bool) *ast.StructType {
		switch x := e.(type) {
		case *ast.ParenExpr:
			return unwrapStruct(x.X, seen)
		case *ast.ArrayType:
			if x.Len != nil {
				return unwrapStruct(x.Elt, seen)
			}
		case *ast.StructType:
			return x
		case *ast.Ident:
			if unmanagedRuntimeStructNames[x.Name] || seen[x.Name] {
				return nil
			}
			seen[x.Name] = true
			for _, td := range p.typeDefs[x.Name] {
				if st := unwrapStruct(td, seen); st != nil {
					return st
				}
			}
		}
		return nil
	}
	isUnmanagedPtr := func(e ast.Expr) bool {
		for {
			switch x := e.(type) {
			case *ast.ParenExpr:
				e = x.X
			case *ast.StarExpr:
				e = x.X
			case *ast.ArrayType:
				e = x.Elt
			case *ast.Ident:
				return unmanagedRuntimeStructNames[x.Name]
			default:
				return false
			}
		}
	}
	var collect func(st *ast.StructType, prefix string, seen map[string]bool, out *[]string)
	collect = func(st *ast.StructType, prefix string, seen map[string]bool, out *[]string) {
		if st == nil || st.Fields == nil {
			return
		}
		for _, fld := range st.Fields.List {
			if isUnmanagedPtr(fld.Type) {
				continue
			}
			for _, id := range fld.Names {
				if id.Name == "_" {
					continue
				}
				fp := id.Name
				if prefix != "" {
					fp = prefix + "." + id.Name
				}
				if nonHeapOrAliasedStructFields[varName+"."+fp] {
					continue
				}
				if sub := unwrapStruct(fld.Type, mapsCloneBool(seen)); sub != nil {
					collect(sub, fp, mapsCloneBool(seen), out)
					continue
				}
				switch t := fld.Type.(type) {
				case *ast.StarExpr, *ast.FuncType, *ast.InterfaceType, *ast.MapType, *ast.ChanType:
					*out = append(*out, fp)
				case *ast.SelectorExpr:
					if xid, ok := t.X.(*ast.Ident); ok && xid.Name == "unsafe" && t.Sel.Name == "Pointer" {
						*out = append(*out, fp)
					}
				case *ast.ArrayType:
					if t.Len == nil {
						*out = append(*out, fp)
					}
				case *ast.Ident:
					if t.Name == "string" || t.Name == "any" || t.Name == "error" {
						*out = append(*out, fp)
					}
				}
			}
		}
	}

	var out []string
	for _, d := range p.varsByName[varName] {
		if st := unwrapStruct(d.typeExpr, map[string]bool{}); st != nil {
			collect(st, "", map[string]bool{}, &out)
			break
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

func mapsCloneBool(m map[string]bool) map[string]bool {
	cp := make(map[string]bool, len(m))
	for k, v := range m {
		cp[k] = v
	}
	return cp
}
