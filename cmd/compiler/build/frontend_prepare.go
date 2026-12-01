// Copyright 2026 The XGo Authors (xgo.dev). All rights reserved.
// Use of this source code is governed by the Apache License, Version 2.0.

package build

import (
	"fmt"
	"github.com/xgo-dev/llgo/types"
	"os"
	"slices"
	"sort"
	"strings"

	"github.com/xgo-dev/llgo/cmd/compiler/cl"
	"github.com/xgo-dev/llgo/cmd/compiler/frontcache"
	"github.com/xgo-dev/llgo/cmd/compiler/goescape"
	"github.com/xgo-dev/llgo/cmd/compiler/optlevel"
	"github.com/xgo-dev/llgo/ssa"
	"github.com/xgo-dev/llgo/ssa/ssautil"
)

func (f *frontendCache) build(selected map[*ssa.Package]bool) {
	var entries []ssaBuildEntry
	var missing []string
	for _, entry := range f.entries {
		if !f.built[entry.pkg] && selected[entry.pkg] {
			if f.ctx.dedup.IsExported(entry.id) {
				if f.ctx.buildConf.Verbose {
					fmt.Fprintf(os.Stderr, "FRONTEND SOURCE REQUIRED: %s (reason=%s)\n", entry.id, f.sourceReason[entry.id])
				}
				missing = append(missing, entry.id)
				continue
			}
			entries = append(entries, entry)
		}
	}
	if len(missing) > 0 {
		sort.Strings(missing)
		f.err = &frontendSourceRequiredError{pkgIDs: missing}
		return
	}
	buildSSAPkgs(f.ctx, entries)
	for _, entry := range entries {
		f.built[entry.pkg] = true
	}
}

func (f *frontendCache) buildAll() {
	selected := make(map[*ssa.Package]bool)
	for _, entry := range f.entries {
		selected[entry.pkg] = true
	}
	f.build(selected)
}

func (f *frontendCache) source(pkg Package, selected map[*ssa.Package]bool, reason string) {
	selected[pkg.SSA] = true
	if pkg.AltPkg != nil {
		selected[f.ctx.progSSA.Package(pkg.AltPkg.Types)] = true
	}
	pkg.frontendOpaque = nil
	if f.sourceReason == nil {
		f.sourceReason = make(map[string]string)
	}
	if _, exists := f.sourceReason[pkg.ID]; !exists {
		f.sourceReason[pkg.ID] = reason
	}
}

func (f *frontendCache) indexTypes() {
	for _, entry := range f.entries {
		if cached := f.ctx.dedup.Check(entry.id); cached != nil {
			f.types.AddPackage(cached.Types, cached.TypesInfo)
		} else if entry.pkg != nil {
			f.types.AddPackage(entry.pkg.Pkg, nil)
		}
	}
}

// prepare consults source exports before Package.Build, then certifies opaque
// imports against the final archive key. A missing body contract always selects
// the ordinary source path; an archive hit alone never proves frontend facts.
func (f *frontendCache) prepare() error {
	span := f.ctx.buildTrace.startCoordinator("load frontend exports", nil)
	defer span.done()
	// indexTypes only reads dedup/entries into f.types while loadAll computes
	// package input keys and decodes on-disk .llgoex records; overlap them.
	limit := f.ctx.buildConf.parallelism()
	ordered := f.orderedPackages()
	var loaded []frontendLoadResult
	if limit == 1 {
		f.indexTypes()
		loaded = f.loadAll(ordered, 1)
	} else {
		indexDone := make(chan struct{})
		go func() {
			defer close(indexDone)
			f.indexTypes()
		}()
		loaded = f.loadAll(ordered, limit-1)
		<-indexDone
	}
	selected := make(map[*ssa.Package]bool)
	for i, pkg := range ordered {
		record := loaded[i].record
		if record != nil && pkg.Name != "main" && !f.ctx.packageCacheDisabled(pkg.ID) {
			f.records[pkg.ID] = record
		} else {
			f.source(pkg, selected, "prepare-miss")
		}
	}
	for _, root := range f.ctx.initial {
		if pkg := f.ctx.pkgs[root]; pkg != nil {
			f.source(pkg, selected, "initial-root")
		}
	}
	for _, entry := range f.entries {
		if f.owners[entry.pkg] == nil {
			selected[entry.pkg] = true
		}
	}
	// The Wasm initializer plan is a whole-program fixed point. Until its exact
	// program-context export is available, compute it from complete source SSA.
	if f.ctx.buildConf.Goarch == "wasm" && f.program == nil {
		f.buildAll()
	} else {
		f.build(selected)
	}
	if f.err != nil {
		return f.err
	}
	if err := f.materialize(); err != nil {
		return err
	}
	f.captureConsumerCallees()
	return nil
}

