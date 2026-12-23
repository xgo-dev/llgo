// Formal Verification (Group 2 - End-to-End Unmodified Production Cache Keys):
// Exercises the UNMODIFIED production cache keys (ipa.PlanKey, ipa.ProgramFacts.SliceHash,
// dag.ObjectKey, dag.StartupConfig, dag.LinkKey, packages.Graph.Prune) with ZERO
// wrapper hashing or synthetic key augmentation:
//   - L3 ObjectKey consumes ONLY unmodified pf.SliceHash(pkgPath) + local CGU digest +
//     codegen config (StartupConfig for startup CGU) + Backend.ID()/Fingerprint().
//   - L4 LinkKey consumes ONLY actual artifact CONTENT digests (sha256 of emitted
//     object bytes AND external static archive `.a` bytes in linker order — NOT ObjectKey!).
//
// Verified scenarios (comparing cached output bit-for-bit against clean rebuild):
//  1. Startup-flag-only change (UsesArgs): shared dependency hits L3 ObjectKey (0 recompile);
//     startup CGU misses via StartupConfig; new startup .o content digest forces relink.
//  2. Private function body edit (PlanKey HIT): local CGU digest misses ObjectKey for dep;
//     new dep.o content digest invalidates LinkKey and forces relink.
//  3. Cross-package inline candidate body edit: helper InlineBodyHash changes -> PlanKey
//     misses -> unmodified pf.SliceHash("dep") invalidates -> dep recompiles & relinks.
//  4. External static archive `.a` content change: PlanKey HITS, ALL Go `.o` objects HIT L3
//     (0 Go recompiles!), yet LinkKey misses on sha256(archiveBytes) and forces relink!
//  5. Stage 1.5 Graph.Prune retains observable init subgraph while dropping pruned imports.
//  6. Three negative mutants (dropping StartupConfig, dropping CGU digest on PlanKey hit,
//     dropping external `.a` content digest from LinkKey) all diverge from clean rebuild.
package dag_test

