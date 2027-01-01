package overlay_test

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"slices"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/internal/runtime/overlay"
	"github.com/xgo-dev/llgo/target"
)

type atomicAccessMode uint8

const (
	atomicReadWrite atomicAccessMode = iota
	atomicWriteOnly
	atomicSeqlockSingleWriter
)

type structFieldRule struct {
	structName          string
	fieldName           string
	mode                atomicAccessMode
	initAllowedFuncs    map[string]bool
	crossMReadMustAtom  map[string]bool
	unambiguousField    bool
	failClosedOnUnknown bool
}

func isAtomicOrFutexHelper(name string) bool {
	if name == "osFutexWait" || name == "osFutexWake" {
		return true
	}
	for _, prefix := range []string{
		"rtAtomicLoad", "rtAtomicStore", "rtAtomicCas",
		"rtAtomicXadd", "rtAtomicXchg", "rtAtomicOr", "rtAtomicAnd",
	} {
		if strings.HasPrefix(name, prefix) {
			return true
		}
	}
	return false
}

var tlsInitAllowedFuncs = map[string]bool{
	"rtInitMainThread": true, "rtWorkerEntry": true, "rtAttachForeignM": true,
	"rtExtThreadDestructor": true, "rtSysmonEntry": true,
}

// auditedStructFields lists cross-M shared g/mState/pState/chan fields whose
// accesses must go through rtAtomic* / osFutex* helpers outside explicit
// single-thread initialization functions. mState.cState, mState.p, and pState.m
// fail closed if a receiver type cannot be resolved, preventing silent exemptions.
var auditedStructFields = []structFieldRule{
	{structName: "g", fieldName: "execKind", mode: atomicReadWrite, unambiguousField: true},
	{structName: "gcExtThreadNode", fieldName: "tlsGate", mode: atomicReadWrite, unambiguousField: true},
	{structName: "mState", fieldName: "cState", mode: atomicReadWrite, failClosedOnUnknown: true, initAllowedFuncs: map[string]bool{"rtInitMainThread": true, "rtAllocWorkerM": true, "rtAttachForeignM": true}},
	{structName: "mState", fieldName: "cSlow", mode: atomicReadWrite, unambiguousField: true},
	{structName: "mState", fieldName: "retakePending", mode: atomicReadWrite, unambiguousField: true},
	{structName: "mState", fieldName: "syscallTick", mode: atomicReadWrite, unambiguousField: true},
	{structName: "mState", fieldName: "inSyscallDetached", mode: atomicReadWrite, unambiguousField: true},
	{structName: "mState", fieldName: "parkFutex", mode: atomicReadWrite, unambiguousField: true},
	{structName: "mState", fieldName: "workHandAck", mode: atomicReadWrite, unambiguousField: true},
	{structName: "mState", fieldName: "tlabSeq", mode: atomicSeqlockSingleWriter, unambiguousField: true},
	{structName: "mState", fieldName: "p", mode: atomicWriteOnly, failClosedOnUnknown: true, initAllowedFuncs: map[string]bool{"rtInitMainThread": true}, crossMReadMustAtom: map[string]bool{"rtSysmonScanMs": true}},
	{structName: "tlsState", fieldName: "p", mode: atomicWriteOnly, failClosedOnUnknown: true, initAllowedFuncs: tlsInitAllowedFuncs},
	{structName: "tlsState", fieldName: "preemptFlag", mode: atomicReadWrite, unambiguousField: true, initAllowedFuncs: tlsInitAllowedFuncs},
	{structName: "pState", fieldName: "m", mode: atomicReadWrite, failClosedOnUnknown: true, initAllowedFuncs: map[string]bool{"rtInitMainThread": true}},
	{structName: "pState", fieldName: "directHandoffs", mode: atomicWriteOnly, unambiguousField: true},
	{structName: "rtChan", fieldName: "closedFlag", mode: atomicReadWrite, unambiguousField: true},
	{structName: "pollDesc", fieldName: "atomicInfo", mode: atomicReadWrite, unambiguousField: true},
	{structName: "pollDesc", fieldName: "rg", mode: atomicReadWrite, unambiguousField: true, initAllowedFuncs: map[string]bool{"rtPollSlot": true}},
	{structName: "pollDesc", fieldName: "wg", mode: atomicReadWrite, unambiguousField: true, initAllowedFuncs: map[string]bool{"rtPollSlot": true}},
	{structName: "waitq", fieldName: "head", mode: atomicWriteOnly, crossMReadMustAtom: map[string]bool{"chanCanSendHint": true, "chanCanRecvHint": true}},
	{structName: "gcSpan", fieldName: "active", mode: atomicReadWrite, unambiguousField: true},
	{structName: "gcSpan", fieldName: "sweepGen", mode: atomicReadWrite, unambiguousField: true},
}

