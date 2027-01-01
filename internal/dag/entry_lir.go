package dag

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"

	"github.com/xgo-dev/llgo/build"
	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/compiler"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/target"
)

type entryMainOpts struct {
	initArgsEnvSym  string
	runMainSym      string
	pclnLoadPolicy  uint32
	workerStackSize uint64
	noUnwind        bool
	noGoSpawn       bool
	useRuntimeTLS   bool
	checkUncaughtEH bool
	goJSMode        bool
}

// buildEntryMainCGU synthesizes the minimal executable startup entry CGU
// directly as a verified Layer-2 *lir.CGU with zero C source, zero stdio
// headers, and zero host libc dependency:
//   - Desktop OS targets: `main(argc, argv, envp) int32`
//   - Bare-metal embedded targets: `main() int32` with AttrNoUnwind
//   - WebAssembly executables (`wasip1/wasm` and `js/wasm`, wasm32/wasm64):
//     `main(argc, argv) int32` plus a weak `_start()` trampoline calling
//     `main(0, nil)` so CRTNone `wasm-ld` links have a default entry point
//     while CRTSystem links with `crt1-command.o` cleanly override `_start`.
func buildEntryMainCGU(spec *target.Spec, initSyms []string, mainSym string) (*lir.CGU, error) {
	return buildEntryMainCGUWithOpts(spec, initSyms, mainSym, entryMainOpts{})
}

func buildEntryMainCGUWithArgs(spec *target.Spec, initSyms []string, mainSym string, initArgsEnvSym string) (*lir.CGU, error) {
	return buildEntryMainCGUWithOpts(spec, initSyms, mainSym, entryMainOpts{initArgsEnvSym: initArgsEnvSym})
}

