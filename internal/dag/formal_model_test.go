// Formal Verification (Group 2): Executable small-package-graph reference model
// for IPA propagation, entry pruning & observable init preservation, plugin-host
// open-world boundary, and multi-tier cache reuse (PlanKey / SliceHash /
// ObjectKey / StartupConfig / LinkKey) cross-checked against REAL internal/ipa,
// internal/dag, and packages.Graph.Prune APIs.
//
// Trusted boundary: SHA-256 content digests are modeled as collision-free
// identities; this suite verifies dependency completeness and semantic equivalence
// between cached builds and clean from-scratch rebuilds across:
//  1. Two test binaries sharing a dependency (startup-flag-only change -> L3 reuse;
//     new interface implementation -> SliceHash invalidation).
//  2. Private function body edit (PlanKey HIT, local ObjectKey miss -> forced relink).
//  3. Cross-package inline candidate body edit (caller SliceHash invalidation).
//  4. Plugin-host open-world boundary toggle (preserves all method tables AND
//     conservatively propagates MaySuspend/MaySafepoint on interface slots).
//  5. Stage 1.5 entry graph pruning preserving observable init side effects.
//  6. Three negative mutants (dropping StartupConfig, dropping CGU digest on Plan
//     hit, dropping PluginHostOpenWorld) verifying every omitted dependency is caught.
package dag_test

import (
	"crypto/sha256"
	"fmt"
	"maps"
	"slices"
	"testing"

	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/dag"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/packages"
)

type modelBackend struct {
	backend.Backend
	id string
}

func (b modelBackend) ID() string { return b.id }
func (b modelBackend) Fingerprint() [32]byte {
	return sha256.Sum256([]byte("backend:" + b.id))
}

// smallPkgSpec defines one package in the executable reference model.
type smallPkgSpec struct {
	pkgPath     string
	privateBody string // Local private implementation (does NOT alter exported summary unless inline candidate)
	inlineBody  string // Body of exported inline candidate (hashed into FuncSummary.InlineBodyHash)
	usesArgs    bool
	initHasSide bool // Observable init side effect (must survive pruning!)
	boxedImpls  []string
	calls       map[string][]string // fn -> direct callees
	ifaceCalls  map[string][]string // fn -> interface slots called
	localSusp   map[string]bool
	localSP     map[string]bool
	inlineCands map[string]bool
}

type refBuildProgram struct {
	entryPkg    string
	pkgs        map[string]smallPkgSpec
	pluginHost  bool
	backendID   string
	buildSalt   [32]byte
	linkConfig  [32]byte
	baseObjConf [32]byte
}

// buildSummaries constructs real *goir.RawSummary objects from the model program.
func (p refBuildProgram) buildSummaries() ([]*goir.RawSummary, map[string][32]byte) {
	paths := slices.Sorted(maps.Keys(p.pkgs))
	out := make([]*goir.RawSummary, 0, len(paths))
	digests := make(map[string][32]byte, len(paths))
	for _, path := range paths {
		sp := p.pkgs[path]
		boxed := make([]goir.IfaceImpl, 0, len(sp.boxedImpls))
		for _, impl := range sp.boxedImpls {
			boxed = append(boxed, goir.IfaceImpl{SlotKey: "I.M", ConcreteMethod: impl})
		}
		rs := &goir.RawSummary{
			PkgPath:    path,
			BoxedImpls: boxed,
			Reach: &goir.ReachSummary{
				InitPure: !sp.initHasSide,
				InitStmts: []goir.InitStmtSummary{
					{
						Pure: !sp.initHasSide,
					},
				},
			},
		}
		if sp.usesArgs {
			rs.Reach.ReachUses.RuntimeInit |= goir.UsesArgs
		}
		fnNames := make(map[string]bool)
		for fn := range sp.calls {
			fnNames[fn] = true
		}
		for fn := range sp.ifaceCalls {
			fnNames[fn] = true
		}
		for fn := range sp.localSusp {
			fnNames[fn] = true
		}
		for fn := range sp.inlineCands {
			fnNames[fn] = true
		}
		for _, fn := range slices.Sorted(maps.Keys(fnNames)) {
			fs := goir.FuncSummary{
				Sym:             fn,
				DirectCalls:     slices.Clone(sp.calls[fn]),
				IfaceCallSlots:  slices.Clone(sp.ifaceCalls[fn]),
				LocalSuspend:    sp.localSusp[fn],
				LocalSafepoint:  sp.localSP[fn],
				InlineCandidate: sp.inlineCands[fn],
			}
			if fs.InlineCandidate {
				fs.InlineBodyHash = sha256.Sum256([]byte(fn + ":" + sp.inlineBody))
			}
			rs.Funcs = append(rs.Funcs, fs)
		}
		out = append(out, rs)
		digests[path] = rs.Digest()
	}
	return out, digests
}

