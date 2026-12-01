// Copyright 2026 The XGo Authors (xgo.dev). All rights reserved.
// Use of this source code is governed by the Apache License, Version 2.0.

package build

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"go/token"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"sync"

	"github.com/xgo-dev/llgo/cmd/compiler/cl"
	"github.com/xgo-dev/llgo/cmd/compiler/frontcache"
	"github.com/xgo-dev/llgo/cmd/compiler/goescape"
	"github.com/xgo-dev/llgo/ssa"
	"github.com/xgo-dev/llgo/types"
)

const frontendExportVersion = 13

type frontendFunction struct {
	ID       string
	Body     string `json:"-"` // Optional SSA bytes are carried by the binary format.
	Facts    cl.FrontendFacts
	Escape   *goescape.Summary `json:",omitempty"`
	CacheKey string            `json:",omitempty"`
}

// frontendExport certifies both the source-derived features and the particular
// archive whose placement/caller contracts it describes. Source features may
// be read before whole-program feature selection; archive contracts may only
// be used after the final archive fingerprint matches Archive.
type frontendExport struct {
	Version      int
	Input        string
	Archive      string
	Functions    []frontendFunction
	Types        frontcache.TypeGraph
	RuntimeTypes []int
	Link         *frontendLinkExport `json:",omitempty"`
}

type frontendEnvelope struct {
	Digest  string
	Payload json.RawMessage
}

type frontendCache struct {
	ctx            *context
	keys           map[string]string
	baseKeys       map[string]string
	locals         map[string]string
	consumerKeys   map[string]string
	inlineBodies   map[string]string
	pkgInlineIDs   map[string]map[string]bool
	depInlineAll   map[string]map[string]bool
	hasLocalDep    map[string]bool
	calleeCertHit  map[string]bool
	records        map[string]*frontendExport
	runtimeTypes   map[*frontendExport][]types.Type
	owners         map[*ssa.Package]Package
	packages       map[string]*types.Package
	ids            map[*types.Package]string
	types          *frontcache.Types
	entries        []ssaBuildEntry
	built          map[*ssa.Package]bool
	methods        []*ssa.Function
	functions      map[string]*ssa.Function
	instances      map[*ssa.Function]bool
	bound          map[*ssa.Function]bool
	fnIDs          map[*ssa.Function]string
	imports        map[*ssa.Function]goescape.Summary
	importKeys     map[*ssa.Function]string
	opaquePkgs     map[*ssa.Package]bool
	ambiguous      map[string]bool
	uncacheable    map[Package]bool
	fingerprintErr map[Package]bool
	sourceReason   map[string]string
	loader         *frontendTypeLoader
	err            error
	bodyFiles      map[string]*token.File
	decodedBodies  map[*ssa.Function]*ssa.Function
	programInput   string
	program        *frontendProgramExport
}

func frontendCacheEnabled(conf *Config) bool {
	return cacheEnabled() && isEnvOn(llgoEscapeCache, true) && !conf.ForceRebuild && conf.ModuleHook == nil &&
		conf.Mode != ModeGen && conf.BuildMode == BuildModeExe && !conf.deadcodeDropEnabled() && conf.DependencyEscapeDiagnostics <= 0
}

func (c *context) newFrontendCache(entries []ssaBuildEntry, mode ssa.BuilderMode) *frontendCache {
	if !frontendCacheEnabled(c.buildConf) || c.mode == ModeGen {
		return nil
	}
	f := &frontendCache{ctx: c, entries: entries, keys: make(map[string]string), locals: make(map[string]string),
		records: make(map[string]*frontendExport), owners: make(map[*ssa.Package]Package),
		packages: make(map[string]*types.Package), ids: make(map[*types.Package]string), built: make(map[*ssa.Package]bool)}
	for _, entry := range entries {
		if entry.pkg != nil && entry.pkg.Pkg != nil {
			f.packages[entry.id], f.ids[entry.pkg.Pkg] = entry.pkg.Pkg, entry.id
		}
	}
	for _, pkg := range c.pkgByID {
		f.owners[pkg.SSA] = pkg
		if pkg.AltPkg != nil {
			f.owners[c.progSSA.Package(pkg.AltPkg.Types)] = pkg
		}
	}
	f.types = frontcache.NewTypes(f.ids, c.progSSA.Fset)
	if c.buildConf.Goarch == "wasm" {
		f.programInput = f.programKey(mode)
		f.program = f.loadProgram()
	}
	return f
}