func buildEntryMainCGUWithOpts(spec *target.Spec, initSyms []string, mainSym string, opts entryMainOpts) (*lir.CGU, error) {
	initArgsEnvSym := opts.initArgsEnvSym
	if mainSym == "" {
		return nil, fmt.Errorf("dag: entry main symbol is empty")
	}
	addrSize := int64(8)
	if spec != nil && spec.PtrSize() > 0 {
		addrSize = spec.PtrSize()
	}
	ptrAlign := addrSize
	i32Align := int64(4)
	if addrSize == 2 {
		ptrAlign = 1
		i32Align = 1
	}

	cgu := lir.NewCGU("llgo.entry.main", addrSize)
	tyVoid := cgu.AddType(lir.PhysVoid, 0, 1)
	tyI8 := cgu.AddType(lir.PhysI8, 1, 1)
	tyI32 := cgu.AddType(lir.PhysI32, 4, i32Align)
	tyPtr := cgu.AddType(lir.PhysPtr, addrSize, ptrAlign)

	useSwiftSelf := compiler.TargetSupportsSwiftSelfTLS(spec)
	usesRuntimeTLS := useSwiftSelf && (opts.useRuntimeTLS || len(initSyms) > 0 || initArgsEnvSym != "" || opts.runMainSym != "" || opts.pclnLoadPolicy != 0 || opts.workerStackSize > 0)
	var tlsSpec lir.ParamSpec
	if useSwiftSelf {
		tlsLayout := gc.TLSLayoutForTarget(addrSize, addrSize)
		tlsSpec = lir.ParamSpec{
			TypeID:     tyPtr,
			Attr:       lir.ParamSwiftSelf | lir.ParamNonNull,
			DerefBytes: tlsLayout.Size,
		}
	}

	isEmbedded := spec != nil && spec.IsBareMetal()
	if !isEmbedded {
		cgu.Globals = append(cgu.Globals,
			lir.Global{
				Sym:     "__llgo_argc",
				TypeID:  tyI32,
				Linkage: lir.LinkExternal,
				Vis:     lir.VisDefault,
				Align:   4,
			},
			lir.Global{
				Sym:     "__llgo_argv",
				TypeID:  tyPtr,
				Linkage: lir.LinkExternal,
				Vis:     lir.VisDefault,
				Align:   int32(addrSize),
			},
		)
	}
	if usesRuntimeTLS {
		cgu.Globals = append(cgu.Globals, lir.Global{
			Sym:        "runtime.gTLS",
			TypeID:     tyI8,
			Linkage:    lir.LinkExternal,
			TLSModel:   lir.TLSInitialExec,
			ExternDecl: true,
		})
	}
	wantNoGoSpawn := opts.noGoSpawn && !isEmbedded && (spec == nil || !spec.IsWasm())
	if wantNoGoSpawn {
		cgu.Globals = append(cgu.Globals, lir.Global{
			Sym:        "runtime.rtNoGoSpawn",
			TypeID:     tyI32,
			Linkage:    lir.LinkExternal,
			ExternDecl: true,
		})
	}

	appendSwiftSelf := func(ps []lir.ParamSpec) []lir.ParamSpec {
		if !useSwiftSelf {
			return ps
		}
		return append(ps, tlsSpec)
	}

	declared := make(map[string]bool, len(initSyms)+2)
	declareVoidGoFunc := func(sym string) {
		if sym == "" || declared[sym] {
			return
		}
		declared[sym] = true
		cgu.AddFunc(lir.FuncSpec{
			Sym:     sym,
			Sig:     lir.FuncSig{CallConv: lir.CCGo, Params: appendSwiftSelf(nil)},
			Linkage: lir.LinkExternal,
			Vis:     lir.VisDefault,
		})
	}
	if initArgsEnvSym != "" && !isEmbedded && (spec == nil || !spec.IsWasm()) {
		declared[initArgsEnvSym] = true
		cgu.AddFunc(lir.FuncSpec{
			Sym: initArgsEnvSym,
			Sig: lir.FuncSig{
				CallConv: lir.CCGo,
				Params: appendSwiftSelf([]lir.ParamSpec{
					{TypeID: tyI32},
					{TypeID: tyPtr},
					{TypeID: tyPtr},
				}),
			},
			Linkage: lir.LinkExternal,
			Vis:     lir.VisDefault,
		})
	}
	var tyI64 lir.TypeID
	wantWorkerStack := opts.workerStackSize > 0 && !isEmbedded && (spec == nil || !spec.IsWasm())
	if wantWorkerStack {
		tyI64 = cgu.AddType(lir.PhysI64, 8, 8)
		declared["runtime.rtSetWorkerStackSize"] = true
		cgu.AddFunc(lir.FuncSpec{
			Sym: "runtime.rtSetWorkerStackSize",
			Sig: lir.FuncSig{
				CallConv: lir.CCGo,
				Params:   appendSwiftSelf([]lir.ParamSpec{{TypeID: tyI64}}),
			},
			Linkage: lir.LinkExternal,
			Vis:     lir.VisDefault,
		})
	}
	wantPCLNInit := opts.pclnLoadPolicy != 0 && !isEmbedded && (spec == nil || !spec.IsWasm())
	wantPCLNBackground := wantPCLNInit && opts.pclnLoadPolicy == encodePCLNLoadPolicy(build.PCLNLoadBackground)
	if wantPCLNBackground {
		declareVoidGoFunc("runtime.rtPCLNBackgroundPreload")
		declared["runtime.rtInitPCLNBackground"] = true
		cgu.AddFunc(lir.FuncSpec{
			Sym: "runtime.rtInitPCLNBackground",
			Sig: lir.FuncSig{
				CallConv: lir.CCGo,
				Params:   appendSwiftSelf([]lir.ParamSpec{{TypeID: tyPtr}}),
			},
			Linkage: lir.LinkExternal,
			Vis:     lir.VisDefault,
		})
	} else if wantPCLNInit {
		declared["runtime.rtInitPCLNLoad"] = true
		cgu.AddFunc(lir.FuncSpec{
			Sym: "runtime.rtInitPCLNLoad",
			Sig: lir.FuncSig{
				CallConv: lir.CCGo,
				Params:   appendSwiftSelf([]lir.ParamSpec{{TypeID: tyI32}}),
			},
			Linkage: lir.LinkExternal,
			Vis:     lir.VisDefault,
		})
	}
	for _, sym := range initSyms {
		declareVoidGoFunc(sym)
	}
	declareVoidGoFunc(mainSym)
	wantCheckUncaughtEH := opts.checkUncaughtEH && spec != nil && spec.UsesReturnFlagEH()
	if wantCheckUncaughtEH {
		declared["runtime.ehCheckUncaught"] = true
		cgu.AddFunc(lir.FuncSpec{
			Sym:     "runtime.ehCheckUncaught",
			Sig:     lir.FuncSig{CallConv: lir.CCGo, Params: appendSwiftSelf(nil)},
			Linkage: lir.LinkExternal,
			Vis:     lir.VisDefault,
			Attr:    lir.AttrNoUnwind,
		})
	}
	if opts.runMainSym != "" && !isEmbedded && (spec == nil || !spec.IsWasm()) {
		declared[opts.runMainSym] = true
		cgu.AddFunc(lir.FuncSpec{
			Sym: opts.runMainSym,
			Sig: lir.FuncSig{
				CallConv: lir.CCGo,
				Params: appendSwiftSelf([]lir.ParamSpec{
					{TypeID: tyPtr},
				}),
			},
			Linkage: lir.LinkExternal,
			Vis:     lir.VisDefault,
		})
	}
	if opts.goJSMode && spec != nil && spec.IsWasm() {
		declareGoJSRuntimeHooks(cgu, declared, tyI32, tyPtr)
	}

	var params []lir.ParamSpec
	var mainAttr lir.FuncAttr
	switch {
	case isEmbedded:
		mainAttr = lir.AttrNoUnwind
	case spec != nil && spec.IsWasm():
		params = []lir.ParamSpec{
			{TypeID: tyI32},
			{TypeID: tyPtr},
		}
	default:
		params = []lir.ParamSpec{
			{TypeID: tyI32},
			{TypeID: tyPtr},
			{TypeID: tyPtr},
		}
	}
	if opts.noUnwind {
		mainAttr |= lir.AttrNoUnwind
	}

	mainFn := cgu.AddFunc(lir.FuncSpec{
		Sym: "main",
		Sig: lir.FuncSig{
			CallConv: lir.CCC,
			Params:   params,
			Results:  []lir.TypeID{tyI32},
		},
		Linkage: lir.LinkExternal,
		Vis:     lir.VisDefault,
		Attr:    mainAttr,
	})
	blk := mainFn.NewBlock()
	var tlsVal *lir.Value
	if usesRuntimeTLS {
		tlsVal = blk.AddValue(lir.OpSymAddr, tyPtr, 0, "runtime.gTLS")
	} else if useSwiftSelf {
		tyWord := tyI32
		if addrSize == 8 {
			if tyI64 == 0 {
				tyI64 = cgu.AddType(lir.PhysI64, 8, 8)
			}
			tyWord = tyI64
		}
		tlsVal = blk.AddValue(lir.OpStackAlloc, tyPtr, tlsSpec.DerefBytes, "dummy_tls")
		tlsVal.AddFlags(lir.EncodeAlignFlag(addrSize))
		zeroByte := blk.AddValue(lir.OpConstInt, tyI8, 0, "")
		tlsSz := blk.AddValue(lir.OpConstInt, tyWord, tlsSpec.DerefBytes, "")
		blk.AddValue(lir.OpMemset, tyVoid, addrSize, "", tlsVal.ID, zeroByte.ID, tlsSz.ID)
	}
	callGo := func(sym string, args ...lir.ValueID) {
		if useSwiftSelf {
			args = append(args, tlsVal.ID)
		}
		blk.AddValue(lir.OpCall, tyVoid, 0, sym, args...)
	}
	if !isEmbedded {
		pArgc := blk.AddValue(lir.OpParam, tyI32, 0, "")
		pArgv := blk.AddValue(lir.OpParam, tyPtr, 1, "")
		argcAddr := blk.AddValue(lir.OpSymAddr, tyPtr, 0, "__llgo_argc")
		blk.AddValue(lir.OpStore, tyVoid, 4, "", argcAddr.ID, pArgc.ID)
		argvAddr := blk.AddValue(lir.OpSymAddr, tyPtr, 0, "__llgo_argv")
		blk.AddValue(lir.OpStore, tyVoid, addrSize, "", argvAddr.ID, pArgv.ID)
		if initArgsEnvSym != "" && (spec == nil || !spec.IsWasm()) {
			pEnvp := blk.AddValue(lir.OpParam, tyPtr, 2, "")
			callGo(initArgsEnvSym, pArgc.ID, pArgv.ID, pEnvp.ID)
		} else if opts.goJSMode && spec != nil && spec.IsWasm() {
			callGo("runtime.rtJSInitArgsEnv", pArgc.ID, pArgv.ID)
		}
	}
	if wantWorkerStack {
		szVal := blk.AddValue(lir.OpConstInt, tyI64, int64(opts.workerStackSize), "")
		callGo("runtime.rtSetWorkerStackSize", szVal.ID)
	}
	if wantNoGoSpawn {
		noGoAddr := blk.AddValue(lir.OpSymAddr, tyPtr, 0, "runtime.rtNoGoSpawn")
		one := blk.AddValue(lir.OpConstInt, tyI32, 1, "")
		blk.AddValue(lir.OpStore, tyVoid, 4, "", noGoAddr.ID, one.ID)
	}
	pclnInitEmitted := false
	emitPCLNInit := func() {
		if wantPCLNInit && !pclnInitEmitted {
			pclnInitEmitted = true
			if wantPCLNBackground {
				bgPtr := blk.AddValue(lir.OpSymAddr, tyPtr, 0, "runtime.rtPCLNBackgroundPreload")
				callGo("runtime.rtInitPCLNBackground", bgPtr.ID)
			} else {
				polVal := blk.AddValue(lir.OpConstInt, tyI32, int64(opts.pclnLoadPolicy), "")
				callGo("runtime.rtInitPCLNLoad", polVal.ID)
			}
		}
	}
	hasRuntimeInitSym := slices.Contains(initSyms, "runtime.init")
	if !hasRuntimeInitSym {
		emitPCLNInit()
	}
	for _, sym := range initSyms {
		if sym != "" {
			callGo(sym)
			if wantCheckUncaughtEH {
				callGo("runtime.ehCheckUncaught")
			}
			if sym == "runtime.init" {
				emitPCLNInit()
			}
		}
	}
	emitPCLNInit()
	if opts.runMainSym != "" && !isEmbedded && (spec == nil || !spec.IsWasm()) {
		mainPtr := blk.AddValue(lir.OpSymAddr, tyPtr, 0, mainSym)
		callGo(opts.runMainSym, mainPtr.ID)
		if wantCheckUncaughtEH {
			callGo("runtime.ehCheckUncaught")
		}
	} else if opts.goJSMode && spec != nil && spec.IsWasm() {
		mainPtr := blk.AddValue(lir.OpSymAddr, tyPtr, 0, mainSym)
		callGo("runtime.rtJSRunMain", mainPtr.ID)
		if wantCheckUncaughtEH {
			callGo("runtime.ehCheckUncaught")
		}
	} else {
		callGo(mainSym)
		if wantCheckUncaughtEH {
			callGo("runtime.ehCheckUncaught")
		}
	}
	zero := blk.AddValue(lir.OpConstInt, tyI32, 0, "")
	blk.Set(lir.BlockRet, []lir.ValueID{zero.ID}, nil)

	if spec != nil && spec.IsWasm() {
		// All Wasm executable targets (`wasip1/wasm` and `js/wasm`, both wasm32
		// and wasm64) use `wasm-ld`, whose default executable entry symbol is
		// `_start`. Emitting a weak `_start` trampoline calling `main(0, nil)`
		// satisfies freestanding CRTNone links without libc/CRT while allowing
		// CRTSystem links that pass `crt1-command.o` (via wasi-sdk or explicit
		// input) to override `_start` with a strong definition. Reactor/library
		// builds (c-shared/c-archive) never invoke buildEntryMainCGU.
		startFn := cgu.AddFunc(lir.FuncSpec{
			Sym: "_start",
			Sig: lir.FuncSig{
				CallConv: lir.CCC,
			},
			Linkage: lir.LinkWeak,
			Vis:     lir.VisDefault,
			Attr:    mainAttr,
		})
		sblk := startFn.NewBlock()
		argc := sblk.AddValue(lir.OpConstInt, tyI32, 0, "")
		argv := sblk.AddValue(lir.OpConstNull, tyPtr, 0, "")
		sblk.AddValue(lir.OpCall, tyI32, 0, "main", argc.ID, argv.ID)
		sblk.Set(lir.BlockRet, nil, nil)

		if opts.goJSMode {
			emitGoJSWasmExports(cgu, mainAttr, tyVoid, tyI32, tyPtr)
		}
	}

	if err := cgu.Verify(); err != nil {
		return nil, fmt.Errorf("dag: verify synthesized entry main CGU: %w", err)
	}
	cgu.Hash = cgu.ComputeHash()
	return cgu, nil
}

