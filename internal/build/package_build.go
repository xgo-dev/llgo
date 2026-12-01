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
	"os"
	"runtime/debug"
	"slices"
	"sync"

	"github.com/xgo-dev/llgo/cl"
	"github.com/xgo-dev/llgo/internal/optlevel"
	"github.com/xgo-dev/llgo/internal/packages"
	llssa "github.com/xgo-dev/llgo/ssa"
)

// exclusiveIsolatedPackageSSACost is the estimated SSA instruction threshold
// above which an isolated package runs exclusively before the parallel worker
// pool. Outlier packages (e.g. >500k SSA instructions) allocate multi-gigabyte
// LLVM optimization working sets; overlapping them with other heavy LLVM
// workers can exhaust runner RAM.
const exclusiveIsolatedPackageSSACost = 500_000

// packageLinkSnapshot is the LLVM-free part of an isolated package needed by
// later root link plans. Keeping it on aPackage lets the package worker destroy
// its Program immediately instead of extending that Program's lifetime to the
// last root that imports it.
type packageLinkSnapshot struct {
	needAbiInit     int
	methodByIndex   map[int]none
	methodByName    map[string]none
	abiSymbols      map[string]none
	abiTypes        []llssa.AbiTypeInfo
	hasLocalExports bool
	cExports        []cExport
}

type packageBuildTask struct {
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
		_, patched := ctx.patches[task.pkg.PkgPath]
		// typepatch.Merge still updates the shared patch.Types scope while a
		// package is lowered. Keep patched packages isolated from the coordinator
		// Program, but do not execute two such merges concurrently. Also keep
		// outlier multi-hundred-thousand-SSA packages exclusive so their large
		// LLVM working sets do not stack with other parallel backend workers.
		task.parallel = task.isolated && !patched && task.estimatedBackendCost() < exclusiveIsolatedPackageSSACost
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
		if task.isolated && task.estimatedBackendCost() >= exclusiveIsolatedPackageSSACost {
			debug.FreeOSMemory()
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
			if _, patched := ctx.patches[task.pkg.PkgPath]; patched {
				class = "patched"
			} else {
				class = "exclusive"
			}
		}
		traceSpan = ctx.buildTrace.startPackageCoordinator("backend+publish", task.pkg.PkgPath)
	}
	traceSpan.setArg("package_id", task.pkg.ID)
	traceSpan.setArg("class", class)
	traceSpan.setArg("archive_publication", !task.pkg.CacheHit)
	traceSpan.setArg("ssa_instructions", task.ssaInstructions)
	ctx.buildTrace.flowFromSSA(task.pkg.ID, traceSpan)
	defer traceSpan.done()
	return buildPackage(ctx, task, verbose, isolated)
}

func buildPackage(ctx *context, task *packageBuildTask, verbose, isolated bool) error {
	defer task.pkg.cleanupTemporaryObjFiles()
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
		if task.estimatedBackendCost() >= exclusiveIsolatedPackageSSACost {
			debug.FreeOSMemory()
		}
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

// isolatedPackageOptLevel bounds peak LLVM optimizer/codegen RAM for outlier
// monolithic packages (>=500k Go SSA instructions) during non-LTO native builds
// when the caller did not explicitly choose an optimization level. Explicit
// -O0/-O1/-O2/-O3/-Os/-Oz flags are always preserved.
func (ctx *context) isolatedPackageOptLevel(task *packageBuildTask) optlevel.Level {
	if ctx.buildConf == nil {
		return optlevel.Unset
	}
	if ctx.buildConf.optLevelDefaulted &&
		task != nil && task.estimatedBackendCost() >= exclusiveIsolatedPackageSSACost &&
		!ctx.buildConf.ltoEnabled() && ctx.buildConf.Goarch != "wasm" {
		return optlevel.O0
	}
	return ctx.buildConf.OptLevel
}

func (ctx *context) executeIsolatedPackage(task *packageBuildTask, verbose bool) error {
	optLevel := ctx.isolatedPackageOptLevel(task)
	var session backendSession
	if optLevel.IsValid() && ctx.buildConf != nil && optLevel != ctx.buildConf.OptLevel {
		session = ctx.newBackendSessionWithOptLevel(optLevel)
	} else {
		session = ctx.newBackendSession()
	}
	owned := true
	defer func() {
		if owned {
			task.pkg.LPkg = nil
			session.prog.Dispose()
		}
	}()
	backendCtx := ctx.newBackendTask(session)
	if optLevel.IsValid() && ctx.buildConf != nil && optLevel != ctx.buildConf.OptLevel {
		confCopy := *ctx.buildConf
		confCopy.OptLevel = optLevel
		backendCtx.buildConf = &confCopy
	}

	if err := buildPkg(backendCtx, task.pkg, verbose); err != nil {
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
		abiTypes:        append([]llssa.AbiTypeInfo(nil), lpkg.Prog.AbiTypes()...),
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
		sizePruningRoots:      ctx.sizePruningRoots,
		cTransformer:          session.transformer,
		buildTrace:            ctx.buildTrace,
		sfilesCache:           ctx.sfilesCache,
		sfilesFrozen:          true,
		llgoFilesCache:        ctx.llgoFilesCache,
		llgoFilesFrozen:       true,
		nativeAsmObjects:      ctx.nativeAsmObjects,
		plan9AsmSources:       ctx.plan9AsmSources,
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
