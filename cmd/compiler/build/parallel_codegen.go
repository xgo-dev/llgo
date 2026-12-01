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

var errCGUInvariantFallback = errors.New("cgu shard invariant requires single-module fallback")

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
		if ctx.prog.HasPackageExportsFor(pkgPath) || len(ctx.prog.PackageLocalitiesFor(aPkg.Types)) != 0 {
			return false
		}
	}
	return true
}

type cguShardResult struct {
	buf         packageArchiveBuffer
	hasBuf      bool
	snap        *packageLinkSnapshot
	needRuntime bool
	needPyInit  bool
	pcln        objectPCLN
	err         error

	// Retained only for shard 0 so the coordinator can emit __llgo_pcln.o
	// without allocating an extra LLVMContext/TargetMachine.
	session *backendSession
	lpkg    llvmgen.Package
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
	extra := acquireCGUExtraSlots(ctx.codegenBudget, plan.ShardCount-1)
	if extra <= 0 {
		return false, nil
	}
	released := 0
	defer func() {
		if rem := extra - released; rem > 0 {
			releaseCGUExtraSlots(ctx.codegenBudget, rem)
		}
	}()

	targetShards := 1 + extra
	if targetShards < plan.ShardCount {
		plan = cl.PlanCGUShards(aPkg.SSA, ctx.conf.Fset, targetShards)
		if plan == nil || plan.ShardCount <= 1 {
			return false, nil
		}
	}
	shards := plan.ShardCount
	if unused := targetShards - shards; unused > 0 {
		releaseCGUExtraSlots(ctx.codegenBudget, unused)
		released += unused
	}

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

	results := make([]cguShardResult, shards)
	var wg sync.WaitGroup
	for s := 1; s < shards; s++ {
		wg.Add(1)
		go func(shardIdx int) {
			defer wg.Done()
			results[shardIdx] = ctx.compileCGUShard(aPkg, plan, shardIdx, goembed.VarMap{}, false)
		}(s)
	}
	results[0] = ctx.compileCGUShard(aPkg, plan, 0, embedMap, true)
	wg.Wait()

	defer func() {
		if results[0].session != nil {
			results[0].session.prog.Dispose()
			results[0].session = nil
			results[0].lpkg = nil
		}
	}()

	disposeShardBuffers := func() {
		for i := range results {
			if results[i].hasBuf {
				results[i].buf.buffer.Dispose()
				results[i].hasBuf = false
			}
		}
	}

	fallback := false
	var firstErr error
	for i := range results {
		if results[i].err != nil {
			if errors.Is(results[i].err, errCGUInvariantFallback) {
				fallback = true
			} else if firstErr == nil {
				firstErr = results[i].err
			}
		}
	}
	if firstErr != nil {
		disposeShardBuffers()
		return false, firstErr
	}
	if fallback {
		disposeShardBuffers()
		return false, nil
	}

	bufs := make([]packageArchiveBuffer, 0, shards+1)
	snaps := make([]*packageLinkSnapshot, 0, shards)
	pclns := make([]objectPCLN, 0, shards)
	var needRt, needPyInit bool
	for i := range results {
		bufs = append(bufs, results[i].buf)
		results[i].hasBuf = false
		if results[i].snap != nil {
			snaps = append(snaps, results[i].snap)
		}
		pclns = append(pclns, results[i].pcln)
		needRt = needRt || results[i].needRuntime
		needPyInit = needPyInit || results[i].needPyInit
	}
	aPkg.ObjBuffers = append(aPkg.ObjBuffers, bufs...)
	if ctx.buildConf.PCLNMode != PCLNNone {
		if err := emitPackagePCLNData(ctx, results[0].lpkg, aPkg, mergeObjectPCLN(pclns)); err != nil {
			return false, err
		}
	}
	aPkg.linkSnapshot = mergePackageLinkSnapshots(snaps)
	if task.needsRuntimeSignals() {
		aPkg.setNeedRuntimeOrPyInit(needRt, needPyInit)
	}
	task.trace.setArg("llvm_module_prepared", true)
	task.trace.setArg("llvm_codegen_started", true)
	task.trace.setArg("cgu_shards", shards)
	if debugBuild || verbose {
		fmt.Fprintf(os.Stderr, "==> Export %s: %s\n", pkgPath, aPkg.ExportFile)
	}
	return true, nil
}