// auditedGlobals lists cross-M shared scheduler and STW globals that must
// never be read or written without an atomic or futex helper.
var auditedGlobals = []string{
	"gcSTWRequested", "gcSTWSeq", "gcSTWWaiters", "gcForkState", "gcForkWaiters",
	"gcConcState", "gcConcMarkingFlag", "gcConcCycleSeq", "gcConcWorkersActive", "gcScavengeInFlight",
	"gcConcBgWorkers", "gcConcTargetWorkers", "gcConcTermWanted", "gcWorkFullTop", "gcWorkFreeTop", "gcWorkFullCnt",
	"gcMarkOverflowFlag", "gcNewSpanCross", "gcMarkNewSpanCount", "gcSweepGen", "gcUnsweptSmallMask", "gcUnsweptLargeFlag",
	"gcSweepInFlight", "gcSweepIdleTrimNeeded", "gcSweepBgActive", "gcMarksClean", "gcCycleMarkedBytes", "gcFreedObjects",
	"rtSysmonStarted", "rtSysmonParked", "rtSysmonInRetake", "rtRunningPMask", "rtActivePMask", "rtPWaiters", "rtPYieldTickets",
	"rtMainParked", "rtSpinningMs", "rtWatchdogArmed", "rtLockedMs", "rtLockedWorkerMs", "rtRunnableExtCallbacks",
	"rtMainLockedParkG", "rtExtWaiters", "rtTimedParkers", "rtWorkerPark", "rtAllM", "rtTimerActiveMask", "rtTimerNextWhen",
}

type runtimeDeclIndex struct {
	structFields     map[string]map[string]bool
	structFieldTypes map[string]map[string]string
	structElemTypes  map[string]map[string]string
	funcRetTypes     map[string]string
	funcRetElemTypes map[string]string
	varTypes         map[string]string
	varElemTypes     map[string]string
	globalVars       map[string]bool
}

type atomicAuditResult struct {
	violations   []string
	structFields map[string]map[string]bool
	globalVars   map[string]bool
	fieldHits    map[string]int
	globalHits   map[string]int
}

