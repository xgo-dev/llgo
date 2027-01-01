package dag

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/xgo-dev/llgo/build"
	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/compiler"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/target"
)

const (
	libraryInitStateSym      = "llgo.rt.initState"
	libraryInitInProgressSym = "llgo.rt.initInProgress"
	libraryEnsureInitSym     = "llgo_rt_ensure_init"
	libraryCtorPriority      = 65535
)

// shouldRegisterGlobalCtor reports whether llgo_rt_ensure_init should be
// registered in @llvm.global_ctors (Mach-O __mod_init_func, ELF .init_array,
// Wasm __wasm_call_ctors, COFF .CRT$XCU). On Windows c-shared/plugin DLLs,
// .CRT$XCU executes inside DllMain under the OS loader lock, where spawning
// runtime threads or acquiring synchronization primitives can deadlock; those
// builds omit @llvm.global_ctors, so Windows DLL host consumers must invoke
// llgo_rt_ensure_init() explicitly before calling exported Go functions.
func shouldRegisterGlobalCtor(spec *target.Spec, mode build.BuildMode) bool {
	if spec != nil && spec.IsWindows() && (mode == build.ModeCShared || mode == build.ModePlugin) {
		return false
	}
	return true
}

// libraryInitInProgressTLSModel selects the TLS storage model for
// @llgo.rt.initInProgress. Desktop targets use TLSGeneralDynamic (safe in both
// executables and PIC shared libraries). Threaded WebAssembly (+atomics /
// wasi_threads) and multi-core/threaded bare-metal targets use TLSLocalExec so
// concurrent threads never share the reentrancy flag. TLSNone (a plain
// process-global i8) is used ONLY for single-threaded WebAssembly and
// single-core bare-metal targets without thread-local storage.
func libraryInitInProgressTLSModel(spec *target.Spec) lir.TLSModel {
	if spec == nil {
		return lir.TLSGeneralDynamic
	}
	if isWasmTargetSpec(spec) {
		if isThreadedWasmSpec(spec) {
			return lir.TLSLocalExec
		}
		return lir.TLSNone
	}
	if spec.IsBareMetal() {
		if isThreadedBareMetalSpec(spec) {
			return lir.TLSLocalExec
		}
		return lir.TLSNone
	}
	return lir.TLSGeneralDynamic
}

func isWasmTargetSpec(spec *target.Spec) bool {
	if spec.IsWasm() {
		return true
	}
	return strings.HasPrefix(strings.ToLower(spec.Triple), "wasm") ||
		strings.EqualFold(spec.GOARCH, "wasm") ||
		strings.EqualFold(spec.GOOS, "wasip1") ||
		strings.EqualFold(spec.GOOS, "js")
}

func isThreadedWasmSpec(spec *target.Spec) bool {
	if strings.Contains(strings.ToLower(spec.Triple), "threads") {
		return true
	}
	for _, feat := range strings.Split(spec.Features, ",") {
		if strings.EqualFold(strings.TrimSpace(feat), "+atomics") {
			return true
		}
	}
	for _, tag := range spec.BuildTags {
		switch strings.ToLower(strings.TrimSpace(tag)) {
		case "wasi_threads", "threads", "atomics":
			return true
		}
	}
	switch strings.ToLower(strings.TrimSpace(spec.Scheduler)) {
	case "pthread", "cores":
		return true
	}
	return false
}

func isThreadedBareMetalSpec(spec *target.Spec) bool {
	switch strings.ToLower(strings.TrimSpace(spec.Scheduler)) {
	case "cores", "pthread":
		return true
	}
	for _, tag := range spec.BuildTags {
		switch strings.ToLower(strings.TrimSpace(tag)) {
		case "multicore", "smp":
			return true
		}
	}
	return false
}

func librarySpinPauseTemplate(spec *target.Spec) string {
	if spec == nil {
		return ""
	}
	switch spec.GOARCH {
	case "arm64":
		return "yield"
	case "amd64", "386":
		return "pause"
	default:
		return ""
	}
}

func dedupeNonEmptySyms(syms []string) []string {
	if len(syms) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(syms))
	out := make([]string, 0, len(syms))
	for _, sym := range syms {
		if sym == "" || seen[sym] {
			continue
		}
		seen[sym] = true
		out = append(out, sym)
	}
	return out
}

