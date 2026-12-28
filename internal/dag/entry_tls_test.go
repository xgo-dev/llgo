package dag

import (
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/build"
	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/backend/llvm"
	"github.com/xgo-dev/llgo/internal/coro"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/packages"
	"github.com/xgo-dev/llgo/target"
)

func TestEntryMainTLSZeroInitAndRuntimeTLSFlag(t *testing.T) {
	spec, err := target.Resolve("darwin", "arm64", "")
	if err != nil {
		t.Fatal(err)
	}

	t.Run("minimal_dummy_tls_zero_initialized", func(t *testing.T) {
		cgu, err := buildEntryMainCGUWithOpts(spec, nil, "main.main", entryMainOpts{noUnwind: true})
		if err != nil {
			t.Fatal(err)
		}
		ir, err := llvm.EmitIR(cgu, backend.Options{Target: spec, EmitIR: true})
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(ir, "runtime.gTLS") {
			t.Fatalf("minimal entry must not reference runtime.gTLS:\n%s", ir)
		}
		idxAlloca := strings.Index(ir, "alloca [64 x i8], align 8")
		idxMemset := strings.Index(ir, `call void @"llvm.memset.p0.i64"(ptr align 8 %v`)
		idxCall := strings.Index(ir, `call void @"main.main"(ptr swiftself nonnull dereferenceable(64) %v`)
		if idxAlloca < 0 || idxMemset < 0 || idxCall < 0 || idxMemset >= idxCall {
			t.Fatalf("dummy_tls must be zero-initialized via llvm.memset before main.main:\n%s", ir)
		}
	})

	t.Run("use_runtime_tls_even_with_empty_inits", func(t *testing.T) {
		cgu, err := buildEntryMainCGUWithOpts(spec, nil, "main.main", entryMainOpts{useRuntimeTLS: true})
		if err != nil {
			t.Fatal(err)
		}
		ir, err := llvm.EmitIR(cgu, backend.Options{Target: spec, EmitIR: true})
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(ir, `@"runtime.gTLS" = external thread_local(initialexec) global i8`) {
			t.Fatalf("entry with useRuntimeTLS=true missing runtime.gTLS extern decl:\n%s", ir)
		}
		if strings.Contains(ir, "alloca [64 x i8]") {
			t.Fatalf("entry with useRuntimeTLS=true must not allocate dummy_tls:\n%s", ir)
		}
	})

	t.Run("non_minimal_plan_sets_useRuntimeTLS", func(t *testing.T) {
		sum := &goir.RawSummary{
			PkgPath: "main",
			Reach:   &goir.ReachSummary{InitPure: true},
			Funcs:   []goir.FuncSummary{{Sym: "main.main", ReachUses: goir.ReachUses{RuntimeInit: goir.UsesAlloc}}},
		}
		facts := ipa.Analyze([]*goir.RawSummary{sum}, ipa.PlanOptions{EntryID: "main"})
		prep := &preparedBuild{
			spec:           spec,
			entryPkgPath:   "main",
			reachableOrder: []string{"main"},
			l2ByPkg:        map[string]*l2Entry{"main": {pkgPath: "main", rawSummary: sum}},
			facts:          facts,
		}
		_, opts := planExeEntryMain(prep, nil, build.Config{}, gc.ProfilePrecise, false, false)
		if !opts.useRuntimeTLS {
			t.Fatalf("non-minimal planExeEntryMain must set useRuntimeTLS=true, got %+v", opts)
		}
	})
}

func TestCodegenConfigDigestDistinguishesSaturatingFloatToInt(t *testing.T) {
	spec, err := target.Resolve("darwin", "arm64", "")
	if err != nil {
		t.Fatal(err)
	}
	dOff := computeCodegenConfigDigest(spec, build.Config{OptLevel: build.OptO2}, "precise", coro.ModeStackless)
	dOn := computeCodegenConfigDigest(spec, build.Config{OptLevel: build.OptO2, SaturatingFloatToInt: true}, "precise", coro.ModeStackless)
	if dOff == dOn {
		t.Fatal("computeCodegenConfigDigest must distinguish SaturatingFloatToInt")
	}
}