// shouldUseMinimalDirectMain reports whether an executable uses the
// freestanding runtime unit with zero allocator, concurrency, panic/defer,
// args/env, reflection, GC-root, package-init, CGo/native, or sanitizer
// requirements, allowing C `main` to invoke `main.main` directly so the linker
// dead-strips unused scheduler/TLS/GC startup code.
func shouldUseMinimalDirectMain(
	prepared *preparedBuild,
	diskCache *DiskCache,
	cfg build.Config,
	hasGCRoots, hasPkgInits, hasNativeOrCgo bool,
) bool {
	if prepared == nil || prepared.facts == nil || !prepared.facts.ClosedTypeDomain() || prepared.cguRequiresRuntime || hasGCRoots || hasPkgInits || hasNativeOrCgo || isGoJSWasmSpec(prepared.spec) {
		return false
	}
	if cfg.SanitizerEnabled() || cfg.PthreadStackSize > 0 {
		return false
	}
	if cfg.PCLNMode == build.PCLNExternal && cfg.PCLNLoad != build.PCLNLoadLazy {
		return false
	}
	if slices.Contains(prepared.reachableOrder, "runtime") {
		return false
	}
	if prepared.facts.HasCCallback() {
		return false
	}
	caps := prepared.facts.ProgramCaps()
	if caps.UsesReflect || caps.UsesMethodMetadata || caps.UsesDynamicIfaceAssert ||
		caps.NeedsTypeLinks || caps.PluginHostOpenWorld {
		return false
	}
	if caps.RuntimeInitFlags == 0 {
		return true
	}
	// When no package initializer actually exists (hasPkgInits == false), a
	// compiler-builtin import such as "unsafe" (e.g. from specialized
	// runtime.writeStdout) can conservatively set UsesAlloc via
	// anyReachableInit. Verify directly from reachable summaries that zero
	// reachable code or init statements require runtime initialization.
	if caps.RuntimeInitFlags != goir.UsesAlloc {
		return false
	}
	return reachableSummariesHaveZeroRuntimeInit(prepared, diskCache)
}