func auditRuntimeAtomicAST(files map[string]string) (*atomicAuditResult, error) {
	fset := token.NewFileSet()
	parsed := make(map[string]*ast.File, len(files))
	names := make([]string, 0, len(files))
	for name := range files {
		names = append(names, name)
	}
	slices.Sort(names)

	decls := &runtimeDeclIndex{
		structFields:     make(map[string]map[string]bool),
		structFieldTypes: make(map[string]map[string]string),
		structElemTypes:  make(map[string]map[string]string),
		funcRetTypes: map[string]string{
			"rtCurrentM": "mState", "rtAllocWorkerM": "mState", "rtAttachForeignM": "mState",
			"rtAcquireIdleP": "pState", "rtTryAcquirePSlot": "pState",
			"rtCBStackPop": "cbSavedFrame", "rtCurTLS": "tlsState", "rtCurrentG": "g",
		},
		funcRetElemTypes: make(map[string]string),
		varTypes:         map[string]string{"gMainM": "mState", "gTLS": "tlsState", "rtSched": "schedState"},
		varElemTypes:     map[string]string{"rtAllP": "pState"},
		globalVars:       make(map[string]bool),
	}
	res := &atomicAuditResult{
		structFields: decls.structFields,
		globalVars:   decls.globalVars,
		fieldHits:    make(map[string]int),
		globalHits:   make(map[string]int),
	}
	for _, name := range names {
		f, err := parser.ParseFile(fset, name, files[name], 0)
		if err != nil {
			return nil, fmt.Errorf("parse %s: %w", name, err)
		}
		parsed[name] = f
		collectTopLevelDecls(f, decls)
	}

	fieldRulesByName := make(map[string][]structFieldRule)
	for _, r := range auditedStructFields {
		fieldRulesByName[r.fieldName] = append(fieldRulesByName[r.fieldName], r)
	}
	globalRuleSet := make(map[string]bool, len(auditedGlobals))
	for _, g := range auditedGlobals {
		globalRuleSet[g] = true
	}

	for _, name := range names {
		for _, decl := range parsed[name].Decls {
			if fn, ok := decl.(*ast.FuncDecl); ok && fn.Body != nil {
				auditFuncAtomicAccesses(fset, name, fn, decls, fieldRulesByName, globalRuleSet, res)
			}
		}
	}
	return res, nil
}

func baseStructTypeName(expr ast.Expr) string {
	for {
		switch x := expr.(type) {
		case *ast.ParenExpr:
			expr = x.X
		case *ast.StarExpr:
			expr = x.X
		case *ast.Ident:
			return x.Name
		default:
			return ""
		}
	}
}

func elemStructTypeName(expr ast.Expr) string {
	for {
		switch x := expr.(type) {
		case *ast.ParenExpr:
			expr = x.X
		case *ast.StarExpr:
			expr = x.X
		case *ast.ArrayType:
			return baseStructTypeName(x.Elt)
		case *ast.MapType:
			return baseStructTypeName(x.Value)
		default:
			return ""
		}
	}
}

func collectTopLevelDecls(f *ast.File, d *runtimeDeclIndex) {
	for _, decl := range f.Decls {
		switch x := decl.(type) {
		case *ast.FuncDecl:
			if x.Recv == nil && x.Type.Results != nil && len(x.Type.Results.List) > 0 {
				rt := x.Type.Results.List[0].Type
				if ty := baseStructTypeName(rt); ty != "" {
					d.funcRetTypes[x.Name.Name] = ty
				}
				if ety := elemStructTypeName(rt); ety != "" {
					d.funcRetElemTypes[x.Name.Name] = ety
				}
			}
		case *ast.GenDecl:
			for _, spec := range x.Specs {
				switch s := spec.(type) {
				case *ast.TypeSpec:
					st, ok := s.Type.(*ast.StructType)
					if !ok || st.Fields == nil {
						continue
					}
					sn := s.Name.Name
					if d.structFields[sn] == nil {
						d.structFields[sn] = make(map[string]bool)
						d.structFieldTypes[sn] = make(map[string]string)
						d.structElemTypes[sn] = make(map[string]string)
					}
					for _, fld := range st.Fields.List {
						fty, ety := baseStructTypeName(fld.Type), elemStructTypeName(fld.Type)
						for _, id := range fld.Names {
							d.structFields[sn][id.Name] = true
							if fty != "" {
								d.structFieldTypes[sn][id.Name] = fty
							}
							if ety != "" {
								d.structElemTypes[sn][id.Name] = ety
							}
						}
					}
				case *ast.ValueSpec:
					if x.Tok != token.VAR {
						continue
					}
					vty, ety := baseStructTypeName(s.Type), elemStructTypeName(s.Type)
					for _, id := range s.Names {
						d.globalVars[id.Name] = true
						if vty != "" {
							d.varTypes[id.Name] = vty
						}
						if ety != "" {
							d.varElemTypes[id.Name] = ety
						}
					}
				}
			}
		}
	}
}