import (
	"crypto/sha256"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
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

type pkgSource struct {
	pkgPath     string
	privateBody string
	inlineBody  string
	usesArgs    bool
	usesReflect bool
	initHasSide bool
	calls       map[string][]string
	inlineCands map[string]bool
}

type buildScenario struct {
	entryPkg        string
	pkgs            map[string]pkgSource
	pkgStrOverrides map[string]map[string]string // Per-package `-ldflags -X` string overrides (Stage 6.1, NOT Stage 2 L2!)
	extArchive      []byte                       // External static `.a` archive linked in linker order
	backendID       string
	buildSalt       [32]byte
	linkConfig      [32]byte
	baseObjConf     [32]byte
}

func (p buildScenario) buildSummaries() ([]*goir.RawSummary, map[string][32]byte) {
	paths := slices.Sorted(maps.Keys(p.pkgs))
	out := make([]*goir.RawSummary, 0, len(paths))
	digests := make(map[string][32]byte, len(paths))
	for _, path := range paths {
		sp := p.pkgs[path]
		var rtInit goir.RuntimeInitFlags
		if sp.usesArgs {
			rtInit |= goir.UsesArgs
		}
		rs := &goir.RawSummary{
			PkgPath: path,
			Reach: &goir.ReachSummary{
				ReachUses: goir.ReachUses{
					UsesReflect: sp.usesReflect,
					RuntimeInit: rtInit,
				},
				InitPure:  !sp.initHasSide,
				InitStmts: []goir.InitStmtSummary{{Pure: !sp.initHasSide}},
			},
		}
		fnNames := make(map[string]bool)
		for fn := range sp.calls {
			fnNames[fn] = true
		}
		for fn := range sp.inlineCands {
			fnNames[fn] = true
		}
		for _, fn := range slices.Sorted(maps.Keys(fnNames)) {
			fs := goir.FuncSummary{
				Sym:             fn,
				DirectCalls:     slices.Clone(sp.calls[fn]),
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

type dagCacheMutant uint8

const (
	dagMutantNone dagCacheMutant = iota
	dagMutantDropStartupConfig
	dagMutantDropLocalCGUDigest
	dagMutantDropExternalArchiveFromLinkKey
	dagMutantDropStringOverridesFromObjectKey
)

type artifactCache struct {
	plans    map[[32]byte]*ipa.ProgramFacts
	objects  map[[32]byte][]byte // ObjectKey -> emitted object bytes
	binaries map[[32]byte]string // LinkKey(contentDigests) -> linked executable
}

func newArtifactCache() *artifactCache {
	return &artifactCache{
		plans:    make(map[[32]byte]*ipa.ProgramFacts),
		objects:  make(map[[32]byte][]byte),
		binaries: make(map[[32]byte]string),
	}
}

type buildOutcome struct {
	planKey        [32]byte
	planHit        bool
	recompiledPkgs []string
	relinked       bool
	binary         string
}

// runProductionKeyBuild runs the build using STRICTLY UNMODIFIED production keys
// (ipa.PlanKey, pf.SliceHash, dag.ObjectKey, dag.StartupConfig, dag.LinkKey).
func runProductionKeyBuild(sc buildScenario, cache *artifactCache, mut dagCacheMutant) buildOutcome {
	summaries, digests := sc.buildSummaries()
	entryDigest := digests[sc.entryPkg]
	depDigests := maps.Clone(digests)
	delete(depDigests, sc.entryPkg)

	opts := ipa.PlanOptions{
		EntryID:         sc.entryPkg,
		BuildConfigSalt: sc.buildSalt,
	}
	pk := ipa.PlanKey(depDigests, entryDigest, opts)

	var pf *ipa.ProgramFacts
	planHit := false
	if cache != nil {
		if cached, ok := cache.plans[pk]; ok {
			pf = cached
			planHit = true
		}
	}
	if !planHit {
		pf = ipa.NewFactsFromSummaries(summaries, sc.buildSalt)
		if cache != nil {
			cache.plans[pk] = pf
		}
	}

	be := modelBackend{id: sc.backendID}
	var linkContentDigests [][32]byte // L4 LinkKey receives CONTENT digests of objects & archives!
	var linkedParts []string
	var recompiled []string

	for _, s := range summaries {
		sp := sc.pkgs[s.PkgPath]
		cguDigest := sha256.Sum256([]byte(fmt.Sprintf("%s|%s|%s|%v",
			s.PkgPath, sp.privateBody, sp.inlineBody, sp.initHasSide)))
		if mut == dagMutantDropLocalCGUDigest {
			cguDigest = [32]byte{} // BUG: omits local CGU digest!
		}

		// Apply package-local `-ldflags -X` string overrides strictly at Stage 6 / L3
		// so L2 Canonical goir & PlanKey remain 100% shared across entries with different `-X`!
		pkgObjConf := sc.baseObjConf
		if mut != dagMutantDropStringOverridesFromObjectKey {
			pkgObjConf = dag.StringOverridesConfig(sc.baseObjConf, sc.pkgStrOverrides[s.PkgPath])
		}

		// STRICT: pass UNMODIFIED production pf.SliceHash(s.PkgPath) directly to dag.ObjectKey!
		objKey := dag.ObjectKey(be, cguDigest, pf.SliceHash(s.PkgPath), pkgObjConf)
		var objBytes []byte
		if cache != nil {
			if cachedObj, ok := cache.objects[objKey]; ok {
				objBytes = cachedObj
			}
		}
		if objBytes == nil {
			recompiled = append(recompiled, s.PkgPath)
			objBytes = emitPkgObjectBytes(sc, pf, s)
			if cache != nil {
				cache.objects[objKey] = objBytes
			}
		}
		// LinkKey consumes the CONTENT digest of the emitted object artifact!
		linkContentDigests = append(linkContentDigests, sha256.Sum256(objBytes))
		linkedParts = append(linkedParts, string(objBytes))
	}

	// Startup CGU keyed by unmodified pf.SliceHash(entryPkg) + StartupConfig.
	startupCfg := dag.StartupConfig(sc.baseObjConf, pf.ProgramCaps().RuntimeInitFlags)
	if mut == dagMutantDropStartupConfig {
		startupCfg = sc.baseObjConf // BUG: omits startup flags!
	}
	startupKey := dag.ObjectKey(be, sha256.Sum256([]byte("startup-cgu")), pf.SliceHash(sc.entryPkg), startupCfg)
	var startupBytes []byte
	if cache != nil {
		if cached, ok := cache.objects[startupKey]; ok {
			startupBytes = cached
		}
	}
	if startupBytes == nil {
		recompiled = append(recompiled, "<startup>")
		startupBytes = []byte(fmt.Sprintf("be=%s,startup(flags=%d,allMT=%v)",
			sc.backendID, pf.ProgramCaps().RuntimeInitFlags, pf.ProgramCaps().NeedsAllMethodTables()))
		if cache != nil {
			cache.objects[startupKey] = startupBytes
		}
	}
	linkContentDigests = append(linkContentDigests, sha256.Sum256(startupBytes))
	linkedParts = append(linkedParts, string(startupBytes))

	// External static archive `.a` content digest in linker order!
	if len(sc.extArchive) > 0 {
		if mut != dagMutantDropExternalArchiveFromLinkKey {
			linkContentDigests = append(linkContentDigests, sha256.Sum256(sc.extArchive))
		}
		linkedParts = append(linkedParts, "archive:"+string(sc.extArchive))
	}

	lk := dag.LinkKey(sc.linkConfig, linkContentDigests)
	if cache != nil {
		if cachedBin, ok := cache.binaries[lk]; ok {
			return buildOutcome{
				planKey:        pk,
				planHit:        planHit,
				recompiledPkgs: recompiled,
				relinked:       false,
				binary:         cachedBin,
			}
		}
	}
	// Linked binary depends STRICTLY on linkConfig + linked artifact bytes
	// (no out-of-band backendID outside emitted object content!).
	bin := fmt.Sprintf("BIN[link=%x]{%v}", sc.linkConfig[:4], linkedParts)
	if cache != nil {
		cache.binaries[lk] = bin
	}
	return buildOutcome{
		planKey:        pk,
		planHit:        planHit,
		recompiledPkgs: recompiled,
		relinked:       true,
		binary:         bin,
	}
}

func emitPkgObjectBytes(sc buildScenario, pf *ipa.ProgramFacts, s *goir.RawSummary) []byte {
	sp := sc.pkgs[s.PkgPath]
	var parts []string
	parts = append(parts, fmt.Sprintf("be=%s,pkg=%s,priv=%s,allMT=%v",
		sc.backendID, s.PkgPath, sp.privateBody, pf.ProgramCaps().NeedsAllMethodTables()))
	if ovs := sc.pkgStrOverrides[s.PkgPath]; len(ovs) > 0 {
		for _, sym := range slices.Sorted(maps.Keys(ovs)) {
			parts = append(parts, fmt.Sprintf("X:%s=%s", sym, ovs[sym]))
		}
	}
	for _, f := range s.Funcs {
		inlText := ""
		for _, callee := range f.DirectCalls {
			if cand, ok := pf.InlineCandidate(callee); ok {
				inlText += fmt.Sprintf("+%s:%x", callee, cand.InlineBodyHash[:4])
			}
		}
		ff := pf.Func(f.Sym)
		parts = append(parts, fmt.Sprintf("%s(susp=%v,sp=%v,inl=%s)", f.Sym, ff.MaySuspend(), ff.MaySafepoint(), inlText))
	}
	return []byte(fmt.Sprintf("{%v}", parts))
}

func baseBuildScenario() buildScenario {
	return buildScenario{
		entryPkg:   "app/a_test",
		backendID:  "llvm-cgo",
		extArchive: []byte("libext_v1_bytes"),
		pkgs: map[string]pkgSource{
			"app/a_test": {
				pkgPath:     "app/a_test",
				privateBody: "testA_v1",
				calls:       map[string][]string{"app/a_test.TestA": {"dep.Run"}},
			},
			"dep": {
				pkgPath:     "dep",
				privateBody: "dep_v1",
				initHasSide: true,
				calls:       map[string][]string{"dep.Run": {"helper.InlineVal"}},
			},
			"helper": {
				pkgPath:     "helper",
				privateBody: "helper_priv_v1",
				inlineBody:  "return 42",
				inlineCands: map[string]bool{"helper.InlineVal": true},
			},
		},
	}
}

// TestFormalModelGroup2_IPACacheReuseAndPruning validates end-to-end cache soundness
// using UNMODIFIED production PlanKey, SliceHash, ObjectKey, StartupConfig, LinkKey
// (over real object & archive content digests), and packages.Graph.Prune.
func TestFormalModelGroup2_IPACacheReuseAndPruning(t *testing.T) {
	assertMatchesClean := func(t *testing.T, sc buildScenario, cached buildOutcome) {
		t.Helper()
		clean := runProductionKeyBuild(sc, nil, dagMutantNone)
		if cached.binary != clean.binary {
			t.Fatalf("cache soundness violation!\n  cached: %s\n  clean:  %s", cached.binary, clean.binary)
		}
	}

	t.Run("SharedDepHitsL3OnStartupFlagOnlyChange", func(t *testing.T) {
		cache := newArtifactCache()
		s1 := baseBuildScenario()
		assertMatchesClean(t, s1, runProductionKeyBuild(s1, cache, dagMutantNone))

		// Flip ONLY UsesArgs on entry -> dep & helper MUST hit L3; startup recompiles & relinks!
		s2 := baseBuildScenario()
		e := s2.pkgs["app/a_test"]
		e.usesArgs = true
		s2.pkgs["app/a_test"] = e
		r2 := runProductionKeyBuild(s2, cache, dagMutantNone)
		assertMatchesClean(t, s2, r2)
		if slices.Contains(r2.recompiledPkgs, "dep") || slices.Contains(r2.recompiledPkgs, "helper") {
			t.Fatalf("shared deps unnecessarily recompiled on startup-flag-only change: %v", r2.recompiledPkgs)
		}
		if !slices.Contains(r2.recompiledPkgs, "<startup>") || !r2.relinked {
			t.Fatalf("startup CGU must recompile and relink on UsesArgs change: recompiled=%v relinked=%v",
				r2.recompiledPkgs, r2.relinked)
		}
	})

	t.Run("PlanHitWithLocalPrivateEditForcesRelink", func(t *testing.T) {
		cache := newArtifactCache()
		s1 := baseBuildScenario()
		_ = runProductionKeyBuild(s1, cache, dagMutantNone)

		s2 := baseBuildScenario()
		d := s2.pkgs["dep"]
		d.privateBody = "dep_v2_changed"
		s2.pkgs["dep"] = d
		r2 := runProductionKeyBuild(s2, cache, dagMutantNone)
		assertMatchesClean(t, s2, r2)
		if !r2.planHit {
			t.Fatal("expected PlanKey HIT when private body changed without summary change")
		}
		if !slices.Equal(r2.recompiledPkgs, []string{"dep"}) || !r2.relinked {
			t.Fatalf("expected ONLY dep recompiled + relinked, got recompiled=%v relinked=%v",
				r2.recompiledPkgs, r2.relinked)
		}
	})

	t.Run("CrossPkgInlineBodyEditInvalidatesUnmodifiedSliceHash", func(t *testing.T) {
		cache := newArtifactCache()
		s1 := baseBuildScenario()
		_ = runProductionKeyBuild(s1, cache, dagMutantNone)

		s2 := baseBuildScenario()
		h := s2.pkgs["helper"]
		h.inlineBody = "return 99"
		s2.pkgs["helper"] = h
		r2 := runProductionKeyBuild(s2, cache, dagMutantNone)
		assertMatchesClean(t, s2, r2)
		if !slices.Contains(r2.recompiledPkgs, "dep") {
			t.Fatalf("caller dep MUST recompile via unmodified SliceHash when helper InlineBodyHash changed: %v", r2.recompiledPkgs)
		}
	})

	t.Run("ExternalArchiveContentChangeForcesRelinkWithZeroGoRecompiles", func(t *testing.T) {
		cache := newArtifactCache()
		s1 := baseBuildScenario()
		_ = runProductionKeyBuild(s1, cache, dagMutantNone)

		// Change ONLY external static `.a` archive bytes!
		s2 := baseBuildScenario()
		s2.extArchive = []byte("libext_v2_patched_bytes")
		r2 := runProductionKeyBuild(s2, cache, dagMutantNone)
		assertMatchesClean(t, s2, r2)
		if !r2.planHit {
			t.Fatal("external archive content edit should keep PlanKey HIT")
		}
		if len(r2.recompiledPkgs) != 0 {
			t.Fatalf("external archive edit should reuse ALL L3 Go objects, got recompiled=%v", r2.recompiledPkgs)
		}
		if !r2.relinked {
			t.Fatal("external archive content change MUST invalidate LinkKey and force relink")
		}
	})

	t.Run("BackendSwitchInvalidatesL3AndRelinksConsistently", func(t *testing.T) {
		cache := newArtifactCache()
		s1 := baseBuildScenario()
		r1 := runProductionKeyBuild(s1, cache, dagMutantNone)
		assertMatchesClean(t, s1, r1)

		// Switch ONLY Backend.ID() / Backend.Fingerprint() on the warm cache:
		// PlanKey HITS (frontend/IPA unchanged), ALL L3 objects + startup recompile
		// with new backend bytes, LinkKey misses on changed object content digests,
		// and cached binary matches clean rebuild bit-for-bit!
		s2 := baseBuildScenario()
		s2.backendID = "llvm-cpp"
		r2 := runProductionKeyBuild(s2, cache, dagMutantNone)
		assertMatchesClean(t, s2, r2)
		if !r2.planHit {
			t.Fatal("switching backend should keep PlanKey HIT")
		}
		for _, wantPkg := range []string{"app/a_test", "dep", "helper", "<startup>"} {
			if !slices.Contains(r2.recompiledPkgs, wantPkg) {
				t.Fatalf("backend switch failed to invalidate L3 ObjectKey for %q (recompiled=%v)", wantPkg, r2.recompiledPkgs)
			}
		}
		if !r2.relinked {
			t.Fatal("backend switch emitting distinct object bytes MUST invalidate LinkKey and relink")
		}
		if r2.binary == r1.binary {
			t.Fatal("expected distinct linked binary output after switching backend")
		}
	})

	t.Run("LDFlagsXSharesL2AndIsolatesOnlyOverriddenPkgL3", func(t *testing.T) {
		cache := newArtifactCache()
		sA := baseBuildScenario()
		sA.pkgStrOverrides = map[string]map[string]string{
			"dep": {"dep.Version": "A"},
		}
		rA := runProductionKeyBuild(sA, cache, dagMutantNone)
		assertMatchesClean(t, sA, rA)

		// Consecutive warm build A -> B changing ONLY `-ldflags -X dep.Version=B`:
		//   1. L2 RawSummary & IPA PlanKey HIT (0 frontend / Stage 2 / IPA re-runs!);
		//   2. Unrelated packages (`app/a_test`, `helper`, `<startup>`) HIT L3 (0 recompiles!);
		//   3. ONLY `dep` misses L3 (via StringOverridesConfig), emits Version=B, and relinks;
		//   4. Both binaries match clean rebuild bit-for-bit with distinct outputs!
		sB := baseBuildScenario()
		sB.pkgStrOverrides = map[string]map[string]string{
			"dep": {"dep.Version": "B"},
		}
		rB := runProductionKeyBuild(sB, cache, dagMutantNone)
		assertMatchesClean(t, sB, rB)
		if !rB.planHit {
			t.Fatal("`-ldflags -X` change must NOT invalidate shared L2 / PlanKey")
		}
		if !slices.Equal(rB.recompiledPkgs, []string{"dep"}) {
			t.Fatalf("expected ONLY overridden package `dep` recompiled on `-X` A->B, got %v", rB.recompiledPkgs)
		}
		if !rB.relinked || rA.binary == rB.binary {
			t.Fatalf("expected relink with distinct Version=A vs Version=B binaries (relinked=%v)", rB.relinked)
		}

		// Consecutive warm build B -> A returning to `-ldflags -X dep.Version=A`:
		//   ALL layers (PlanKey, L3 dep(A), L4 LinkKey) MUST HIT with 0 recompiles & 0 relinks,
		//   producing exact Version=A output matching clean rebuild!
		rA2 := runProductionKeyBuild(sA, cache, dagMutantNone)
		assertMatchesClean(t, sA, rA2)
		if !rA2.planHit || len(rA2.recompiledPkgs) != 0 || rA2.relinked {
			t.Fatalf("expected full cache hit on A->B->A return (planHit=%v, recompiled=%v, relinked=%v)",
				rA2.planHit, rA2.recompiledPkgs, rA2.relinked)
		}
		if rA2.binary != rA.binary {
			t.Fatalf("A->B->A returned different binary from initial A build")
		}
	})

	t.Run("SharedStdlibDoubleEntryReuseMatchesCleanRebuild", func(t *testing.T) {
		// Two entries with different concrete interface implementations and reflect
		// usage (`entryA`: mono implA, reflect=false; `entryB`: bi {implA, implB},
		// reflect=true) share stdlib `std/io` (`KeepAllSafeStd: ["std/io"]`) in one
		// warm object cache, keyed strictly by UNMODIFIED production
		// `pf.SliceHash(pkgPath)` + `dag.ObjectKey`!
		type sharedEntry struct {
			entryPkg    string
			usesReflect bool
			ifaceTarget string // entry's closed-world devirt target for io.Reader.Read
		}

		buildEntry := func(e sharedEntry, objCache map[[32]byte][]byte, leakEntryDevirtIntoSharedStd bool) (recompiled []string, binary string) {
			salt := sha256.Sum256([]byte("shared-std-dag-v1"))
			be := modelBackend{id: "llvm-cgo"}
			stdIO := &goir.RawSummary{
				PkgPath: "std/io",
				Reach:   &goir.ReachSummary{InitPure: true},
				Funcs:   []goir.FuncSummary{{Sym: "std/io.Copy", IfaceCallSlots: []string{"io.Reader.Read"}}},
			}
			var rtUses goir.ReachUses
			rtUses.UsesReflect = e.usesReflect
			app := &goir.RawSummary{
				PkgPath: e.entryPkg,
				Reach:   &goir.ReachSummary{InitPure: true, ReachUses: rtUses},
				Funcs:   []goir.FuncSummary{{Sym: e.entryPkg + ".Main", DirectCalls: []string{"std/io.Copy"}, IfaceCallSlots: []string{"io.Reader.Read"}}},
			}
			sums := []*goir.RawSummary{app, stdIO}
			// UNMODIFIED production ProgramFacts & SliceHash!
			pf := ipa.NewFactsFromSummariesWithOptions(sums, ipa.PlanOptions{
				EntryID:         e.entryPkg,
				KeepAllSafeStd:  []string{"std/io"},
				BuildConfigSalt: salt,
			})
			var linked []string
			for _, s := range sums {
				cguHash := sha256.Sum256([]byte("cgu:" + s.PkgPath))
				objKey := dag.ObjectKey(be, cguHash, pf.SliceHash(s.PkgPath), sha256.Sum256([]byte("cfg")))
				var obj []byte
				if objCache != nil {
					obj = objCache[objKey]
				}
				if obj == nil {
					recompiled = append(recompiled, s.PkgPath)
					allMT := pf.NeedsAllMethodTablesForPkg(s.PkgPath)
					if pf.IsSharedStdPkg(s.PkgPath) && !leakEntryDevirtIntoSharedStd {
						// Sound shared stdlib codegen: consumes ONLY entry-independent
						// conservative facts (`IfaceSlotForPkg` empty, `allMT=true`, `susp=true`).
						ff := pf.Func("std/io.Copy")
						obj = []byte(fmt.Sprintf("obj(std/io,allMT=%v,dispatch=indirect,susp=%v)", allMT, ff.MaySuspend()))
					} else if pf.IsSharedStdPkg(s.PkgPath) && leakEntryDevirtIntoSharedStd {
						// BUG mutant: leaks entry-specific devirt into shared stdlib .o!
						obj = []byte(fmt.Sprintf("obj(std/io,allMT=%v,devirt=%s)", allMT, e.ifaceTarget))
					} else {
						obj = []byte(fmt.Sprintf("obj(%s,allMT=%v,devirt=%s)", s.PkgPath, allMT, e.ifaceTarget))
					}
					if objCache != nil {
						objCache[objKey] = obj
					}
				}
				linked = append(linked, string(obj))
			}
			return recompiled, fmt.Sprintf("BIN{%v}", linked)
		}

		eA := sharedEntry{entryPkg: "entryA", usesReflect: false, ifaceTarget: "mono:impl.A.Read"}
		eB := sharedEntry{entryPkg: "entryB", usesReflect: true, ifaceTarget: "bi:impl.A.Read,impl.B.Read"}

		cache := make(map[[32]byte][]byte)
		_, binA := buildEntry(eA, cache, false)
		_, cleanA := buildEntry(eA, nil, false)
		if binA != cleanA {
			t.Fatalf("entryA cached != clean:\n  cached=%s\n  clean=%s", binA, cleanA)
		}

		recompB, binB := buildEntry(eB, cache, false)
		_, cleanB := buildEntry(eB, nil, false)
		if binB != cleanB {
			t.Fatalf("entryB cached != clean:\n  cached=%s\n  clean=%s", binB, cleanB)
		}
		if slices.Contains(recompB, "std/io") {
			t.Fatalf("entryB unnecessarily recompiled shared std/io via production SliceHash (recompiled=%v)", recompB)
		}

		// Negative mutant: leaking entryA's devirt into cached std/io makes entryB diverge from clean rebuild!
		badCache := make(map[[32]byte][]byte)
		_, _ = buildEntry(eA, badCache, true)
		_, badBinB := buildEntry(eB, badCache, true)
		_, cleanBadB := buildEntry(eB, nil, true)
		if badBinB == cleanBadB {
			t.Fatal("mutant leaking entry-specific devirt into shared stdlib unexpectedly matched clean rebuild")
		}
	})

	t.Run("ConcurrentColdStartObjectFlightDeduplicatesSameKeyOnly", func(t *testing.T) {
		var flight dag.ObjectFlight
		be := modelBackend{id: "llvm-cgo"}
		cgu := sha256.Sum256([]byte("shared-dep-cgu"))
		sliceA := sha256.Sum256([]byte("slice-assumptions-A"))
		sliceB := sha256.Sum256([]byte("slice-assumptions-B"))
		cfg := sha256.Sum256([]byte("cfg-v1"))

		keySame := dag.ObjectKey(be, cgu, sliceA, cfg)
		keyDiff := dag.ObjectKey(be, cgu, sliceB, cfg)

		// Sub-case 1: 8 concurrent cold-start callers requesting the SAME ObjectKey
		// (e.g. two test binaries cold-starting simultaneously) execute CompileCGU strictly ONCE!
		const nCallers = 8
		var sameCalls atomic.Int32
		allReady := make(chan struct{})
		var readyCount atomic.Int32
		releaseCompile := make(chan struct{})
		compileStarted := make(chan struct{})

		var wg sync.WaitGroup
		results := make([][]byte, nCallers)
		errs := make([]error, nCallers)
		for i := range nCallers {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				if readyCount.Add(1) == nCallers {
					close(allReady)
				}
				<-allReady
				results[idx], errs[idx] = flight.Do(keySame, func() ([]byte, error) {
					if sameCalls.Add(1) == 1 {
						close(compileStarted)
					}
					<-releaseCompile
					return []byte("compiled-obj-A"), nil
				})
			}(i)
		}
		<-compileStarted
		// Deterministically wait until all remaining 7 callers are queued in-flight
		// on the single active CompileCGU before releasing it (zero race/flakiness!).
		for flight.Waiters(keySame) < nCallers-1 {
			runtime.Gosched()
		}
		close(releaseCompile)
		wg.Wait()

		if got := sameCalls.Load(); got != 1 {
			t.Fatalf("concurrent identical ObjectKey compiled %d times, want strictly 1", got)
		}
		for i := range nCallers {
			if errs[i] != nil || string(results[i]) != "compiled-obj-A" {
				t.Fatalf("caller %d got (%q, %v), want (%q, nil)", i, results[i], errs[i], "compiled-obj-A")
			}
		}

		// Sub-case 2: 2 concurrent entries with DIFFERENT SliceHash assumptions (different
		// ObjectKeys) MUST execute concurrently in parallel (strict two-way barrier:
		// would deadlock if serialized by a coarse global lock!).
		var diffCalls atomic.Int32
		inA := make(chan struct{})
		inB := make(chan struct{})
		var wg2 sync.WaitGroup
		wg2.Add(2)
		go func() {
			defer wg2.Done()
			got, err := flight.Do(keySame, func() ([]byte, error) {
				diffCalls.Add(1)
				close(inA)
				<-inB
				return []byte("obj-slice-A"), nil
			})
			if err != nil || string(got) != "obj-slice-A" {
				t.Errorf("keySame got (%q, %v), want (%q, nil)", got, err, "obj-slice-A")
			}
		}()
		go func() {
			defer wg2.Done()
			got, err := flight.Do(keyDiff, func() ([]byte, error) {
				diffCalls.Add(1)
				close(inB)
				<-inA
				return []byte("obj-slice-B"), nil
			})
			if err != nil || string(got) != "obj-slice-B" {
				t.Errorf("keyDiff got (%q, %v), want (%q, nil)", got, err, "obj-slice-B")
			}
		}()
		wg2.Wait()
		if got := diffCalls.Load(); got != 2 {
			t.Fatalf("concurrent distinct ObjectKeys compiled %d times, want 2", got)
		}
	})

	t.Run("ObjectFlightLeaderPanicAndGoexitFailWaitersAndAllowRetry", func(t *testing.T) {
		var flight dag.ObjectFlight
		key := sha256.Sum256([]byte("panic-flight-key"))

		// Sub-case 1: Leader panics while a follower is queued on the same key.
		//   - Leader caller still observes the original panic value;
		//   - Follower wakes with a non-nil error (NEVER (nil, nil));
		//   - Subsequent retry on the same key succeeds cleanly.
		leaderStarted := make(chan struct{})
		releaseLeader := make(chan struct{})
		var recovered any
		var followerBytes []byte
		var followerErr error

		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			defer func() { recovered = recover() }()
			_, _ = flight.Do(key, func() ([]byte, error) {
				close(leaderStarted)
				<-releaseLeader
				panic("boom-compile")
			})
		}()
		<-leaderStarted
		go func() {
			defer wg.Done()
			followerBytes, followerErr = flight.Do(key, func() ([]byte, error) {
				return []byte("should-not-run"), nil
			})
		}()
		for flight.Waiters(key) < 1 {
			runtime.Gosched()
		}
		close(releaseLeader)
		wg.Wait()

		if recovered != "boom-compile" {
			t.Fatalf("leader recovered = %v, want %q", recovered, "boom-compile")
		}
		if followerErr == nil {
			t.Fatalf("waiter received (bytes=%q, err=nil) after leader panic; must fail with non-nil error", followerBytes)
		}
		if followerBytes != nil {
			t.Fatalf("waiter received non-nil bytes %q on leader panic", followerBytes)
		}

		// Retry on the exact same key MUST succeed cleanly (in-flight entry cleared).
		got, err := flight.Do(key, func() ([]byte, error) {
			return []byte("retry-ok"), nil
		})
		if err != nil || string(got) != "retry-ok" {
			t.Fatalf("retry after leader panic got (%q, %v), want (%q, nil)", got, err, "retry-ok")
		}

		// Sub-case 2: Leader terminates via runtime.Goexit() while a follower waits.
		keyExit := sha256.Sum256([]byte("goexit-flight-key"))
		exitStarted := make(chan struct{})
		releaseExit := make(chan struct{})
		var exitFollowerBytes []byte
		var exitFollowerErr error

		var wgExit sync.WaitGroup
		wgExit.Add(2)
		go func() {
			defer wgExit.Done()
			_, _ = flight.Do(keyExit, func() ([]byte, error) {
				close(exitStarted)
				<-releaseExit
				runtime.Goexit()
				return nil, nil
			})
		}()
		<-exitStarted
		go func() {
			defer wgExit.Done()
			exitFollowerBytes, exitFollowerErr = flight.Do(keyExit, func() ([]byte, error) {
				return []byte("should-not-run"), nil
			})
		}()
		for flight.Waiters(keyExit) < 1 {
			runtime.Gosched()
		}
		close(releaseExit)
		wgExit.Wait()

		if exitFollowerErr == nil || exitFollowerBytes != nil {
			t.Fatalf("waiter after leader Goexit got (%q, %v), want (nil, non-nil err)", exitFollowerBytes, exitFollowerErr)
		}
		got2, err2 := flight.Do(keyExit, func() ([]byte, error) {
			return []byte("retry-after-goexit-ok"), nil
		})
		if err2 != nil || string(got2) != "retry-after-goexit-ok" {
			t.Fatalf("retry after leader Goexit got (%q, %v), want (%q, nil)", got2, err2, "retry-after-goexit-ok")
		}

		// Sub-case 3: Leader calls panic(nil) under GODEBUG=panicnil=1!
		// Re-exec this already-built test binary (~5ms) with GODEBUG=panicnil=1
		// so we prove Do does NOT swallow panic(nil) on the leader while still
		// waking queued waiters with a non-nil error and allowing retry.
		cmd := exec.Command(os.Args[0], "-test.run=^TestObjectFlightPanicNilHelper$")
		cmd.Env = append(os.Environ(), "GODEBUG=panicnil=1", "LLGO_TEST_PANICNIL_HELPER=1")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("GODEBUG=panicnil=1 helper failed: %v\n%s", err, out)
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
		base := baseBuildScenario()

		// Mutant 1: omitting StartupConfig returns stale binary when UsesArgs changes.
		c1 := newArtifactCache()
		_ = runProductionKeyBuild(base, c1, dagMutantDropStartupConfig)
		s1b := baseBuildScenario()
		e := s1b.pkgs["app/a_test"]
		e.usesArgs = true
		s1b.pkgs["app/a_test"] = e
		if runProductionKeyBuild(s1b, c1, dagMutantDropStartupConfig).binary == runProductionKeyBuild(s1b, nil, dagMutantNone).binary {
			t.Fatal("Mutant 1 (drop StartupConfig) unexpectedly matched clean rebuild")
		}

		// Mutant 2: omitting local CGU digest returns stale binary on PlanKey hit + private edit.
		c2 := newArtifactCache()
		_ = runProductionKeyBuild(base, c2, dagMutantDropLocalCGUDigest)
		s2b := baseBuildScenario()
		d := s2b.pkgs["dep"]
		d.privateBody = "dep_v2_changed"
		s2b.pkgs["dep"] = d
		if runProductionKeyBuild(s2b, c2, dagMutantDropLocalCGUDigest).binary == runProductionKeyBuild(s2b, nil, dagMutantNone).binary {
			t.Fatal("Mutant 2 (drop CGU digest on PlanKey hit) unexpectedly matched clean rebuild")
		}

		// Mutant 3: omitting external `.a` archive content digest from LinkKey returns stale binary!
		c3 := newArtifactCache()
		_ = runProductionKeyBuild(base, c3, dagMutantDropExternalArchiveFromLinkKey)
		s3b := baseBuildScenario()
		s3b.extArchive = []byte("libext_v2_patched_bytes")
		if runProductionKeyBuild(s3b, c3, dagMutantDropExternalArchiveFromLinkKey).binary == runProductionKeyBuild(s3b, nil, dagMutantNone).binary {
			t.Fatal("Mutant 3 (drop external archive from LinkKey) unexpectedly matched clean rebuild")
		}

		// Mutant 4: omitting `-ldflags -X` StringOverridesConfig from ObjectKey serves stale Version=A!
		c4 := newArtifactCache()
		s4a := baseBuildScenario()
		s4a.pkgStrOverrides = map[string]map[string]string{"dep": {"dep.Version": "A"}}
		_ = runProductionKeyBuild(s4a, c4, dagMutantDropStringOverridesFromObjectKey)
		s4b := baseBuildScenario()
		s4b.pkgStrOverrides = map[string]map[string]string{"dep": {"dep.Version": "B"}}
		if runProductionKeyBuild(s4b, c4, dagMutantDropStringOverridesFromObjectKey).binary == runProductionKeyBuild(s4b, nil, dagMutantNone).binary {
			t.Fatal("Mutant 4 (drop -ldflags -X StringOverridesConfig from ObjectKey) unexpectedly matched clean rebuild")
		}
	})
}

// TestObjectFlightPanicNilHelper is invoked as a fast subprocess with
// GODEBUG=panicnil=1 by ObjectFlightLeaderPanicAndGoexitFailWaitersAndAllowRetry.
func TestObjectFlightPanicNilHelper(t *testing.T) {
	if os.Getenv("LLGO_TEST_PANICNIL_HELPER") != "1" {
		return
	}
	var flight dag.ObjectFlight
	key := sha256.Sum256([]byte("panicnil-flight-key"))
	leaderStarted := make(chan struct{})
	releaseLeader := make(chan struct{})
	returnedNormally := false
	var followerBytes []byte
	var followerErr error

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		defer func() { _ = recover() }()
		_, _ = flight.Do(key, func() ([]byte, error) {
			close(leaderStarted)
			<-releaseLeader
			panic(nil)
		})
		returnedNormally = true
	}()
	<-leaderStarted
	go func() {
		defer wg.Done()
		followerBytes, followerErr = flight.Do(key, func() ([]byte, error) {
			return []byte("should-not-run"), nil
		})
	}()
	for flight.Waiters(key) < 1 {
		runtime.Gosched()
	}
	close(releaseLeader)
	wg.Wait()

	if returnedNormally {
		t.Fatal("ObjectFlight.Do swallowed leader panic(nil) under GODEBUG=panicnil=1")
	}
	if followerErr == nil || followerBytes != nil {
		t.Fatalf("waiter under GODEBUG=panicnil=1 got (%q, %v), want (nil, non-nil err)", followerBytes, followerErr)
	}
	got, err := flight.Do(key, func() ([]byte, error) {
		return []byte("retry-after-panicnil-ok"), nil
	})
	if err != nil || string(got) != "retry-after-panicnil-ok" {
		t.Fatalf("retry after panic(nil) got (%q, %v), want (%q, nil)", got, err, "retry-after-panicnil-ok")
	}
}