// decodeDiskL2Summary loads and decodes a disk-cached binary L2 RawSummary.
// It returns (nil, false, nil) on cache miss and (nil, true, err) on decode failure.
func decodeDiskL2Summary(dc *DiskCache, l2Key [32]byte) (*goir.RawSummary, bool, error) {
	raw, ok := loadDiskL2Summary(dc, l2Key)
	if !ok || len(raw) == 0 {
		return nil, false, nil
	}
	decoded, err := goir.DecodeRawSummary(raw)
	if err != nil {
		return nil, true, err
	}
	return decoded, true, nil
}

// loadL2RawSummary returns a read-only *goir.RawSummary for l2, checking the
// in-memory GoIR package snapshot, cached l2.rawSummary, and disk cache in
// order. The returned pointer may alias l2.rawSummary and must not be mutated.
func loadL2RawSummary(l2 *l2Entry, diskCache *DiskCache) *goir.RawSummary {
	if l2 == nil {
		return nil
	}
	if gpkg := l2.pkgSnapshot(); gpkg != nil {
		if sum := gpkg.SummaryView(); sum != nil {
			return sum
		}
	}
	l2.pkgMu.Lock()
	rs := l2.rawSummary
	l2Key := l2.l2Key
	l2.pkgMu.Unlock()
	if rs != nil {
		return rs
	}
	decoded, ok, err := decodeDiskL2Summary(diskCache, l2Key)
	if !ok || err != nil {
		return nil
	}
	return decoded
}