// inputKey is deliberately separate from the final archive key. Late Wasm
// feature decisions and initializer-removal plans are not known yet. Reusing
// a provisional final fingerprint would silently freeze those inputs to zero.
func (f *frontendCache) inputKey(pkg Package) (string, error) {
	if key, ok := f.keys[pkg.ID]; ok {
		return key, nil
	}
	// Source replacements can form cycles. Commit a component once all of its
	// outgoing dependency keys are known. Shared dependencies then contribute one
	// fixed-size key per import, including on a diamond-shaped import graph.
	type node struct {
		pkg        Package
		order, low int
		active     bool
		inputs     []string
	}
	if f.consumerKeys == nil {
		f.consumerKeys = make(map[string]string)
	}
	if f.baseKeys == nil {
		f.baseKeys = make(map[string]string)
	}
	if f.inlineBodies == nil {
		f.inlineBodies = make(map[string]string)
	}
	if f.pkgInlineIDs == nil {
		f.pkgInlineIDs = make(map[string]map[string]bool)
	}
	if f.depInlineAll == nil {
		f.depInlineAll = make(map[string]map[string]bool)
	}
	if f.hasLocalDep == nil {
		f.hasLocalDep = make(map[string]bool)
	}
	if f.calleeCertHit == nil {
		f.calleeCertHit = make(map[string]bool)
	}
	nodes := make(map[string]*node)
	var stack []*node
	var visit func(Package) error
	visit = func(current Package) error {
		n := &node{pkg: current, order: len(nodes), low: len(nodes), active: true}
		nodes[current.ID] = n
		stack = append(stack, n)
		local := f.locals[current.ID]
		if local == "" {
			var err error
			local, err = f.computeLocalFingerprint(f.manifestTemplate(), current)
			if err != nil {
				return err
			}
			f.locals[current.ID] = local
		}

		var depInline map[string]bool
		localDep := false
		for _, dep := range effectiveDependencies(current) {
			if f.keys[dep.ID] == "" {
				other := nodes[dep.ID]
				if other == nil {
					loaded := f.ctx.pkgByID[dep.ID]
					if loaded == nil {
						loaded = &aPackage{Package: dep}
					}
					if err := visit(loaded); err != nil {
						return err
					}
					n.low = min(n.low, nodes[dep.ID].low)
				} else if other.active {
					n.low = min(n.low, other.order)
				}
			}
			n.inputs = append(n.inputs, current.ID+"\x00"+dep.ID+"\x00"+moduleVersion(dep.Module)+"\x00"+f.consumerKey(dep.ID))
			if !isRuntimePkg(dep.PkgPath) {
				if dep.Module != nil && moduleVersion(dep.Module) == "" {
					localDep = true
				}
				if f.hasLocalDep[dep.ID] {
					localDep = true
				}
			}
			if ids := f.pkgInlineIDs[dep.ID]; len(ids) > 0 {
				if depInline == nil {
					depInline = make(map[string]bool, len(ids))
				}
				for cid := range ids {
					depInline[cid] = true
				}
			}
		}
		if n.low != n.order {
			return nil
		}
		var members []*node
		var inputs []string
		for {
			last := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			last.active = false
			members = append(members, last)
			inputs = append(inputs, last.inputs...)
			inputs = append(inputs, last.pkg.ID+"\x00"+f.locals[last.pkg.ID])
			if last == n {
				break
			}
		}
		component := frontendComponent(inputs)
		for _, m := range members {
			id := m.pkg.ID
			baseKey := frontendGraphKey(id, component)
			f.baseKeys[id] = baseKey
			key := baseKey
			if len(members) == 1 {
				if localDep {
					f.hasLocalDep[id] = true
				}
				if len(depInline) > 0 {
					f.depInlineAll[id] = depInline
					if callees, ok := f.loadCalleeSet(baseKey); ok {
						f.calleeCertHit[id] = true
						if overlay := f.inlineOverlayDigest(baseKey, callees); overlay != "" {
							key = frontendDigest([]byte(baseKey + "\x00inline:" + overlay))
						}
					} else {
						all := make([]string, 0, len(depInline))
						for cid := range depInline {
							all = append(all, cid)
						}
						sort.Strings(all)
						if overlay := f.inlineOverlayDigest(baseKey, all); overlay != "" {
							key = frontendDigest([]byte(baseKey + "\x00inline:" + overlay))
						}
					}
				}
				local := f.locals[id]
				contract := f.consumerContract(m.pkg, baseKey, local)
				var ownAndDep map[string]bool
				if len(depInline) > 0 || len(contract.InlineBodies) > 0 {
					ownAndDep = make(map[string]bool, len(depInline)+len(contract.InlineBodies))
					for cid := range depInline {
						ownAndDep[cid] = true
					}
					for cid, digest := range contract.InlineBodies {
						f.inlineBodies[cid] = digest
						ownAndDep[cid] = true
					}
					f.pkgInlineIDs[id] = ownAndDep
				}
				if contract.SurfaceLocal != local {
					f.consumerKeys[id] = frontendGraphKey(id, frontendComponent(append(slices.Clone(m.inputs), id+"\x00"+contract.SurfaceLocal)))
				} else if key != baseKey {
					f.consumerKeys[id] = baseKey
				}
			}
			f.keys[id] = key
		}
		return nil
	}
	if err := visit(pkg); err != nil {
		return "", err
	}
	return f.keys[pkg.ID], nil
}