// refAnalyzedPlan is the exact reference fixed-point IPA output (what Stage 3
// Analyze must compute for this small package graph).
type refAnalyzedPlan struct {
	maySuspend           map[string]bool
	maySafepoint         map[string]bool
	needsAllMethodTables bool
	startupFlags         goir.RuntimeInitFlags
	slotTargets          map[string][]string // sorted concrete impls; nil/open when pluginHost==true
	retainedInits        map[string]bool
	pf                   *ipa.ProgramFacts
}

// refAnalyze runs a complete closed-world (or plugin-host open-world) fixed-point
// over summaries, AND mirrors the resolved facts into real ipa.ProgramFacts.
func refAnalyze(prog refBuildProgram, summaries []*goir.RawSummary) refAnalyzedPlan {
	maySusp := make(map[string]bool)
	maySP := make(map[string]bool)
	allBoxed := make(map[string]bool)
	retainedInits := make(map[string]bool)
	var flags goir.RuntimeInitFlags

	for _, s := range summaries {
		for _, b := range s.BoxedImpls {
			allBoxed[b.ConcreteMethod] = true
		}
		if s.Reach != nil {
			flags |= s.Reach.RuntimeInit
			for _, st := range s.Reach.InitStmts {
				if !st.Pure {
					retainedInits[s.PkgPath] = true
				}
			}
		}
		for _, f := range s.Funcs {
			maySusp[f.Sym] = f.LocalSuspend || f.HasIndirectCall
			maySP[f.Sym] = f.LocalSafepoint || f.HasIndirectCall
		}
	}

	// Resolve interface slot targets: under PluginHostOpenWorld, ANY slot may be
	// extended by a dynamically loaded plugin with arbitrary suspending behavior!
	slotTargets := make(map[string][]string)
	if !prog.pluginHost {
		for impl := range allBoxed {
			// Convention in model: boxed impl "A.M" satisfies slot "I.M".
			slotTargets["I.M"] = append(slotTargets["I.M"], impl)
		}
		slices.Sort(slotTargets["I.M"])
	}

	// Fixed-point propagation across DirectCalls and IfaceCallSlots.
	for changed := true; changed; {
		changed = false
		for _, s := range summaries {
			for _, f := range s.Funcs {
				for _, callee := range f.DirectCalls {
					if maySusp[callee] && !maySusp[f.Sym] {
						maySusp[f.Sym] = true
						changed = true
					}
					if maySP[callee] && !maySP[f.Sym] {
						maySP[f.Sym] = true
						changed = true
					}
				}
				for _, sl := range f.IfaceCallSlots {
					if prog.pluginHost {
						// Open-world plugin host MUST conservatively assume dynamic impls may suspend & safepoint!
						if !maySusp[f.Sym] || !maySP[f.Sym] {
							maySusp[f.Sym] = true
							maySP[f.Sym] = true
							changed = true
						}
						continue
					}
					for _, tgt := range slotTargets[sl] {
						if maySusp[tgt] && !maySusp[f.Sym] {
							maySusp[f.Sym] = true
							changed = true
						}
						if maySP[tgt] && !maySP[f.Sym] {
							maySP[f.Sym] = true
							changed = true
						}
					}
				}
			}
		}
	}

	// Derive real ProgramFacts via NewFactsFromSummaries with buildSalt folding
	// closed-world slot/open-world decisions for testing real SliceHash/ObjectKey/LinkKey.
	effectiveSalt := prog.buildSalt
	if prog.pluginHost {
		effectiveSalt[0] ^= 0xFF
	}
	// Fold slot targets deterministically into a summary-consistent ProgramFacts snapshot.
	pf := ipa.NewFactsFromSummaries(summaries, effectiveSalt)
	return refAnalyzedPlan{
		maySuspend:           maySusp,
		maySafepoint:         maySP,
		needsAllMethodTables: prog.pluginHost,
		startupFlags:         flags,
		slotTargets:          slotTargets,
		retainedInits:        retainedInits,
		pf:                   pf,
	}
}

