package cl

import (
	"go/ast"
	"go/token"
	"go/types"
	"strings"
	"sync"

	"github.com/xgo-dev/llgo/internal/directive"
	"github.com/xgo-dev/llgo/internal/locality"
	"github.com/xgo-dev/llgo/internal/optlevel"
	llssa "github.com/xgo-dev/llgo/ssa"
	"github.com/xgo-dev/llvm"
	"golang.org/x/tools/go/ssa"
)

// These are frontend import costs, not LLVM instruction counts. LLVM makes
// the final call-site inlining decision after normal lowering. Like Go's
// inliner, charge calls whose bodies cannot be imported more than simple ops.
const (
	inlineBodyBudget      = 80
	inlineMaxBodyBudget   = 512
	inlinePGOBudget       = 512
	inlineCallCost        = 57
	inlineColdCallCost    = 1
	inlineModuleBudget    = 1024
	inlinePGOModuleBudget = 4096
	inlineImportDepth     = 5
)

type inlineCost struct {
	cost      int
	recursive bool
	limited   bool
	cold      bool
	globals   []*ssa.Global
}

type inlineCostEntry struct {
	once sync.Once
	info inlineCost
}

// Shared for one compilation, including dependencies whose backend archive is
// cached. Each root candidate is analyzed once; nested depth/cycle results stay
// local to that analysis so they cannot affect another root's decision.
type inlineFacts struct {
	mu    sync.RWMutex
	costs map[*ssa.Function]*inlineCostEntry
}

func newInlineFacts() *inlineFacts {
	return &inlineFacts{costs: make(map[*ssa.Function]*inlineCostEntry)}
}

func (f *inlineFacts) cost(fn *ssa.Function) int {
	return f.info(fn).cost
}

func (f *inlineFacts) info(fn *ssa.Function) inlineCost {
	f.mu.RLock()
	entry := f.costs[fn]
	f.mu.RUnlock()
	if entry == nil {
		f.mu.Lock()
		entry = f.costs[fn]
		if entry == nil {
			entry = &inlineCostEntry{}
			f.costs[fn] = entry
		}
		f.mu.Unlock()
	}
	entry.once.Do(func() {
		entry.info = analyzeInlineCost(fn, make(map[*ssa.Function]inlineCost), make(map[*ssa.Function]bool))
	})
	return entry.info
}

func analyzeInlineCost(fn *ssa.Function, costs map[*ssa.Function]inlineCost, active map[*ssa.Function]bool) inlineCost {
	reject := inlineCost{cost: inlineMaxBodyBudget + 1}
	if fn == nil {
		return reject
	}
	if c, ok := costs[fn]; ok {
		return c
	}
	if active[fn] {
		return inlineCost{cost: reject.cost, recursive: true}
	}
	if len(active) >= 32 {
		// Reject the unresolved chain as a whole, including a possible cycle
		// beyond the analysis limit, rather than treating it as a cheap call.
		return inlineCost{cost: reject.cost, limited: true}
	}
	result := reject
	defer func() {
		if !result.limited {
			costs[fn] = result
		}
	}()
	if fn.Pkg == nil || fn.Parent() != nil ||
		len(fn.Blocks) == 0 || len(fn.FreeVars) != 0 || len(fn.AnonFuncs) != 0 || fn.Recover != nil ||
		fn.Signature.Variadic() ||
		fn.Name() == "init" || strings.HasPrefix(fn.Name(), "init#") ||
		inlineProhibited(fn) {
		return reject
	}
	active[fn] = true
	defer delete(active, fn)
	cost := 0
	hasPanic := false
	hasReturn := false
	var globals []*ssa.Global
	seenGlobals := make(map[*ssa.Global]bool)
	for _, block := range fn.Blocks {
		for _, succ := range block.Succs {
			if succ.Dominates(block) {
				return reject // Keep loops out of the initial import policy.
			}
		}
		for _, instr := range block.Instrs {
			switch v := instr.(type) {
			case *ssa.DebugRef:
				continue
			case *ssa.Go, *ssa.Defer, *ssa.RunDefers, *ssa.MakeClosure:
				return reject
			case *ssa.Panic:
				// A panic branch is cold: charge it like an ordinary
				// instruction and let the caller decide the final cost. A
				// panic-only function is not imported, but calling it from an
				// otherwise hot body is cheap (see inlineColdCallCost).
				hasPanic = true
			case *ssa.Return:
				hasReturn = true
			case *ssa.Call:
				if builtin, ok := v.Call.Value.(*ssa.Builtin); ok {
					if builtin.Name() == "recover" {
						return reject
					}
				} else if !isCheapLinkedIntrinsic(v.Call.StaticCallee()) {
					// llgo:link functions spelled as llgo.* are compiler
					// intrinsics (for example clite.Advance -> llgo.advance),
					// not real calls; charging 57 for them makes small runtime
					// helpers such as NewSlice2 look unimportable.
					callee := analyzeInlineCost(v.Call.StaticCallee(), costs, active)
					if callee.recursive || callee.limited {
						result = callee
						return result
					}
					switch {
					case callee.cold:
						cost += inlineColdCallCost
					case callee.cost <= inlineMaxBodyBudget:
						cost += callee.cost
					default:
						cost += inlineCallCost
					}
				}
			}
			for _, operand := range instr.Operands(nil) {
				if operand != nil {
					if global, ok := (*operand).(*ssa.Global); ok && !seenGlobals[global] {
						seenGlobals[global] = true
						globals = append(globals, global)
					}
				}
			}
			cost++
			if cost > inlineMaxBodyBudget {
				return reject
			}
		}
	}
	if hasPanic && !hasReturn {
		// A function whose every path panics is a cold helper (for example
		// runtime.panicBounds). Keep it out of imported bodies, but make calls
		// to it cheap for the caller. The globals slice is intentionally not
		// carried: cost == reject.cost keeps this body out of importInlineBody,
		// so its locality/global checks never apply. If cold bodies ever become
		// importable, carry globals through and re-run those checks.
		result = inlineCost{cost: reject.cost, cold: true}
		return result
	}
	result = inlineCost{cost: cost, globals: globals}
	return result
}

