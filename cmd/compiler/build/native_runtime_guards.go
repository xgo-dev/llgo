package build

import (
	"fmt"
	"go/token"
	"os"
	"slices"
	"strings"

	"github.com/xgo-dev/llgo/callgraph/rta"
	"github.com/xgo-dev/llgo/cmd/compiler/cl"
	"github.com/xgo-dev/llgo/cmd/compiler/env"
	"github.com/xgo-dev/llgo/cmd/compiler/llvmgen"
	"github.com/xgo-dev/llgo/cmd/compiler/packages"
	llruntime "github.com/xgo-dev/llgo/runtime"
	"github.com/xgo-dev/llgo/ssa"
	"github.com/xgo-dev/llgo/ssa/ssautil"
)

const (
	nativeMultiGoroutineMember = "llgoNativeMultiGoroutine"
	nativeMultiGoroutineGuard  = "runtime." + nativeMultiGoroutineMember
	runtimeMultiThreadMember   = "llgoRuntimeMultiThread"
	runtimeMultiThreadGuard    = llvmgen.PkgRuntime + "." + runtimeMultiThreadMember
	stdoutMultiThreadMember    = "llgoStdoutMultiThread"
	stdoutMultiThreadGuard     = "os." + stdoutMultiThreadMember
)

// configureNativeRuntimeGuards specializes link-time guards for closed native
// executables while keeping shared package archives (runtime.a, os.a,
// syscall.a, and runtime/internal/runtime.a) identical and cache-reusable
// across all programs.
func configureNativeRuntimeGuards(ctx *context, goroot string, omitted []cl.OptionalInitializer,
	assembly []string, isSymbolRoot func(string) bool) {
	if ctx == nil || !ctx.nativeClosedProgram || len(ctx.initial) != 1 || ctx.initial[0].Name != "main" {
		return
	}
	restore := omitInitializerEdges(omitted)
	defer restore()
	if slices.Contains(ctx.initializerGuardsOff, darwinExecutableCwdGuard) {
		if osPkg := ctx.progSSA.ImportedPackage("os"); osPkg != nil {
			if cwdInit := osPkg.Func(darwinExecutableCwdInitializer); cwdInit != nil {
				blocks := cwdInit.Blocks
				cwdInit.Blocks = nil
				defer func() { cwdInit.Blocks = blocks }()
			}
		}
	}
	// Preserve CPU startup and GODEBUG diagnostics. During RTA only, use the
	// verified package-local targets of doDerived calls, including calls in
	// LLGo's architecture-specific startup wrapper.
	cpuDerivedProviders, restoreCPU := devirtualizeInternalCPUDoDerivedRTA(ctx, goroot, isSymbolRoot)
	defer restoreCPU()
	// Packages with a non-additive AltPkg (e.g. runtime replaced by
	// runtime/internal/lib/runtime via //llgo:skipall) never compile their
	// stdlib function bodies; LLGo compiles AltPkg instead. Hide the replaced
	// stdlib bodies during reachability analysis and redirect calls to their
	// matching AltPkg implementations via nativeReachabilityFixpoint.
	replacedPkgs := make(map[*ssa.Package]*ssa.Package)
	for _, pkg := range ctx.pkgByID {
		if pkg.AltPkg != nil && !llruntime.HasAdditiveAltPkg(pkg.PkgPath) && pkg.Types != nil {
			ssaPkg := ctx.progSSA.Package(pkg.Types)
			var altSSAPkg *ssa.Package
			if pkg.AltPkg.Types != nil {
				altSSAPkg = ctx.progSSA.Package(pkg.AltPkg.Types)
			}
			if ssaPkg != nil {
				replacedPkgs[ssaPkg] = altSSAPkg
			}
		}
	}
	if len(replacedPkgs) != 0 {
		type savedFn struct {
			fn     *ssa.Function
			blocks []*ssa.BasicBlock
		}
		var hidden []savedFn
		for fn := range ssautil.AllFunctions(ctx.progSSA) {
			if fn != nil && fn.Pkg != nil && len(fn.Blocks) != 0 {
				if _, replaced := replacedPkgs[fn.Pkg]; replaced {
					hidden = append(hidden, savedFn{fn, fn.Blocks})
					fn.Blocks = nil
				}
			}
		}
		defer func() {
			for _, item := range hidden {
				item.fn.Blocks = item.blocks
			}
		}()
	}
	envPkg := environmentSyscallPackage(ctx.progSSA)
	analyzeEnvironment := envPkg != nil && !slices.Contains(ctx.initializerGuardsOff, wasiEnvironmentNeededGuard)
	result := nativeReachabilityFixpoint(ctx, goroot, assembly, replacedPkgs, cpuDerivedProviders)
	if result == nil {
		return
	}
	if !result.callbacksKnown {
		if ctx.buildConf.Verbose || ctx.buildConf.PrintCommands {
			fmt.Fprintln(os.Stderr, "llgo: retain native multithreaded runtime and environment snapshot (unresolved finalizer or cleanup)")
		}
		return
	}
	single := configureNativeSingleGoroutine(ctx, result.paths, assembly, isSymbolRoot)
	if !analyzeEnvironment {
		return
	}
	if single {
		// Recheck only if the single-goroutine guards removed call edges.
		if restore := omitDisabledNativeRuntimeBodies(ctx); restore != nil {
			defer restore()
			result = nativeReachabilityFixpoint(ctx, goroot, assembly, replacedPkgs, cpuDerivedProviders)
			if result == nil {
				return
			}
		}
	}
	if result.callbacksKnown {
		configureEnvironmentSnapshot(ctx, envPkg, result.paths, isSymbolRoot)
	}
}