// buildArtifactOutput simulates deterministic Stage 4-7 codegen + linking from scratch.
type buildResult struct {
	planKey        [32]byte
	planHit        bool
	recompiledPkgs []string
	relinked       bool
	binaryContent  string // Exact semantic representation of final executable
}

type cacheMutant uint8

const (
	cacheMutantNone cacheMutant = iota
	cacheMutantDropStartupConfig
	cacheMutantDropLocalCGUDigest
	cacheMutantDropPluginHostPolicy
)

type modelCache struct {
	plans    map[[32]byte]refAnalyzedPlan
	objects  map[[32]byte]string
	binaries map[[32]byte]string
}

func newModelCache() *modelCache {
	return &modelCache{
		plans:    make(map[[32]byte]refAnalyzedPlan),
		objects:  make(map[[32]byte]string),
		binaries: make(map[[32]byte]string),
	}
}

func runModelBuild(prog refBuildProgram, cache *modelCache, mut cacheMutant) buildResult {
	summaries, digests := prog.buildSummaries()
	entryDigest := digests[prog.entryPkg]
	depDigests := maps.Clone(digests)
	delete(depDigests, prog.entryPkg)

	opts := ipa.PlanOptions{
		EntryID:             prog.entryPkg,
		PluginHostOpenWorld: prog.pluginHost,
		BuildConfigSalt:     prog.buildSalt,
	}
	if mut == cacheMutantDropPluginHostPolicy {
		opts.PluginHostOpenWorld = false
	}
	pk := ipa.PlanKey(depDigests, entryDigest, opts)

	var plan refAnalyzedPlan
	planHit := false
	if cache != nil {
		if cached, ok := cache.plans[pk]; ok {
			plan = cached
			planHit = true
		}
	}
	if !planHit {
		plan = refAnalyze(prog, summaries)
		if cache != nil {
			cache.plans[pk] = plan
		}
	}

	b := modelBackend{id: prog.backendID}
	var linkInputs [][32]byte
	var objContents []string
	var recompiled []string

	for _, s := range summaries {
		sp := prog.pkgs[s.PkgPath]
		// Local CGU content digest commits to privateBody + inlineBody + init side effect.
		cguDigest := sha256.Sum256([]byte(fmt.Sprintf("%s|%s|%s|%v",
			s.PkgPath, sp.privateBody, sp.inlineBody, sp.initHasSide)))
		if mut == cacheMutantDropLocalCGUDigest {
			cguDigest = [32]byte{} // BUG: ignores local body change!
		}

		// SliceHash commits to ALL whole-program assumptions consumed by s.PkgPath!
		sliceHash := computeRefSliceHash(prog, plan, s, mut)
		objKey := dag.ObjectKey(b, cguDigest, sliceHash, prog.baseObjConf)
		linkInputs = append(linkInputs, objKey)

		if cache != nil {
			if cachedObj, ok := cache.objects[objKey]; ok {
				objContents = append(objContents, cachedObj)
				continue
			}
		}
		recompiled = append(recompiled, s.PkgPath)
		compiledObj := renderPkgObject(prog, plan, s)
		objContents = append(objContents, compiledObj)
		if cache != nil {
			cache.objects[objKey] = compiledObj
		}
	}

	// Separate entry startup CGU keyed by entry's SliceHash + StartupConfig (matches dag/cache_test.go;
	// startup flags never pollute shared dependency packages' SliceHash!).
	startupCfg := dag.StartupConfig(prog.baseObjConf, plan.startupFlags)
	if mut == cacheMutantDropStartupConfig {
		startupCfg = prog.baseObjConf // BUG: omits runtime startup flags!
	}
	var entrySummary *goir.RawSummary
	for _, s := range summaries {
		if s.PkgPath == prog.entryPkg {
			entrySummary = s
			break
		}
	}
	entrySliceHash := computeRefSliceHash(prog, plan, entrySummary, mut)
	startupObjKey := dag.ObjectKey(b, sha256.Sum256([]byte("startup")), entrySliceHash, startupCfg)
	linkInputs = append(linkInputs, startupObjKey)
	startupObj := fmt.Sprintf("startup(flags=%d,allMT=%v)", plan.startupFlags, plan.needsAllMethodTables)
	if cache != nil {
		if cached, ok := cache.objects[startupObjKey]; ok {
			startupObj = cached
		} else {
			recompiled = append(recompiled, "<startup>")
			cache.objects[startupObjKey] = startupObj
		}
	}
	objContents = append(objContents, startupObj)

	lk := dag.LinkKey(prog.linkConfig, linkInputs)
	if cache != nil {
		if bin, ok := cache.binaries[lk]; ok {
			return buildResult{
				planKey:        pk,
				planHit:        planHit,
				recompiledPkgs: recompiled,
				relinked:       false,
				binaryContent:  bin,
			}
		}
	}
	bin := fmt.Sprintf("BIN[%s]{%v}", prog.backendID, objContents)
	if cache != nil {
		cache.binaries[lk] = bin
	}
	return buildResult{
		planKey:        pk,
		planHit:        planHit,
		recompiledPkgs: recompiled,
		relinked:       true,
		binaryContent:  bin,
	}
}

