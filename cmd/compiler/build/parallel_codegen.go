// Copyright 2026 The XGo Authors (xgo.dev). All rights reserved.
// Use of this source code is governed by the Apache License, Version 2.0.

package build

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"sync"

	llabi "github.com/xgo-dev/llgo/cmd/compiler/abi"
	"github.com/xgo-dev/llgo/cmd/compiler/cl"
	"github.com/xgo-dev/llgo/cmd/compiler/goembed"
	"github.com/xgo-dev/llgo/cmd/compiler/llvmgen"
	llruntime "github.com/xgo-dev/llgo/runtime"
	gllvm "github.com/xgo-dev/llvm"
)

const parallelCodegenMaxCGUs = 6

var (
	errCGUInvariantFallback = errors.New("cgu shard invariant requires single-module fallback")
	cguAcquireExtraSlots    = acquireCGUExtraSlots
)

func countNativeObjectBuffers(bufs []packageArchiveBuffer) int {
	n := 0
	for _, b := range bufs {
		if b.name != packagePCLNMember {
			n++
		}
	}
	return n
}

func normalizeNativeActionBuffers(aPkg *aPackage, base string) bool {
	if len(aPkg.ObjBuffers) == 0 {
		return false
	}
	end := len(aPkg.ObjBuffers)
	if aPkg.ObjBuffers[end-1].name == packagePCLNMember {
		end--
	}
	if end == 0 {
		return false
	}
	if end == 1 && aPkg.ObjBuffers[0].name == base+".o" {
		aPkg.ObjBuffers[0].name = "_llgo_.o"
		return true
	}
	for i := range end {
		if aPkg.ObjBuffers[i].name != fmt.Sprintf("%s.%d.o", base, i) {
			return false
		}
	}
	for i := range end {
		aPkg.ObjBuffers[i].name = fmt.Sprintf("_llgo_.%d.o", i)
	}
	return true
}

// exportPackageObjects emits the native object buffer (or clang object path)
// for a single-module package compilation.
func exportPackageObjects(ctx *context, pkgPath, exportFile string, pkg llvmgen.Package) (string, []packageArchiveBuffer, error) {
	prepareWasmGCGlobals(pkg.Module(), pkg.Prog.GCRootsEnabled(), pkgPath+"/"+filepath.Base(exportFile), ctx.buildConf.goGlobalDCEEnabled())
	applyWASILTOFeatures(ctx, pkg.Module())
	applyEmscriptenEHFeature(ctx, pkg.Module())
	if !useInMemoryNativeCodegen(ctx) {
		path, err := exportObjectWithClang(ctx, pkgPath, exportFile, []byte(pkg.String()))
		return path, nil, err
	}
	if ctx.buildConf.CheckLLFiles || ctx.buildConf.GenLL {
		if err := dumpLLVMIRIfNeeded(ctx, pkgPath, exportFile, pkg.String()); err != nil {
			return "", nil, err
		}
	}
	buf, kind, err := emitObjectToMemoryBuffer(ctx.buildConf, ctx.prog, pkg.Module())
	if err != nil {
		return "", nil, err
	}
	name := filepath.Base(exportFile) + ".o"
	if ctx.shouldPrintCommands(false) {
		fmt.Fprintf(os.Stderr, "# compiling archive member %s for pkg: %s\n", name, pkgPath)
		fmt.Fprintf(os.Stderr, "# using %s\n", kind)
	}
	return "", []packageArchiveBuffer{{name: name, buffer: buf}}, nil
}

func acquireCGUExtraSlots(budget chan struct{}, maxExtra int) int {
	if budget == nil || maxExtra <= 0 {
		return 0
	}
	acquired := 0
	for acquired < maxExtra {
		select {
		case budget <- struct{}{}:
			acquired++
		default:
			return acquired
		}
	}
	return acquired
}

func releaseCGUExtraSlots(budget chan struct{}, count int) {
	for range count {
		<-budget
	}
}