func devirtualizeInternalCPUDoDerivedRTA(ctx *context, goroot string, isSymbolRoot func(string) bool) (map[*ssa.Function][]*ssa.Function, func()) {
	noop := func() {}
	if ctx == nil || ctx.progSSA == nil {
		return nil, noop
	}
	if isSymbolRoot != nil && isSymbolRoot("internal/cpu.doDerived") {
		return nil, noop
	}
	cpuPkg := ctx.progSSA.ImportedPackage("internal/cpu")
	if cpuPkg == nil || cpuPkg.Pkg == nil {
		return nil, noop
	}
	if goroot != "" {
		var loaded *packages.Package
		for _, pkg := range ctx.pkgByID {
			if pkg.Package != nil && pkg.PkgPath == "internal/cpu" {
				loaded = pkg.Package
				break
			}
		}
		if loaded == nil || !isStandardLibraryPackage(loaded, goroot) {
			return nil, noop
		}
	}
	doDerived, ok := cpuPkg.Members["doDerived"].(*ssa.Global)
	if !ok {
		return nil, noop
	}
	// Verify every reference to internal/cpu.doDerived stays inside internal/cpu
	// and every write stores either nil or a concrete function/closure.
	var targets []*ssa.Function
	callers := make(map[*ssa.Function]bool)
	var operands [8]*ssa.Value
	for fn := range ssautil.AllFunctions(ctx.progSSA) {
		if fn == nil {
			continue
		}
		for _, block := range fn.Blocks {
			for _, inst := range block.Instrs {
				if _, debug := inst.(*ssa.DebugRef); debug {
					continue
				}
				usesDerived := false
				for _, op := range inst.Operands(operands[:0]) {
					if op != nil && *op == doDerived {
						usesDerived = true
						break
					}
				}
				if !usesDerived {
					continue
				}
				if fn.Pkg != cpuPkg {
					return nil, noop
				}
				switch inst := inst.(type) {
				case *ssa.UnOp:
					if inst.Op != token.MUL || inst.X != doDerived {
						return nil, noop
					}
					callers[fn] = true
				case *ssa.Store:
					if inst.Addr != doDerived {
						return nil, noop
					}
					switch val := inst.Val.(type) {
					case *ssa.Function:
						if !slices.Contains(targets, val) {
							targets = append(targets, val)
						}
					case *ssa.MakeClosure:
						target, ok := val.Fn.(*ssa.Function)
						if !ok {
							return nil, noop
						}
						if !slices.Contains(targets, target) {
							targets = append(targets, target)
						}
					case *ssa.Const:
						if !val.IsNil() {
							return nil, noop
						}
					default:
						return nil, noop
					}
				default:
					return nil, noop
				}
			}
		}
	}
	// A bodyless target (e.g. a //go:linkname declaration) cannot be rooted
	// directly; keep the original indirect call so RTA follows its stub edge.
	for _, target := range targets {
		if len(target.Blocks) == 0 {
			return nil, noop
		}
	}
	// Preserve every call except verified indirect calls through doDerived.
	// The underlying SSA and package archives are unchanged after analysis.
	type blockPatch struct {
		block      *ssa.BasicBlock
		orig, next []ssa.Instruction
	}
	var patches []blockPatch
	extra := make(map[*ssa.Function][]*ssa.Function)
	for fn := range callers {
		for _, block := range fn.Blocks {
			var filtered []ssa.Instruction
			for i, inst := range block.Instrs {
				call, ok := inst.(*ssa.Call)
				if !ok || call.Call.IsInvoke() || call.Call.StaticCallee() != nil {
					if filtered != nil {
						filtered = append(filtered, inst)
					}
					continue
				}
				load, ok := call.Call.Value.(*ssa.UnOp)
				if !ok || load.Op != token.MUL || load.X != doDerived {
					if filtered != nil {
						filtered = append(filtered, inst)
					}
					continue
				}
				if refs := call.Referrers(); refs != nil {
					for _, ref := range *refs {
						if _, debug := ref.(*ssa.DebugRef); !debug {
							return nil, noop
						}
					}
				}
				if filtered == nil {
					filtered = append(make([]ssa.Instruction, 0, len(block.Instrs)-1), block.Instrs[:i]...)
				}
			}
			if filtered != nil {
				patches = append(patches, blockPatch{block: block, orig: block.Instrs, next: filtered})
				if len(targets) != 0 {
					extra[fn] = targets
				}
			}
		}
	}
	if len(patches) == 0 {
		return nil, noop
	}
	for _, p := range patches {
		p.block.Instrs = p.next
	}
	return extra, func() {
		for _, p := range patches {
			p.block.Instrs = p.orig
		}
	}
}