func inferExprStructType(expr ast.Expr, locals, elemLocals map[string]string, d *runtimeDeclIndex) string {
	switch x := expr.(type) {
	case *ast.ParenExpr:
		return inferExprStructType(x.X, locals, elemLocals, d)
	case *ast.UnaryExpr:
		if x.Op == token.AND || x.Op == token.MUL {
			return inferExprStructType(x.X, locals, elemLocals, d)
		}
	case *ast.StarExpr:
		return inferExprStructType(x.X, locals, elemLocals, d)
	case *ast.CompositeLit:
		return baseStructTypeName(x.Type)
	case *ast.TypeAssertExpr:
		return baseStructTypeName(x.Type)
	case *ast.Ident:
		if ty := locals[x.Name]; ty != "" {
			return ty
		}
		return d.varTypes[x.Name]
	case *ast.IndexExpr:
		return inferExprElemStructType(x.X, locals, elemLocals, d)
	case *ast.SelectorExpr:
		if pt := inferExprStructType(x.X, locals, elemLocals, d); pt != "" {
			if ft := d.structFieldTypes[pt][x.Sel.Name]; ft != "" {
				return ft
			}
		}
	case *ast.CallExpr:
		if ty := baseStructTypeName(x.Fun); ty != "" {
			if _, isStruct := d.structFields[ty]; isStruct || ty == "mState" || ty == "pState" || ty == "cbSavedFrame" || ty == "tlsState" || ty == "g" {
				return ty
			}
		}
		if id, ok := x.Fun.(*ast.Ident); ok {
			if rt := d.funcRetTypes[id.Name]; rt != "" {
				return rt
			}
		}
	}
	return ""
}

func inferExprElemStructType(expr ast.Expr, locals, elemLocals map[string]string, d *runtimeDeclIndex) string {
	switch x := expr.(type) {
	case *ast.ParenExpr:
		return inferExprElemStructType(x.X, locals, elemLocals, d)
	case *ast.UnaryExpr:
		if x.Op == token.AND || x.Op == token.MUL {
			return inferExprElemStructType(x.X, locals, elemLocals, d)
		}
	case *ast.SliceExpr:
		return inferExprElemStructType(x.X, locals, elemLocals, d)
	case *ast.CompositeLit:
		return elemStructTypeName(x.Type)
	case *ast.Ident:
		if ety := elemLocals[x.Name]; ety != "" {
			return ety
		}
		return d.varElemTypes[x.Name]
	case *ast.SelectorExpr:
		if pt := inferExprStructType(x.X, locals, elemLocals, d); pt != "" {
			return d.structElemTypes[pt][x.Sel.Name]
		}
	case *ast.CallExpr:
		if id, ok := x.Fun.(*ast.Ident); ok {
			return d.funcRetElemTypes[id.Name]
		}
	}
	return ""
}