func reachableSummariesHaveZeroRuntimeInit(prepared *preparedBuild, diskCache *DiskCache) bool {
	for _, pkgPath := range prepared.reachableOrder {
		sum := loadL2RawSummary(prepared.l2ByPkg[pkgPath], diskCache)
		if sum == nil || sum.Reach == nil {
			return false
		}
		r := sum.Reach
		if r.ReachUses.RuntimeInit != 0 {
			return false
		}
		for _, imp := range r.Imports {
			if imp == "" || imp == pkgPath || imp == "unsafe" {
				continue
			}
			if prepared.l2ByPkg[imp] == nil {
				return false
			}
		}
		for _, stmt := range r.InitStmts {
			if !stmt.Pure || stmt.ReachUses.RuntimeInit != 0 {
				return false
			}
		}
		for i := range sum.Funcs {
			fs := &sum.Funcs[i]
			if fs.Sym != "" && prepared.facts.Func(fs.Sym).Reachable() && fs.ReachUses.RuntimeInit != 0 {
				return false
			}
		}
	}
	return true
}

func pkgHasCoroDescs(prepared *preparedBuild, pkgPath string, l2 *l2Entry) bool {
	if prepared.facts == nil {
		return false
	}
	if pf, ok := prepared.facts.PkgFacts(pkgPath); ok {
		return pf.MaySuspend
	}
	if l2 != nil && l2.rawSummary != nil {
		return compiler.PkgMayHaveCoroDescs(l2.rawSummary, prepared.facts)
	}
	return false
}