// isCheapLinkedIntrinsic reports whether fn is an llgo:link function whose
// target is a compiler intrinsic (llgo.*), rather than a C or runtime call.
func isCheapLinkedIntrinsic(fn *ssa.Function) bool {
	if fn == nil {
		return false
	}
	if origin := fn.Origin(); origin != nil {
		fn = origin
	}
	decl, _ := fn.Syntax().(*ast.FuncDecl)
	if decl == nil {
		return false
	}
	for _, d := range directive.ParseGroup(decl.Doc) {
		if d.Name != "llgo:link" {
			continue
		}
		fields := strings.Fields(d.Args)
		if len(fields) != 0 && strings.HasPrefix(fields[len(fields)-1], "llgo.") {
			return true
		}
	}
	return false
}

// inlineProhibited checks declaration restrictions shared by the original and
// replacement. Body availability and cost apply only to the resolved target.
func inlineProhibited(fn *ssa.Function) bool {
	if fn.Pkg != nil {
		if kind, _ := PkgKindOf(fn.Pkg.Pkg); kind == PkgDeclOnly {
			return true // Declaration packages do not own executable Go bodies.
		}
	}
	if fn.Synthetic != "" || fn.Origin() != nil ||
		fn.Signature.RecvTypeParams().Len() != 0 || fn.Signature.TypeParams().Len() != 0 {
		return true
	}
	decl, _ := fn.Syntax().(*ast.FuncDecl)
	if decl == nil {
		return false
	}
	for _, d := range directive.ParseGroup(decl.Doc) {
		switch d.Name {
		case "go:noinline", "go:cgo_unsafe_args", "go:uintptrkeepalive", "go:uintptrescapes",
			"go:yeswritebarrierrec", "go:norace", "go:nocheckptr",
			"llgo:env", "llgo:link", "go:linkname":
			return true
		}
	}
	return false
}

// ResolveInlineTarget selects the same implementation for frontend body
// preloading and backend import. An unresolved patched method must not fall
// back to its original body. Body availability and cost are checked separately.
func ResolveInlineTarget(fn *ssa.Function, patches Patches) *ssa.Function {
	if fn == nil || fn.Pkg == nil || inlineProhibited(fn) {
		return nil
	}
	patch, ok := patches[llssa.PathOf(fn.Pkg.Pkg)]
	if !ok {
		return fn
	}
	if patch.Alt == nil {
		return nil
	}
	recv := fn.Signature.Recv()
	if recv == nil {
		if replacement := patch.Alt.Func(fn.Name()); replacement != nil {
			return replacement
		}
		return fn
	}
	receiver := recvNamedOk(recv.Type())
	if receiver == nil {
		return nil
	}
	// Use SSA members, not the merged type scope: the latter may contain
	// original types and has a different package identity after lowering.
	member := patch.Alt.Type(receiver.Obj().Name())
	if member == nil {
		// Even an original-only type may be excluded by skip directives.
		// The merged scope alone cannot prove ownership of its method bodies.
		return nil
	}
	replacement, ok := types.Unalias(member.Type()).(*types.Named)
	if !ok {
		return nil
	}
	for method := range replacement.Methods() {
		if method.Name() == fn.Name() {
			return patch.Alt.Prog.FuncValue(method)
		}
	}
	return nil
}