// canShardIsolatedPackage reports whether task is an eligible pure-Go isolated
// package that can be partitioned into SSA-level codegen units before LLVM IR
// generation, lowering, optimization, and machine codegen.
func (ctx *context) canShardIsolatedPackage(task *packageBuildTask) bool {
	if ctx == nil || ctx.buildConf == nil || task == nil || task.pkg == nil || task.pkg.Package == nil {
		return false
	}
	conf := ctx.buildConf
	if conf.parallelism() <= 1 || ctx.codegenBudget == nil {
		return false
	}
	if ctx.mode != ModeBuild || conf.BuildMode != BuildModeExe {
		return false
	}
	if conf.ltoEnabled() || conf.Goarch == "wasm" || !useInMemoryNativeCodegen(ctx) {
		return false
	}
	if conf.CheckLLFiles || conf.GenLL || conf.deadcodeDropEnabled() || conf.packageMetaEnabled() {
		return false
	}
	if conf.Coverage != nil || conf.ModuleHook != nil {
		return false
	}
	if !task.isolated || task.kind != cl.PkgNormal {
		return false
	}
	aPkg := task.pkg
	if aPkg.CacheHit || aPkg.frontendOpaque != nil || aPkg.SSA == nil || aPkg.ExportFile == "" {
		return false
	}
	pkgPath := aPkg.PkgPath
	if aPkg.AltPkg != nil || isRuntimePkg(pkgPath) || pkgPath == "runtime" || pkgPath == "os" || llruntime.SkipToBuild(pkgPath) {
		return false
	}
	if len(aPkg.OtherFiles) != 0 {
		return false
	}
	if _, hasC := aPkg.Imports["C"]; hasC {
		return false
	}
	// Packages importing Python bindings record used Python symbols on each
	// module and load them in AfterInit (shard 0's init). Keep them single-CGU
	// so every Python symbol referenced in the package is loaded by init.
	for _, imp := range aPkg.Imports {
		if imp != nil && imp.Types != nil {
			if impKind, _ := cl.PkgKindOf(imp.Types); impKind == cl.PkgPyModule {
				return false
			}
		}
	}
	if flags, imports := collectGoCgoPragmas(aPkg.Syntax); len(flags)+len(imports) != 0 {
		return false
	}
	if aPkg.Types != nil && aPkg.Types.Scope().Lookup("LLGoFiles") != nil {
		return false
	}
	if sfiles := ctx.sfilesCache[aPkg.ID]; len(sfiles) != 0 {
		return false
	}
	if cgoPlan, err := aPkg.planCgo(ctx, aPkg.Package); err != nil ||
		len(cgoPlan.files) != 0 || len(cgoPlan.preambles) != 0 || len(cgoPlan.ldflags) != 0 {
		return false
	}
	if ctx.prog != nil {
		// Preloaded //export entries for package main are keyed by "main.<Func>"
		// (llvmgen.PathOf(pkg.Types)), whereas library packages use pkgPath.
		if ctx.prog.HasPackageExportsFor(pkgPath) {
			return false
		}
		if aPkg.Types != nil {
			if exportPath := llvmgen.PathOf(aPkg.Types); exportPath != pkgPath && ctx.prog.HasPackageExportsFor(exportPath) {
				return false
			}
			if len(ctx.prog.PackageLocalitiesFor(aPkg.Types)) != 0 {
				return false
			}
		}
	}
	return true
}

type cguShardState struct {
	session     backendSession
	shardCtx    *context
	lpkg        llvmgen.Package
	active      bool
	bcDigest    string
	buf         packageArchiveBuffer
	hasBuf      bool
	snap        *packageLinkSnapshot
	needRuntime bool
	needPyInit  bool
	pcln        objectPCLN
	err         error
}

func (s *cguShardState) disposeSession() {
	if s.active {
		s.session.prog.Dispose()
		s.active = false
		s.lpkg = nil
		s.shardCtx = nil
	}
}

func (s *cguShardState) disposeBuf() {
	if s.hasBuf {
		s.buf.buffer.Dispose()
		s.hasBuf = false
	}
}

