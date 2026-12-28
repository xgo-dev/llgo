package dag

import (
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
		facts:          facts,
	}
	baseCfg := computeCodegenConfigDigest(spec, build.Config{OptLevel: build.OptO2}, "precise", coro.ModeStackless)

	// Main-only -gcflags=-d=converthash=qy changes main's pkgCfg without changing example.com/lib's pkgCfg.
	cfgMainOnly := build.Config{OptLevel: build.OptO2, GCFlags: []string{"-d=converthash=qy"}}
	cfgPlain := build.Config{OptLevel: build.OptO2}
	mainPlain, err := computePkgCodegenConfig(baseCfg, cfgPlain, prep, "main")
	if err != nil {
		t.Fatal(err)
	}
	mainSat, err := computePkgCodegenConfig(baseCfg, cfgMainOnly, prep, "main")
	if err != nil {
		t.Fatal(err)
	}
	if mainPlain == mainSat {
		t.Fatal("main pkgCfg must change when -gcflags=-d=converthash=qy applies to main")
	}
	libPlain, err := computePkgCodegenConfig(baseCfg, cfgPlain, prep, "example.com/lib")
	if err != nil {
		t.Fatal(err)
	}
	libWithMainFlag, err := computePkgCodegenConfig(baseCfg, cfgMainOnly, prep, "example.com/lib")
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
	mainOverridden, err := computePkgCodegenConfig(baseCfg, cfgOverridden, prep, "main")
	if err != nil {
		t.Fatal(err)
	}
	mainOnlyL, err := computePkgCodegenConfig(baseCfg, cfgOnlyL, prep, "main")
	if err != nil {
		t.Fatal(err)
	}
	mainCleared, err := computePkgCodegenConfig(baseCfg, cfgCleared, prep, "main")
	if err != nil {
		t.Fatal(err)
	}
	if mainOverridden != mainOnlyL {
		t.Fatal("later matching -gcflags=-l must replace earlier -gcflags=-d=converthash=qy")
	}
	if mainCleared != mainPlain {
		t.Fatal("explicit empty -gcflags= must clear earlier -gcflags=-d=converthash=qy back to plain")
	}
}