// forceRuntimeHelperInline lists the tiny lowering helpers whose imported
// copies must be inlined even at -Os. Keep this list narrow: alwaysinline
// duplicates the body at every call site. Match package and receiver, not
// just the function name: a user package may define the same symbol.
func staticForceInline(fn *ssa.Function) bool {
	if fn == nil || fn.Pkg == nil || fn.Pkg.Pkg == nil {
		return false
	}
	switch fn.Pkg.Pkg.Path() {
	case llssa.PkgRuntime:
		switch fn.Name() {
		case "NewSlice2", "NewSlice3Bounds", "newSliceUnchecked":
			return true
		}
	case "bytes":
		if fn.Name() != "tryGrowByReslice" || fn.Signature.Recv() == nil {
			return false
		}
		named := recvNamedOk(fn.Signature.Recv().Type())
		return named != nil && named.Obj().Name() == "Buffer"
	}
	return false
}

// pgoFuncName maps an SSA function to the package-qualified key used by
// internal/pgo. The key keeps the full package path (stdlib included) and
// omits the receiver, matching the profile normalizer.
func pgoFuncName(fn *ssa.Function) string {
	if fn == nil || fn.Pkg == nil || fn.Pkg.Pkg == nil {
		return ""
	}
	return fn.Pkg.Pkg.Path() + "." + fn.Name()
}

// pgoHot reports whether fn is hot according to the loaded PGO profile.
func (p *context) pgoHot(fn *ssa.Function) bool {
	if p == nil || p.options.PGO == nil || fn == nil {
		return false
	}
	return p.options.PGO.Hot(pgoFuncName(fn))
}

// smallInlineFunc keeps alwaysinline from marking huge functions such as
// encoding/xml.(*Decoder).text even when they are hot.
func smallInlineFunc(fn *ssa.Function) bool {
	if fn == nil || len(fn.Blocks) == 0 {
		return false
	}
	const maxInstructions = 400
	n := 0
	for _, block := range fn.Blocks {
		n += len(block.Instrs)
		if n > maxInstructions {
			return false
		}
	}
	return true
}

// forceInlineBody reports whether fn should carry alwaysinline and use the
// extended import budget. With PGO, the decision comes from the profile; the
// static list is the fallback when no profile is supplied.
func (p *context) forceInlineBody(fn *ssa.Function) bool {
	if fn == nil {
		return false
	}
	if p.options.PGO != nil {
		return p.pgoHot(fn) && smallInlineFunc(fn)
	}
	return staticForceInline(fn)
}

// runtimeInlineFunc resolves a lowering helper from the runtime package once
// per frontend context. The hook fires for every InlineCall site, so walking
// AllPackages on a miss would add compile-time cost to slice-heavy packages.
func (p *context) runtimeInlineFunc(name string) *ssa.Function {
	if p.runtimeInlineFns == nil {
		p.runtimeInlineFns = make(map[string]*ssa.Function)
		rt := p.goProg.ImportedPackage(llssa.PkgRuntime)
		if rt == nil {
			for _, pkg := range p.goProg.AllPackages() {
				if pkg.Pkg != nil && pkg.Pkg.Path() == llssa.PkgRuntime {
					rt = pkg
					break
				}
			}
		}
		p.runtimeInlinePkg = rt
	}
	if fn, ok := p.runtimeInlineFns[name]; ok {
		return fn
	}
	var fn *ssa.Function
	if p.runtimeInlinePkg != nil {
		fn, _ = p.runtimeInlinePkg.Members[name].(*ssa.Function)
	}
	p.runtimeInlineFns[name] = fn
	return fn
}

// tryImportRuntimeInlineBody is the lowering-time bridge for runtime helpers
// that are introduced by LLGo itself (slice, make, append, ...) rather than by
// a Go SSA call. The frontend already has the helper's Go SSA available as a
// dependency; reuse the same eligibility and cost policy as an ordinary
// cross-package call.
func (p *context) tryImportRuntimeInlineBody(name string) {
	if !p.inlineBodiesEnabled() || p.goProg == nil {
		return
	}
	base := name
	if i := strings.LastIndexByte(base, '.'); i >= 0 {
		base = base[i+1:]
	}
	if p.options.PGO != nil {
		if !p.options.PGO.Hot(llssa.PkgRuntime + "." + base) {
			return
		}
	} else {
		switch base {
		case "NewSlice2", "NewSlice3Bounds":
		default:
			return
		}
	}
	fn := p.runtimeInlineFunc(base)
	if fn == nil || p.inlineChecked[fn] {
		return
	}
	p.importInlineBody(fn)
}