// executeIsolatedPackageSharded attempts pre-llvmgen SSA-level CGU sharding
// for an eligible large pure-Go package. It returns (false, nil) when the
// package should run on the ordinary single-session isolated path.
func (ctx *context) executeIsolatedPackageSharded(task *packageBuildTask, verbose bool) (bool, error) {
	if !ctx.canShardIsolatedPackage(task) {
		return false, nil
	}
	aPkg := task.pkg
	maxShards := min(parallelCodegenMaxCGUs, ctx.buildConf.parallelism())
	plan := cl.PlanCGUShards(aPkg.SSA, ctx.conf.Fset, maxShards)
	if plan == nil || plan.ShardCount <= 1 {
		return false, nil
	}
	// Keep plan.ShardCount deterministic for a given package and -p so archive
	// contents and native archive action keys do not depend on scheduler timing
	// (including cold-to-warm transitions where extra==0 on the cold build);
	// idle budget tokens only control how many shards execute concurrently.
	extra := cguAcquireExtraSlots(ctx.codegenBudget, plan.ShardCount-1)
	if extra > 0 {
		defer releaseCGUExtraSlots(ctx.codegenBudget, extra)
	}
	shards := plan.ShardCount
	workers := 1 + extra

	pkgPath := aPkg.PkgPath
	if debugBuild || verbose && !ctx.buildConf.PrintPackages {
		fmt.Fprintln(os.Stderr, pkgPath)
	}
	if verbose && pkgExists(ctx.initial, aPkg.Package) {
		fmt.Fprintf(os.Stderr, "==> Compile %s\n", pkgPath)
	}

	embedMap, err := goembed.LoadDirectives(ctx.conf.Fset, aPkg.Syntax)
	if err != nil {
		return false, fmt.Errorf("load go:embed directives for %s failed: %w", pkgPath, err)
	}
	ctx.recordActualEmbedFiles(aPkg.Package, nil, embedMap)

	wantActionCache := false
	if !ctx.sourceDigests.mutated() {
		if dir, _ := ctx.nativeArchiveActionDir(task); dir != "" {
			wantActionCache = true
		}
	}

	states := make([]cguShardState, shards)
	defer func() {
		for i := range states {
			states[i].disposeSession()
		}
	}()
	disposeAllBuffers := func() {
		for i := range states {
			states[i].disposeBuf()
		}
	}

	runShards := func(fn func(shardIdx int)) {
		if workers <= 1 {
			for s := range shards {
				fn(s)
			}
			return
		}
		if workers >= shards {
			var wg sync.WaitGroup
			for s := 1; s < shards; s++ {
				wg.Add(1)
				go func(shardIdx int) {
					defer wg.Done()
					fn(shardIdx)
				}(s)
			}
			fn(0)
			wg.Wait()
			return
		}
		jobs := make(chan int, shards)
		for s := range shards {
			jobs <- s
		}
		close(jobs)
		var wg sync.WaitGroup
		for range workers - 1 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for s := range jobs {
					fn(s)
				}
			}()
		}
		for s := range jobs {
			fn(s)
		}
		wg.Wait()
	}

	// Phase 1: Lower all K shards from Go SSA to isolated LLVM modules in parallel.
	runShards(func(shardIdx int) {
		em := goembed.VarMap{}
		if shardIdx == 0 {
			em = embedMap
		}
		ctx.lowerCGUShard(&states[shardIdx], aPkg, plan, shardIdx, em, wantActionCache)
	})

	if fallback, firstErr := checkCGUShardErrors(states); firstErr != nil {
		return false, firstErr
	} else if fallback {
		return false, nil
	}

	task.trace.setArg("llvm_module_prepared", true)

	// Check the content-addressed native archive action cache across all K
	// pre-optimization bitcode digests before running LLVM optimization/codegen.
	action := ""
	if wantActionCache {
		digests := make([]string, shards)
		for i := range states {
			digests[i] = states[i].bcDigest
		}
		action = ctx.nativeArchiveActionSharded(task, states[0].lpkg.Prog, digests)
		if action != "" {
			snaps := make([]*packageLinkSnapshot, shards)
			var needRt, needPyInit bool
			for i := range states {
				snaps[i] = snapshotLLVMGenPackage(states[i].lpkg)
				needRt = needRt || states[i].lpkg.NeedRuntime
				needPyInit = needPyInit || states[i].lpkg.NeedPyInit
			}
			if restoreNativeArchiveActionSharded(aPkg, action, snaps) {
				if task.needsRuntimeSignals() {
					aPkg.setNeedRuntimeOrPyInit(needRt, needPyInit)
				}
				task.trace.setArg("native_archive_action_hit", true)
				task.trace.setArg("cgu_shards", shards)
				return true, nil
			}
		}
	}

	// Phase 2: Run LLVM optimization, lowering, and machine codegen in parallel.
	task.trace.setArg("llvm_codegen_started", true)
	runShards(func(shardIdx int) {
		finishCGUShard(&states[shardIdx], aPkg, plan, shardIdx, shardIdx == 0)
	})

	if fallback, firstErr := checkCGUShardErrors(states); firstErr != nil {
		disposeAllBuffers()
		return false, firstErr
	} else if fallback {
		disposeAllBuffers()
		return false, nil
	}

	bufs := make([]packageArchiveBuffer, 0, shards+1)
	snaps := make([]*packageLinkSnapshot, 0, shards)
	pclns := make([]objectPCLN, 0, shards)
	var needRt, needPyInit bool
	for i := range states {
		bufs = append(bufs, states[i].buf)
		states[i].hasBuf = false
		if states[i].snap != nil {
			snaps = append(snaps, states[i].snap)
		}
		pclns = append(pclns, states[i].pcln)
		needRt = needRt || states[i].needRuntime
		needPyInit = needPyInit || states[i].needPyInit
	}
	aPkg.ObjBuffers = append(aPkg.ObjBuffers, bufs...)
	if ctx.buildConf.PCLNMode != PCLNNone {
		if err := emitPackagePCLNData(ctx, states[0].lpkg, aPkg, mergeObjectPCLN(pclns)); err != nil {
			return false, err
		}
	}
	aPkg.linkSnapshot = mergePackageLinkSnapshots(snaps)
	if task.needsRuntimeSignals() {
		aPkg.setNeedRuntimeOrPyInit(needRt, needPyInit)
	}
	task.trace.setArg("cgu_shards", shards)
	if action != "" && len(aPkg.ObjFiles) == 0 && normalizeNativeActionBuffers(aPkg, filepath.Base(aPkg.ExportFile)) {
		task.nativeAction = action
	}
	if debugBuild || verbose {
		fmt.Fprintf(os.Stderr, "==> Export %s: %s\n", pkgPath, aPkg.ExportFile)
	}
	return true, nil
}

