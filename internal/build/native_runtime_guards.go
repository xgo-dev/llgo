package build

import (
	"fmt"
	"go/token"
	"os"
	"slices"
	"strings"

	"github.com/xgo-dev/llgo/cl"
	"github.com/xgo-dev/llgo/internal/env"
	"github.com/xgo-dev/llgo/internal/packages"
	llruntime "github.com/xgo-dev/llgo/runtime"
	llssa "github.com/xgo-dev/llgo/ssa"
	gllvm "github.com/xgo-dev/llvm"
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
	cpuInitNeededMember        = "llgoCPUInitNeeded"
	cpuInitNeededGuard         = "internal/cpu." + cpuInitNeededMember
	runtimeCPUFeaturesSymbol   = llssa.PkgRuntime + ".CPUFeatures"
)

// configureNativeRuntimeGuards specializes link-time guards for closed native
// executables while keeping shared package archives (runtime.a, os.a,
// internal/cpu.a) identical and cache-reusable across all programs.
func configureNativeRuntimeGuards(ctx *context, goroot string, omitted []cl.OptionalInitializer,
	assembly []string, blankImports map[string]bool, isSymbolRoot func(string) bool) {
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
		// multi-goroutine traceback edges so downstream guards (such as
		// internal/cpu) do not see dead internal/sync -> atomic paths.
		restoreSingle := omitDisabledNativeRuntimeBodies(ctx)
		defer restoreSingle()
		analysisRoots, result = nativeReachabilityFixpoint(ctx, goroot, assembly, replacedPkgs)
		if result == nil {
			return
		}
	}
	if cpuRoots, cpuResult, ok := configureNativeCPUInit(ctx, goroot, assembly, blankImports, isSymbolRoot, replacedPkgs); ok {
		analysisRoots, result = cpuRoots, cpuResult
	}
	if envPkg := environmentSyscallPackage(ctx.progSSA); envPkg != nil &&
		!slices.Contains(ctx.initializerGuardsOff, wasiEnvironmentNeededGuard) {
		configureWASIEnvironmentSnapshot(ctx, envPkg, analysisRoots, result, nil, isSymbolRoot)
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

func configureNativeCPUInit(ctx *context, goroot string,
	assembly []string, blankImports map[string]bool, isSymbolRoot func(string) bool,
	replacedPkgs map[*ssa.Package]*ssa.Package) ([]*ssa.Function, *rta.Result, bool) {
	if blankImports["internal/cpu"] || ctx.progSSA.ImportedPackage("simd/archsimd") != nil {
		return nil, nil, false
	}
	cpuPkg := ctx.progSSA.ImportedPackage("internal/cpu")
	if cpuPkg == nil || cpuPkg.Members[cpuInitNeededMember] == nil {
		return nil, nil, false
	}
	if ctx.prog != nil {
		for source, target := range ctx.prog.Linknames() {
			clean := strings.TrimPrefix(strings.TrimPrefix(target, "go:"), "C.")
			if strings.HasPrefix(source, "internal/cpu.") {
				if source == cpuInitNeededGuard {
					return nil, nil, false
				}
				continue
			}
			// Go stdlib runtime/os_*.go declares push linknames supplying OS
			// probe helpers to internal/cpu; LLGo replaces stdlib runtime with
			// runtime/internal/lib/runtime and provides these in _patch/internal/cpu.
			if source == "runtime.internal_cpu_sysctlbynameInt32" ||
				source == "runtime.internal_cpu_sysctlbynameBytes" ||
				source == "runtime.cpu_isProcessorFeaturePresent" {
				continue
			}
			if strings.HasPrefix(clean, "internal/cpu.") || clean == runtimeCPUFeaturesSymbol {
				return nil, nil, false
			}
		}
	}
	// Hide internal/cpu's own init functions while proving that nothing
	// outside internal/cpu observes CPU flags, so internal/cpu.Initialize's
	// indirect doDerived callback cannot self-root dead functions.
	type savedInit struct {
		fn     *ssa.Function
		blocks []*ssa.BasicBlock
	}
	var hiddenInits []savedInit
	for _, member := range cpuPkg.Members {
		fn, ok := member.(*ssa.Function)
		if ok && (fn.Name() == "init" || strings.HasPrefix(fn.Name(), "init#")) && len(fn.Blocks) != 0 {
			hiddenInits = append(hiddenInits, savedInit{fn, fn.Blocks})
			fn.Blocks = nil
		}
	}
	defer func() {
		for _, item := range hiddenInits {
			item.fn.Blocks = item.blocks
		}
	}()
	roots, result := nativeReachabilityFixpoint(ctx, goroot, assembly, replacedPkgs)
	if result == nil {
		return nil, nil, false
	}
	hasAsmCPU := false
	for _, sym := range assembly {
		if strings.HasPrefix(sym, "internal/cpu.") || sym == runtimeCPUFeaturesSymbol {
			hasAsmCPU = true
			break
		}
	}
	if hasAsmCPU && nativeAsmReferencesCPU(ctx, roots, result) {
		return nil, nil, false
	}
	cpuInit := cpuPkg.Func("init")
	rtInternalPkg := ctx.progSSA.ImportedPackage(llssa.PkgRuntime)
	var cpuFeaturesGlobal *ssa.Global
	var simdHasAVX, requireSIMD *ssa.Function
	if rtInternalPkg != nil {
		cpuFeaturesGlobal, _ = rtInternalPkg.Members["CPUFeatures"].(*ssa.Global)
		simdHasAVX = rtInternalPkg.Func("SIMDHasAVX")
		requireSIMD = rtInternalPkg.Func("RequireSIMD")
	}

	// Collect package globals that are actually read by any reachable function
	// (or externally referenced via linkname/assembly), so dead package-init
	// copies such as internal/runtime/sys.DITSupported = cpu.ARM64.HasDIT do
	// not keep internal/cpu probing alive when nothing reads the destination.
	readGlobals := make(map[*ssa.Global]bool)
	var operands [8]*ssa.Value
	for fn := range result.Reachable {
		if fn.Pkg == cpuPkg || !hasCallPath(result.CallGraph, roots, fn, nil) {
			continue
		}
		for _, block := range fn.Blocks {
			for _, inst := range block.Instrs {
				if _, debug := inst.(*ssa.DebugRef); debug {
					continue
				}
				store, isStore := inst.(*ssa.Store)
				for _, operand := range inst.Operands(operands[:0]) {
					if operand == nil || *operand == nil {
						continue
					}
					if g, ok := (*operand).(*ssa.Global); ok {
						if isStore && store.Addr == g {
							continue
						}
						readGlobals[g] = true
					}
				}
			}
		}
	}
	isExternalGlobal := func(g *ssa.Global) bool {
		if g == nil || g.Pkg == nil || g.Pkg.Pkg == nil {
			return true
		}
		return isSymbolRoot != nil && isSymbolRoot(llssa.FullName(g.Pkg.Pkg, g.Name()))
	}

	for fn := range result.Reachable {
		if fn.Pkg == cpuPkg || !hasCallPath(result.CallGraph, roots, fn, nil) {
			continue
		}
		for _, block := range fn.Blocks {
			for _, inst := range block.Instrs {
				if _, debug := inst.(*ssa.DebugRef); debug {
					continue
				}
				for _, operand := range inst.Operands(operands[:0]) {
					if operand == nil || *operand == nil {
						continue
					}
					switch v := (*operand).(type) {
					case *ssa.Global:
						if v.Pkg == cpuPkg || (cpuFeaturesGlobal != nil && v == cpuFeaturesGlobal) {
							if isDeadCPUInitGlobalStore(fn, inst, readGlobals, isExternalGlobal) {
								continue
							}
							return nil, nil, false
						}
					case *ssa.Function:
						if (v.Pkg == cpuPkg && v != cpuInit) ||
							(simdHasAVX != nil && v == simdHasAVX) ||
							(requireSIMD != nil && v == requireSIMD) {
							return nil, nil, false
						}
					}
				}
			}
		}
	}
	ctx.initializerGuardsOff = append(ctx.initializerGuardsOff, cpuInitNeededGuard)
	if ctx.buildConf.Verbose || ctx.buildConf.PrintCommands {
		fmt.Fprintln(os.Stderr, "llgo: omit unobserved internal/cpu initialization")
	}
	return roots, result, true
}

func isDeadCPUInitGlobalStore(fn *ssa.Function, inst ssa.Instruction, readGlobals map[*ssa.Global]bool, isExternalGlobal func(*ssa.Global) bool) bool {
	if fn == nil || (fn.Name() != "init" && !strings.HasPrefix(fn.Name(), "init#")) {
		return false
	}
	var walk func(ssa.Instruction, int) bool
	walk = func(cur ssa.Instruction, depth int) bool {
		if depth > 8 {
			return false
		}
		switch cur := cur.(type) {
		case *ssa.Store:
			dst, ok := cur.Addr.(*ssa.Global)
			return ok && dst.Pkg == fn.Pkg && !readGlobals[dst] && !isExternalGlobal(dst)
		case *ssa.FieldAddr, *ssa.IndexAddr, *ssa.Convert, *ssa.ChangeType:
			val := cur.(ssa.Value)
			refs := val.Referrers()
			if refs == nil || len(*refs) == 0 {
				return false
			}
			for _, ref := range *refs {
				if _, debug := ref.(*ssa.DebugRef); debug {
					continue
				}
				if !walk(ref, depth+1) {
					return false
				}
			}
			return true
		case *ssa.UnOp:
			if cur.Op != token.MUL {
				return false
			}
			refs := cur.Referrers()
			if refs == nil || len(*refs) == 0 {
				return false
			}
			for _, ref := range *refs {
				if _, debug := ref.(*ssa.DebugRef); debug {
					continue
				}
				if !walk(ref, depth+1) {
					return false
				}
			}
			return true
		default:
			return false
		}
	}
	return walk(inst, 0)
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

// nativeAsmReferencesCPU checks whether any reachable (or non-Go-stub) Plan 9
// assembly function in the closed program references internal/cpu globals or
// runtime.CPUFeatures. Unreachable stdlib assembly helpers such as
// internal/runtime/sys.EnableDIT do not observe CPU flags at runtime.
func nativeAsmReferencesCPU(ctx *context, roots []*ssa.Function, result *rta.Result) bool {
	for _, entry := range ctx.pkgByID {
		var checkPkgs []*packages.Package
		if entry.AltPkg == nil || llruntime.HasAdditiveAltPkg(entry.PkgPath) {
			checkPkgs = append(checkPkgs, entry.Package)
		}
		if entry.AltPkg != nil && entry.AltPkg.Package != nil {
			checkPkgs = append(checkPkgs, entry.AltPkg.Package)
		}
		for _, pkg := range checkPkgs {
			if pkg == nil || pkg.PkgPath == "internal/cpu" {
				continue
			}
			files, err := compiledPkgSFiles(ctx, pkg)
			if err != nil {
				return true
			}
			if len(files) == 0 {
				continue
			}
			ssaPkg := ctx.progSSA.Package(pkg.Types)
			for _, path := range files {
				mod, err := translatePruningAssembly(ctx, pkg, path)
				if err != nil {
					return true
				}
				if mod.IsNil() {
					continue
				}
				refs := asmModuleReferencesReachableCPU(mod, pkg, ssaPkg, roots, result)
				mod.Dispose()
				if refs {
					return true
				}
			}
		}
	}
	return false
}

func asmModuleReferencesReachableCPU(mod gllvm.Module, pkg *packages.Package, ssaPkg *ssa.Package, roots []*ssa.Function, result *rta.Result) bool {
	var cpuGlobals []gllvm.Value
	for global := mod.FirstGlobal(); !global.IsNil(); global = gllvm.NextGlobal(global) {
		name := global.Name()
		if strings.HasPrefix(name, "internal/cpu.") || name == runtimeCPUFeaturesSymbol {
			cpuGlobals = append(cpuGlobals, global)
		}
	}
	if len(cpuGlobals) == 0 {
		return false
	}
	for fn := mod.FirstFunction(); !fn.IsNil(); fn = gllvm.NextFunction(fn) {
		if fn.IsDeclaration() || !llvmFuncUsesAnyValue(fn, cpuGlobals) {
			continue
		}
		// Match the assembly function back to its Go SSA declaration. If no
		// Go stub exists (assembly-only entry) or the stub is reachable, keep
		// internal/cpu initialization conservatively.
		if ssaPkg == nil || pkg.Types == nil {
			return true
		}
		prefix := llssa.FullName(pkg.Types, "")
		goName, ok := strings.CutPrefix(fn.Name(), prefix)
		if !ok {
			return true
		}
		ssaFn := ssaPkg.Func(goName)
		if ssaFn == nil {
			return true
		}
		if _, reached := result.Reachable[ssaFn]; reached && hasCallPath(result.CallGraph, roots, ssaFn, nil) {
			return true
		}
	}
	return false
}

func llvmFuncUsesAnyValue(fn gllvm.Value, targets []gllvm.Value) bool {
	for bb := fn.FirstBasicBlock(); !bb.IsNil(); bb = gllvm.NextBasicBlock(bb) {
		for inst := bb.FirstInstruction(); !inst.IsNil(); inst = gllvm.NextInstruction(inst) {
			if llvmValueUsesAny(inst, targets) {
				return true
			}
		}
	}
	return false
}

func llvmValueUsesAny(val gllvm.Value, targets []gllvm.Value) bool {
	n := val.OperandsCount()
	for i := 0; i < n; i++ {
		op := val.Operand(i)
		for _, target := range targets {
			if op == target {
				return true
			}
		}
		if !op.IsAConstantExpr().IsNil() && llvmValueUsesAny(op, targets) {
			return true
		}
	}
	return false
}