// inferFuncLocals collects local variable types and container element types
// in a single pre-order pass over fn.Body, including ValueSpec, AssignStmt,
// and RangeStmt bindings.
func inferFuncLocals(fn *ast.FuncDecl, d *runtimeDeclIndex) (map[string]string, map[string]string) {
	locals := make(map[string]string)
	elemLocals := make(map[string]string)
	bind := func(name, ty, ety string) {
		if name == "" || name == "_" {
			return
		}
		if ty != "" {
			locals[name] = ty
		}
		if ety != "" {
			elemLocals[name] = ety
		}
	}
	for _, fl := range []*ast.FieldList{fn.Recv, fn.Type.Params, fn.Type.Results} {
		if fl == nil {
			continue
		}
		for _, f := range fl.List {
			ty, ety := baseStructTypeName(f.Type), elemStructTypeName(f.Type)
			for _, id := range f.Names {
				bind(id.Name, ty, ety)
			}
		}
	}
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		switch s := n.(type) {
		case *ast.ValueSpec:
			if s.Type != nil {
				ty, ety := baseStructTypeName(s.Type), elemStructTypeName(s.Type)
				for _, id := range s.Names {
					bind(id.Name, ty, ety)
				}
			}
			for i, id := range s.Names {
				if i < len(s.Values) {
					bind(id.Name, inferExprStructType(s.Values[i], locals, elemLocals, d), inferExprElemStructType(s.Values[i], locals, elemLocals, d))
				}
			}
		case *ast.AssignStmt:
			for i, lhs := range s.Lhs {
				if id, ok := lhs.(*ast.Ident); ok && i < len(s.Rhs) {
					bind(id.Name, inferExprStructType(s.Rhs[i], locals, elemLocals, d), inferExprElemStructType(s.Rhs[i], locals, elemLocals, d))
				}
			}
		case *ast.RangeStmt:
			if valID, ok := s.Value.(*ast.Ident); ok {
				bind(valID.Name, inferExprElemStructType(s.X, locals, elemLocals, d), "")
			}
		}
		return true
	})
	return locals, elemLocals
}

func callFuncIdent(expr ast.Expr) string {
	switch x := expr.(type) {
	case *ast.Ident:
		return x.Name
	case *ast.SelectorExpr:
		return x.Sel.Name
	}
	return ""
}

func isPointerConversionCall(ce *ast.CallExpr) bool {
	if len(ce.Args) != 1 {
		return false
	}
	switch fn := ce.Fun.(type) {
	case *ast.SelectorExpr:
		id, ok := fn.X.(*ast.Ident)
		return ok && id.Name == "unsafe" && fn.Sel.Name == "Pointer"
	case *ast.ParenExpr:
		_, ok := fn.X.(*ast.StarExpr)
		return ok
	case *ast.StarExpr:
		return true
	}
	return false
}

// isWrappedInAtomicHelper reports whether stack[len(stack)-1] is passed by
// address (&target, optionally wrapped in unsafe.Pointer/(*uint32) casts) as
// argument 0 of an approved rtAtomic* or osFutex* helper.
func isWrappedInAtomicHelper(stack []ast.Node) (bool, string) {
	if len(stack) < 3 {
		return false, ""
	}
	cur := stack[len(stack)-1]
	idx := len(stack) - 2
	for idx >= 0 {
		if pe, ok := stack[idx].(*ast.ParenExpr); ok && pe.X == cur {
			cur = pe
			idx--
			continue
		}
		break
	}
	if idx < 0 {
		return false, ""
	}
	ue, ok := stack[idx].(*ast.UnaryExpr)
	if !ok || ue.Op != token.AND || ue.X != cur {
		return false, ""
	}
	cur = ue
	idx--
	for idx >= 0 {
		switch p := stack[idx].(type) {
		case *ast.ParenExpr:
			if p.X == cur {
				cur = p
				idx--
				continue
			}
		case *ast.CallExpr:
			if isPointerConversionCall(p) && p.Args[0] == cur {
				cur = p
				idx--
				continue
			}
		}
		break
	}
	if idx < 0 {
		return false, ""
	}
	ce, ok := stack[idx].(*ast.CallExpr)
	if !ok || len(ce.Args) == 0 || ce.Args[0] != cur {
		return false, ""
	}
	helper := callFuncIdent(ce.Fun)
	return isAtomicOrFutexHelper(helper), helper
}

func isDirectPlainWrite(stack []ast.Node) bool {
	if len(stack) < 2 {
		return false
	}
	target := stack[len(stack)-1]
	switch p := stack[len(stack)-2].(type) {
	case *ast.AssignStmt:
		for _, lhs := range p.Lhs {
			if lhs == target {
				return true
			}
		}
	case *ast.IncDecStmt:
		return p.X == target
	}
	return false
}