func (f *frontendCache) materialize() error {
	var runtimeTypes []types.Type
	for _, pkg := range f.orderedPackages() {
		record := f.records[pkg.ID]
		if record == nil || f.built[pkg.SSA] {
			continue
		}
		if cached, ok := f.runtimeTypes[record]; ok {
			runtimeTypes = append(runtimeTypes, cached...)
			continue
		}
		start := len(runtimeTypes)
		importer := &frontcache.TypeImporter{Graph: &record.Types, Packages: f.packages, Existing: f.types, Position: f.position}
		valid := true
		for _, ref := range record.RuntimeTypes {
			typ, err := importer.Import(ref)
			if err != nil {
				valid = false
				break
			}
			runtimeTypes = append(runtimeTypes, typ)
		}
		if valid {
			if f.runtimeTypes == nil {
				f.runtimeTypes = make(map[*frontendExport][]types.Type)
			}
			f.runtimeTypes[record] = slices.Clone(runtimeTypes[start:])
		} else {
			runtimeTypes = runtimeTypes[:start]
			selected := make(map[*ssa.Package]bool)
			f.source(pkg, selected, "materialize-runtime-type")
			f.build(selected)
		}
	}
	methods := f.ctx.callerTracking.MaterializeFrontendMethods(f.ctx.progSSA.AllPackages(), runtimeTypes)
	f.methods = nil
	for _, values := range methods {
		f.methods = append(f.methods, values...)
	}
	if f.err != nil {
		return f.err
	}
	f.bindFunctions()
	return nil
}

func (f *frontendCache) functionPackage(fn *ssa.Function) *ssa.Package {
	if fn.Pkg != nil {
		return fn.Pkg
	}
	return f.ctx.progSSA.Package(frontcache.Owner(fn))
}

func (f *frontendCache) functionID(fn *ssa.Function) string {
	if id, ok := f.fnIDs[fn]; ok {
		return id
	}
	id := frontcache.FunctionID(fn, f.types)
	if f.fnIDs == nil {
		f.fnIDs = make(map[*ssa.Function]string)
	}
	f.fnIDs[fn] = id
	return id
}

func (f *frontendCache) bindFunctions() {
	if f.functions == nil {
		f.functions = make(map[string]*ssa.Function)
	}
	if f.instances == nil {
		f.instances = make(map[*ssa.Function]bool)
	}
	if f.ambiguous == nil {
		f.ambiguous = make(map[string]bool)
	}
	if f.uncacheable == nil {
		f.uncacheable = make(map[Package]bool)
	}
	if f.bound == nil {
		f.bound = make(map[*ssa.Function]bool)
	}
	add := func(fn *ssa.Function) {
		if fn == nil || f.bound[fn] {
			return
		}
		f.bound[fn] = true
		if frontendCallerSynthetic(fn) {
			return
		}
		if frontendInstance(fn) {
			f.instances[fn] = true
			return
		}
		id := f.functionID(fn)
		if f.ambiguous[id] {
			f.uncacheable[f.owners[f.functionPackage(fn)]] = true
			return
		}
		if previous := f.functions[id]; previous != nil && previous != fn {
			f.ambiguous[id] = true
			f.uncacheable[f.owners[f.functionPackage(fn)]] = true
			f.uncacheable[f.owners[f.functionPackage(previous)]] = true
			delete(f.functions, id)
			return
		}
		f.functions[id] = fn
	}
	for fn := range ssautil.AllFunctions(f.ctx.progSSA) {
		add(fn)
	}
	for _, fn := range f.methods {
		add(fn)
	}
}