// buildLibraryInitCGU synthesizes the host-owned library startup CGU
// (`llgo.entry.cinit`) for c-archive, c-shared, plugin, and CRTHostOwned
// builds. It NEVER emits C `main`. Instead it emits:
//   - An internal i32 atomic state global `@llgo.rt.initState` (0=uninit, 1=initializing, 2=ready),
//   - An internal thread-local i8 flag `@llgo.rt.initInProgress` (plain global on
//     Wasm/bare-metal) preventing deadlock if Go `init()` re-enters
//     `llgo_rt_ensure_init()` via a C callback on the initializing thread,
//   - An exported idempotent C-ABI function `llgo_rt_ensure_init()` with an
//     acquire-load fast path (`state == 2 -> ret`), reentrancy check, atomic CAS
//     `0 -> 1` (acq_rel/acquire) to claim one-time execution of all deduplicated
//     `initSyms`, a release store `state = 2` on completion, and an acquire-load
//     spin wait (with target CPU pause/yield hint) for concurrent callers while
//     `state == 1`,
//   - Optional `@llvm.global_ctors` registration via SectionAttr{Kind: 2}.
func buildLibraryInitCGU(spec *target.Spec, mode build.BuildMode, initSyms []string) (*lir.CGU, error) {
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

	cgu := lir.NewCGU("llgo.entry.cinit", addrSize)
	tyVoid := cgu.AddType(lir.PhysVoid, 0, 1)
	tyI1 := cgu.AddType(lir.PhysI1, 1, 1)
	tyI8 := cgu.AddType(lir.PhysI8, 1, 1)
	tyI32 := cgu.AddType(lir.PhysI32, 4, i32Align)
	tyPtr := cgu.AddType(lir.PhysPtr, addrSize, ptrAlign)

	cgu.Globals = append(cgu.Globals,
		lir.Global{
			Sym:     libraryInitStateSym,
			TypeID:  tyI32,
			Linkage: lir.LinkInternal,
			Align:   4,
		},
		lir.Global{
			Sym:      libraryInitInProgressSym,
			TypeID:   tyI8,
			Linkage:  lir.LinkInternal,
			TLSModel: libraryInitInProgressTLSModel(spec),
			Align:    1,
		},
	)

	uniqueInits := dedupeNonEmptySyms(initSyms)
	useSwiftSelf := compiler.TargetSupportsSwiftSelfTLS(spec) && len(uniqueInits) > 0
	var initParams []lir.ParamSpec
	if useSwiftSelf {
		tlsLayout := gc.TLSLayoutForTarget(addrSize, addrSize)
		initParams = []lir.ParamSpec{{
			TypeID:     tyPtr,
			Attr:       lir.ParamSwiftSelf | lir.ParamNonNull,
			DerefBytes: tlsLayout.Size,
		}}
		cgu.Globals = append(cgu.Globals, lir.Global{
			Sym:        "runtime.gTLS",
			TypeID:     tyI8,
			Linkage:    lir.LinkExternal,
			TLSModel:   lir.TLSInitialExec,
			ExternDecl: true,
		})
	}
	for _, sym := range uniqueInits {
		cgu.AddFunc(lir.FuncSpec{
			Sym:     sym,
			Sig:     lir.FuncSig{CallConv: lir.CCGo, Params: initParams},
			Linkage: lir.LinkExternal,
			Vis:     lir.VisDefault,
		})
	}

	var fnAttr lir.FuncAttr
	if spec != nil && spec.IsBareMetal() {
		fnAttr = lir.AttrNoUnwind
	}
	var sec lir.SectionAttr
	if shouldRegisterGlobalCtor(spec, mode) {
		sec = lir.SectionAttr{
			Kind:     2, // @llvm.global_ctors
			Priority: libraryCtorPriority,
		}
	}

	fn := cgu.AddFunc(lir.FuncSpec{
		Sym:     libraryEnsureInitSym,
		Sig:     lir.FuncSig{CallConv: lir.CCC},
		Linkage: lir.LinkExternal,
		Vis:     lir.VisDefault,
		Attr:    fnAttr,
		Section: sec,
	})

	bEntry := fn.NewBlock()        // b0: acquire-load fast path
	bRet := fn.NewBlock()          // b1: void return
	bCheckReentry := fn.NewBlock() // b2: check TLS initInProgress on current thread
	bTryClaim := fn.NewBlock()     // b3: atomic CAS 0 -> 1
	bDoInit := fn.NewBlock()       // b4: set TLS flag, run uniqueInits once, clear TLS flag, release-store 2
	bSpin := fn.NewBlock()         // b5: pause/yield + acquire-load spin wait until 2

	// b0: if atomic_load_acquire(&initState) == 2 { return }
	stateAddr := bEntry.AddValue(lir.OpSymAddr, tyPtr, 0, libraryInitStateSym)
	st0 := bEntry.AddValue(lir.OpAtomicLoad, tyI32, lir.AtomicAcquire, "", stateAddr.ID)
	c2 := bEntry.AddValue(lir.OpConstInt, tyI32, 2, "")
	doneFast := bEntry.AddValue(lir.OpICmp, tyI1, lir.ICmpEQ, "", st0.ID, c2.ID)
	bEntry.Set(lir.BlockIf, []lir.ValueID{doneFast.ID}, []lir.BlockID{bRet.BlockID(), bCheckReentry.BlockID()})

	// b1: ret void
	bRet.Set(lir.BlockRet, nil, nil)

	// b2: if tls_initInProgress != 0 { return } // owner re-entered during init()
	inProgAddr := bCheckReentry.AddValue(lir.OpSymAddr, tyPtr, 0, libraryInitInProgressSym)
	inProgVal := bCheckReentry.AddValue(lir.OpLoad, tyI8, 1, "", inProgAddr.ID)
	c0i8 := bCheckReentry.AddValue(lir.OpConstInt, tyI8, 0, "")
	isReentry := bCheckReentry.AddValue(lir.OpICmp, tyI1, lir.ICmpNE, "", inProgVal.ID, c0i8.ID)
	bCheckReentry.Set(lir.BlockIf, []lir.ValueID{isReentry.ID}, []lir.BlockID{bRet.BlockID(), bTryClaim.BlockID()})

	// b3: if cmpxchg(&initState, 0, 1, acq_rel, acquire) { goto bDoInit } else { goto bSpin }
	c0 := bTryClaim.AddValue(lir.OpConstInt, tyI32, 0, "")
	c1 := bTryClaim.AddValue(lir.OpConstInt, tyI32, 1, "")
	casOrder := lir.PackCmpXchgOrder(lir.OrderAcqRel, lir.OrderAcquire)
	won := bTryClaim.AddValue(lir.OpAtomicCmpXchg, tyI1, casOrder, "", stateAddr.ID, c0.ID, c1.ID)
	bTryClaim.Set(lir.BlockIf, []lir.ValueID{won.ID}, []lir.BlockID{bDoInit.BlockID(), bSpin.BlockID()})

	// b4: mark current thread as initializing, run uniqueInits once, clear flag, publish state = 2 (release).
	c1i8 := bDoInit.AddValue(lir.OpConstInt, tyI8, 1, "")
	bDoInit.AddValue(lir.OpStore, tyVoid, 1, "", inProgAddr.ID, c1i8.ID)
	var tlsVal *lir.Value
	if useSwiftSelf {
		tlsVal = bDoInit.AddValue(lir.OpSymAddr, tyPtr, 0, "runtime.gTLS")
	}
	for _, sym := range uniqueInits {
		if useSwiftSelf {
			bDoInit.AddValue(lir.OpCall, tyVoid, 0, sym, tlsVal.ID)
		} else {
			bDoInit.AddValue(lir.OpCall, tyVoid, 0, sym)
		}
	}
	bDoInit.AddValue(lir.OpStore, tyVoid, 1, "", inProgAddr.ID, c0i8.ID)
	bDoInit.AddValue(lir.OpAtomicStore, tyVoid, lir.AtomicRelease, "", stateAddr.ID, c2.ID)
	bDoInit.Set(lir.BlockPlain, nil, []lir.BlockID{bRet.BlockID()})

	// b5: emit target CPU spin-pause hint and spin until atomic_load_acquire(&initState) == 2.
	if pauseTmpl := librarySpinPauseTemplate(spec); pauseTmpl != "" {
		asmVal := bSpin.AddValue(lir.OpInlineAsm, tyVoid, 1, pauseTmpl+"\x00~{memory}")
		asmVal.AddFlags(lir.FlagSideEffect | lir.FlagNoUnwind)
	}
	st1 := bSpin.AddValue(lir.OpAtomicLoad, tyI32, lir.AtomicAcquire, "", stateAddr.ID)
	doneSpin := bSpin.AddValue(lir.OpICmp, tyI1, lir.ICmpEQ, "", st1.ID, c2.ID)
	bSpin.Set(lir.BlockIf, []lir.ValueID{doneSpin.ID}, []lir.BlockID{bRet.BlockID(), bSpin.BlockID()})

	if err := cgu.Verify(); err != nil {
		return nil, fmt.Errorf("dag: verify synthesized library init CGU: %w", err)
	}
	cgu.Hash = cgu.ComputeHash()
	return cgu, nil
}