func TestCGURuntimeStartupDefenseInDepth(t *testing.T) {
	spec, err := target.Resolve("darwin", "arm64", "")
	if err != nil {
		t.Fatal(err)
	}

	makeCGU := func(callSym string) *lir.CGU {
		cgu := lir.NewCGU("main", 8)
		voidT := cgu.AddType(lir.PhysVoid, 0, 1)
		fn := cgu.AddFunc(lir.FuncSpec{Sym: "main.main", Sig: lir.FuncSig{CallConv: lir.CCGo}})
		b := fn.NewBlock()
		if callSym != "" {
			b.AddValue(lir.OpCall, voidT, 0, callSym)
		}
		b.Set(lir.BlockRet, nil, nil)
		return cgu
	}

	if cguRequiresRuntimeStartup(makeCGU("runtime.writeStdout")) {
		t.Fatal("freestanding runtime.writeStdout must not force runtime startup")
	}
	if !cguRequiresRuntimeStartup(makeCGU("runtime.gcAllocNoScan")) {
		t.Fatal("runtime.gcAllocNoScan must force runtime startup")
	}

	// Unreferenced discardable RTTI helper (e.g. rtti.hash.str calling
	// runtime.strhash) must NOT force runtime startup, while a referenced RTTI
	// descriptor reaching rtti.hash.str MUST force runtime startup.
	makeRTTICGU := func(refFromMain bool) *lir.CGU {
		cgu := lir.NewCGU("main", 8)
		voidT := cgu.AddType(lir.PhysVoid, 0, 1)
		ptrT := cgu.AddType(lir.PhysPtr, 8, 8)
		cgu.Globals = append(cgu.Globals,
			lir.Global{
				Sym:     "rtti.hashval.str",
				TypeID:  ptrT,
				Linkage: lir.LinkOnceODR,
				Relocs:  []lir.Reloc{{Offset: 0, Sym: "rtti.hash.str"}},
			},
			lir.Global{
				Sym:     "rtti.type.string",
				TypeID:  ptrT,
				Linkage: lir.LinkOnceODR,
				Relocs:  []lir.Reloc{{Offset: 0, Sym: "rtti.hashval.str"}},
			},
		)
		hashFn := cgu.AddFunc(lir.FuncSpec{Sym: "rtti.hash.str", Sig: lir.FuncSig{CallConv: lir.CCGo}, Linkage: lir.LinkOnceODR})
		hb := hashFn.NewBlock()
		hb.AddValue(lir.OpCall, voidT, 0, "runtime.strhash")
		hb.Set(lir.BlockRet, nil, nil)

		mainFn := cgu.AddFunc(lir.FuncSpec{Sym: "main.main", Sig: lir.FuncSig{CallConv: lir.CCGo}})
		mb := mainFn.NewBlock()
		mb.AddValue(lir.OpCall, voidT, 0, "runtime.printstring")
		if refFromMain {
			mb.AddValue(lir.OpSymAddr, ptrT, 0, "rtti.type.string")
		}
		mb.Set(lir.BlockRet, nil, nil)
		return cgu
	}
	if cguRequiresRuntimeStartup(makeRTTICGU(false)) {
		t.Fatal("unreferenced rtti.hash.str must not force runtime startup")
	}
	if !cguRequiresRuntimeStartup(makeRTTICGU(true)) {
		t.Fatal("reachable rtti.hash.str via rtti.type.string must force runtime startup")
	}

	// Real user module named rtti.example.org must NEVER be treated as discardable RTTI.
	rttiModCGU := lir.NewCGU("rtti.example.org", 8)
	voidT := rttiModCGU.AddType(lir.PhysVoid, 0, 1)
	readFn := rttiModCGU.AddFunc(lir.FuncSpec{
		Sym:     "rtti.example.org.Read",
		Sig:     lir.FuncSig{CallConv: lir.CCGo},
		Linkage: lir.LinkExternal,
	})
	rb := readFn.NewBlock()
	rb.AddValue(lir.OpCall, voidT, 0, "runtime.GOMAXPROCS")
	rb.Set(lir.BlockRet, nil, nil)
	if !cguRequiresRuntimeStartup(rttiModCGU) {
		t.Fatal("module rtti.example.org calling runtime.GOMAXPROCS must force runtime startup")
	}

	// Non-passthrough read of rewritten swiftself TLS parameter must force runtime
	// startup, while forwarding swiftself to minimal runtime.printstring must not.
	makeSwiftSelfCGU := func(readTLS bool) *lir.CGU {
		cgu := lir.NewCGU("main", 8)
		vT := cgu.AddType(lir.PhysVoid, 0, 1)
		pT := cgu.AddType(lir.PhysPtr, 8, 8)
		i64T := cgu.AddType(lir.PhysI64, 8, 8)
		tlsSpec := lir.ParamSpec{TypeID: pT, Attr: lir.ParamSwiftSelf | lir.ParamNonNull}
		cgu.AddFunc(lir.FuncSpec{
			Sym:     "runtime.printstring",
			Sig:     lir.FuncSig{CallConv: lir.CCGo, Params: []lir.ParamSpec{tlsSpec}},
			Linkage: lir.LinkExternal,
		})
		mfn := cgu.AddFunc(lir.FuncSpec{
			Sym: "main.main",
			Sig: lir.FuncSig{CallConv: lir.CCGo, Params: []lir.ParamSpec{tlsSpec}},
		})
		b := mfn.NewBlock()
		tlsParam := b.AddValue(lir.OpParam, pT, 0, "tls")
		if readTLS {
			b.AddValue(lir.OpLoad, i64T, 0, "", tlsParam.ID)
		} else {
			b.AddValue(lir.OpCall, vT, 0, "runtime.printstring", tlsParam.ID)
		}
		b.Set(lir.BlockRet, nil, nil)
		return cgu
	}
	if cguRequiresRuntimeStartup(makeSwiftSelfCGU(false)) {
		t.Fatal("pure swiftself passthrough to runtime.printstring must not force runtime startup")
	}
	if !cguRequiresRuntimeStartup(makeSwiftSelfCGU(true)) {
		t.Fatal("non-passthrough load from swiftself TLS param must force runtime startup")
	}

	zeroSum := &goir.RawSummary{
		PkgPath: "main",
		Reach:   &goir.ReachSummary{InitPure: true},
		Funcs:   []goir.FuncSummary{{Sym: "main.main"}},
	}
	facts := ipa.Analyze([]*goir.RawSummary{zeroSum}, ipa.PlanOptions{EntryID: "main"})
	prep := &preparedBuild{
		spec:               spec,
		entryPkgPath:       "main",
		reachableOrder:     []string{"main"},
		l2ByPkg:            map[string]*l2Entry{"main": {pkgPath: "main", rawSummary: zeroSum}},
		facts:              facts,
		cguRequiresRuntime: true,
	}
	inits, opts := planExeEntryMain(prep, nil, build.Config{}, gc.ProfilePrecise, true, false)
	if opts.noUnwind || !opts.useRuntimeTLS || !containsStr(inits, "runtime.init") {
		t.Fatalf("cguRequiresRuntime must disable minimal direct main: inits=%v opts=%+v", inits, opts)
	}
}