// importBodies preserves the ordinary inliner's decisions. Source packages
// which actually lower code may import an eligible dependency body; cached
// packages that only contribute declarations do not request optimization bodies.
func (f *frontendCache) importBodies() error {
	if f.ctx.frontendOptions.DisableInlineBodyImports || devIncrementalModeEnabled() ||
		(f.ctx.buildConf != nil && f.ctx.buildConf.OptLevel == optlevel.O0) {
		return nil
	}
	bodyBudget, _, depth := cl.FrontendInlinePolicy()
	// Resolving a target depends on declarations, not materialized bodies.
	// Keep these results across rounds without caching depth-dependent visits.
	targets := make(map[*ssa.Function]*ssa.Function)
	costs := make(map[string]int)
	bodies := make(map[string]string)
	for _, record := range f.records {
		for _, fn := range record.Functions {
			costs[fn.ID] = fn.Facts.InlineCost
			if fn.Body != "" {
				bodies[fn.ID] = fn.Body
			}
		}
	}
	active := make(map[*ssa.Function]bool)
	partial := make(map[*ssa.Function]bool)
	var visit func(*ssa.Function, int, map[*ssa.Package]bool)
	visit = func(fn *ssa.Function, level int, needed map[*ssa.Package]bool) {
		if fn == nil || active[fn] || level > depth {
			return
		}
		active[fn] = true
		defer delete(active, fn)
		for _, block := range fn.Blocks {
			for _, instr := range block.Instrs {
				call, ok := instr.(ssa.CallInstruction)
				if !ok {
					continue
				}
				callee := call.Common().StaticCallee()
				if callee != nil && f.importLeafBody(callee, bodies) {
					continue
				}
				target, resolved := targets[callee]
				if !resolved {
					target = cl.ResolveInlineTarget(callee, f.ctx.patches)
					targets[callee] = target
				}
				if target == nil {
					continue
				}
				if cost, ok := costs[f.functionID(target)]; ok && cost <= bodyBudget {
					owner := f.owners[target.Pkg]
					f.loader.observeBody(owner)
					if owner != nil && !f.built[target.Pkg] {
						// A certified archive already supplies the package-wide facts.
						// Build only the referenced declaration when typed source is available.
						if owner.frontendOpaque != nil && owner.AltPkg == nil && target.Pkg == owner.SSA &&
							!f.uncacheable[owner] && (partial[target] || target.Pkg.BuildFunction(target)) {
							partial[target] = true
						} else {
							f.source(owner, needed, "inline-body")
						}
					}
					visit(target, level+1, needed)
				}
			}
		}
	}
	for round := 0; round <= depth; round++ {
		selected := make(map[*ssa.Package]bool)
		for _, fn := range f.functions {
			owner := f.owners[f.functionPackage(fn)]
			if owner != nil && (!owner.CacheHit || owner.Name == "main") && f.built[f.functionPackage(fn)] {
				visit(fn, 0, selected)
			}
		}
		for fn := range f.instances {
			if len(fn.Blocks) == 0 {
				continue
			}
			owner := f.owners[f.functionPackage(fn)]
			if owner != nil && (!owner.CacheHit || owner.Name == "main") {
				visit(fn, 0, selected)
			}
		}
		if len(selected) == 0 {
			if len(partial) > 0 {
				if f.ctx.buildTrace != nil {
					names := make([]string, 0, len(partial))
					for fn := range partial {
						names = append(names, fn.String())
					}
					sort.Strings(names)
					f.ctx.buildTrace.startCoordinator("inline source bodies", map[string]any{"functions": names}).done()
				}
				return f.materialize()
			}
			return nil
		}
		// Before abandoning this type universe for an opaque inline body,
		// include generic requirements already visible in the same callers.
		for pkg := range selected {
			if owner := f.owners[pkg]; owner != nil && f.ctx.dedup.IsExported(owner.ID) {
				for fn := range f.liveGenericInstances(f.loweredPackages()) {
					if def := f.owners[f.functionPackage(fn)]; def != nil && f.ctx.dedup.IsExported(def.ID) {
						f.source(def, selected, "generic-instance:"+fn.String())
					}
				}
				break
			}
		}
		f.build(selected)
		if err := f.materialize(); err != nil {
			return err
		}
	}
	return nil
}

func (f *frontendCache) markUncacheable(pkg Package) {
	if pkg == nil {
		return
	}
	if f.uncacheable == nil {
		f.uncacheable = make(map[Package]bool)
	}
	f.uncacheable[pkg] = true
}

