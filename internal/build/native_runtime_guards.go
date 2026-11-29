package build

import (
	"fmt"
	"os"
	"slices"
	"strings"

	"github.com/xgo-dev/llgo/cl"
	"github.com/xgo-dev/llgo/internal/env"
	"github.com/xgo-dev/llgo/internal/packages"
	llruntime "github.com/xgo-dev/llgo/runtime"
	llssa "github.com/xgo-dev/llgo/ssa"
	"golang.org/x/tools/go/callgraph/rta"
	"golang.org/x/tools/go/ssa"
	"golang.org/x/tools/go/ssa/ssautil"
)

const (
	nativeMultiGoroutineMember = "llgoNativeMultiGoroutine"
	nativeMultiGoroutineGuard  = "runtime." + nativeMultiGoroutineMember
	runtimeMultiThreadMember   = "llgoRuntimeMultiThread"
	runtimeMultiThreadGuard    = llssa.PkgRuntime + "." + runtimeMultiThreadMember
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
	// internal/cpu.Initialize always runs at startup so GODEBUG=cpu.*
	// diagnostics remain intact, but its package-local doDerived() indirect
	// call cannot target functions outside internal/cpu; omit its body during
	// RTA so unrelated address-taken func() callbacks (e.g. time.initLocal)
	// are not spuriously rooted.
	restoreCPU := omitInternalCPUDoDerivedRTA(ctx, goroot, isSymbolRoot)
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
	analysisRoots, result := nativeReachabilityFixpoint(ctx, goroot, assembly, replacedPkgs)
	if result == nil {
		return
	}
	if configureNativeSingleGoroutine(ctx, analysisRoots, result, assembly, isSymbolRoot) {
		// Recompute reachability without the newly-omitted stdout mutex and
		// multi-goroutine traceback edges before checking downstream guards.
		restoreSingle := omitDisabledNativeRuntimeBodies(ctx)
		defer restoreSingle()
		analysisRoots, result = nativeReachabilityFixpoint(ctx, goroot, assembly, replacedPkgs)
		if result == nil {
			return
		}
	}
	if envPkg := environmentSyscallPackage(ctx.progSSA); envPkg != nil &&
		!slices.Contains(ctx.initializerGuardsOff, wasiEnvironmentNeededGuard) {
		configureWASIEnvironmentSnapshot(ctx, envPkg, analysisRoots, result, nil, isSymbolRoot)
	}
}

func omitInternalCPUDoDerivedRTA(ctx *context, goroot string, isSymbolRoot func(string) bool) func() {
	if ctx == nil || ctx.progSSA == nil {
		return func() {}
	}
	if isSymbolRoot != nil && isSymbolRoot("internal/cpu.doDerived") {
		return func() {}
	}
	cpuPkg := ctx.progSSA.ImportedPackage("internal/cpu")
	if cpuPkg == nil || cpuPkg.Pkg == nil {
		return func() {}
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
			return func() {}
		}
	}
	for _, imp := range cpuPkg.Pkg.Imports() {
		if imp.Path() != "unsafe" {
			return func() {}
		}
	}
	initFn := cpuPkg.Func("Initialize")
	if initFn == nil || len(initFn.Blocks) == 0 {
		return func() {}
	}
	for _, block := range initFn.Blocks {
		for _, inst := range block.Instrs {
			if _, ok := inst.(*ssa.Go); ok {
				return func() {}
			}
		}
	}
	blocks := initFn.Blocks
	initFn.Blocks = nil
	return func() { initFn.Blocks = blocks }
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
	return func() {
		for _, item := range hidden {
			item.fn.Blocks = item.blocks
		}
	}
}

func configureNativeSingleGoroutine(ctx *context, roots []*ssa.Function, result *rta.Result,
	assembly []string, isSymbolRoot func(string) bool) bool {
	rtPkg := ctx.progSSA.ImportedPackage("runtime")
	rtLibPkg := ctx.progSSA.ImportedPackage(env.LLGoRuntimePkg + "/internal/lib/runtime")
	rtInternalPkg := ctx.progSSA.ImportedPackage(llssa.PkgRuntime)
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
			return false
		}
	}
	for _, sym := range assembly {
		if isNativeThreadSpawnSymbol(sym) {
			return false
		}
	}
	if ctx.prog != nil {
		for source, target := range ctx.prog.Linknames() {
			clean := strings.TrimPrefix(strings.TrimPrefix(target, "go:"), "C.")
			if isNativeThreadSpawnSymbol(clean) && !strings.HasPrefix(source, env.LLGoRuntimePkg+"/") && !strings.HasPrefix(source, "runtime.") {
				return false
			}
		}
	}
	for fn := range result.Reachable {
		if !hasCallPath(result.CallGraph, roots, fn, nil) {
			continue
		}
		if isNativeConcurrentFunction(fn) {
			return false
		}
		for _, block := range fn.Blocks {
			for _, inst := range block.Instrs {
				switch inst := inst.(type) {
				case *ssa.Go:
					return false
				case ssa.CallInstruction:
					if callee := inst.Common().StaticCallee(); isNativeConcurrentFunction(callee) {
						return false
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
	case llssa.PkgRuntime:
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

// nativeReachabilityFixpoint computes reachability for a closed native
// executable by activating Go //go:linkname providers (such as
// runtime.newTimer -> time.newTimer or os.net_newUnixFile -> net.newUnixFile)
// on demand when their linked stub is actually reached, instead of rooting
// every stdlib/runtime linkname provider unconditionally.
func nativeReachabilityFixpoint(ctx *context, goroot string, assembly []string,
	replacedPkgs map[*ssa.Package]*ssa.Package) ([]*ssa.Function, *rta.Result) {
	if ctx == nil || ctx.progSSA == nil {
		return nil, nil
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
	addRoot := func(fn *ssa.Function) {
		if fn == nil || len(fn.Blocks) == 0 || seenRoot[fn] {
			return
		}
		seenRoot[fn] = true
		roots = append(roots, fn)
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
				full := llssa.FullName(p.Types, fn.Name())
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
		return nil, nil
	}
	for {
		result := rta.Analyze(roots, true)
		added := false
		for stub, providers := range linkProviders {
			if _, ok := result.Reachable[stub]; !ok {
				continue
			}
			for _, fn := range providers {
				if !seenRoot[fn] {
					addRoot(fn)
					added = true
				}
			}
		}
		if !added {
			return roots, result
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
