package overlay_test

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lower"
	"github.com/xgo-dev/llgo/target"
)

// trackedRuntimeGlobalAllowlist enumerates the ONLY pointer-bearing runtime
// globals that are permitted to remain in runtime.$gcRoots despite having
// in-place atomic writes or referencing runtime.g. Every entry MUST own genuine
// Go-heap pointers AND be mutated strictly in mCStateGo (never in mCStateIdle,
// sysmon, or async signal handlers) or on single-threaded js/wasm.
var trackedRuntimeGlobalAllowlist = map[string]string{
	"itabCache":                 "Go-heap itab cache mutated under itabCacheLock strictly in mCStateGo",
	"jsEventG":                  "single-threaded js/wasm event-loop g (no multi-M / no TSan)",
	"reflectOffPtrs":            "Go-heap reflect offset table published with WB strictly in mCStateGo",
	"rtDynItabSnapPtr":          "Go-heap dynamic itab snapshot published with WB strictly in mCStateGo",
	"rtDynMethodPtrs":           "Go-heap dynamic method table published with WB strictly in mCStateGo",
	"rtDynMethodSetPtr":         "Go-heap dynamic method-set snapshot published with WB strictly in mCStateGo",
	"rtPCLNTablePtr":            "Go-heap pclntab table published once strictly in mCStateGo",
	"rtReflectSigCache":         "Go-heap reflect signature cache mutated under rtReflectSigCacheLock strictly in mCStateGo",
	"rtSemaTable":               "Go-heap semaphore waiter table with embedded rtMutex mutated strictly in mCStateGo",
	"rtTypelinkOffPtr":          "Go-heap typelink offset cache published strictly in mCStateGo",
	"rtTypelinkSortedPtr":       "Go-heap sorted typelink cache published strictly in mCStateGo",
	"rtWasmDynIfaceWrapSnapPtr": "Go-heap wasm dynamic-iface wrapper snapshot published strictly in mCStateGo",
	"rtWasmLayoutPtr":           "Go-heap wasm reflect layout cache published strictly in mCStateGo",
}

// unmanagedRuntimeStructNames identifies runtime structs whose instances live
// in unmanaged BSS/OS-mmap memory or are explicitly scanned by gcScanAllRoots()
// / gcScanSchedRoots() / gcScanSelectRoots(). Any package-level global whose
// type transitively references one of these structs must be excluded from
// runtime.$gcRoots (or explicitly allowlisted above).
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
	file     string
	line     int
	typeExpr ast.Expr
	isTLS    bool
	isGLS    bool
}

type gcRootsAuditResult struct {
	allVars        map[string][]*rtGlobalDecl
	trackedPtrVars map[string]bool
	atomicWritten  map[string][]string
	unmanagedTyped map[string][]string
	violations     []string
	allowlistHits  map[string]bool
	staleAllowlist []string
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

func isRuntimeGlobalTrackedByLower(name string) bool {
	pkg := goir.NewPackage("runtime", 8, 8)
	ptrT := pkg.AddBasicType(goir.TypeUnsafePtr)
	pkg.AddGlobal(goir.Global{Sym: "runtime." + name, TypeID: ptrT})
	pkg.Freeze()
	return lower.HasGlobalGCRoots(pkg)
}

func loadAllRuntimeOverlaySources(t *testing.T) map[string]string {
	t.Helper()
	dir := filepath.Join("_files", "runtime")
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read %s: %v", dir, err)
	}
	sources := make(map[string]string, len(entries))
	for _, ent := range entries {
		if ent.IsDir() || !strings.HasSuffix(ent.Name(), ".go") || strings.HasSuffix(ent.Name(), "_test.go") {
			continue
		}
		data, rerr := os.ReadFile(filepath.Join(dir, ent.Name()))
		if rerr != nil {
			t.Fatalf("read %s: %v", ent.Name(), rerr)
		}
		sources[ent.Name()] = string(data)
	}
	if len(sources) == 0 {
		t.Fatal("loaded 0 runtime overlay source files")
	}
	return sources
}