// certify runs only after all layout/feature/initializer inputs are fixed.
func (f *frontendCache) certify() error {
	span := f.ctx.buildTrace.startCoordinator("certify frontend exports", nil)
	defer span.done()
	// Whole-program feature and layout decisions are final. All package
	// manifests now share exactly the same environment and common sections.
	base := newManifestBuilder()
	f.ctx.collectEnvInputs(base)
	f.ctx.collectCommonInputs(base)
	common := base.data()
	common.Package = nil
	prefix, err := buildManifestYAML(common)
	if err != nil {
		return err
	}
	f.ctx.fingerprintPrefix = prefix
	selected := make(map[*ssa.Package]bool)
	type certifyCandidate struct {
		pkg    Package
		record *frontendExport
	}
	var candidates []certifyCandidate
	for _, pkg := range f.orderedPackages() {
		record := f.records[pkg.ID]
		if record == nil || f.built[pkg.SSA] {
			continue
		}
		if f.uncacheable[pkg] {
			f.source(pkg, selected, "uncacheable")
			continue
		}
		if err := f.ctx.collectFingerprint(pkg); err != nil {
			f.markUncacheable(pkg)
			if f.fingerprintErr == nil {
				f.fingerprintErr = make(map[Package]bool)
			}
			f.fingerprintErr[pkg] = true
			f.source(pkg, selected, "fingerprint-error")
			continue
		}
		if record.Archive != pkg.Fingerprint {
			f.source(pkg, selected, "archive-mismatch")
			continue
		}
		candidates = append(candidates, certifyCandidate{pkg: pkg, record: record})
	}
	if len(candidates) > 0 {
		_ = f.ctx.ensureCacheManager()
		_ = f.ctx.targetTriple()
		cacheLoaded := make([]bool, len(candidates))
		forEachFrontendPackage(len(candidates), f.ctx.buildConf.parallelism(), func(i int) {
			cacheLoaded[i] = f.ctx.tryLoadFromCacheEx(candidates[i].pkg, false)
		})
		for i, cand := range candidates {
			if !cacheLoaded[i] {
				f.source(cand.pkg, selected, "archive-mismatch")
				continue
			}
			snapshot, err := f.importLink(cand.record.Link)
			if err != nil {
				f.ctx.loadLinkSnapshotSidecar(cand.pkg)
				f.source(cand.pkg, selected, "import-link:"+err.Error())
				continue
			}
			cand.pkg.frontendOpaque, cand.pkg.linkSnapshot = cand.record, snapshot
		}
	}
	if len(selected) > 0 {
		f.build(selected)
		if f.err != nil {
			return f.err
		}
		if err := f.materialize(); err != nil {
			return err
		}
	}
	// Inline preflight also needs archive state for the source-built packages.
	// Skip packages that are decl-only/empty-link or fail speculative
	// fingerprinting (e.g. unused cross-build runtime packages); real build
	// errors are surfaced by prePackageBuild only if the package is needed.
	for _, pkg := range f.orderedPackages() {
		if f.fingerprintErr[pkg] {
			continue
		}
		task := newPackageBuildTask(pkg)
		if task.isDeclOnly() || (task.isLinkOnly() && !task.hasSource()) {
			continue
		}
		if pkg.Fingerprint == "" {
			if err := f.ctx.collectFingerprint(pkg); err != nil {
				f.markUncacheable(pkg)
				if f.fingerprintErr == nil {
					f.fingerprintErr = make(map[Package]bool)
				}
				f.fingerprintErr[pkg] = true
				continue
			}
		}
		f.ctx.tryLoadFromCache(pkg)
	}
	if err := f.importBodies(); err != nil {
		return err
	}
	// A new generic wrapper or runtime type can require a function absent from a
	// dependency's inventory. Build its source instead of fabricating false facts.
	for {
		selected = make(map[*ssa.Package]bool)
		inventories := make(map[*ssa.Package]map[string]frontendFunction)
		for ssaPkg, owner := range f.owners {
			if owner.frontendOpaque == nil {
				continue
			}
			inventory := make(map[string]frontendFunction, len(owner.frontendOpaque.Functions))
			for _, fn := range owner.frontendOpaque.Functions {
				inventory[fn.ID] = fn
			}
			inventories[ssaPkg] = inventory
		}
		for id, fn := range f.functions {
			owner := f.owners[f.functionPackage(fn)]
			if owner == nil || owner.frontendOpaque == nil {
				continue
			}
			if _, found := inventories[f.functionPackage(fn)][id]; !found || f.uncacheable[owner] {
				f.source(owner, selected, "missing-inventory:"+id)
			}
		}
		liveInstances := f.liveGenericInstances(f.loweredPackages())
		for fn := range f.instances {
			owner := f.owners[f.functionPackage(fn)]
			if owner == nil {
				continue
			}
			if liveInstances[fn] {
				f.loader.observeBody(owner)
				if owner.frontendOpaque != nil || f.ctx.dedup.IsExported(owner.ID) || len(fn.Blocks) == 0 {
					f.source(owner, selected, "generic-instance:"+fn.String())
				}
				continue
			}
			if owner.frontendOpaque == nil {
				continue
			}
			id := f.functionID(fn)
			if _, found := inventories[f.functionPackage(fn)][id]; !found || f.uncacheable[owner] {
				f.source(owner, selected, "missing-generic-inventory:"+id)
			}
		}
		if len(selected) == 0 {
			break
		}
		f.build(selected)
		if f.err != nil {
			return f.err
		}
		if err := f.materialize(); err != nil {
			return err
		}
	}
	f.imports, f.importKeys, f.opaquePkgs = make(map[*ssa.Function]goescape.Summary), make(map[*ssa.Function]string), make(map[*ssa.Package]bool)
	instancesByID := make(map[string]*ssa.Function, len(f.instances))
	for fn := range f.instances {
		id := f.functionID(fn)
		if id != "" && !f.ambiguous[id] {
			instancesByID[id] = fn
		}
	}
	for ssaPkg, owner := range f.owners {
		if owner.frontendOpaque == nil {
			continue
		}
		f.opaquePkgs[ssaPkg] = true
		facts := make(map[*ssa.Function]cl.FrontendFacts)
		for _, item := range owner.frontendOpaque.Functions {
			fn := f.functions[item.ID]
			if fn == nil {
				fn = instancesByID[item.ID]
			}
			if fn == nil || f.functionPackage(fn) != ssaPkg {
				continue
			}
			facts[fn] = item.Facts
			if item.Escape != nil && goescape.ValidSummary(fn, *item.Escape) && (len(fn.Blocks) == 0 || item.CacheKey != "") {
				f.imports[fn], f.importKeys[fn] = *item.Escape, item.CacheKey
			}
		}
		f.ctx.callerTracking.ImportFrontendFacts(ssaPkg, facts)
	}
	hits := 0
	for _, pkg := range f.orderedPackages() {
		if pkg.frontendOpaque != nil {
			hits++
		}
	}
	if f.ctx.buildConf.Verbose {
		fmt.Fprintf(os.Stderr, "FRONTEND CACHE packages=%d skipped_ssa=%d\n", len(f.ctx.pkgByID), hits)
	}
	span.setArg("packages", len(f.ctx.pkgByID))
	span.setArg("skipped_ssa", hits)
	span.setArg("imported_inline_bodies", len(f.ctx.frontendOptions.ImportedBodies))
	if span != nil {
		// Alternate implementations can have their own SSA package for one logical package.
		span.setArg("registered_ssa_packages", len(f.ctx.progSSA.AllPackages()))
		span.setArg("built_ssa_packages", len(f.built))
	}
	if target := f.ctx.prog.Target(); target != nil && target.GOARCH == "wasm" {
		span.setArg("wasm_reflect_bridges", target.WasmReflectBridges)
		span.setArg("wasm_func_info_entries", target.WasmFuncInfoEntries)
		span.setArg("wasm_runtime_free", f.ctx.wasmRuntimeFree)
	}
	if f.loader != nil {
		span.setArg("type_exports", len(f.loader.selected))
		span.setArg("types_exportdata", len(f.loader.exportDataHits))
	}
	if f.ctx.dedup != nil {
		span.setArg("skipped_parse", f.ctx.dedup.SkippedParseCount())
	}
	if f.program != nil {
		if err := f.restoreInitializers(); err != nil {
			return err
		}
	}
	return f.err
}