// Replacement cycles retain their full component identity. A package's own
// artifacts always use keys; only dependency edges may use a narrower key.
func (f *frontendCache) consumerKey(id string) string {
	if key := f.consumerKeys[id]; key != "" {
		return key
	}
	return f.keys[id]
}

func frontendComponent(inputs []string) string {
	sort.Strings(inputs)
	data, _ := json.Marshal(inputs)
	return frontendDigest(data)
}

func frontendGraphKey(id, component string) string {
	return frontendDigest([]byte(fmt.Sprintf("frontend-graph:%d:%s\x00%s", frontendExportVersion, id, component)))
}

func frontendDigest(data []byte) string {
	digest := sha256.Sum256(data)
	return hex.EncodeToString(digest[:])
}

func (f *frontendCache) path(key string) string {
	return filepath.Join(f.ctx.ensureCacheManager().root, "frontend", key+".llgoex")
}

func (f *frontendCache) manifestTemplate() *manifestBuilder {
	base := newManifestBuilder()
	f.ctx.collectEnvInputs(base)
	f.ctx.collectCommonInputs(base)
	base.common.WasmReflectBridges, base.common.WasmFuncInfoEntries, base.common.WasmRuntimeFree = false, false, false
	if len(base.common.BuildTags) > 1 {
		base.common.BuildTags = append([]string(nil), base.common.BuildTags...)
		sort.Strings(base.common.BuildTags)
	}
	return base
}

func (f *frontendCache) computeLocalFingerprint(base *manifestBuilder, current Package) (string, error) {
	m := newManifestBuilder()
	m.env = base.env
	m.common = base.common
	if err := f.ctx.collectPackageInputs(m, current); err != nil {
		return "", err
	}
	m.pkg.DeadInits, m.pkg.FrontendInputs = nil, ""
	return m.Fingerprint(), nil
}

// precomputeLocals populates f.locals for pkgs and all reachable effective
// dependencies in parallel, warming non-thread-safe metadata caches once up front.
func (f *frontendCache) precomputeLocals(pkgs []Package, limit int) {
	seen := make(map[string]bool, len(pkgs))
	var todo []Package
	var collect func(Package)
	collect = func(current Package) {
		if current == nil || seen[current.ID] {
			return
		}
		seen[current.ID] = true
		if f.locals[current.ID] == "" {
			todo = append(todo, current)
		}
		for _, dep := range effectiveDependencies(current) {
			loaded := f.ctx.pkgByID[dep.ID]
			if loaded == nil {
				loaded = &aPackage{Package: dep}
			}
			collect(loaded)
		}
	}
	for _, pkg := range pkgs {
		collect(pkg)
	}
	if len(todo) == 0 {
		return
	}

	// Warm shared caches serially before fanning out file digesting across workers.
	_ = f.ctx.ensureCacheManager()
	_ = f.ctx.getLLVMVersion()
	base := f.manifestTemplate()
	for _, pkg := range todo {
		_, _ = pkgSFiles(f.ctx, pkg.Package)
		if f.ctx.mode != ModeGen {
			_, _ = llgoPkgFileInputs(f.ctx, pkg.Package)
			if pkg.AltPkg != nil {
				_, _ = llgoPkgFileInputs(f.ctx, pkg.AltPkg.Package)
			}
		}
	}

	results := make([]string, len(todo))
	forEachFrontendPackage(len(todo), limit, func(i int) {
		if fp, err := f.computeLocalFingerprint(base, todo[i]); err == nil {
			results[i] = fp
		}
	})
	for i, pkg := range todo {
		if results[i] != "" {
			f.locals[pkg.ID] = results[i]
		}
	}
}