func isDeclOrKeyPosition(stack []ast.Node) bool {
	if len(stack) < 2 {
		return false
	}
	cur := stack[len(stack)-1]
	switch p := stack[len(stack)-2].(type) {
	case *ast.KeyValueExpr:
		return p.Key == cur
	case *ast.Field:
		for _, id := range p.Names {
			if id == cur {
				return true
			}
		}
	case *ast.SelectorExpr:
		return p.Sel == cur
	}
	return false
}

func walkASTWithStack(root ast.Node, visit func(n ast.Node, stack []ast.Node)) {
	var stack []ast.Node
	var walk func(ast.Node)
	walk = func(n ast.Node) {
		if n == nil {
			return
		}
		stack = append(stack, n)
		visit(n, stack)
		ast.Inspect(n, func(child ast.Node) bool {
			if child == n {
				return true
			}
			if child != nil {
				walk(child)
			}
			return false
		})
		stack = stack[:len(stack)-1]
	}
	walk(root)
}

func funcHasAtomicWriteToField(fn *ast.FuncDecl, fieldName string) bool {
	found := false
	walkASTWithStack(fn.Body, func(n ast.Node, stack []ast.Node) {
		if found {
			return
		}
		if se, ok := n.(*ast.SelectorExpr); ok && se.Sel.Name == fieldName {
			if okAtom, helper := isWrappedInAtomicHelper(stack); okAtom &&
				(strings.Contains(helper, "Store") || strings.Contains(helper, "Cas") ||
					strings.Contains(helper, "Xadd") || strings.Contains(helper, "Xchg")) {
				found = true
			}
		}
	})
	return found
}

func auditFuncAtomicAccesses(
	fset *token.FileSet,
	fileName string,
	fn *ast.FuncDecl,
	decls *runtimeDeclIndex,
	fieldRulesByName map[string][]structFieldRule,
	globalRuleSet map[string]bool,
	res *atomicAuditResult,
) {
	fnName := fn.Name.Name
	locals, elemLocals := inferFuncLocals(fn, decls)
	tlabChecked := false
	hasAtomicTLABSeqWrite := false
	checkTLABWriter := func() bool {
		if !tlabChecked {
			tlabChecked = true
			hasAtomicTLABSeqWrite = funcHasAtomicWriteToField(fn, "tlabSeq")
		}
		return hasAtomicTLABSeqWrite
	}

	walkASTWithStack(fn.Body, func(n ast.Node, stack []ast.Node) {
		switch x := n.(type) {
		case *ast.SelectorExpr:
			rules := fieldRulesByName[x.Sel.Name]
			if len(rules) == 0 {
				return
			}
			ownerTy := inferExprStructType(x.X, locals, elemLocals, decls)
			for _, rule := range rules {
				matched := ownerTy == rule.structName ||
					(ownerTy == "" && (rule.unambiguousField || rule.failClosedOnUnknown))
				if !matched {
					continue
				}
				key := rule.structName + "." + rule.fieldName
				if okAtom, _ := isWrappedInAtomicHelper(stack); okAtom {
					res.fieldHits[key]++
					return
				}
				if rule.initAllowedFuncs[fnName] {
					return
				}
				isWrite := isDirectPlainWrite(stack)
				bad := false
				switch rule.mode {
				case atomicReadWrite:
					bad = true
				case atomicWriteOnly:
					bad = isWrite || rule.crossMReadMustAtom[fnName]
				case atomicSeqlockSingleWriter:
					bad = isWrite || !checkTLABWriter()
				}
				if bad {
					pos := fset.Position(x.Pos())
					detail := key
					if ownerTy == "" && rule.failClosedOnUnknown {
						detail = fmt.Sprintf("%s (unresolved receiver; fail-closed)", key)
					}
					res.violations = append(res.violations, fmt.Sprintf(
						"%s:%d (%s): non-atomic %s of %s",
						fileName, pos.Line, fnName, accessKind(isWrite), detail,
					))
				}
				return
			}
		case *ast.Ident:
			if !globalRuleSet[x.Name] || isDeclOrKeyPosition(stack) {
				return
			}
			if _, shadowed := locals[x.Name]; shadowed {
				return
			}
			if okAtom, _ := isWrappedInAtomicHelper(stack); okAtom {
				res.globalHits[x.Name]++
				return
			}
			pos := fset.Position(x.Pos())
			res.violations = append(res.violations, fmt.Sprintf(
				"%s:%d (%s): non-atomic access to global %s",
				fileName, pos.Line, fnName, x.Name,
			))
		}
	})
}