// capture freezes package contracts before LLVM lowering mutates patch scopes.
func (f *frontendCache) capture(result *goescape.Result) {
	f.captureProgram()
	bodyBudget, _, _ := cl.FrontendInlinePolicy()
	// RuntimeTypes computes reflection reachability for the entire Program.
	// Partition it and the function inventory once before emitting each archive.
	functions := make(map[Package][]*ssa.Function)
	groupFunc := func(fn *ssa.Function) {
		owner := f.owners[f.functionPackage(fn)]
		if owner != nil && owner.frontendOpaque == nil && !f.uncacheable[owner] {
			functions[owner] = append(functions[owner], fn)
		}
	}
	for _, fn := range f.functions {
		if !frontendInstance(fn) {
			groupFunc(fn)
		}
	}
	for fn := range f.instances {
		groupFunc(fn)
	}
	owners := make(map[*types.Package]Package, len(f.owners))
	for ssaPkg, owner := range f.owners {
		if ssaPkg != nil && owner.frontendOpaque == nil && !f.uncacheable[owner] {
			owners[ssaPkg.Pkg] = owner
		}
	}
	runtimeTypes := make(map[Package][]types.Type)
	if len(owners) > 0 {
		for _, typ := range f.ctx.progSSA.RuntimeTypes() {
			if named, ok := derefFrontendType(typ).(*types.Named); ok {
				if owner := owners[named.Obj().Pkg()]; owner != nil {
					runtimeTypes[owner] = append(runtimeTypes[owner], typ)
				}
			}
		}
	}
	var sourceInputs map[string]string
	for _, pkg := range f.orderedPackages() {
		if pkg.frontendOpaque != nil {
			if f.loader != nil && !f.loader.selected[pkg.ID] {
				f.loader.capture(pkg, pkg.frontendOpaque, f.types)
				_ = f.loader.store(pkg)
				// The successful retry only needed source types. Remember that
				// distinction without forcing Package.Build on the next edit.
				key := f.loader.keys[pkg.ID]
				if key != "" && (f.ctx.buildConf.frontendSourcePkgs[pkg.ID] || f.loader.sourceInputs[pkg.ID] == key) {
					if sourceInputs == nil {
						sourceInputs = make(map[string]string)
					}
					sourceInputs[pkg.ID] = key
				}
			}
			continue
		}
		if f.uncacheable[pkg] {
			delete(f.records, pkg.ID)
			continue
		}
		graph := frontcache.NewSummaryTypeGraph(f.types, f.ctx.progSSA.Fset, f.packages)
		record := &frontendExport{Version: frontendExportVersion, Input: f.keys[pkg.ID]}
		seenIDs := make(map[string]bool)
		for _, fn := range functions[pkg] {
			id := f.functionID(fn)
			if id == "" || seenIDs[id] {
				continue
			}
			seenIDs[id] = true
			item := frontendFunction{ID: id, Facts: f.ctx.callerTracking.ExportFrontendFacts(f.functionPackage(fn), fn), CacheKey: result.ComponentKey(fn)}
			if item.Facts.InlineCost <= bodyBudget && !item.Facts.CallerFrame && !item.Facts.UsesRecover {
				item.Body = exportLeafBody(fn)
			}
			if summary, ok := result.Summary(fn); ok && goescape.ValidSummary(fn, summary) {
				item.Escape = &summary
			}
			record.Functions = append(record.Functions, item)
		}
		sort.Slice(record.Functions, func(i, j int) bool { return record.Functions[i].ID < record.Functions[j].ID })
		for _, typ := range runtimeTypes[pkg] {
			record.RuntimeTypes = append(record.RuntimeTypes, graph.Add(typ))
		}
		record.Types = *graph
		f.records[pkg.ID] = record
		if f.loader != nil {
			f.loader.capture(pkg, record, f.types)
		}
	}
	if f.loader != nil && f.loader.inlineHintKey != "" {
		f.loader.storeInlineHint(f.rootInlineSourcePackages(), sourceInputs)
	}
}