func TestPerPackageConverthashCacheKeyAndScoping(t *testing.T) {
	spec, err := target.Resolve("darwin", "arm64", "")
	if err != nil {
		t.Fatal(err)
	}
	mainSum := &goir.RawSummary{
		PkgPath: "main",
		Reach:   &goir.ReachSummary{InitPure: true},
		Funcs:   []goir.FuncSummary{{Sym: "main.main"}},
	}
	libSum := &goir.RawSummary{
		PkgPath: "example.com/lib",
		Reach:   &goir.ReachSummary{InitPure: true},
		Funcs:   []goir.FuncSummary{{Sym: "example.com/lib.F"}},
	}
	facts := ipa.Analyze([]*goir.RawSummary{mainSum, libSum}, ipa.PlanOptions{EntryID: "main"})
	prep := &preparedBuild{
		spec:           spec,
		entryPkgPath:   "main",
		reachableOrder: []string{"main", "example.com/lib"},
		l2ByPkg: map[string]*l2Entry{
			"main":            {pkgPath: "main", rawSummary: mainSum},
			"example.com/lib": {pkgPath: "example.com/lib", rawSummary: libSum},
		},
		facts: facts,
	}
	baseCfg := computeCodegenConfigDigest(spec, build.Config{OptLevel: build.OptO2}, "precise", coro.ModeStackless)

	// Main-only -gcflags=-d=converthash=qy changes main's pkgCfg without changing example.com/lib's pkgCfg.
	cfgMainOnly := build.Config{OptLevel: build.OptO2, GCFlags: []string{"-d=converthash=qy"}}
	cfgPlain := build.Config{OptLevel: build.OptO2}
	mainPlain, err := computePkgCodegenConfig(baseCfg, cfgPlain, prep, nil, "main")
	if err != nil {
		t.Fatal(err)
	}
	mainSat, err := computePkgCodegenConfig(baseCfg, cfgMainOnly, prep, nil, "main")
	if err != nil {
		t.Fatal(err)
	}
	if mainPlain == mainSat {
		t.Fatal("main pkgCfg must change when -gcflags=-d=converthash=qy applies to main")
	}
	libPlain, err := computePkgCodegenConfig(baseCfg, cfgPlain, prep, nil, "example.com/lib")
	if err != nil {
		t.Fatal(err)
	}
	libWithMainFlag, err := computePkgCodegenConfig(baseCfg, cfgMainOnly, prep, nil, "example.com/lib")
	if err != nil {
		t.Fatal(err)
	}
	if libPlain != libWithMainFlag {
		t.Fatal("main-only -gcflags=-d=converthash=qy must not bleed into example.com/lib")
	}

	// A later matching -gcflags=-l replaces earlier -gcflags=-d=converthash=qy
	// (matching plain -l, not converthash=qy), and an explicit empty -gcflags=
	// clears both back to plain.
	cfgOverridden := build.Config{OptLevel: build.OptO2, GCFlags: []string{"-d=converthash=qy", "-l"}}
	cfgOnlyL := build.Config{OptLevel: build.OptO2, GCFlags: []string{"-l"}}
	cfgCleared := build.Config{OptLevel: build.OptO2, GCFlags: []string{"-d=converthash=qy", ""}}
	mainOverridden, err := computePkgCodegenConfig(baseCfg, cfgOverridden, prep, nil, "main")
	if err != nil {
		t.Fatal(err)
	}
	mainOnlyL, err := computePkgCodegenConfig(baseCfg, cfgOnlyL, prep, nil, "main")
	if err != nil {
		t.Fatal(err)
	}
	mainCleared, err := computePkgCodegenConfig(baseCfg, cfgCleared, prep, nil, "main")
	if err != nil {
		t.Fatal(err)
	}
	if mainOverridden != mainOnlyL {
		t.Fatal("later matching -gcflags=-l must replace earlier -gcflags=-d=converthash=qy")
	}
	if mainCleared != mainPlain {
		t.Fatal("explicit empty -gcflags= must clear earlier -gcflags=-d=converthash=qy back to plain")
	}

	// Empty Config.Dir must resolve relative '.' against os.Getwd(), NOT entryNode.Dir.
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	entryOtherDir := filepath.Join(t.TempDir(), "entrypkg")
	prepRel := &preparedBuild{
		spec:         spec,
		entryPkgPath: "example.com/entry",
		entryNode:    &packages.GraphNode{PkgPath: "example.com/entry", Dir: entryOtherDir},
		nodeByPkg: map[string]*packages.GraphNode{
			"example.com/entry": {PkgPath: "example.com/entry", Dir: entryOtherDir},
			"example.com/cwd":   {PkgPath: "example.com/cwd", Dir: wd},
		},
	}
	cfgEmptyDir := build.Config{GCFlags: []string{".=-d=converthash=qy"}}
	if got, err := resolvePkgSaturatingFloatToInt(cfgEmptyDir, prepRel, "example.com/entry"); err != nil || got {
		t.Fatalf("empty Config.Dir wrongly matched entryNode.Dir for '.': got=%v err=%v", got, err)
	}
	if got, err := resolvePkgSaturatingFloatToInt(cfgEmptyDir, prepRel, "example.com/cwd"); err != nil || !got {
		t.Fatalf("empty Config.Dir failed to match os.Getwd() for '.': got=%v err=%v", got, err)
	}

	// ReadRuntimeBody gate must block runtime inline helpers when runtime has -l or mismatched converthash.
	dummyRead := func(string) (goir.Func, bool) { return goir.Func{}, false }
	if fn := wrapRuntimeBodyReader(build.Config{GCFlags: []string{"runtime=-l"}}, prep, build.GCFlagsPkgOptions{}, dummyRead); fn != nil {
		t.Fatal("wrapRuntimeBodyReader must return nil when runtime has -l")
	}
	if fn := wrapRuntimeBodyReader(build.Config{GCFlags: []string{"runtime=-d=converthash=qy"}}, prep, build.GCFlagsPkgOptions{}, dummyRead); fn != nil {
		t.Fatal("wrapRuntimeBodyReader must return nil when runtime converthash differs from caller")
	}
	if fn := wrapRuntimeBodyReader(build.Config{GCFlags: []string{"all=-d=converthash=qy"}}, prep, build.GCFlagsPkgOptions{SaturatingFloatToInt: true}, dummyRead); fn == nil {
		t.Fatal("wrapRuntimeBodyReader must allow runtime helpers when caller and runtime match")
	}

	// Synthesized runtime unit rejects effective selective converthash.
	if _, err := resolveRuntimeUnitGCFlags(build.Config{GCFlags: []string{"runtime=-d=converthash=q0"}}, nil); err == nil {
		t.Fatal("resolveRuntimeUnitGCFlags must reject effective selective runtime=-d=converthash=q0")
	}
	if rtGC, err := resolveRuntimeUnitGCFlags(build.Config{GCFlags: []string{"std=-l -N -d=converthash=qy"}}, nil); err != nil || !rtGC.SaturatingFloatToInt || !rtGC.DisableInline || !rtGC.DisableOpt {
		t.Fatalf("resolveRuntimeUnitGCFlags(std=-l -N -d=converthash=qy) = (%+v, %v)", rtGC, err)
	}
}