func needsSynthRuntimeCoroDescs(prepared *preparedBuild, pclnBg bool, hasUserCoroDescs bool) bool {
	if !prepared.synthRuntimeHasCoroDescs {
		return false
	}
	if hasUserCoroDescs || pclnBg || prepared.facts == nil || !prepared.facts.ClosedTypeDomain() {
		return true
	}
	caps := prepared.facts.ProgramCaps()
	if caps.RuntimeInitFlags&(goir.UsesConcurrency|goir.UsesGoSpawn) != 0 ||
		prepared.facts.LoopPreemptActive() ||
		prepared.facts.HasCCallback() {
		return true
	}
	return prepared.entryPkgPath != "" && prepared.facts.EntryMainMaySuspend(prepared.entryPkgPath+".main")
}

func planExeEntryMain(
	prepared *preparedBuild,
	diskCache *DiskCache,
	cfg build.Config,
	gcProf gc.Profile,
	synthRuntimeHasInit bool,
	hasNativeOrCgo bool,
) ([]string, entryMainOpts) {
	var gcRootInits []string
	var coroDescInits []string
	if gcProf.Caps().NeedsShadowRoots {
		coroMode, _ := parseCoroMode(cfg.CoroMode, prepared.spec)
		if prepared.coroMode != 0 {
			coroMode = prepared.coroMode
		}
		for _, pkgPath := range prepared.reachableOrder {
			l2 := prepared.l2ByPkg[pkgPath]
			if l2 == nil {
				continue
			}
			if l2.hasGCRoots {
				gcRootInits = append(gcRootInits, compiler.GCRootRegisterSym(pkgPath))
			}
			if coroMode.NeedsSplitting() && pkgHasCoroDescs(prepared, pkgPath, l2) {
				coroDescInits = append(coroDescInits, compiler.CoroDescRegisterSym(pkgPath))
			}
		}
		if coroMode.NeedsSplitting() && needsSynthRuntimeCoroDescs(prepared, cfg.PCLNLoad == build.PCLNLoadBackground, len(coroDescInits) > 0) {
			coroDescInits = append([]string{compiler.CoroDescRegisterSym("runtime")}, coroDescInits...)
		}
	}
	var typelinkInits []string
	hasRuntimePkg := slices.Contains(prepared.reachableOrder, "runtime")
	if prepared.facts != nil && (prepared.facts.ProgramCaps().NeedsTypeLinks || !prepared.facts.ClosedTypeDomain()) && hasRuntimePkg {
		for _, pkgPath := range prepared.reachableOrder {
			if l2 := prepared.l2ByPkg[pkgPath]; l2 != nil && l2.hasTypelinks {
				typelinkInits = append(typelinkInits, compiler.TypelinkRegisterSym(pkgPath))
			}
		}
	}
	var pkgInits []string
	for _, pkgPath := range prepared.reachableOrder {
		l2 := prepared.l2ByPkg[pkgPath]
		if !l2.hasPkgInit {
			continue
		}
		pf, ok := prepared.facts.PkgFacts(pkgPath)
		if !ok || pf.ReachableInit {
			pkgInits = append(pkgInits, pkgPath+".init")
		}
	}

	if shouldUseMinimalDirectMain(prepared, diskCache, cfg, len(gcRootInits) > 0, len(pkgInits) > 0, hasNativeOrCgo) {
		return nil, entryMainOpts{noUnwind: true}
	}

	var initSyms []string
	if synthRuntimeHasInit {
		initSyms = append(initSyms, "runtime.init")
	}
	initSyms = append(initSyms, gcRootInits...)
	initSyms = append(initSyms, coroDescInits...)
	initSyms = append(initSyms, typelinkInits...)

	// Always run runtime.init before all other package initializers (matching Go
	// startup ordering so runtime CPU feature detection, map algorithms, and
	// static tables are initialized before crypto/bytealg/stdlib inits).
	emittedRuntimeInit := synthRuntimeHasInit
	if !emittedRuntimeInit {
		if l2 := prepared.l2ByPkg["runtime"]; l2 != nil && l2.hasPkgInit {
			pf, ok := prepared.facts.PkgFacts("runtime")
			if !ok || pf.ReachableInit {
				initSyms = append(initSyms, "runtime.init")
				emittedRuntimeInit = true
			}
		}
	}
	for _, sym := range pkgInits {
		if sym == "runtime.init" && emittedRuntimeInit {
			continue
		}
		initSyms = append(initSyms, sym)
	}

	opts := entryMainOpts{useRuntimeTLS: true}
	if isGoJSWasmSpec(prepared.spec) {
		opts.goJSMode = true
	}
	if prepared.spec != nil && prepared.spec.UsesReturnFlagEH() &&
		(prepared.facts == nil || !prepared.facts.ClosedTypeDomain() ||
			prepared.facts.ProgramCaps().RuntimeInitFlags&(goir.UsesPanic|goir.UsesConcurrency) != 0) {
		opts.checkUncaughtEH = true
	}
	hasRtSchedMain := synthRuntimeHasInit
	if !prepared.spec.IsWasm() && !prepared.spec.IsBareMetal() && hasRuntimePkg && prepared.goTC != nil {
		if _, hasRtOverlay := prepared.effectiveOverlay[filepath.Join(prepared.goTC.GOROOT, "src", "runtime", "llgo_overlay_stdlib_hooks.go")]; hasRtOverlay {
			opts.initArgsEnvSym = "runtime.initArgsEnv"
		}
		if _, hasSchedMain := prepared.effectiveOverlay[filepath.Join(prepared.goTC.GOROOT, "src", "runtime", "llgo_overlay_sched_main.go")]; hasSchedMain {
			hasRtSchedMain = true
		}
	}
	if !prepared.spec.IsWasm() && !prepared.spec.IsBareMetal() {
		if cfg.PthreadStackSize > 0 {
			opts.workerStackSize = uint64(cfg.PthreadStackSize)
		}
		if cfg.PCLNMode == build.PCLNExternal && cfg.PCLNLoad != build.PCLNLoadLazy {
			opts.pclnLoadPolicy = encodePCLNLoadPolicy(cfg.PCLNLoad)
		}
	}
	if !prepared.spec.IsWasm() && !prepared.spec.IsBareMetal() && hasRtSchedMain && prepared.facts != nil {
		if coroMode, err := parseCoroMode(cfg.CoroMode, prepared.spec); err == nil && coroMode == compiler.CoroStackless {
			mainSym := prepared.entryPkgPath + ".main"
			caps := prepared.facts.ProgramCaps()
			if prepared.facts.EntryMainMaySuspend(mainSym) ||
				(caps.RuntimeInitFlags&goir.UsesConcurrency) != 0 ||
				cfg.PCLNLoad == build.PCLNLoadBackground ||
				!prepared.facts.ClosedTypeDomain() {
				opts.runMainSym = "runtime.rtRunMain"
			}
			if cfg.Mode == build.ModeExe &&
				!(cfg.PCLNMode == build.PCLNExternal && cfg.PCLNLoad == build.PCLNLoadBackground) &&
				!caps.PluginHostOpenWorld &&
				!prepared.facts.HasCCallback() &&
				!prepared.facts.LoopPreemptActive() &&
				(caps.RuntimeInitFlags&goir.UsesGoSpawn) == 0 {
				opts.noGoSpawn = true
			}
		}
	}
	return initSyms, opts
}