func checkCGUShardErrors(states []cguShardState) (fallback bool, firstErr error) {
	for i := range states {
		if states[i].err != nil {
			if errors.Is(states[i].err, errCGUInvariantFallback) {
				fallback = true
			} else if firstErr == nil {
				firstErr = states[i].err
			}
		}
	}
	return fallback, firstErr
}

func (ctx *context) lowerCGUShard(st *cguShardState, aPkg *aPackage, plan *cl.CGUPlan, shardIdx int, embedMap goembed.VarMap, computeDigest bool) {
	session := ctx.newBackendSession()
	st.session = session
	st.active = true
	defer func() {
		if r := recover(); r != nil {
			if recovered, ok := r.(error); ok {
				st.err = recovered
			} else {
				st.err = fmt.Errorf("cgu shard %d of %s panicked during lowering: %v", shardIdx, aPkg.PkgPath, r)
			}
			st.disposeSession()
		}
	}()

	shardCtx := ctx.newBackendTask(session)
	st.shardCtx = shardCtx

	options := shardCtx.frontendOptions
	options.DeclarationsOnly = false
	options.CExportWrappers = needsCExportWrappers(shardCtx, aPkg)
	options.StaticByteArrays = aPkg.staticByteArrays
	options.GuardedInitializers = aPkg.guardedInitializers
	options.CGUShard = &cl.CGUShard{
		Plan:  plan,
		Index: shardIdx,
	}

	ret, externs, err := cl.NewPackageExWithEmbedMetaOptions(
		shardCtx.prog, shardCtx.callerTracking, shardCtx.patches, aPkg.rewriteVars,
		aPkg.SSA, aPkg.Syntax, embedMap, false, options,
	)
	if err != nil {
		st.err = err
		st.disposeSession()
		return
	}
	if len(externs) != 0 || ret.NeedPyInit || len(ret.ExportFuncs()) != 0 {
		st.err = errCGUInvariantFallback
		st.disposeSession()
		return
	}
	st.lpkg = ret
	if computeDigest {
		bc := gllvm.WriteBitcodeToMemoryBuffer(ret.Module())
		st.bcDigest = digestBytes(bc.Bytes())
		bc.Dispose()
	}
}