func TestInspectPackagesPerPackageDisableOpt(t *testing.T) {
	spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatalf("target.Resolve: %v", err)
	}
	modDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(modDir, "go.mod"), []byte("module example.com/inspn\n\ngo 1.24\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(modDir, "lib"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(modDir, "lib", "lib.go"), []byte("package lib\n\n//go:noinline\nfunc Add(a, b int) int { return a + b }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(modDir, "main.go"), []byte("package main\n\nimport \"example.com/inspn/lib\"\n\n//go:noinline\nfunc compute(x int) int { return lib.Add(x, 1) }\n\nfunc main() { println(compute(41)) }\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	be, err := llvm.New(llvm.Config{})
	if err != nil {
		t.Fatalf("llvm.New: %v", err)
	}
	drv, err := NewDriver(DriverConfig{
		Backend:  be,
		CacheDir: filepath.Join(t.TempDir(), "cache"),
	})
	if err != nil {
		t.Fatalf("NewDriver: %v", err)
	}
	defer drv.Close()

	arts, _, err := drv.InspectPackages(context.Background(), build.Config{
		Dir:      modDir,
		Target:   spec,
		OptLevel: build.OptOz,
		GCFlags:  []string{"example.com/inspn/lib=-N"},
	}, false, ".")
	if err != nil {
		t.Fatalf("InspectPackages: %v", err)
	}
	libArt := arts["example.com/inspn/lib"]
	mainArt := arts["main"]
	if libArt == nil || mainArt == nil {
		t.Fatalf("missing artifacts: lib=%v main=%v", libArt != nil, mainArt != nil)
	}
	if strings.Contains(libArt.IR, "minsize") {
		t.Fatalf("example.com/inspn/lib with -gcflags=...=-N must NOT emit minsize:\n%s", libArt.IR)
	}
	if !strings.Contains(libArt.IR, "optnone") {
		t.Fatalf("example.com/inspn/lib with -gcflags=...=-N must emit optnone for LTO preservation:\n%s", libArt.IR)
	}
	if !strings.Contains(mainArt.IR, "minsize") {
		t.Fatalf("main under OptOz without -N must retain minsize:\n%s", mainArt.IR)
	}
}