func omitDisabledNativeRuntimeBodies(ctx *context) func() {
	type saved struct {
		fn     *ssa.Function
		blocks []*ssa.BasicBlock
	}
	var hidden []saved
	hide := func(pkg *ssa.Package, names ...string) {
		if pkg == nil {
			return
		}
		for _, name := range names {
			if fn := pkg.Func(name); fn != nil && len(fn.Blocks) != 0 {
				hidden = append(hidden, saved{fn, fn.Blocks})
				fn.Blocks = nil
			}
		}
	}
	if slices.Contains(ctx.initializerGuardsOff, stdoutMultiThreadGuard) {
		hide(ctx.progSSA.ImportedPackage("os"), "llgoStdoutLock", "llgoStdoutUnlock")
	}
	if slices.Contains(ctx.initializerGuardsOff, nativeMultiGoroutineGuard) {
		for _, path := range []string{"runtime", env.LLGoRuntimePkg + "/internal/lib/runtime"} {
			hide(ctx.progSSA.ImportedPackage(path), "tracebackCreator", "appendCurrentCreatedBy", "appendOtherTracebacks")
		}
	}
	if len(hidden) == 0 {
		return nil
	}
	return func() {
		for _, item := range hidden {
			item.fn.Blocks = item.blocks
		}
	}
}