func auditRuntimeGCRootsAST(sources map[string]string, allowlist map[string]string) (*gcRootsAuditResult, error) {
	fset := token.NewFileSet()
	typeDefs := make(map[string][]ast.Expr)
	allVars := make(map[string][]*rtGlobalDecl)
	parsed := make(map[string]*ast.File, len(sources))

	names := make([]string, 0, len(sources))
	for name := range sources {
		names = append(names, name)
	}
	slices.Sort(names)

	hasDirective := func(cg *ast.CommentGroup, key string) bool {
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

	for _, name := range names {
		f, err := parser.ParseFile(fset, name, sources[name], parser.ParseComments)
		if err != nil {
			return nil, fmt.Errorf("parse %s: %w", name, err)
		}
		parsed[name] = f
		for _, decl := range f.Decls {
			gd, ok := decl.(*ast.GenDecl)
			if !ok {
				continue
			}
			declTLS := hasDirective(gd.Doc, "llgointernal:tls")
			declGLS := hasDirective(gd.Doc, "llgointernal:gls")
			for _, spec := range gd.Specs {
				switch s := spec.(type) {
				case *ast.TypeSpec:
					typeDefs[s.Name.Name] = append(typeDefs[s.Name.Name], s.Type)
				case *ast.ValueSpec:
					if gd.Tok != token.VAR {
						continue
					}
					specTLS := declTLS || hasDirective(s.Doc, "llgointernal:tls")
					specGLS := declGLS || hasDirective(s.Doc, "llgointernal:gls")
					for i, id := range s.Names {
						if id.Name == "_" {
							continue
						}
						te := s.Type
						if te == nil && i < len(s.Values) {
							te = s.Values[i]
						}
						allVars[id.Name] = append(allVars[id.Name], &rtGlobalDecl{
							name:     id.Name,
							file:     name,
							line:     fset.Position(id.Pos()).Line,
							typeExpr: te,
							isTLS:    specTLS,
							isGLS:    specGLS,
						})
					}
				}
			}
		}
	}

	// directUnmanagedTarget unwraps pointer/array indirections directly on an
	// expression (e.g. *g, **g, [N]*g, *mState, *pollDesc, *selectWaitState)
	// without dereferencing through unrelated Go-heap structs like *sudog or
	// *notifyWaiter that merely hold a *g field.
	var directUnmanagedTarget func(e ast.Expr) string
	directUnmanagedTarget = func(e ast.Expr) string {
		for {
			switch x := e.(type) {
			case *ast.ParenExpr:
				e = x.X
			case *ast.StarExpr:
				e = x.X
			case *ast.ArrayType:
				e = x.Elt
			case *ast.Ident:
				if unmanagedRuntimeStructNames[x.Name] {
					return x.Name
				}
				return ""
			default:
				return ""
			}
		}
	}

	var inspectType func(e ast.Expr, seen map[string]bool) (hasPtr bool, unmanaged []string)
	inspectType = func(e ast.Expr, seen map[string]bool) (bool, []string) {
		if e == nil {
			return false, nil
		}
		switch x := e.(type) {
		case *ast.StarExpr:
			if um := directUnmanagedTarget(x.X); um != "" {
				return true, []string{um}
			}
			return true, nil
		case *ast.SelectorExpr:
			if id, ok := x.X.(*ast.Ident); ok && id.Name == "unsafe" && x.Sel.Name == "Pointer" {
				return true, nil
			}
			return false, nil
		case *ast.FuncType, *ast.InterfaceType, *ast.MapType, *ast.ChanType:
			return true, nil
		case *ast.ArrayType:
			hp, um := inspectType(x.Elt, seen)
			if x.Len == nil {
				return true, um
			}
			return hp, um
		case *ast.StructType:
			if x.Fields == nil {
				return false, nil
			}
			var found bool
			var allUM []string
			for _, fld := range x.Fields.List {
				hp, um := inspectType(fld.Type, seen)
				if hp {
					found = true
				}
				allUM = append(allUM, um...)
			}
			return found, allUM
		case *ast.Ident:
			var um []string
			if unmanagedRuntimeStructNames[x.Name] {
				um = append(um, x.Name)
			}
			switch x.Name {
			case "string", "any", "error":
				return true, um
			case "bool", "byte", "rune", "int", "int8", "int16", "int32", "int64",
				"uint", "uint8", "uint16", "uint32", "uint64", "uintptr",
				"float32", "float64", "complex64", "complex128":
				return false, um
			}
			if seen[x.Name] {
				return false, um
			}
			seen[x.Name] = true
			var found bool
			for _, td := range typeDefs[x.Name] {
				hp, subUM := inspectType(td, seen)
				if hp {
					found = true
				}
				um = append(um, subUM...)
			}
			return found, um
		case *ast.BasicLit:
			return x.Kind == token.STRING, nil
		case *ast.CompositeLit:
			return inspectType(x.Type, seen)
		case *ast.UnaryExpr:
			if x.Op == token.AND {
				if um := directUnmanagedTarget(x.X); um != "" {
					return true, []string{um}
				}
				return true, nil
			}
		case *ast.CallExpr:
			if id, ok := x.Fun.(*ast.Ident); ok {
				if id.Name == "string" {
					return true, nil
				}
				return inspectType(id, seen)
			}
		}
		return false, nil
	}

	// storageRootGlobal resolves an addressable lvalue (g, g.field, g[i], or
	// alias.field / alias[i] where alias holds an address inside a global's BSS
	// storage) to the set of backing runtime globals. Plain value loads of a
	// pointer global (e.g. w := rtSigIdleHead; &w.flag) do NOT enter addrAliases
	// because they point to heap objects rather than the global's own BSS bytes.
	var storageRootGlobals func(e ast.Expr, addrAliases map[string]map[string]bool) map[string]bool
	storageRootGlobals = func(e ast.Expr, addrAliases map[string]map[string]bool) map[string]bool {
		switch x := e.(type) {
		case *ast.ParenExpr:
			return storageRootGlobals(x.X, addrAliases)
		case *ast.SelectorExpr:
			return storageRootGlobals(x.X, addrAliases)
		case *ast.IndexExpr:
			return storageRootGlobals(x.X, addrAliases)
		case *ast.Ident:
			if al, ok := addrAliases[x.Name]; ok {
				return al
			}
			if _, ok := allVars[x.Name]; ok {
				return map[string]bool{x.Name: true}
			}
		}
		return nil
	}

	// addrExprGlobals resolves an address-valued expression (&g, &g[i].f,
	// unsafe.Pointer(&g), unsafe.Add(p, off), (*T)(p), or a local alias holding
	// such an address) to the backing global(s) whose own BSS storage is
	// addressed.
	var addrExprGlobals func(e ast.Expr, addrAliases map[string]map[string]bool) map[string]bool
	addrExprGlobals = func(e ast.Expr, addrAliases map[string]map[string]bool) map[string]bool {
		switch x := e.(type) {
		case *ast.ParenExpr:
			return addrExprGlobals(x.X, addrAliases)
		case *ast.UnaryExpr:
			if x.Op == token.AND {
				return storageRootGlobals(x.X, addrAliases)
			}
		case *ast.CallExpr:
			if len(x.Args) == 1 && isPointerConversionCall(x) {
				return addrExprGlobals(x.Args[0], addrAliases)
			}
			if sel, ok := x.Fun.(*ast.SelectorExpr); ok && len(x.Args) >= 1 {
				if id, ok := sel.X.(*ast.Ident); ok && id.Name == "unsafe" && sel.Sel.Name == "Add" {
					return addrExprGlobals(x.Args[0], addrAliases)
				}
			}
		case *ast.Ident:
			if al, ok := addrAliases[x.Name]; ok {
				return al
			}
		}
		return nil
	}

	atomicWrites := make(map[string]map[string]bool)
	recordWrite := func(gname, op string) {
		if atomicWrites[gname] == nil {
			atomicWrites[gname] = make(map[string]bool)
		}
		atomicWrites[gname][op] = true
	}

	for _, name := range names {
		for _, decl := range parsed[name].Decls {
			fd, ok := decl.(*ast.FuncDecl)
			if !ok || fd.Body == nil {
				continue
			}
			addrAliases := make(map[string]map[string]bool)
			for range 3 {
				ast.Inspect(fd.Body, func(n ast.Node) bool {
					as, ok := n.(*ast.AssignStmt)
					if !ok {
						return true
					}
					for i := 0; i < len(as.Lhs) && i < len(as.Rhs); i++ {
						id, ok := as.Lhs[i].(*ast.Ident)
						if !ok || id.Name == "_" {
							continue
						}
						gs := addrExprGlobals(as.Rhs[i], addrAliases)
						if len(gs) > 0 {
							if addrAliases[id.Name] == nil {
								addrAliases[id.Name] = make(map[string]bool)
							}
							for g := range gs {
								addrAliases[id.Name][g] = true
							}
						}
					}
					return true
				})
			}
			ast.Inspect(fd.Body, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				if sel, ok := call.Fun.(*ast.SelectorExpr); ok {
					switch sel.Sel.Name {
					case "lock", "lockWithM", "unlock", "unlockWithM":
						for g := range storageRootGlobals(sel.X, addrAliases) {
							recordWrite(g, "rtMutex."+sel.Sel.Name)
						}
					}
					return true
				}
				if len(call.Args) == 0 {
					return true
				}
				fnName := callFuncIdent(call.Fun)
				if !isRuntimeAtomicWriteHelper(fnName) {
					return true
				}
				for g := range addrExprGlobals(call.Args[0], addrAliases) {
					recordWrite(g, fnName)
				}
				return true
			})
		}
	}

	res := &gcRootsAuditResult{
		allVars:        allVars,
		trackedPtrVars: make(map[string]bool),
		atomicWritten:  make(map[string][]string),
		unmanagedTyped: make(map[string][]string),
		allowlistHits:  make(map[string]bool),
	}

	varNames := make([]string, 0, len(allVars))
	for name := range allVars {
		varNames = append(varNames, name)
	}
	sort.Strings(varNames)

	for _, name := range varNames {
		decls := allVars[name]
		var anyPtr, anyTLSOrGLS bool
		umSet := make(map[string]bool)
		for _, d := range decls {
			if d.isTLS || d.isGLS {
				anyTLSOrGLS = true
			}
			hp, um := inspectType(d.typeExpr, make(map[string]bool))
			if hp {
				anyPtr = true
			}
			for _, u := range um {
				umSet[u] = true
			}
		}
		if !anyPtr || anyTLSOrGLS {
			continue
		}
		tracked := isRuntimeGlobalTrackedByLower(name)
		if tracked {
			res.trackedPtrVars[name] = true
		}

		var wops []string
		for op := range atomicWrites[name] {
			wops = append(wops, op)
		}
		sort.Strings(wops)
		if len(wops) > 0 {
			res.atomicWritten[name] = wops
		}

		var ums []string
		for u := range umSet {
			ums = append(ums, u)
		}
		sort.Strings(ums)
		if len(ums) > 0 {
			res.unmanagedTyped[name] = ums
		}

		if !tracked || (len(wops) == 0 && len(ums) == 0) {
			continue
		}
		if _, allowed := allowlist[name]; allowed {
			res.allowlistHits[name] = true
			continue
		}
		var reasons []string
		if len(wops) > 0 {
			reasons = append(reasons, fmt.Sprintf("in-place atomic writes %v", wops))
		}
		if len(ums) > 0 {
			reasons = append(reasons, fmt.Sprintf("unmanaged runtime type(s) %v", ums))
		}
		res.violations = append(res.violations, fmt.Sprintf(
			"runtime.%s (%s:%d) is tracked in runtime.$gcRoots despite %s; exclude it in internal/lower/gc_roots.go (if unmanaged/explicitly scanned) or document & allowlist it if Go-heap-owning and mutated strictly in mCStateGo",
			name, decls[0].file, decls[0].line, strings.Join(reasons, " + "),
		))
	}

	for name := range allowlist {
		if !res.allowlistHits[name] {
			res.staleAllowlist = append(res.staleAllowlist, name)
		}
	}
	sort.Strings(res.staleAllowlist)
	return res, nil
}