func accessKind(isWrite bool) string {
	if isWrite {
		return "write"
	}
	return "read"
}

// loadMultiMRuntimeSources selects the exact multi-M desktop runtime source
// files via overlay.Resolve build-tag evaluation across Linux (default + TSan
// pthread), Darwin, and Windows targets, automatically excluding single-thread
// baremetal/freestanding/nogc files without a hardcoded skip list.
func loadMultiMRuntimeSources(t *testing.T) map[string]string {
	t.Helper()
	cfgs := []overlay.Config{
		{Target: &target.Spec{GOOS: "linux", GOARCH: "amd64"}, GoMinor: 27, GCProfile: "precise", Scheduler: "stackless"},
		{Target: &target.Spec{GOOS: "linux", GOARCH: "amd64"}, GoMinor: 27, GCProfile: "precise", Scheduler: "stackless", Sanitizer: true},
		{Target: &target.Spec{GOOS: "linux", GOARCH: "arm64"}, GoMinor: 27, GCProfile: "precise", Scheduler: "stackless"},
		{Target: &target.Spec{GOOS: "darwin", GOARCH: "arm64"}, GoMinor: 27, GCProfile: "precise", Scheduler: "stackless"},
		{Target: &target.Spec{GOOS: "windows", GOARCH: "amd64"}, GoMinor: 27, GCProfile: "precise", Scheduler: "stackless"},
	}
	out := make(map[string]string, 128)
	for _, cfg := range cfgs {
		ps, err := overlay.Resolve("runtime", cfg)
		if err != nil {
			t.Fatalf("overlay.Resolve(%s/%s, san=%v): %v", cfg.Target.GOOS, cfg.Target.GOARCH, cfg.Sanitizer, err)
		}
		for _, sf := range ps.Sources {
			if sf.FromGOROOT || sf.Name == "target_consts.go" {
				continue
			}
			out[sf.Name] = string(sf.Src)
		}
	}
	return out
}