func (d *Driver) getOrBuildEntryMain(
	ctx context.Context,
	diskCache *DiskCache,
	spec *target.Spec,
	initSyms []string,
	mainSym string,
	opts entryMainOpts,
	baseCodegenCfg [32]byte,
	backendOpts backend.Options,
) (ArtifactRef, error) {
	cgu, err := buildEntryMainCGUWithOpts(spec, initSyms, mainSym, opts)
	if err != nil {
		return ArtifactRef{}, err
	}
	if diskCache == nil {
		diskCache = d.diskCache
	}

	needPCLN := needsPerCGUPCLNUnits(backendOpts)
	key := ObjectKey(d.backend, cgu.Hash, [32]byte{}, baseCodegenCfg)
	if ref, hit := getCachedObjectRef(diskCache, key, needPCLN); hit {
		return ref, nil
	}
	return d.doObjFlight(diskCache, key, func() (ArtifactRef, error) {
		if ref, hit := getCachedObjectRef(diskCache, key, needPCLN); hit {
			return ref, nil
		}
		out, cerr := d.emitCGU(ctx, cgu, backendOpts)
		if cerr != nil {
			return ArtifactRef{}, fmt.Errorf("dag: compile synthesized entry main CGU: %w", cerr)
		}
		payload, perr := selectBackendArtifact(out, backendOpts)
		if perr != nil {
			return ArtifactRef{}, fmt.Errorf("dag: entry main artifact: %w", perr)
		}
		ref, serr := putCachedObjectRef(diskCache, key, payload, out.PCLN, needPCLN)
		if serr != nil {
			return ArtifactRef{}, fmt.Errorf("dag: cache entry main artifact: %w", serr)
		}
		return ref, nil
	})
}