func configureNativeSingleGoroutine(ctx *context, paths map[*ssa.Function]bool,
	assembly []string, isSymbolRoot func(string) bool) bool {
	retain := func(reason string) bool {
		if ctx.buildConf.Verbose || ctx.buildConf.PrintCommands {
			fmt.Fprintf(os.Stderr, "llgo: retain native multithreaded runtime (%s)\n", reason)
		}
		return false
	}
	rtPkg := ctx.progSSA.ImportedPackage("runtime")
	rtLibPkg := ctx.progSSA.ImportedPackage(env.LLGoRuntimePkg + "/internal/lib/runtime")
	rtInternalPkg := ctx.progSSA.ImportedPackage(llvmgen.PkgRuntime)
	osPkg := ctx.progSSA.ImportedPackage("os")
	hasRTGuard := (rtPkg != nil && rtPkg.Members[nativeMultiGoroutineMember] != nil) ||
		(rtLibPkg != nil && rtLibPkg.Members[nativeMultiGoroutineMember] != nil)
	hasRTInternalGuard := ctx.buildConf.BuildMode == BuildModeExe &&
		rtInternalPkg != nil && rtInternalPkg.Members[runtimeMultiThreadMember] != nil
	hasOSGuard := osPkg != nil && osPkg.Members[stdoutMultiThreadMember] != nil
	if !hasRTGuard && !hasRTInternalGuard && !hasOSGuard {
		return false
	}
	for _, name := range []string{
		nativeMultiGoroutineGuard,
		runtimeMultiThreadGuard,
		stdoutMultiThreadGuard,
		"runtime.tracebackCreator",
		"runtime.appendOtherTracebacks",
		"runtime.appendCurrentCreatedBy",
	} {
		if isSymbolRoot(name) {
			return retain("visible symbol " + name)
		}
	}
	for _, sym := range assembly {
		if isNativeThreadSpawnSymbol(sym) {
			return retain("assembly references " + sym)
		}
	}
	if ctx.prog != nil {
		for source, target := range ctx.prog.Linknames() {
			clean := strings.TrimPrefix(strings.TrimPrefix(target, "go:"), "C.")
			if isNativeThreadSpawnSymbol(clean) && !strings.HasPrefix(source, env.LLGoRuntimePkg+"/") && !strings.HasPrefix(source, "runtime.") {
				return retain("linkname " + source + " targets " + clean)
			}
		}
	}
	for fn := range paths {
		if isNativeConcurrentFunction(fn) {
			return retain("reachable function " + fn.String())
		}
		for _, block := range fn.Blocks {
			for _, inst := range block.Instrs {
				switch inst := inst.(type) {
				case *ssa.Go:
					return retain("go statement in " + fn.String())
				case ssa.CallInstruction:
					if callee := inst.Common().StaticCallee(); isNativeConcurrentFunction(callee) {
						return retain(fn.String() + " calls " + callee.String())
					}
				}
			}
		}
	}
	if hasRTGuard {
		ctx.initializerGuardsOff = append(ctx.initializerGuardsOff, nativeMultiGoroutineGuard)
	}
	if hasRTInternalGuard {
		ctx.initializerGuardsOff = append(ctx.initializerGuardsOff, runtimeMultiThreadGuard)
	}
	if hasOSGuard {
		ctx.initializerGuardsOff = append(ctx.initializerGuardsOff, stdoutMultiThreadGuard)
	}
	if ctx.buildConf.Verbose || ctx.buildConf.PrintCommands {
		fmt.Fprintln(os.Stderr, "llgo: specialize native single-goroutine runtime")
	}
	return true
}

func isNativeThreadSpawnSymbol(sym string) bool {
	switch sym {
	case "pthread_create", "llgo_thread_create", "CreateThread",
		"runtime.SetFinalizer", "runtime.AddCleanup", "runtime.SetCPUProfileRate",
		"runtime.signal_enable", "os/signal.signal_enable":
		return true
	}
	return false
}

func isNativeConcurrentFunction(fn *ssa.Function) bool {
	if fn == nil || fn.Pkg == nil || fn.Pkg.Pkg == nil {
		return false
	}
	pkgPath := fn.Pkg.Pkg.Path()
	name := fn.Name()
	switch pkgPath {
	case "os/signal":
		return name != "init" && !strings.HasPrefix(name, "init#")
	case "runtime", env.LLGoRuntimePkg + "/internal/lib/runtime":
		switch name {
		case "SetFinalizer", "AddCleanup", "SetCPUProfileRate", "signal_enable", "startFinalizer", "startCleanup":
			return true
		}
	case "runtime/pprof":
		switch name {
		case "StartCPUProfile":
			return true
		}
	case env.LLGoRuntimePkg + "/internal/thread":
		return fn.Signature.Recv() == nil && name == "Create"
	case llvmgen.PkgRuntime:
		if fn.Signature.Recv() != nil {
			return false
		}
		switch name {
		case "Go", "CreateThread", "CreateThreadEx":
			return true
		}
	}
	return false
}

type nativeReachabilityResult struct {
	roots          []*ssa.Function
	paths          map[*ssa.Function]bool
	callbacksKnown bool
}