func (d *Driver) getOrBuildLibraryInit(
	ctx context.Context,
	diskCache *DiskCache,
	spec *target.Spec,
	mode build.BuildMode,
	initSyms []string,
	baseCodegenCfg [32]byte,
	backendOpts backend.Options,
) (ArtifactRef, error) {
	cgu, err := buildLibraryInitCGU(spec, mode, initSyms)
	if err != nil {
		return ArtifactRef{}, err
	}
	if diskCache == nil {
		diskCache = d.diskCache
	}

	key := ObjectKey(d.backend, cgu.Hash, [32]byte{}, baseCodegenCfg)
	if ref, hit, gerr := diskCache.Get(key); gerr == nil && hit {
		return ref, nil
	}
	return d.doObjFlight(diskCache, key, func() (ArtifactRef, error) {
		if ref, hit, gerr := diskCache.Get(key); gerr == nil && hit {
			return ref, nil
		}
		out, cerr := d.emitCGU(ctx, cgu, backendOpts)
		if cerr != nil {
			return ArtifactRef{}, fmt.Errorf("dag: compile synthesized library init CGU: %w", cerr)
		}
		payload, perr := selectBackendArtifact(out, backendOpts)
		if perr != nil {
			return ArtifactRef{}, fmt.Errorf("dag: library init artifact: %w", perr)
		}
		ref, serr := diskCache.PutBytes(key, payload)
		if serr != nil {
			return ArtifactRef{}, fmt.Errorf("dag: cache library init artifact: %w", serr)
		}
		return ref, nil
	})
}