func (f *frontendCache) loweredPackages() map[Package]bool {
	nonCached := make(map[Package]bool)
	for _, pkg := range f.ctx.pkgByID {
		if !pkg.CacheHit || pkg.Name == "main" {
			nonCached[pkg] = true
		}
	}
	return nonCached
}

// liveGenericInstances returns the subset of generic instantiations that are
// transitively referenced by non-cached packages' built SSA bodies (including
// interface-boxed generic types). Generic instances materialized solely from
// opaque cached packages' record.RuntimeTypes do not require rebuilding their
// defining packages.
func (f *frontendCache) liveGenericInstances(nonCached map[Package]bool) map[*ssa.Function]bool {
	live := make(map[*ssa.Function]bool)
	visited := make(map[*ssa.Function]bool)
	seenTypes := make(map[types.Type]bool)
	var operands []*ssa.Value
	var walk func(*ssa.Function)
	walkType := func(typ types.Type) {
		if typ == nil || seenTypes[typ] {
			return
		}
		seenTypes[typ] = true
		mset := f.ctx.progSSA.MethodSets.MethodSet(typ)
		for i := 0; i < mset.Len(); i++ {
			if m := f.ctx.progSSA.MethodValue(mset.At(i)); m != nil && frontendInstance(m) {
				walk(m)
			}
		}
	}
	walk = func(fn *ssa.Function) {
		if fn == nil || visited[fn] {
			return
		}
		visited[fn] = true
		if frontendInstance(fn) {
			live[fn] = true
		}
		for _, anon := range fn.AnonFuncs {
			walk(anon)
		}
		for _, block := range fn.Blocks {
			for _, instr := range block.Instrs {
				if mi, ok := instr.(*ssa.MakeInterface); ok {
					walkType(mi.X.Type())
				} else if ta, ok := instr.(*ssa.TypeAssert); ok {
					walkType(ta.AssertedType)
				}
				operands = instr.Operands(operands[:0])
				for _, op := range operands {
					if op == nil || *op == nil {
						continue
					}
					if target, ok := (*op).(*ssa.Function); ok {
						walk(target)
					}
				}
			}
		}
	}
	for _, fn := range f.functions {
		owner := f.owners[f.functionPackage(fn)]
		if (owner == nil || nonCached[owner]) && len(fn.Blocks) > 0 {
			walk(fn)
		}
	}
	for fn := range f.instances {
		owner := f.owners[f.functionPackage(fn)]
		if owner != nil && nonCached[owner] && len(fn.Blocks) > 0 {
			walk(fn)
		}
	}
	return live
}