// nativeReachabilityFixpoint computes reachability for a closed native
// executable by activating Go //go:linkname providers (such as
// runtime.newTimer -> time.newTimer or os.net_newUnixFile -> net.newUnixFile)
// on demand when their linked stub is actually reached, instead of rooting
// every stdlib/runtime linkname provider unconditionally.
func nativeReachabilityFixpoint(ctx *context, goroot string, assembly []string,
	replacedPkgs map[*ssa.Package]*ssa.Package, extraProviders map[*ssa.Function][]*ssa.Function) *nativeReachabilityResult {
	if ctx == nil || ctx.progSSA == nil {
		return nil
	}
	asmSet := make(map[string]bool, len(assembly))
	for _, sym := range assembly {
		asmSet[sym] = true
	}
	// Map every SSA function by full symbol name (including stdlib alias for
	// non-additive AltPkg overlay functions).
	byName := make(map[string][]*ssa.Function)
	addNamed := func(name string, fn *ssa.Function) {
		byName[name] = append(byName[name], fn)
	}
	var roots []*ssa.Function
	seenRoot := make(map[*ssa.Function]bool)
	addRoot := func(fn *ssa.Function) bool {
		if fn == nil || len(fn.Blocks) == 0 || seenRoot[fn] {
			return false
		}
		seenRoot[fn] = true
		roots = append(roots, fn)
		return true
	}
	if entry := ctx.progSSA.Package(ctx.initial[0].Types); entry != nil {
		addRoot(entry.Func("main"))
	}
	altTargetPath := make(map[*ssa.Package]string, len(replacedPkgs))
	for stdlibPkg, altPkg := range replacedPkgs {
		if stdlibPkg != nil && stdlibPkg.Pkg != nil && altPkg != nil {
			altTargetPath[altPkg] = stdlibPkg.Pkg.Path()
		}
	}
	for _, pkg := range ctx.pkgByID {
		var checkPkgs []*packages.Package
		if pkg.AltPkg == nil || llruntime.HasAdditiveAltPkg(pkg.PkgPath) {
			checkPkgs = append(checkPkgs, pkg.Package)
		}
		if pkg.AltPkg != nil {
			checkPkgs = append(checkPkgs, pkg.AltPkg.Package)
		}
		for _, p := range checkPkgs {
			if p == nil || p.Types == nil {
				continue
			}
			ssaPkg := ctx.progSSA.Package(p.Types)
			if ssaPkg == nil {
				continue
			}
			addRoot(ssaPkg.Func("init"))
			exported, _ := formatExportRoots(ctx.progSSA, nil, p, goroot)
			for _, fn := range exported {
				addRoot(fn)
			}
			targetPath := altTargetPath[ssaPkg]
			for _, member := range ssaPkg.Members {
				fn, ok := member.(*ssa.Function)
				if !ok {
					continue
				}
				full := llvmgen.FullName(p.Types, fn.Name())
				addNamed(full, fn)
				if targetPath != "" {
					addNamed(targetPath+"."+fn.Name(), fn)
				}
				if asmSet[full] || (targetPath != "" && asmSet[targetPath+"."+fn.Name()]) {
					addRoot(fn)
				}
			}
		}
	}
	// Build directed stub -> provider edges from //go:linkname directives and
	// replaced non-additive AltPkg overlays. Any C/assembly linkname or
	// unmatched linkname into a loaded package stays conservatively rooted.
	linkProviders := make(map[*ssa.Function][]*ssa.Function)
	for trigger, providers := range extraProviders {
		linkProviders[trigger] = append(linkProviders[trigger], providers...)
	}
	if len(replacedPkgs) != 0 {
		altByRel := make(map[*ssa.Package]map[string]*ssa.Function, len(replacedPkgs))
		for fn := range ssautil.AllFunctions(ctx.progSSA) {
			if fn == nil || fn.Pkg == nil || len(fn.Blocks) == 0 {
				continue
			}
			if _, ok := altTargetPath[fn.Pkg]; !ok {
				continue
			}
			m := altByRel[fn.Pkg]
			if m == nil {
				m = make(map[string]*ssa.Function)
				altByRel[fn.Pkg] = m
			}
			m[fn.RelString(fn.Pkg.Pkg)] = fn
		}
		for fn := range ssautil.AllFunctions(ctx.progSSA) {
			if fn == nil || fn.Pkg == nil || len(fn.Blocks) != 0 {
				continue
			}
			altPkg, replaced := replacedPkgs[fn.Pkg]
			if !replaced || altPkg == nil {
				continue
			}
			if provider := altByRel[altPkg][fn.RelString(fn.Pkg.Pkg)]; provider != nil {
				linkProviders[fn] = append(linkProviders[fn], provider)
			}
		}
	}
	if ctx.prog != nil {
		// Group push- and pull-linknames by their canonical target symbol so
		// cross-package pairs (e.g. a user stub `//go:linkname f time.Time.abs`
		// paired with stdlib `//go:linkname legacyTimeTimeAbs time.Time.abs`)
		// wire stub -> provider on demand instead of unconditionally rooting
		// dead compatibility aliases when no stub exists in the closed program.
		type linkGroup struct {
			stubs     []*ssa.Function
			providers []*ssa.Function
			forced    bool
		}
		groups := make(map[string]*linkGroup)
		addGroup := func(key string) *linkGroup {
			g := groups[key]
			if g == nil {
				g = &linkGroup{}
				groups[key] = g
			}
			return g
		}
		addMembers := func(g *linkGroup, fns []*ssa.Function) {
			for _, fn := range fns {
				if len(fn.Blocks) == 0 {
					if !slices.Contains(g.stubs, fn) {
						g.stubs = append(g.stubs, fn)
					}
				} else if !slices.Contains(g.providers, fn) {
					g.providers = append(g.providers, fn)
				}
			}
		}
		for source, target := range ctx.prog.Linknames() {
			clean := strings.TrimPrefix(target, "go:")
			g := addGroup(clean)
			if strings.HasPrefix(clean, "C.") || asmSet[source] || asmSet[clean] {
				g.forced = true
			}
			addMembers(g, byName[source])
			addMembers(g, byName[clean])
		}
		for clean, g := range groups {
			if len(g.providers) == 0 {
				continue
			}
			if g.forced {
				for _, fn := range g.providers {
					addRoot(fn)
				}
				continue
			}
			if len(g.stubs) != 0 {
				for _, stub := range g.stubs {
					linkProviders[stub] = append(linkProviders[stub], g.providers...)
				}
				continue
			}
			// Only compiler-synthesized entry/runtime hooks can be called
			// without a Go stub or assembly reference in a closed program.
			targetPkg := linknamePackagePath(clean)
			if targetPkg == "" || targetPkg == "main" || targetPkg == "runtime" ||
				strings.HasPrefix(targetPkg, env.LLGoRuntimePkg) {
				for _, fn := range g.providers {
					addRoot(fn)
				}
			}
		}
	}
	if len(roots) == 0 {
		return nil
	}
	// A registration can be reached through a runtime overlay or linkname
	// stub. Recognize the stub while its call still carries the arguments.
	registrations := make(map[*ssa.Function]bool)
	for stub, providers := range linkProviders {
		if slices.ContainsFunc(providers, registersInitializerCallback) {
			registrations[stub] = true
		}
	}
	isRegistration := func(fn *ssa.Function) bool {
		return registrations[fn] || registersInitializerCallback(fn)
	}

	// A registration reachable as a host entry has no Go arguments to inspect.
	callbacksKnown := !slices.ContainsFunc(roots, isRegistration)
	seen := make(map[*ssa.Function]bool)
	for {
		result := rta.Analyze(roots, true)
		paths := initializerCallPaths(result.CallGraph, roots, nil)
		added := false
		for stub, providers := range linkProviders {
			if _, ok := result.Reachable[stub]; !ok {
				continue
			}
			for _, fn := range providers {
				// Only a new root can extend the fixpoint.
				added = addRoot(fn) || added
			}
		}
		hasRegistration := false
		for fn, info := range result.Reachable {
			if !isRegistration(fn) {
				continue
			}
			hasRegistration = true
			if info.AddrTaken {
				callbacksKnown = false
				break
			}
		}
		if callbacksKnown && hasRegistration {
			for fn := range paths {
				if seen[fn] {
					continue
				}
				seen[fn] = true
				for _, block := range fn.Blocks {
					for _, instr := range block.Instrs {
						call, ok := instr.(ssa.CallInstruction)
						if !ok || !isRegistration(call.Common().StaticCallee()) {
							continue
						}
						args := call.Common().Args
						if len(args) < 2 {
							callbacksKnown = false
							continue
						}
						target, known := initializerCallback(args[1])
						if !known {
							callbacksKnown = false
						} else {
							added = addRoot(target) || added
						}
					}
				}
			}
		}
		if !added {
			return &nativeReachabilityResult{roots: roots, paths: paths, callbacksKnown: callbacksKnown}
		}
	}
}

func linknamePackagePath(symbol string) string {
	slash := strings.LastIndexByte(symbol, '/')
	dot := strings.IndexByte(symbol[slash+1:], '.')
	if dot <= 0 {
		return ""
	}
	return symbol[:slash+1+dot]
}