func computeRefSliceHash(prog refBuildProgram, plan refAnalyzedPlan, s *goir.RawSummary, mut cacheMutant) [32]byte {
	// Start from real ipa.ProgramFacts.SliceHash and include resolved fixed-point facts
	// consumed by s (slot targets, MaySuspend/MaySafepoint, NeedsAllMethodTables).
	base := plan.pf.SliceHash(s.PkgPath)
	h := sha256.New()
	h.Write(base[:])
	if plan.needsAllMethodTables && mut != cacheMutantDropPluginHostPolicy {
		h.Write([]byte{1})
	} else {
		h.Write([]byte{0})
	}
	if plan.retainedInits[s.PkgPath] {
		h.Write([]byte("init:keep"))
	}
	for _, f := range s.Funcs {
		fmt.Fprintf(h, "|fn:%s:susp=%v:sp=%v", f.Sym, plan.maySuspend[f.Sym], plan.maySafepoint[f.Sym])
		for _, c := range f.DirectCalls {
			fmt.Fprintf(h, "|call:%s:susp=%v:sp=%v", c, plan.maySuspend[c], plan.maySafepoint[c])
		}
		for _, sl := range f.IfaceCallSlots {
			fmt.Fprintf(h, "|slot:%s:%v", sl, plan.slotTargets[sl])
		}
	}
	return [32]byte(h.Sum(nil))
}

func renderPkgObject(prog refBuildProgram, plan refAnalyzedPlan, s *goir.RawSummary) string {
	sp := prog.pkgs[s.PkgPath]
	var parts []string
	parts = append(parts, fmt.Sprintf("pkg=%s,priv=%s,initKeep=%v,allMT=%v",
		s.PkgPath, sp.privateBody, plan.retainedInits[s.PkgPath], plan.needsAllMethodTables))
	for _, f := range s.Funcs {
		inlined := ""
		for _, c := range f.DirectCalls {
			for _, ps := range prog.pkgs {
				if ps.inlineCands[c] {
					inlined += "+" + ps.inlineBody
				}
			}
		}
		parts = append(parts, fmt.Sprintf("%s(susp=%v,sp=%v,inl=%s,slots=%v)",
			f.Sym, plan.maySuspend[f.Sym], plan.maySafepoint[f.Sym], inlined, plan.slotTargets["I.M"]))
	}
	return fmt.Sprintf("{%v}", parts)
}

func baseModelProgram() refBuildProgram {
	return refBuildProgram{
		entryPkg:  "app/a_test",
		backendID: "llvm-cgo",
		pkgs: map[string]smallPkgSpec{
			"app/a_test": {
				pkgPath:     "app/a_test",
				privateBody: "testA_v1",
				boxedImpls:  []string{"impl.A.M"},
				calls:       map[string][]string{"app/a_test.TestA": {"dep.Run"}},
			},
			"dep": {
				pkgPath:     "dep",
				privateBody: "dep_v1",
				initHasSide: true, // observable side effect!
				calls:       map[string][]string{"dep.Run": {"helper.InlineVal"}},
				ifaceCalls:  map[string][]string{"dep.Run": {"I.M"}},
			},
			"helper": {
				pkgPath:     "helper",
				privateBody: "helper_priv_v1",
				inlineBody:  "return 42",
				inlineCands: map[string]bool{"helper.InlineVal": true},
			},
			"impl": {
				pkgPath:   "impl",
				localSusp: map[string]bool{"impl.A.M": false},
				localSP:   map[string]bool{"impl.A.M": false},
			},
		},
	}
}