func (p *context) inlineBodiesEnabled() bool {
	return p.inlineBodyImportsEnabled() && p.inlineFacts != nil
}

func (p *context) inlineBodyImportsEnabled() bool {
	return !disableInline && !p.options.DisableInlineBodyImports && !p.options.DeclarationsOnly &&
		!p.options.DebuggerFrames && !p.options.ShadowStack && p.prog.Target().OptLevel != optlevel.O0
}

// importInlineBody supplies an optimization-only definition for a direct
// cross-package call. The defining package remains the owner of the real
// function entry, including when its address escapes or LLVM declines to inline.
func (p *context) importInlineBody(original *ssa.Function) {
	if !p.inlineBodiesEnabled() ||
		p.inlineCost >= inlineModuleBudget || original.Pkg == nil || original.Pkg == p.goPkg ||
		llssa.PathOf(original.Pkg.Pkg) == p.pkg.Path() {
		return
	}
	if p.inlineChecked[original] {
		return
	}
	if p.inlineChecked == nil {
		p.inlineChecked = make(map[*ssa.Function]bool)
	}
	p.inlineChecked[original] = true
	depth := p.inlineImports[p.goFn] + 1
	if depth > inlineImportDepth {
		return
	}
	fn := ResolveInlineTarget(original, p.patches)
	if fn == nil {
		return
	}
	facts := p.inlineFacts.info(fn)
	cost := facts.cost
	force := p.forceInlineBody(fn)
	budget := inlineBodyBudget
	moduleBudget := inlineModuleBudget
	if force && p.options.PGO != nil {
		budget = inlinePGOBudget
	}
	if p.options.PGO != nil {
		moduleBudget = inlinePGOModuleBudget
	}
	if cost > budget || p.inlineCost+cost > moduleBudget ||
		p.callerTracking != nil && runtimeCallerFuncSet(p.callerTracking, fn.Pkg)[fn] ||
		needsRuntimeStackNoInline(fn.Pkg.Pkg, fn) || p.functionUsesRecover(fn) {
		return
	}
	// Locality storage is owned by its defining package and deliberately hidden
	// behind functions. Do not import bodies that expose that internal ABI.
	for _, global := range facts.globals {
		if global.Pkg == nil || global.Pkg.Pkg == nil {
			return
		}
		if info, ok := p.resolveLocality(global.Pkg.Pkg, llssa.FullName(global.Pkg.Pkg, global.Name())); ok && info.Locality != locality.None {
			return
		}
	}
	_, name, kind := p.funcName(original)
	_, replacementName, replacementKind := p.funcName(fn)
	if kind != goFunc || replacementKind != goFunc || name != replacementName ||
		!types.Identical(p.patchType(original.Signature), p.patchType(fn.Signature)) {
		return
	}
	// Signature identity excludes receivers. Check their mapped types as
	// well before giving an existing call the replacement method's body.
	if recv := original.Signature.Recv(); recv != nil {
		replacementRecv := fn.Signature.Recv()
		if replacementRecv == nil || !types.Identical(p.patchType(recv.Type()), p.patchType(replacementRecv.Type())) {
			return
		}
	}
	if existing := p.pkg.Module().NamedFunction(name); !existing.IsNil() && !existing.IsDeclaration() {
		return // Never turn an existing real definition into an imported copy.
	}
	if p.inlineImports == nil {
		p.inlineImports = make(map[*ssa.Function]int)
	}
	if p.inlineImports[fn] != 0 {
		return
	}
	p.inlineImports[fn] = depth
	p.inlineCost += cost
	// Queue declaration/body construction between function lowerings: lowering
	// an imported body recursively would overwrite the current builder's state.
	p.inits = append(p.inits, func() {
		if existing := p.pkg.Module().NamedFunction(name); !existing.IsNil() && !existing.IsDeclaration() {
			return
		}
		if decl, ok := fn.Syntax().(*ast.FuncDecl); ok {
			fields := collectAddrOfFieldSelectors([]*ast.File{{Decls: []ast.Decl{decl}}})
			if len(fields) != 0 && p.addrOfFieldAddrs == nil {
				p.addrOfFieldAddrs = make(map[token.Pos]none)
			}
			for pos := range fields {
				p.addrOfFieldAddrs[pos] = none{}
			}
		}
		state := p.state
		p.state = pkgNormal
		entry, _, _ := p.compileFuncDecl(p.pkg, fn)
		p.state = state
		p.pkg.Module().NamedFunction(entry.Name()).SetLinkage(llvm.AvailableExternallyLinkage)
		if force && entry != nil {
			entry.Inline(llssa.AlwaysInline)
		}
	})
}