func finishCGUShard(st *cguShardState, aPkg *aPackage, plan *cl.CGUPlan, shardIdx int, keepSession bool) {
	defer func() {
		if r := recover(); r != nil {
			st.disposeBuf()
			if recovered, ok := r.(error); ok {
				st.err = recovered
			} else {
				st.err = fmt.Errorf("cgu shard %d of %s panicked during codegen: %v", shardIdx, aPkg.PkgPath, r)
			}
		}
		if !keepSession || st.err != nil {
			st.disposeSession()
		}
	}()

	shardCtx := st.shardCtx
	ret := st.lpkg
	pkgPath := aPkg.PkgPath
	mod := ret.Module()

	lowerLargeAggregates(shardCtx.prog, mod)
	if err := optimizeHeapAllocations(shardCtx, pkgPath, mod); err != nil {
		st.err = err
		return
	}
	shardCtx.cTransformer.LowerGoABI(ret.Path(), mod)
	if err := ret.SpecializeSIMD(); err != nil {
		st.err = fmt.Errorf("%s: %w", pkgPath, err)
		return
	}
	lowerAggregateCopies(shardCtx.prog.TargetData(), mod, llabi.AggregateLoweringConfig{
		GoWordSize: shardCtx.prog.GoWordSize(),
		GCRoots:    shardCtx.prog.GCRootsEnabled(),
		Wasm:       false,
	})
	applySizeOptimizationAttributes(mod, shardCtx.buildConf.OptLevel)
	if err := optimizeLLVMModule(shardCtx, pkgPath, mod); err != nil {
		st.err = err
		return
	}
	if err := optimizePostInlineHeapAllocations(shardCtx, pkgPath, mod); err != nil {
		st.err = err
		return
	}
	emitFuncInfoEntrySites(shardCtx, ret)
	ret.ApplyTargetBaseline()

	if err := verifyCGUShardModule(mod, shardIdx, plan.AnchorSym); err != nil {
		st.err = err
		return
	}

	buf, kind, err := emitObjectToMemoryBuffer(shardCtx.buildConf, shardCtx.prog, mod)
	if err != nil {
		st.err = fmt.Errorf("export object shard %d of %s failed: %w", shardIdx, pkgPath, err)
		return
	}
	name := fmt.Sprintf("%s.%d.o", filepath.Base(aPkg.ExportFile), shardIdx)
	if shardCtx.shouldPrintCommands(false) {
		fmt.Fprintf(os.Stderr, "# compiling archive member %s for pkg: %s\n", name, pkgPath)
		fmt.Fprintf(os.Stderr, "# using %s\n", kind)
	}

	st.buf = packageArchiveBuffer{name: name, buffer: buf}
	st.hasBuf = true
	st.snap = snapshotLLVMGenPackage(ret)
	st.needRuntime = ret.NeedRuntime
	st.needPyInit = ret.NeedPyInit
	if shardCtx.buildConf.PCLNMode != PCLNNone {
		st.pcln = collectModuleObjectPCLN(mod)
	}
}

// verifyCGUShardModule asserts lightweight structural invariants before object
// emission: no unexpected global constructors/destructors, and the archive
// anchor symbol is defined in shard 0 and declared externally in shards 1..K-1.
func verifyCGUShardModule(mod gllvm.Module, shardIdx int, anchorSym string) error {
	if moduleHasActiveGlobalCtorOrDtor(mod) {
		return errCGUInvariantFallback
	}
	if anchorSym != "" {
		g := mod.NamedGlobal(anchorSym)
		if g.IsNil() {
			return fmt.Errorf("cgu shard %d missing archive anchor %s", shardIdx, anchorSym)
		}
		if shardIdx == 0 && g.IsDeclaration() {
			return fmt.Errorf("cgu shard 0 archive anchor %s must be defined", anchorSym)
		}
		if shardIdx > 0 && !g.IsDeclaration() {
			return fmt.Errorf("cgu shard %d archive anchor %s must be external declaration", shardIdx, anchorSym)
		}
	}
	return nil
}

func moduleHasActiveGlobalCtorOrDtor(mod gllvm.Module) bool {
	for _, name := range [...]string{"llvm.global_ctors", "llvm.global_dtors"} {
		g := mod.NamedGlobal(name)
		if g.IsNil() || g.IsDeclaration() {
			continue
		}
		init := g.Initializer()
		if init.IsNil() || !init.IsAConstantAggregateZero().IsNil() {
			continue
		}
		if init.IsAConstantArray().IsNil() || init.OperandsCount() > 0 {
			return true
		}
	}
	return false
}