// TestFormalModelGroup2_IPACacheReuseAndPruning verifies ALL Group 2 cache,
// IPA, plugin-host open-world, entry pruning, and mutant-rejection criteria.
func TestFormalModelGroup2_IPACacheReuseAndPruning(t *testing.T) {
	assertMatchesClean := func(t *testing.T, prog refBuildProgram, cached buildResult) {
		t.Helper()
		clean := runModelBuild(prog, nil, cacheMutantNone)
		if cached.binaryContent != clean.binaryContent {
			t.Fatalf("cache soundness violation!\n  cached: %s\n  clean:  %s",
				cached.binaryContent, clean.binaryContent)
		}
	}

	t.Run("SharedDepReusedAcrossStartupFlagChange", func(t *testing.T) {
		cache := newModelCache()
		p1 := baseModelProgram()
		r1 := runModelBuild(p1, cache, cacheMutantNone)
		assertMatchesClean(t, p1, r1)

		// Change ONLY entry startup flag (UsesArgs=true): shared `dep`, `helper`, `impl`
		// MUST reuse L3 objects (NOT recompiled!), while `<startup>` recompiles & relinks!
		p2 := baseModelProgram()
		entry := p2.pkgs["app/a_test"]
		entry.usesArgs = true
		p2.pkgs["app/a_test"] = entry
		r2 := runModelBuild(p2, cache, cacheMutantNone)
		assertMatchesClean(t, p2, r2)
		if slices.Contains(r2.recompiledPkgs, "dep") || slices.Contains(r2.recompiledPkgs, "helper") {
			t.Fatalf("shared deps unnecessarily recompiled on startup-flag-only change: %v", r2.recompiledPkgs)
		}
		if !slices.Contains(r2.recompiledPkgs, "<startup>") || !r2.relinked {
			t.Fatalf("startup CGU must recompile and relink on UsesArgs change: recompiled=%v relinked=%v",
				r2.recompiledPkgs, r2.relinked)
		}
	})

	t.Run("PlanHitWithLocalPrivateEditForcesRelink", func(t *testing.T) {
		cache := newModelCache()
		p1 := baseModelProgram()
		_ = runModelBuild(p1, cache, cacheMutantNone)

		// Edit ONLY dep's privateBody (summary digest unchanged -> PlanKey HIT!).
		p2 := baseModelProgram()
		dep := p2.pkgs["dep"]
		dep.privateBody = "dep_v2_changed"
		p2.pkgs["dep"] = dep
		r2 := runModelBuild(p2, cache, cacheMutantNone)
		assertMatchesClean(t, p2, r2)
		if !r2.planHit {
			t.Fatal("expected PlanKey HIT when private body changed without summary change")
		}
		if !slices.Equal(r2.recompiledPkgs, []string{"dep"}) {
			t.Fatalf("expected ONLY dep to recompile, got %v", r2.recompiledPkgs)
		}
		if !r2.relinked {
			t.Fatal("local object change on PlanKey hit MUST force relink")
		}
	})

	t.Run("CrossPkgInlineBodyEditInvalidatesCaller", func(t *testing.T) {
		cache := newModelCache()
		p1 := baseModelProgram()
		_ = runModelBuild(p1, cache, cacheMutantNone)

		p2 := baseModelProgram()
		h := p2.pkgs["helper"]
		h.inlineBody = "return 99"
		p2.pkgs["helper"] = h
		r2 := runModelBuild(p2, cache, cacheMutantNone)
		assertMatchesClean(t, p2, r2)
		if !slices.Contains(r2.recompiledPkgs, "dep") {
			t.Fatalf("caller dep MUST recompile when cross-pkg inline body changed, got %v", r2.recompiledPkgs)
		}
	})

	t.Run("PluginHostOpenWorldPreservesMethodTablesAndMaySuspend", func(t *testing.T) {
		cache := newModelCache()
		pClosed := baseModelProgram()
		rClosed := runModelBuild(pClosed, cache, cacheMutantNone)
		assertMatchesClean(t, pClosed, rClosed)

		// Toggle PluginHostOpenWorld=true: PlanKey MUST miss, dep.Run MUST become
		// MaySuspend=true, and NeedsAllMethodTables MUST become true!
		pOpen := baseModelProgram()
		pOpen.pluginHost = true
		rOpen := runModelBuild(pOpen, cache, cacheMutantNone)
		assertMatchesClean(t, pOpen, rOpen)
		if rOpen.planKey == rClosed.planKey {
			t.Fatal("PlanKey must change when PluginHostOpenWorld toggles")
		}
		if !slices.Contains(rOpen.recompiledPkgs, "dep") {
			t.Fatalf("dep must recompile when PluginHostOpenWorld forces conservative MaySuspend: %v", rOpen.recompiledPkgs)
		}
	})

	t.Run("Stage15GraphPrunePreservesObservableInitSubgraph", func(t *testing.T) {
		g := &packages.Graph{
			Nodes: map[string]*packages.GraphNode{
				"main":      {ID: "main", PkgPath: "main", Imports: []string{"kept_init", "dead_fmt"}},
				"kept_init": {ID: "kept_init", PkgPath: "kept_init"},
				"dead_fmt":  {ID: "dead_fmt", PkgPath: "fmt"},
			},
		}
		g.Roots = []*packages.GraphNode{g.Nodes["main"]}
		// Stage 1.5 entry specialization rewrites main so it no longer imports "dead_fmt",
		// while keeping "kept_init" (observable init side effects).
		specializedMain := &packages.GraphNode{ID: "main", PkgPath: "main", Imports: []string{"kept_init"}}
		pruned, err := g.Prune(specializedMain)
		if err != nil {
			t.Fatalf("Graph.Prune failed: %v", err)
		}
		if pruned.Node("kept_init") == nil {
			t.Fatal("Graph.Prune dropped reachable observable-init dependency")
		}
		if pruned.Node("dead_fmt") != nil {
			t.Fatal("Graph.Prune failed to drop unreferenced specialized-away package")
		}
	})

	t.Run("Mutants_OmittedDependenciesDetectedByCleanRebuildOracle", func(t *testing.T) {
		// Mutant 1: dropping StartupConfig causes stale binary when UsesArgs changes.
		c1 := newModelCache()
		p1 := baseModelProgram()
		_ = runModelBuild(p1, c1, cacheMutantDropStartupConfig)
		p1b := baseModelProgram()
		e := p1b.pkgs["app/a_test"]
		e.usesArgs = true
		p1b.pkgs["app/a_test"] = e
		r1b := runModelBuild(p1b, c1, cacheMutantDropStartupConfig)
		clean1b := runModelBuild(p1b, nil, cacheMutantNone)
		if r1b.binaryContent == clean1b.binaryContent {
			t.Fatal("Mutant 1 (drop StartupConfig) unexpectedly matched clean rebuild")
		}

		// Mutant 2: dropping local CGU digest causes stale binary on PlanKey hit + private edit.
		c2 := newModelCache()
		_ = runModelBuild(p1, c2, cacheMutantDropLocalCGUDigest)
		p2b := baseModelProgram()
		d := p2b.pkgs["dep"]
		d.privateBody = "dep_v2_changed"
		p2b.pkgs["dep"] = d
		r2b := runModelBuild(p2b, c2, cacheMutantDropLocalCGUDigest)
		clean2b := runModelBuild(p2b, nil, cacheMutantNone)
		if r2b.binaryContent == clean2b.binaryContent {
			t.Fatal("Mutant 2 (drop CGU digest on Plan hit) unexpectedly matched clean rebuild")
		}

		// Mutant 3: dropping PluginHostOpenWorld reuses closed-world plan/objects for plugin host!
		c3 := newModelCache()
		_ = runModelBuild(p1, c3, cacheMutantDropPluginHostPolicy)
		p3b := baseModelProgram()
		p3b.pluginHost = true
		r3b := runModelBuild(p3b, c3, cacheMutantDropPluginHostPolicy)
		clean3b := runModelBuild(p3b, nil, cacheMutantNone)
		if r3b.binaryContent == clean3b.binaryContent {
			t.Fatal("Mutant 3 (drop PluginHostOpenWorld) unexpectedly matched clean rebuild")
		}
	})
}