func TestGCFlagsDepIndexFailClosedSharedStdIsolationRuntimeHooksAndDirWhitespace(t *testing.T) {
	spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatal(err)
	}

	// 1. Trailing whitespace in Config.Dir must be preserved (never TrimSpace'd).
	wsDir := filepath.Join(t.TempDir(), "dir with trailing space ")
	if got := resolveGCFlagsWorkDir(build.Config{Dir: wsDir}); got != wsDir {
		t.Fatalf("resolveGCFlagsWorkDir(%q) = %q, want trailing space preserved", wsDir, got)
	}

	// 2. Missing l2sum sidecar must fail closed in inlineCandidateCalleePkgs so
	// stale caller objects (e.g. bridge.o calling dep via linkname) are NOT reused.
	depSum := &goir.RawSummary{
		PkgPath: "example.com/dep",
		Funcs:   []goir.FuncSummary{{Sym: "example.com/dep.Conv"}},
	}
	bridgeSum := &goir.RawSummary{
		PkgPath: "example.com/bridge",
		Funcs:   []goir.FuncSummary{{Sym: "example.com/bridge.Call"}},
	}
	factsMissing := ipa.Analyze([]*goir.RawSummary{bridgeSum, depSum}, ipa.PlanOptions{EntryID: "example.com/bridge"})
	prepMissing := &preparedBuild{
		spec:           spec,
		entryPkgPath:   "example.com/bridge",
		reachableOrder: []string{"example.com/bridge", "example.com/dep"},
		l2ByPkg: map[string]*l2Entry{
			"example.com/bridge": {pkgPath: "example.com/bridge", rawSummary: nil}, // simulates evicted l2sum
			"example.com/dep":    {pkgPath: "example.com/dep", rawSummary: depSum},
		},
		facts: factsMissing,
	}
	cands := inlineCandidateCalleePkgs(prepMissing, nil, "example.com/bridge")
	if !containsStr(cands, "example.com/dep") {
		t.Fatalf("missing l2sum must fail closed and include example.com/dep, got %v", cands)
	}
	baseCfg := computeCodegenConfigDigest(spec, build.Config{OptLevel: build.OptO2}, "precise", coro.ModeStackless)
	k1, err := computePkgCodegenConfig(baseCfg, build.Config{OptLevel: build.OptO2}, prepMissing, nil, "example.com/bridge")
	if err != nil {
		t.Fatal(err)
	}
	k2, err := computePkgCodegenConfig(baseCfg, build.Config{
		OptLevel: build.OptO2,
		GCFlags:  []string{"example.com/dep=-d=converthash=qy"},
	}, prepMissing, nil, "example.com/bridge")
	if err != nil {
		t.Fatal(err)
	}
	if k1 == k2 {
		t.Fatal("missing l2sum fail-closed path must invalidate bridge pkgCfg when dep converthash changes")
	}

	// 3. Shared stdlib package cache key must use package-scoped IfaceSlotForPkg
	// so an app-only implementation built with -l does NOT pollute shared stdlib.
	const testSlot = "io.Reader.Read"
	sharedSum := &goir.RawSummary{
		PkgPath: "fmt",
		Reach:   &goir.ReachSummary{InitPure: true},
		Funcs: []goir.FuncSummary{{
			Sym:            "fmt.Use",
			IfaceCallSlots: []string{testSlot},
		}},
	}
	appImplSum := &goir.RawSummary{
		PkgPath: "example.com/app",
		Reach:   &goir.ReachSummary{InitPure: true},
		Funcs: []goir.FuncSummary{
			{Sym: "example.com/app.main", IsRoot: true, DirectCalls: []string{"fmt.Use"}},
			{Sym: "example.com/app.T.Read"},
		},
		BoxedImpls: []goir.IfaceImpl{{
			SlotKey:        testSlot,
			ConcreteMethod: "example.com/app.T.Read",
		}},
	}
	factsShared := ipa.Analyze([]*goir.RawSummary{sharedSum, appImplSum}, ipa.PlanOptions{
		EntryID:         "example.com/app",
		KeepAllSafeStd:  []string{"fmt"},
		BuildConfigSalt: sha256.Sum256([]byte("test-shared-std")),
	})
	if !factsShared.IsSharedStdPkg("fmt") {
		t.Fatal("expected fmt to be classified as shared stdlib package")
	}
	prepShared := &preparedBuild{
		spec:           spec,
		entryPkgPath:   "example.com/app",
		reachableOrder: []string{"fmt", "example.com/app"},
		l2ByPkg: map[string]*l2Entry{
			"fmt":             {pkgPath: "fmt", rawSummary: sharedSum},
			"example.com/app": {pkgPath: "example.com/app", rawSummary: appImplSum},
		},
		facts: factsShared,
	}
	if fmtCands := inlineCandidateCalleePkgs(prepShared, nil, "fmt"); containsStr(fmtCands, "example.com/app") {
		t.Fatalf("shared stdlib fmt must not depend on app-only interface impl, got %v", fmtCands)
	}
	fmtPlain, err := computePkgCodegenConfig(baseCfg, build.Config{OptLevel: build.OptO2}, prepShared, nil, "fmt")
	if err != nil {
		t.Fatal(err)
	}
	fmtAppL, err := computePkgCodegenConfig(baseCfg, build.Config{
		OptLevel: build.OptO2,
		GCFlags:  []string{"example.com/app=-l"},
	}, prepShared, nil, "fmt")
	if err != nil {
		t.Fatal(err)
	}
	if fmtPlain != fmtAppL {
		t.Fatal("app-only -l must not pollute shared stdlib fmt pkgCfg")
	}

	// 4. runtime=-l must disable lowering inline runtime hooks (available_externally
	// runtime.gcPush*) and invalidate caller pkgCfg.
	modDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(modDir, "go.mod"), []byte("module example.com/rthook\n\ngo 1.24\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	const hookMain = `package main

var sink *int

//go:noinline
func alloc(v int) *int {
	p := new(int)
	*p = v
	return p
}

//go:noinline
func work(x int) int {
	a := alloc(x)
	b := alloc(x + 1)
	sink = b
	return *a + *b
}

func main() {
	println(work(7))
}
`
	if err := os.WriteFile(filepath.Join(modDir, "main.go"), []byte(hookMain), 0o644); err != nil {
		t.Fatal(err)
	}
	be, err := llvm.New(llvm.Config{})
	if err != nil {
		t.Fatalf("llvm.New: %v", err)
	}
	drv, err := NewDriver(DriverConfig{
		Backend:  be,
		CacheDir: filepath.Join(t.TempDir(), "cache"),
	})
	if err != nil {
		t.Fatalf("NewDriver: %v", err)
	}
	defer drv.Close()

	artsOn, _, err := drv.InspectPackages(context.Background(), build.Config{
		Dir:      modDir,
		Target:   spec,
		OptLevel: build.OptO2,
	}, false, ".")
	if err != nil {
		t.Fatalf("InspectPackages(default): %v", err)
	}
	artsRtL, _, err := drv.InspectPackages(context.Background(), build.Config{
		Dir:      modDir,
		Target:   spec,
		OptLevel: build.OptO2,
		GCFlags:  []string{"runtime=-l"},
	}, false, ".")
	if err != nil {
		t.Fatalf("InspectPackages(runtime=-l): %v", err)
	}
	irOn := artsOn["main"].IR
	irRtL := artsRtL["main"].IR
	if !strings.Contains(irOn, "available_externally") || !strings.Contains(irOn, "runtime.gcPush") {
		t.Fatalf("expected default -O2 IR to attach available_externally runtime.gcPush hook:\n%s", irOn)
	}
	if strings.Contains(irRtL, `define available_externally`) && strings.Contains(irRtL, "runtime.gcPush") {
		t.Fatalf("-gcflags=runtime=-l must suppress available_externally runtime.gcPush inline hooks:\n%s", irRtL)
	}
	// Also confirm computePkgCodegenConfig distinguishes runtime=-l.
	mainCfgOn, err := computePkgCodegenConfig(baseCfg, build.Config{OptLevel: build.OptO2}, prepShared, nil, "example.com/app")
	if err != nil {
		t.Fatal(err)
	}
	mainCfgRtL, err := computePkgCodegenConfig(baseCfg, build.Config{
		OptLevel: build.OptO2,
		GCFlags:  []string{"runtime=-l"},
	}, prepShared, nil, "example.com/app")
	if err != nil {
		t.Fatal(err)
	}
	if mainCfgOn == mainCfgRtL {
		t.Fatal("computePkgCodegenConfig must distinguish runtime=-l for non-runtime packages")
	}
}

func TestGCFlagsDepIndexIsDeclGenericSymAndLinearChain(t *testing.T) {
	spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatal(err)
	}
	baseCfg := computeCodegenConfigDigest(spec, build.Config{OptLevel: build.OptO2}, "precise", coro.ModeStackless)

	// 1. Bodyless IsDecl (//go:linkname) in later-sorting z/bridge must NOT
	// overwrite symOwner of a/dep's defined function a/dep.Conv.
	aDepSum := &goir.RawSummary{
		PkgPath: "a/dep",
		Funcs:   []goir.FuncSummary{{Sym: "a/dep.Conv"}},
	}
	zBridgeSum := &goir.RawSummary{
		PkgPath: "z/bridge",
		Funcs: []goir.FuncSummary{
			{Sym: "a/dep.Conv", IsDecl: true},
			{Sym: "z/bridge.Bridge", DirectCalls: []string{"a/dep.Conv"}},
		},
	}
	factsDecl := ipa.Analyze([]*goir.RawSummary{zBridgeSum, aDepSum}, ipa.PlanOptions{EntryID: "z/bridge"})
	prepDecl := &preparedBuild{
		spec:           spec,
		entryPkgPath:   "z/bridge",
		reachableOrder: []string{"a/dep", "z/bridge"},
		l2ByPkg: map[string]*l2Entry{
			"a/dep":    {pkgPath: "a/dep", rawSummary: aDepSum},
			"z/bridge": {pkgPath: "z/bridge", rawSummary: zBridgeSum},
		},
		facts: factsDecl,
	}
	if cands := inlineCandidateCalleePkgs(prepDecl, nil, "z/bridge"); !containsStr(cands, "a/dep") {
		t.Fatalf("z/bridge with bodyless linkname decl must depend on a/dep, got %v", cands)
	}
	kPlain, err := computePkgCodegenConfig(baseCfg, build.Config{OptLevel: build.OptO2}, prepDecl, nil, "z/bridge")
	if err != nil {
		t.Fatal(err)
	}
	kConv, err := computePkgCodegenConfig(baseCfg, build.Config{
		OptLevel: build.OptO2,
		GCFlags:  []string{"a/dep=-d=converthash=qy"},
	}, prepDecl, nil, "z/bridge")
	if err != nil {
		t.Fatal(err)
	}
	if kPlain == kConv {
		t.Fatal("z/bridge pkgCfg must change when a/dep=-d=converthash=qy")
	}

	// 2. resolveSymOwnerPkg strips generic [...] type arguments (even containing
	// '/' or 'func()') before scanning '/' and '.'.
	pkgSet := map[string]bool{
		"dep":               true,
		"example.com/a/dep": true,
		"example.com/other": true,
	}
	for _, tc := range []struct {
		sym  string
		want string
	}{
		{"dep.F[example.com/other.T]", "dep"},
		{"(*dep.Box[example.com/other.T]).M", "dep"},
		{"(dep.Box[example.com/other.T]).M", "dep"},
		{"(*example.com/a/dep.Box[func(example.com/other.T)]).M", "example.com/a/dep"},
		{"example.com/a/dep.F[map[string]example.com/other.T].func1", "example.com/a/dep"},
	} {
		got, ok := resolveSymOwnerPkg(tc.sym, nil, pkgSet)
		if !ok || got != tc.want {
			t.Fatalf("resolveSymOwnerPkg(%q) = (%q, %v), want (%q, true)", tc.sym, got, ok, tc.want)
		}
	}

	// 3. Direct-import adjacency builds O(P) edges on a 200-package chain
	// (instead of O(P^2) from transDepsByPkg) and projects through pruned nodes.
	const chainLen = 200
	nodes := make(map[string]*packages.GraphNode, chainLen+1)
	l2Map := make(map[string]*l2Entry, chainLen)
	reach := make([]string, chainLen)
	for i := range chainLen {
		p := fmt.Sprintf("example.com/chain/p%03d", i)
		reach[i] = p
		var imps []string
		if i+1 < chainLen {
			if i == 0 {
				imps = []string{"example.com/chain/pruned"}
			} else {
				imps = []string{fmt.Sprintf("example.com/chain/p%03d", i+1)}
			}
		}
		nodes[p] = &packages.GraphNode{PkgPath: p, Imports: imps}
		l2Map[p] = &l2Entry{pkgPath: p, rawSummary: &goir.RawSummary{
			PkgPath: p,
			Funcs:   []goir.FuncSummary{{Sym: p + ".F"}},
		}}
	}
	nodes["example.com/chain/pruned"] = &packages.GraphNode{
		PkgPath: "example.com/chain/pruned",
		Imports: []string{"example.com/chain/p001"},
	}
	prepChain := &preparedBuild{
		spec:           spec,
		entryPkgPath:   reach[0],
		reachableOrder: reach,
		nodeByPkg:      nodes,
		l2ByPkg:        l2Map,
	}
	depIdx := buildGCFlagsDepIndex(prepChain, nil)
	totalEdges := 0
	for _, es := range depIdx.adj {
		totalEdges += len(es)
	}
	if totalEdges != chainLen-1 {
		t.Fatalf("200-package chain total adjacency edges = %d, want %d (linear O(P))", totalEdges, chainLen-1)
	}
	if !containsStr(depIdx.adj[reach[0]], reach[1]) || containsStr(depIdx.adj[reach[0]], "example.com/chain/pruned") {
		t.Fatalf("p000 direct projected edges = %v, want [%s] without pruned intermediate", depIdx.adj[reach[0]], reach[1])
	}
}