func (ctx *context) compileCGUShard(aPkg *aPackage, plan *cl.CGUPlan, shardIdx int, embedMap goembed.VarMap, keepSession bool) (res cguShardResult) {
	session := ctx.newBackendSession()
	defer func() {
		if r := recover(); r != nil {
			if res.hasBuf {
				res.buf.buffer.Dispose()
				res.hasBuf = false
			}
			if recovered, ok := r.(error); ok {
				res.err = recovered
			} else {
				res.err = fmt.Errorf("cgu shard %d of %s panicked: %v", shardIdx, aPkg.PkgPath, r)
			}
		}
		if !keepSession || res.err != nil {
			session.prog.Dispose()
			res.session = nil
			res.lpkg = nil
		}
	}()

	shardCtx := ctx.newBackendTask(session)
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
		res.err = err
		return res
	}
	if len(externs) != 0 {
		res.err = errCGUInvariantFallback
		return res
	}

	pkgPath := aPkg.PkgPath
	mod := ret.Module()
	lowerLargeAggregates(shardCtx.prog, mod)
	if err := optimizeHeapAllocations(shardCtx, pkgPath, mod); err != nil {
		res.err = err
		return res
	}
	shardCtx.cTransformer.LowerGoABI(ret.Path(), mod)
	if err := ret.SpecializeSIMD(); err != nil {
		res.err = fmt.Errorf("%s: %w", pkgPath, err)
		return res
	}
	lowerAggregateCopies(shardCtx.prog.TargetData(), mod, llabi.AggregateLoweringConfig{
		GoWordSize: shardCtx.prog.GoWordSize(),
		GCRoots:    shardCtx.prog.GCRootsEnabled(),
		Wasm:       false,
	})
	applySizeOptimizationAttributes(mod, shardCtx.buildConf.OptLevel)
	if err := optimizeLLVMModule(shardCtx, pkgPath, mod); err != nil {
		res.err = err
		return res
	}
	if err := optimizePostInlineHeapAllocations(shardCtx, pkgPath, mod); err != nil {
		res.err = err
		return res
	}
	emitFuncInfoEntrySites(shardCtx, ret)
	ret.ApplyTargetBaseline()

	if err := verifyCGUShardModule(mod, shardIdx, plan.AnchorSym); err != nil {
		res.err = err
		return res
	}

	buf, kind, err := emitObjectToMemoryBuffer(shardCtx.buildConf, shardCtx.prog, mod)
	if err != nil {
		res.err = fmt.Errorf("export object shard %d of %s failed: %w", shardIdx, pkgPath, err)
		return res
	}
	name := fmt.Sprintf("%s.%d.o", filepath.Base(aPkg.ExportFile), shardIdx)
	if shardCtx.shouldPrintCommands(false) {
		fmt.Fprintf(os.Stderr, "# compiling archive member %s for pkg: %s\n", name, pkgPath)
		fmt.Fprintf(os.Stderr, "# using %s\n", kind)
	}

	res.buf = packageArchiveBuffer{name: name, buffer: buf}
	res.hasBuf = true
	res.snap = snapshotLLVMGenPackage(ret)
	res.needRuntime = ret.NeedRuntime
	res.needPyInit = ret.NeedPyInit
	if shardCtx.buildConf.PCLNMode != PCLNNone {
		res.pcln = collectModuleObjectPCLN(mod)
	}
	if keepSession {
		res.session = &session
		res.lpkg = ret
	}
	return res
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