// rootInlineSourcePackages identifies the small set of dependency packages
// whose source bodies are needed by the current invocation's initial root
// packages (either for cross-package -Os inlining or direct generic
// instantiation). Persisting this hint lets subsequent incremental builds skip
// parsing unrelated dependencies via .llgotypes without retrying.
func (f *frontendCache) rootInlineSourcePackages() []string {
	roots := make(map[Package]bool, len(f.ctx.initial))
	for _, initPkg := range f.ctx.initial {
		if pkg := f.ctx.pkgs[initPkg]; pkg != nil {
			roots[pkg] = true
		}
	}
	needed := make(map[string]bool)
	for fn := range f.liveGenericInstances(roots) {
		if owner := f.owners[f.functionPackage(fn)]; owner != nil && !roots[owner] && owner.Name != "main" {
			needed[owner.ID] = true
		}
	}
	inlineActive := !f.ctx.frontendOptions.DisableInlineBodyImports &&
		!devIncrementalModeEnabled() &&
		(f.ctx.buildConf == nil || f.ctx.buildConf.OptLevel != optlevel.O0)
	if inlineActive {
		bodyBudget, _, depth := cl.FrontendInlinePolicy()
		storedBodies := make(map[string]bool)
		costs := make(map[string]int)
		for _, record := range f.records {
			for _, fn := range record.Functions {
				costs[fn.ID] = fn.Facts.InlineCost
				storedBodies[fn.ID] = fn.Body != ""
			}
		}
		targets := make(map[*ssa.Function]*ssa.Function)
		active := make(map[*ssa.Function]bool)
		var scanned map[*ssa.Function]int
		var visit func(*ssa.Function, int)
		visit = func(fn *ssa.Function, level int) {
			if fn == nil || active[fn] || level > depth {
				return
			}
			if prior, ok := scanned[fn]; ok && prior <= level {
				return
			}
			scanned[fn] = level
			active[fn] = true
			defer delete(active, fn)
			for _, block := range fn.Blocks {
				for _, instr := range block.Instrs {
					call, ok := instr.(ssa.CallInstruction)
					if !ok {
						continue
					}
					callee := call.Common().StaticCallee()
					target, resolved := targets[callee]
					if !resolved {
						target = cl.ResolveInlineTarget(callee, f.ctx.patches)
						targets[callee] = target
					}
					if target == nil || storedBodies[f.functionID(target)] {
						continue
					}
					if cost, ok := costs[f.functionID(target)]; ok && cost <= bodyBudget {
						if owner := f.owners[target.Pkg]; owner != nil && !roots[owner] && owner.Name != "main" {
							needed[owner.ID] = true
						}
						visit(target, level+1)
					}
				}
			}
		}
		// Keep the producer list for local consumers as well as the initial
		// packages. It is an admission hint only: every archive is still
		// validated against the actual source and dependency graph.
		if f.loader.bodyHints.Consumers == nil {
			f.loader.bodyHints.Consumers = make(map[string][]string)
		}
		perOwner := make(map[Package]map[string]bool)
		perOwnerScans := make(map[Package]map[*ssa.Function]int)
		rootScan := make(map[*ssa.Function]int)
		rootNeeds := needed
		record := func(fn *ssa.Function) {
			owner := f.owners[f.functionPackage(fn)]
			if owner == nil || len(fn.Blocks) == 0 {
				return
			}
			if roots[owner] {
				needed, scanned = rootNeeds, rootScan
			} else {
				if _, local := f.loader.localInputs[owner.ID]; !local {
					return
				}
				scanned = perOwnerScans[owner]
				needed = perOwner[owner]
				if needed == nil {
					needed = make(map[string]bool)
					perOwner[owner] = needed
					scanned = make(map[*ssa.Function]int)
					perOwnerScans[owner] = scanned
				}
			}
			visit(fn, 0)
		}
		for _, fn := range f.functions {
			record(fn)
		}
		for fn := range f.instances {
			record(fn)
		}
		for owner, ids := range perOwner {
			for _, old := range f.loader.bodyHints.Consumers[owner.ID] {
				ids[old] = true
			}
			delete(ids, owner.ID)
			f.loader.bodyHints.Consumers[owner.ID] = sortedBodyOwners(ids)
		}
		needed = rootNeeds
	}
	generics := make(map[string]bool)
	for _, id := range f.loader.bodyHints.GenericOwners {
		generics[id] = true
	}
	for fn := range f.instances {
		if owner := f.owners[f.functionPackage(fn)]; owner != nil && f.loader.eligible(owner.Package) {
			generics[owner.ID] = true
		}
	}
	f.loader.bodyHints.GenericOwners = sortedBodyOwners(generics)
	return sortedBodyOwners(needed)
}

