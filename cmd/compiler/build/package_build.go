/*
 * Copyright (c) 2026 The XGo Authors (xgo.dev). All rights reserved.
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

package build

import (
	"fmt"
	"go/ast"
	"os"
	"slices"
	"sync"

	"github.com/xgo-dev/llgo/cmd/compiler/cl"
	"github.com/xgo-dev/llgo/cmd/compiler/internal/cachelock"
	"github.com/xgo-dev/llgo/cmd/compiler/llvmgen"
	"github.com/xgo-dev/llgo/cmd/compiler/packages"
)

// packageLinkSnapshot is the LLVM-free part of an isolated package needed by
// later root link plans. Keeping it on aPackage lets the package worker destroy
// its Program immediately instead of extending that Program's lifetime to the
// last root that imports it.
type packageLinkSnapshot struct {
	needAbiInit     int
	methodByIndex   map[int]none
	methodByName    map[string]none
	abiSymbols      map[string]none
	abiTypes        []llvmgen.AbiTypeInfo
	hasLocalExports bool
	cExports        []cExport
}

type packageBuildTask struct {
	nativeAction    string
	trace           *buildTraceSpan
	pkg             *aPackage
	kind            int
	kindParam       string
	ssaInstructions int64
	skip            bool
	isolated        bool
	parallel        bool
}

func newPackageBuildTask(pkg *aPackage) *packageBuildTask {
	kind, kindParam := cl.PkgKindOf(pkg.Types)
	return &packageBuildTask{
		pkg:             pkg,
		kind:            kind,
		kindParam:       kindParam,
		ssaInstructions: pkg.ssaInstructions,
	}
}

func (task *packageBuildTask) estimatedBackendCost() int64 {
	if task.skip || task.pkg.CacheHit {
		return 0
	}
	return task.ssaInstructions
}

func sortPackageIndexesByEstimatedCost(tasks []*packageBuildTask, indexes []int) {
	slices.SortStableFunc(indexes, func(left, right int) int {
		leftCost := tasks[left].estimatedBackendCost()
		rightCost := tasks[right].estimatedBackendCost()
		switch {
		case leftCost > rightCost:
			return -1
		case leftCost < rightCost:
			return 1
		default:
			return 0
		}
	})
}

func (t *packageBuildTask) isRuntime() bool {
	return isRuntimePkg(t.pkg.PkgPath)
}

func (t *packageBuildTask) isDeclOnly() bool {
	return t.kind == cl.PkgDeclOnly
}

func (t *packageBuildTask) isLinkOnly() bool {
	return t.kind == cl.PkgLinkIR || t.kind == cl.PkgLinkExtern || t.kind == cl.PkgPyModule
}

func (t *packageBuildTask) hasSource() bool {
	return len(t.pkg.GoFiles) > 0
}

func (t *packageBuildTask) needsRuntimeSignals() bool {
	return !t.isLinkOnly() && !t.isDeclOnly()
}

// preparePackageBuilds completes every coordinator-only read before workers
// start. In particular, packageRequiresCoordinator populates both primary and
// alternate SFiles entries, so isolated backends share that cache read-only.
func preparePackageBuilds(ctx *context, tasks []*packageBuildTask, verbose bool) error {
	for _, task := range tasks {
		if err := prePackageBuild(ctx, task, verbose); err != nil {
			return err
		}
		if task.skip {
			continue
		}
		coordinator, err := ctx.packageRequiresCoordinator(task)
		if err != nil {
			return err
		}
		task.isolated = !coordinator
		if patch, patched := ctx.patches[task.pkg.PkgPath]; patched && patch.Types != nil {
			var altFiles []*ast.File
			if task.pkg.AltPkg != nil {
				altFiles = task.pkg.AltPkg.Syntax
			}
			var oldTypes = task.pkg.Types
			if task.pkg.SSA != nil && task.pkg.SSA.Pkg != nil {
				oldTypes = task.pkg.SSA.Pkg
			}
			cl.PreparePatch(patch, oldTypes, altFiles)
			if task.pkg.SSA != nil {
				task.pkg.SSA.Pkg = patch.Types
			}
		}
		// Patched type scopes are finalized serially above before any worker
		// starts, so patched packages can lower in parallel alongside ordinary
		// isolated packages without mutating shared scopes.
		task.parallel = task.isolated
	}
	return nil
}

// buildPackageGroup prepares the group serially, then runs eligible package
// backends with bounded parallelism. Archive creation and cache publication
// stay in the same package job as the backend that produced the object data.
func buildPackageGroup(ctx *context, tasks []*packageBuildTask, verbose bool) error {
	if len(tasks) == 0 {
		return nil
	}
	isolated, err := preparePackageGroup(ctx, tasks, verbose)
	if err != nil {
		return err
	}
	return runBoundedPackageJobs(ctx.buildConf.parallelism(), isolated, func(index int) error {
		return tracePackageBuild(ctx, tasks[index], verbose, true, true)
	})
}

// preparePackageGroup completes coordinator-only preparation and package
// builds, returning the indexes whose backends are eligible for worker execution.
func preparePackageGroup(ctx *context, tasks []*packageBuildTask, verbose bool) ([]int, error) {
	if len(tasks) == 0 {
		return nil, nil
	}
	prepareSpan := ctx.buildTrace.startCoordinator("prepare packages", map[string]any{
		"count":   len(tasks),
		"runtime": tasks[0].isRuntime(),
	})
	if err := preparePackageBuilds(ctx, tasks, verbose); err != nil {
		prepareSpan.done()
		return nil, err
	}
	prepareSpan.done()

	isolated := make([]int, 0, len(tasks))
	// Complete coordinator and patched work before starting ordinary workers:
	// patched lowering finalizes shared type scopes that other packages read.
	for i, task := range tasks {
		if task.skip {
			continue
		}
		if task.parallel {
			isolated = append(isolated, i)
			continue
		}
		if err := tracePackageBuild(ctx, task, verbose, task.isolated, false); err != nil {
			return nil, err
		}
	}
	sortPackageIndexesByEstimatedCost(tasks, isolated)
	return isolated, nil
}

func tracePackageBuild(ctx *context, task *packageBuildTask, verbose, isolated, worker bool) (err error) {
	class := "coordinator"
	var traceSpan *buildTraceSpan
	if worker {
		class = "isolated"
		traceSpan = ctx.buildTrace.startWorker("backend+publish", task.pkg.PkgPath)
	} else {
		if isolated {
			class = "patched"
		}
		traceSpan = ctx.buildTrace.startPackageCoordinator("backend+publish", task.pkg.PkgPath)
	}
	traceSpan.setArg("package_id", task.pkg.ID)
	traceSpan.setArg("class", class)
	traceSpan.setArg("archive_publication", !task.pkg.CacheHit)
	traceSpan.setArg("llvm_module_prepared", false)
	traceSpan.setArg("llvm_codegen_started", false)
	task.trace = traceSpan
	traceSpan.setArg("ssa_instructions", task.ssaInstructions)
	ctx.buildTrace.flowFromSSA(task.pkg.ID, traceSpan)
	defer traceSpan.done()
	return buildPackage(ctx, task, verbose, isolated)
}

// A cold miss can be shared by concurrent builds. Hold only this package's
// lock, inside its job, from the second lookup through archive publication.
func lockPackageBuild(ctx *context, task *packageBuildTask, verbose bool) *os.File {
	pkg := task.pkg
	if pkg.CacheHit || pkg.Name == "main" || pkg.Fingerprint == "" || pkg.Manifest == "" ||
		!cacheEnabled() || ctx.buildConf.ForceRebuild || ctx.packageCacheDisabled(pkg.ID) ||
		!ctx.canUseIsolatedBackend() || ctx.buildConf.deadcodeDropEnabled() ||
		(ctx.mode != ModeBuild && !(ctx.mode == ModeTest && len(ctx.initial) == 1)) {
		return nil
	}
	paths := ctx.ensureCacheManager().PackagePaths(ctx.targetTriple(), pkg.PkgPath, pkg.Fingerprint)
	lock, err := cachelock.Acquire(paths.Archive + ".lock")
	if err != nil {
		if verbose {
			fmt.Fprintf(os.Stderr, "warning: package cache lock for %s: %v\n", pkg.ID, err)
		}
		return nil // caches on read-only filesystems can still compile normally
	}
	if ctx.tryLoadFromCacheEx(pkg, false) {
		if err := ctx.loadLinkSnapshotSidecar(pkg); err != nil {
			task.trace.setArg("link_snapshot_error", err.Error())
		}
		task.trace.setArg("cache_hit_after_lock", true)
		task.trace.setArg("archive_publication", false)
	}
	return lock
}

func buildPackage(ctx *context, task *packageBuildTask, verbose, isolated bool) error {
	defer task.pkg.cleanupTemporaryObjFiles()
	if lock := lockPackageBuild(ctx, task, verbose); lock != nil {
		defer cachelock.Release(lock)
	}
	var err error
	if isolated {
		err = ctx.executeIsolatedPackage(task, verbose)
	} else {
		err = executePackageBuild(ctx, task, verbose)
	}
	if err != nil {
		return err
	}
	if err := finalizePackageBuild(ctx, task, verbose); err != nil {
		return err
	}
	if ctx.frontend != nil && task.pkg.frontendOpaque == nil {
		ctx.snapshotBackendPackage(task.pkg)
		if err := ctx.frontend.store(task.pkg); err != nil && verbose {
			fmt.Fprintf(os.Stderr, "warning: frontend cache %s: %v\n", task.pkg.PkgPath, err)
		}
	}
	// Ordinary builds and single-test executable links consume package snapshots
	// and archives. Let later packages reuse each isolated backend's memory instead of retaining
	// every LLVM context until the final link. Isolated backends are restricted
	// to executables; library header and C export wrapper generation cannot
	// reach this path. Deadcode overrides still inspect live modules.
	if isolated && !ctx.buildConf.deadcodeDropEnabled() &&
		(ctx.mode == ModeBuild || ctx.mode == ModeTest && len(ctx.initial) == 1) {
		ctx.snapshotBackendPackage(task.pkg)
		ctx.disposeBackendPackage(task.pkg)
	}
	return nil
}

func runBoundedPackageJobs(parallelism int, indexes []int, run func(index int) error) error {
	if len(indexes) == 0 {
		return nil
	}
	workers := min(max(1, parallelism), len(indexes))
	jobs := make(chan int, len(indexes))
	errs := make([]error, len(indexes))
	var wg sync.WaitGroup
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for pos := range jobs {
				errs[pos] = runPackageJob(indexes[pos], run)
			}
		}()
	}
	for pos := range indexes {
		jobs <- pos
	}
	close(jobs)
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			return err
		}
	}
	return nil
}

func runPackageJob(index int, run func(index int) error) (err error) {
	defer func() {
		if value := recover(); value != nil {
			if recovered, ok := value.(error); ok {
				err = recovered
			} else {
				err = fmt.Errorf("package job %d panicked: %v", index, value)
			}
		}
	}()
	return run(index)
}

func (ctx *context) canUseIsolatedBackend() bool {
	return ctx.mode != ModeGen &&
		ctx.buildConf.BuildMode == BuildModeExe &&
		ctx.buildConf.ModuleHook == nil
}

func (ctx *context) packageRequiresCoordinator(task *packageBuildTask) (bool, error) {
	if !ctx.canUseIsolatedBackend() {
		return true, nil
	}
	usesPlan9, err := ctx.packageUsesPlan9Asm(task.pkg)
	if err != nil {
		return false, err
	}
	return usesPlan9, nil
}

func (ctx *context) packageUsesPlan9Asm(pkg *aPackage) (bool, error) {
	check := func(p *packages.Package) (bool, error) {
		if p == nil {
			return false, nil
		}
		sfiles, err := pkgSFiles(ctx, p)
		if err != nil {
			return false, err
		}
		return len(sfiles) != 0 && ctx.plan9asmEnabled(p.PkgPath), nil
	}
	if yes, err := check(pkg.Package); err != nil || yes {
		return yes, err
	}
	if pkg.AltPkg != nil {
		return check(pkg.AltPkg.Package)
	}
	return false, nil
}

func (ctx *context) executeIsolatedPackage(task *packageBuildTask, verbose bool) error {
	// True separate-compilation fast path: when an isolated, non-patched package
	// hits the build cache AND has a valid binary LinkSnapshot sidecar, skip
	// creating an LLVMContext and running cl.NewPackageEx altogether.
	if task.pkg.CacheHit && task.pkg.linkSnapshot != nil && task.parallel &&
		!ctx.buildConf.deadcodeDropEnabled() && ctx.buildConf.ModuleHook == nil &&
		(ctx.mode == ModeBuild || ctx.mode == ModeTest && len(ctx.initial) == 1) {
		return nil
	}

	if ctx.codegenBudget != nil {
		ctx.codegenBudget <- struct{}{}
		defer func() { <-ctx.codegenBudget }()
	}

	if sharded, err := ctx.executeIsolatedPackageSharded(task, verbose); err != nil {
		return err
	} else if sharded {
		return nil
	}

	session := ctx.newBackendSession()
	owned := true
	defer func() {
		if owned {
			task.pkg.LPkg = nil
			session.prog.Dispose()
		}
	}()
	backendCtx := ctx.newBackendTask(session)

	if err := buildPkg(backendCtx, task, verbose); err != nil {
		return err
	}
	if task.pkg.LPkg == nil {
		return nil
	}
	owned = false
	if task.needsRuntimeSignals() && task.pkg.frontendOpaque == nil {
		task.pkg.setNeedRuntimeOrPyInit(task.pkg.LPkg.NeedRuntime, task.pkg.LPkg.NeedPyInit)
	}
	// Cache hits still rebuild the frontend module in the isolated Program even
	// though they skip backend emission. Linking needs a small metadata subset of
	// that module in addition to the cached archive.
	//
	// LPkg retains the Program that owns its LLVM context. Ownership moves to the
	// caller on success: the native test DAG snapshots the metadata and disposes
	// it at this package node; other build paths dispose it at their build-level
	// ownership boundary.
	return nil
}

// snapshotBackendPackage copies ABI and export metadata out of one isolated
// Program. It must run on the same package worker before that Program is
// disposed; root link plans consume only the resulting Go-owned values.
func (ctx *context) snapshotBackendPackage(pkg *aPackage) {
	if pkg == nil || pkg.LPkg == nil || pkg.frontendOpaque != nil {
		return
	}
	lpkg := pkg.LPkg
	snapshot := &packageLinkSnapshot{
		needAbiInit:     lpkg.NeedAbiInit,
		methodByIndex:   make(map[int]none, len(lpkg.MethodByIndex)),
		methodByName:    make(map[string]none, len(lpkg.MethodByName)),
		abiSymbols:      linkedModuleGlobals([]Package{pkg}),
		abiTypes:        append([]llvmgen.AbiTypeInfo(nil), lpkg.Prog.AbiTypes()...),
		hasLocalExports: hasLocalCExports(lpkg),
		cExports:        packageCExportDeclarations(lpkg),
	}
	for index := range lpkg.MethodByIndex {
		snapshot.methodByIndex[index] = none{}
	}
	for name := range lpkg.MethodByName {
		snapshot.methodByName[name] = none{}
	}
	pkg.linkSnapshot = snapshot
}

// disposeBackendPackage releases an isolated package Program. Callers must
// first snapshot metadata if later root link plans still need the package.
func (ctx *context) disposeBackendPackage(pkg *aPackage) {
	if pkg == nil || pkg.LPkg == nil {
		return
	}
	prog := pkg.LPkg.Prog
	if prog == nil || prog == ctx.prog {
		return
	}
	pkg.LPkg = nil
	prog.Dispose()
}

func (ctx *context) newBackendTask(session backendSession) *context {
	// preparePackageBuilds populated every task's SFiles and LLGoFiles entries
	// before workers start. Backend tasks share those maps read-only; a frozen
	// miss returns an error instead of mutating coordinator state concurrently.
	return &context{
		conf:                  ctx.conf,
		sourceDigests:         ctx.sourceDigests,
		cacheManager:          ctx.cacheManager,
		progSSA:               ctx.progSSA,
		prog:                  session.prog,
		dedup:                 ctx.dedup,
		patches:               ctx.patches,
		callerTracking:        ctx.callerTracking,
		initial:               ctx.initial,
		pkgs:                  ctx.pkgs,
		pkgByID:               ctx.pkgByID,
		mode:                  ctx.mode,
		output:                ctx.output,
		passOpt:               ctx.passOpt,
		buildConf:             ctx.buildConf,
		crossCompile:          ctx.crossCompile,
		commands:              ctx.commands,
		frontendOptions:       ctx.frontendOptions,
		frontend:              ctx.frontend,
		staticByteArrays:      ctx.staticByteArrays,
		wasmClosedProgram:     ctx.wasmClosedProgram,
		embeddedClosedProgram: ctx.embeddedClosedProgram,
		emscriptenDirectMain:  ctx.emscriptenDirectMain,
		sizePruningRoots:      ctx.sizePruningRoots,
		cTransformer:          session.transformer,
		buildTrace:            ctx.buildTrace,
		codegenBudget:         ctx.codegenBudget,
		sfilesCache:           ctx.sfilesCache,
		sfilesFrozen:          true,
		llgoFilesCache:        ctx.llgoFilesCache,
		llgoFilesFrozen:       true,
		plan9asmReady:         true,
		plan9asmMode:          ctx.plan9asmMode,
		plan9asmPkgs:          ctx.plan9asmPkgs,
		goVersion:             ctx.goVersion,
	}
}

func packageRuntimeNeeds(tasks []*packageBuildTask) (needRuntime, needPyInit bool) {
	for _, task := range tasks {
		needRuntime = needRuntime || task.pkg.NeedRt
		needPyInit = needPyInit || task.pkg.NeedPyInit
	}
	return
}