// TestFormalRuntimeSharedFieldAtomicAudit directly parses the real Go AST of
// overlay-resolved multi-M runtime files and verifies that every audited
// cross-M scheduler/GC struct field and global variable is accessed strictly
// through hardware atomic / futex primitives outside documented initialization
// sites, plus synthetic-AST negative mutants proving accidental plain reads,
// writes, range-variable receivers, and unresolved receivers are caught.
func TestFormalRuntimeSharedFieldAtomicAudit(t *testing.T) {
	sources := loadMultiMRuntimeSources(t)
	res, err := auditRuntimeAtomicAST(sources)
	if err != nil {
		t.Fatalf("auditRuntimeAtomicAST: %v", err)
	}

	// Zero-drift check: every audited struct field and global must actually
	// exist in the parsed runtime declarations and have >= 1 atomic access.
	for _, rule := range auditedStructFields {
		key := rule.structName + "." + rule.fieldName
		if !res.structFields[rule.structName][rule.fieldName] {
			t.Errorf("audited field %s does not exist in runtime AST declarations (stale rule)", key)
		}
		if res.fieldHits[key] == 0 {
			t.Errorf("audited field %s had 0 atomic hits in runtime AST (dead/renamed field)", key)
		}
	}
	for _, g := range auditedGlobals {
		if !res.globalVars[g] {
			t.Errorf("audited global %s does not exist in runtime AST declarations (stale rule)", g)
		}
		if res.globalHits[g] == 0 {
			t.Errorf("audited global %s had 0 atomic hits in runtime AST (dead/renamed global)", g)
		}
	}
	for _, v := range res.violations {
		t.Errorf("atomic AST audit violation: %s", v)
	}
	t.Logf("Runtime shared-field atomic AST audit PASSED: %d files, %d struct fields, %d globals, 0 violations",
		len(sources), len(auditedStructFields), len(auditedGlobals))

	mutants := []struct {
		name      string
		src       string
		wantMatch string
	}{
		{"Mutant_PlainDirectHandoffsWrite", "package runtime\nfunc bad(p *pState) { p.directHandoffs = 0 }", "pState.directHandoffs"},
		{"Mutant_PlainCStateRead", "package runtime\nfunc bad(mp *mState) bool { return mp.cState == 3 }", "mState.cState"},
		{"Mutant_PlainCStateWrite", "package runtime\nfunc bad(mp *mState) { mp.cState = 0 }", "mState.cState"},
		{"Mutant_RangeVarPlainCStateWrite", "package runtime\nfunc bad(ms []*mState) { for _, mp := range ms { mp.cState = 0 } }", "mState.cState"},
		{"Mutant_UnresolvedReceiverFailClosed", "package runtime\nfunc bad() { unknownM().cState = 0 }", "unresolved receiver"},
		{"Mutant_AttachForeignMPlainCState", "package runtime\nfunc bad() { mp := rtAttachForeignM(); mp.cState = 0 }", "mState.cState"},
		{"Mutant_PlainGlobalSTWRead", "package runtime\nfunc bad() bool { return gcSTWRequested != 0 }", "global gcSTWRequested"},
		{"Mutant_PlainSysmonStartedWrite", "package runtime\nfunc bad() { rtSysmonStarted = 1 }", "global rtSysmonStarted"},
		{"Mutant_PlainTLABSeqCrossMRead", "package runtime\nfunc bad(mp *mState) uint32 { return mp.tlabSeq }", "mState.tlabSeq"},
		{"Mutant_PlainTLABSeqWrite", "package runtime\nfunc bad(mp *mState) { mp.tlabSeq = 2 }", "mState.tlabSeq"},
		{"Mutant_PlainMPWrite", "package runtime\nfunc bad(mp *mState) { mp.p = nil }", "mState.p"},
		{"Mutant_PlainChanClosedFlagWrite", "package runtime\nfunc bad(ch *rtChan) { ch.closedFlag = 1 }", "rtChan.closedFlag"},
		{"Mutant_PlainWaitqHeadWrite", "package runtime\nfunc bad(q *waitq, sg *sudog) { q.head = sg }", "waitq.head"},
		{"Mutant_PlainWaitqHeadHintRead", "package runtime\ntype rtChan struct{ recvq waitq }\nfunc chanCanSendHint(ch *rtChan) bool { return ch.recvq.head != nil }", "waitq.head"},
		{"Mutant_PlainGExecKindRead", "package runtime\nfunc bad() bool { return rtSched.mainG.execKind != 0 }", "g.execKind"},
		{"Mutant_PlainGExecKindWrite", "package runtime\nfunc bad(gp *g) { gp.execKind = 0 }", "g.execKind"},
	}

	for _, tc := range mutants {
		t.Run(tc.name, func(t *testing.T) {
			mres, merr := auditRuntimeAtomicAST(map[string]string{"mutant.go": tc.src})
			if merr != nil {
				t.Fatalf("parse mutant: %v", merr)
			}
			for _, v := range mres.violations {
				if strings.Contains(v, tc.wantMatch) {
					return
				}
			}
			t.Fatalf("%s was NOT caught (want match %q, got violations=%v)", tc.name, tc.wantMatch, mres.violations)
		})
	}
}