func sortedBodyOwners(needed map[string]bool) []string {
	out := make([]string, 0, len(needed))
	for id := range needed {
		out = append(out, id)
	}
	sort.Strings(out)
	return out
}

func derefFrontendType(typ types.Type) types.Type {
	if pointer, ok := typ.(*types.Pointer); ok {
		return types.Unalias(pointer.Elem())
	}
	return types.Unalias(typ)
}

// frontendCallerSynthetic reports whether fn is a per-use-site synthetic
// wrapper ($bound method value or $thunk method expression) generated on demand
// with a body by ssa.Builder. Multiple call sites legitimately create distinct
// *ssa.Function instances with identical identities and never rely on opaque
// package contracts.
func frontendCallerSynthetic(fn *ssa.Function) bool {
	if fn == nil || fn.Pkg != nil || fn.Parent() != nil {
		return false
	}
	return strings.HasPrefix(fn.Synthetic, "bound method wrapper for ") ||
		strings.HasPrefix(fn.Synthetic, "thunk for ")
}

// Instances and nested bodies can depend on caller-defined types outside the
// defining library's source closure. They remain source/body imports rather
// than being certified by that library's generic archive contract.
func frontendInstance(fn *ssa.Function) bool {
	for fn != nil {
		if fn.Origin() != nil || len(fn.TypeArgs()) != 0 {
			return true
		}
		fn = fn.Parent()
	}
	return false
}