func snapshotLLVMGenPackage(lpkg llvmgen.Package) *packageLinkSnapshot {
	if lpkg == nil {
		return nil
	}
	abiSymbols := make(map[string]none)
	for g := lpkg.Module().FirstGlobal(); !g.IsNil(); g = gllvm.NextGlobal(g) {
		if g.IsDeclaration() {
			continue
		}
		name := g.Name()
		if len(name) >= len(cl.CGUAnchorPrefix) && name[:len(cl.CGUAnchorPrefix)] == cl.CGUAnchorPrefix {
			continue
		}
		abiSymbols[name] = none{}
	}
	snap := &packageLinkSnapshot{
		needAbiInit:     lpkg.NeedAbiInit,
		methodByIndex:   make(map[int]none, len(lpkg.MethodByIndex)),
		methodByName:    make(map[string]none, len(lpkg.MethodByName)),
		abiSymbols:      abiSymbols,
		abiTypes:        append([]llvmgen.AbiTypeInfo(nil), lpkg.Prog.AbiTypes()...),
		hasLocalExports: hasLocalCExports(lpkg),
		cExports:        packageCExportDeclarations(lpkg),
	}
	for index := range lpkg.MethodByIndex {
		snap.methodByIndex[index] = none{}
	}
	for name := range lpkg.MethodByName {
		snap.methodByName[name] = none{}
	}
	return snap
}

func mergePackageLinkSnapshots(snaps []*packageLinkSnapshot) *packageLinkSnapshot {
	merged := &packageLinkSnapshot{
		methodByIndex: make(map[int]none),
		methodByName:  make(map[string]none),
		abiSymbols:    make(map[string]none),
	}
	seenAbiTypes := make(map[string]none)
	seenCExports := make(map[string]none)
	for _, snap := range snaps {
		if snap == nil {
			continue
		}
		merged.needAbiInit |= snap.needAbiInit
		merged.hasLocalExports = merged.hasLocalExports || snap.hasLocalExports
		for idx := range snap.methodByIndex {
			merged.methodByIndex[idx] = none{}
		}
		for name := range snap.methodByName {
			merged.methodByName[name] = none{}
		}
		for sym := range snap.abiSymbols {
			merged.abiSymbols[sym] = none{}
		}
		for _, info := range snap.abiTypes {
			if _, ok := seenAbiTypes[info.Name]; ok {
				continue
			}
			seenAbiTypes[info.Name] = none{}
			merged.abiTypes = append(merged.abiTypes, info)
		}
		for _, exp := range snap.cExports {
			key := exp.goName + "\x00" + exp.cName
			if _, ok := seenCExports[key]; ok {
				continue
			}
			seenCExports[key] = none{}
			merged.cExports = append(merged.cExports, exp)
		}
	}
	sort.Slice(merged.abiTypes, func(i, j int) bool {
		return merged.abiTypes[i].Name < merged.abiTypes[j].Name
	})
	return merged
}

func mergeObjectPCLN(parts []objectPCLN) objectPCLN {
	var merged objectPCLN
	seenFuncs := make(map[string]none)
	seenLines := make(map[uint64]none)
	for _, part := range parts {
		for _, f := range part.Functions {
			if f.Symbol == "" {
				continue
			}
			if _, ok := seenFuncs[f.Symbol]; ok {
				continue
			}
			seenFuncs[f.Symbol] = none{}
			merged.Functions = append(merged.Functions, f)
		}
		for _, l := range part.Lines {
			if l.ID == 0 || l.Symbol == "" {
				continue
			}
			if _, ok := seenLines[l.ID]; ok {
				continue
			}
			seenLines[l.ID] = none{}
			merged.Lines = append(merged.Lines, l)
		}
	}
	sort.Slice(merged.Functions, func(i, j int) bool {
		return merged.Functions[i].Symbol < merged.Functions[j].Symbol
	})
	sort.Slice(merged.Lines, func(i, j int) bool {
		if merged.Lines[i].Symbol != merged.Lines[j].Symbol {
			return merged.Lines[i].Symbol < merged.Lines[j].Symbol
		}
		if merged.Lines[i].Line != merged.Lines[j].Line {
			return merged.Lines[i].Line < merged.Lines[j].Line
		}
		return merged.Lines[i].ID < merged.Lines[j].ID
	})
	return merged
}