// TestRuntimeGCRootsAtomicAndUnmanagedAudit is a compile-time/AST ratchet that
// prevents non-atomic STW runtime.$gcRoots scanning from ever racing against
// atomically-written or unmanaged runtime globals across all targets.
func TestRuntimeGCRootsAtomicAndUnmanagedAudit(t *testing.T) {
	sources := loadAllRuntimeOverlaySources(t)
	res, err := auditRuntimeGCRootsAST(sources, trackedRuntimeGlobalAllowlist)
	if err != nil {
		t.Fatalf("auditRuntimeGCRootsAST: %v", err)
	}
	for _, v := range res.violations {
		t.Errorf("runtime.$gcRoots ratchet violation: %s", v)
	}
	for _, stale := range res.staleAllowlist {
		t.Errorf("stale trackedRuntimeGlobalAllowlist entry %q (not a tracked pointer global with atomic writes or unmanaged runtime type)", stale)
	}
	if len(res.violations) == 0 && len(res.staleAllowlist) == 0 {
		t.Logf("runtime.$gcRoots AST ratchet PASSED: %d overlay files, %d tracked pointer globals, %d allowlisted mCStateGo caches, 0 violations",
			len(sources), len(res.trackedPtrVars), len(res.allowlistHits))
	}

	// Negative mutants: prove new unexcluded atomic pointer globals, aliased
	// atomic struct/array globals, and unmanaged *g/*mState/*pState globals fail.
	mutants := []struct {
		name      string
		src       string
		wantMatch string
	}{
		{
			name: "Mutant_NewAtomicPointerGlobal",
			src: `package runtime
import "unsafe"
var rtNewAtomicParkG unsafe.Pointer
func bad(gp unsafe.Pointer) { rtAtomicStorePtr(&rtNewAtomicParkG, gp) }
`,
			wantMatch: "runtime.rtNewAtomicParkG",
		},
		{
			name: "Mutant_NewAliasedAtomicArrayGlobal",
			src: `package runtime
import "unsafe"
type fakeSlot struct { ptr unsafe.Pointer }
var rtNewAtomicSlots [8]fakeSlot
func bad(i int, p unsafe.Pointer) { s := &rtNewAtomicSlots[i]; rtAtomicCasPtr(&s.ptr, nil, p) }
`,
			wantMatch: "runtime.rtNewAtomicSlots",
		},
		{
			name: "Mutant_NewUnmanagedGPointerGlobal",
			src: `package runtime
type g struct { next *g }
var rtNewSideG *g
`,
			wantMatch: "runtime.rtNewSideG",
		},
		{
			name: "Mutant_NewUnmanagedMStateGlobal",
			src: `package runtime
type mState struct { id int32; next *mState }
var rtNewSideM *mState
`,
			wantMatch: "runtime.rtNewSideM",
		},
		{
			name: "Mutant_NewEmbeddedMutexPointerGlobal",
			src: `package runtime
import "unsafe"
type rtMutex struct { state uint32 }
func (m *rtMutex) lock() {}
type fakeBucket struct { mu rtMutex; head unsafe.Pointer }
var rtNewLockedTable [4]fakeBucket
func bad(i int) { b := &rtNewLockedTable[i]; b.mu.lock() }
`,
			wantMatch: "runtime.rtNewLockedTable",
		},
	}
	for _, tc := range mutants {
		t.Run(tc.name, func(t *testing.T) {
			mres, merr := auditRuntimeGCRootsAST(map[string]string{"mutant.go": tc.src}, nil)
			if merr != nil {
				t.Fatalf("parse mutant: %v", merr)
			}
			for _, v := range mres.violations {
				if strings.Contains(v, tc.wantMatch) {
					return
				}
			}
			t.Fatalf("%s was NOT caught (want %q, got violations=%v)", tc.name, tc.wantMatch, mres.violations)
		})
	}

	// Cross-check the ACTUAL lowered runtime.$gcRoots table emitted on real
	// compiled multi-M runtime CGUs (reusing sharedPipelineCache targets).
	targetPairs := [][2]string{
		{"darwin", "arm64"},
		{"windows", "amd64"},
	}
	if runtime.GOOS == "linux" {
		targetPairs = append(targetPairs, [2]string{runtime.GOOS, runtime.GOARCH})
	}
	mustExclude := []string{
		"runtime.gMainM",
		"runtime.rtAllM",
		"runtime.rtNetpollOwnerM",
		"runtime.rtMainLockedParkG",
		"runtime.rtAllP",
		"runtime.rtSched",
		"runtime.rtAllGBoot",
		"runtime.rtAllGPtr",
		"runtime.rtAllGDetachedPtr",
		"runtime.rtPollAll",
		"runtime.rtPollFree",
		"runtime.rtSelectActiveOSHead",
		"runtime.rtSelectScratchCache",
		"runtime.rtPanicRing",
		"runtime.rtPanicOverflowRing",
	}
	mustInclude := []string{
		"runtime.rtArgs",
		"runtime.rtEnvs",
		"runtime.rtTypelinkSortedPtr",
		"runtime.rtTypelinkOffPtr",
		"runtime.rtProfTagsBuf",
	}
	for _, tp := range targetPairs {
		t.Run("CompiledGCRoots_"+tp[0]+"_"+tp[1], func(t *testing.T) {
			spec, serr := target.Resolve(tp[0], tp[1], "")
			if serr != nil {
				t.Fatalf("target.Resolve(%s/%s): %v", tp[0], tp[1], serr)
			}
			art := getSharedRuntimePipeline(t, spec, fullOpenWorldConfig(backend.OptO2))
			rootSet := make(map[string]bool)
			foundTable := false
			for _, g := range art.cgu.Globals {
				if g.Sym == "runtime.$gcRoots" {
					foundTable = true
					for _, rel := range g.Relocs {
						rootSet[rel.Sym] = true
					}
				}
			}
			if !foundTable {
				t.Fatalf("missing runtime.$gcRoots global in compiled %s/%s runtime CGU", tp[0], tp[1])
			}
			for _, sym := range mustExclude {
				if rootSet[sym] {
					t.Errorf("%s/%s compiled runtime.$gcRoots unexpectedly contains excluded global %s", tp[0], tp[1], sym)
				}
			}
			for _, sym := range mustInclude {
				if !rootSet[sym] {
					t.Errorf("%s/%s compiled runtime.$gcRoots is missing required Go-heap global %s", tp[0], tp[1], sym)
				}
			}
			for sym := range rootSet {
				short := strings.TrimPrefix(sym, "runtime.")
				if short == sym {
					continue
				}
				if (len(res.atomicWritten[short]) > 0 || len(res.unmanagedTyped[short]) > 0) &&
					trackedRuntimeGlobalAllowlist[short] == "" {
					t.Errorf("%s/%s compiled runtime.$gcRoots contains unallowlisted atomic/unmanaged global %s (atomic=%v unmanaged=%v)",
						tp[0], tp[1], sym, res.atomicWritten[short], res.unmanagedTyped[short])
				}
			}
			t.Logf("%s/%s compiled runtime.$gcRoots verified (%d entries)", tp[0], tp[1], len(rootSet))
		})
	}
}