func collectInitSyms(prepared *preparedBuild, gcProf gc.Profile, synthRuntimeHasInit bool) []string {
	var initSyms []string
	if synthRuntimeHasInit {
		initSyms = append(initSyms, "runtime.init")
	}
	// Register all reachable packages' mutable pointer-bearing globals with the
	// precise GC before running any package initializer so an early GC cycle
	// during init() can never sweep live package globals.
	if gcProf.Caps().NeedsShadowRoots {
		for _, pkgPath := range prepared.reachableOrder {
			if l2 := prepared.l2ByPkg[pkgPath]; l2 != nil && l2.hasGCRoots {
				initSyms = append(initSyms, compiler.GCRootRegisterSym(pkgPath))
			}
		}
		if prepared.coroMode.NeedsSplitting() {
			var coroDescInits []string
			for _, pkgPath := range prepared.reachableOrder {
				if l2 := prepared.l2ByPkg[pkgPath]; l2 != nil && pkgHasCoroDescs(prepared, pkgPath, l2) {
					coroDescInits = append(coroDescInits, compiler.CoroDescRegisterSym(pkgPath))
				}
			}
			if needsSynthRuntimeCoroDescs(prepared, false, len(coroDescInits) > 0) {
				initSyms = append(initSyms, compiler.CoroDescRegisterSym("runtime"))
			}
			initSyms = append(initSyms, coroDescInits...)
		}
	}
	// Register compiled RTTI descriptors with runtime typelinks only when
	// IPA proves typelinks are queried (e.g. PointerTo/SliceOf/StructOf/
	// reflect.typelinks) or the type domain is open so non-typelinks binaries
	// dead-strip them completely.
	if prepared.facts != nil && (prepared.facts.ProgramCaps().NeedsTypeLinks || !prepared.facts.ClosedTypeDomain()) && slices.Contains(prepared.reachableOrder, "runtime") {
		for _, pkgPath := range prepared.reachableOrder {
			if l2 := prepared.l2ByPkg[pkgPath]; l2 != nil && l2.hasTypelinks {
				initSyms = append(initSyms, compiler.TypelinkRegisterSym(pkgPath))
			}
		}
	}
	// Always run runtime.init before all other package initializers so runtime
	// CPU detection, map algorithms, and static tables are ready first.
	initReachable := func(pkgPath string) bool {
		if prepared.facts == nil {
			return true
		}
		pf, ok := prepared.facts.PkgFacts(pkgPath)
		return !ok || pf.ReachableInit
	}
	emittedRuntimeInit := synthRuntimeHasInit
	if !emittedRuntimeInit {
		if l2 := prepared.l2ByPkg["runtime"]; l2 != nil && l2.hasPkgInit && initReachable("runtime") {
			initSyms = append(initSyms, "runtime.init")
			emittedRuntimeInit = true
		}
	}
	for _, pkgPath := range prepared.reachableOrder {
		if pkgPath == "runtime" && emittedRuntimeInit {
			continue
		}
		l2 := prepared.l2ByPkg[pkgPath]
		if l2 == nil || !l2.hasPkgInit {
			continue
		}
		if initReachable(pkgPath) {
			initSyms = append(initSyms, pkgPath+".init")
		}
	}
	return initSyms
}