func (f *frontendCache) loadByKey(cacheRoot, key string) *frontendExport {
	if key == "" {
		return nil
	}
	path := filepath.Join(cacheRoot, "frontend", key+".llgoex")
	info, err := os.Stat(path)
	if err != nil || info.Size() > goescape.MaxCacheBytes {
		return nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	record, err := unmarshalFrontendExport(data)
	if err != nil || record.Version != frontendExportVersion ||
		record.Input != key || record.Archive == "" || record.Link == nil || len(record.Functions) == 0 {
		return nil
	}
	return record
}

type frontendLoadResult struct {
	key    string
	record *frontendExport
}

// Workers write to distinct result slots; publishing into the shared maps
// happens in package order after all workers finish.
func forEachFrontendPackage(count, limit int, visit func(int)) {
	workers := min(limit, count)
	if workers <= 1 {
		for i := range count {
			visit(i)
		}
		return
	}
	var wg sync.WaitGroup
	jobs := make(chan int)
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range jobs {
				visit(i)
			}
		}()
	}
	for i := range count {
		jobs <- i
	}
	close(jobs)
	wg.Wait()
}

func (f *frontendCache) loadAll(pkgs []Package, limit int) []frontendLoadResult {
	f.precomputeLocals(pkgs, limit)
	cacheRoot := f.ctx.ensureCacheManager().root
	results := make([]frontendLoadResult, len(pkgs))
	for i, pkg := range pkgs {
		results[i].key, _ = f.inputKey(pkg)
	}
	forEachFrontendPackage(len(pkgs), limit, func(i int) {
		pkg := pkgs[i]
		if results[i].key != "" && pkg.Name != "main" && !f.ctx.packageCacheDisabled(pkg.ID) {
			results[i].record = f.loadByKey(cacheRoot, results[i].key)
		}
	})
	return results
}

func (f *frontendCache) load(pkg Package) *frontendExport {
	key, err := f.inputKey(pkg)
	if err != nil || key == "" {
		return nil
	}
	return f.loadByKey(f.ctx.ensureCacheManager().root, key)
}

func (f *frontendCache) store(pkg Package) error {
	record := f.records[pkg.ID]
	if record == nil || record.Input == "" || pkg.frontendOpaque != nil || pkg.linkSnapshot == nil || pkg.Name == "main" || f.ctx.packageCacheDisabled(pkg.ID) || f.ctx.sourceDigests.mutated() {
		return nil
	}
	// The pre-backend feature record is immutable. Each package worker owns
	// its own copy and type encoder when adding the archive's link snapshot.
	copy := *record
	copy.Archive = pkg.Fingerprint
	link, err := f.exportLink(pkg.linkSnapshot)
	if err != nil {
		return err
	}
	copy.Link = link
	encoded, err := marshalFrontendExport(&copy)
	if err != nil || len(encoded) > goescape.MaxCacheBytes {
		return err
	}
	if err := writeFileAtomicBytes(f.path(record.Input), encoded); err != nil {
		return err
	}
	if f.loader != nil {
		return f.loader.store(pkg)
	}
	return nil
}

func (f *frontendCache) orderedPackages() []Package {
	var pkgs []Package
	for _, pkg := range f.ctx.pkgByID {
		pkgs = append(pkgs, pkg)
	}
	sort.Slice(pkgs, func(i, j int) bool { return pkgs[i].ID < pkgs[j].ID })
	return pkgs
}
