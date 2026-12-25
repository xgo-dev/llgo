package dag

import (
	"fmt"
	"slices"

	"github.com/xgo-dev/llgo/build"
	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/target"
)

const (
	libraryInitStateSym  = "llgo.rt.initState"
	libraryEnsureInitSym = "llgo_rt_ensure_init"
	libraryCtorPriority  = 65535
)

// shouldRegisterGlobalCtor reports whether llgo_rt_ensure_init should be
// registered in @llvm.global_ctors (Mach-O __mod_init_func, ELF .init_array,
// Wasm __wasm_call_ctors, COFF .CRT$XCU). On Windows c-shared/plugin DLLs,
// .CRT$XCU executes inside DllMain under the OS loader lock, where spawning
// runtime threads or acquiring synchronization primitives can deadlock; those
// builds omit @llvm.global_ctors and rely on explicit/lazy llgo_rt_ensure_init.
func shouldRegisterGlobalCtor(spec *target.Spec, mode build.BuildMode) bool {
	if spec != nil && spec.IsWindows() && (mode == build.ModeCShared || mode == build.ModePlugin) {
		return false
	}
	return true
}

// buildLibraryInitCGU synthesizes the host-owned library startup CGU
// (`llgo.entry.cinit`) for c-archive, c-shared, plugin, and CRTHostOwned
// builds. It NEVER emits C `main`. Instead it emits:
//   - An internal i32 atomic state global `@llgo.rt.initState` (0=uninit, 1=initializing, 2=ready),
//   - An exported idempotent C-ABI function `llgo_rt_ensure_init()` with an
//     acquire-load fast path (`state == 2 -> ret`), atomic CAS `0 -> 1`
//     (acq_rel/acquire) to claim one-time execution of all `initSyms`, a
//     release store `state = 2` on completion, and an acquire-load spin wait
//     for concurrent callers while `state == 1`,
//   - Optional `@llvm.global_ctors` registration via SectionAttr{Kind: 2}.
func buildLibraryInitCGU(spec *target.Spec, mode build.BuildMode, initSyms []string) (*lir.CGU, error) {
	addrSize := int64(8)
	if spec != nil && spec.PtrSize() > 0 {
		addrSize = spec.PtrSize()
	}

	cgu := lir.NewCGU("llgo.entry.cinit", addrSize)
	tyVoid := cgu.AddType(lir.PhysVoid, 0, 1)
	tyI1 := cgu.AddType(lir.PhysI1, 1, 1)
	tyI32 := cgu.AddType(lir.PhysI32, 4, 4)
	tyPtr := cgu.AddType(lir.PhysPtr, addrSize, addrSize)

	cgu.Globals = append(cgu.Globals, lir.Global{
		Sym:     libraryInitStateSym,
		TypeID:  tyI32,
		Linkage: lir.LinkInternal,
		Align:   4,
	})

	declared := make(map[string]bool, len(initSyms))
	for _, sym := range initSyms {
		if sym == "" || declared[sym] {
			continue
		}
		declared[sym] = true
		cgu.AddFunc(lir.FuncSpec{
			Sym:     sym,
			Sig:     lir.FuncSig{CallConv: lir.CCGo},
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

	bEntry := fn.NewBlock()    // b0: acquire-load fast path
	bRet := fn.NewBlock()      // b1: void return
	bTryClaim := fn.NewBlock() // b2: atomic CAS 0 -> 1
	bDoInit := fn.NewBlock()   // b3: run initSyms once, release-store 2
	bSpin := fn.NewBlock()     // b4: acquire-load spin wait until 2

	// b0: if atomic_load_acquire(&initState) == 2 { return }
	stateAddr := bEntry.AddValue(lir.OpSymAddr, tyPtr, 0, libraryInitStateSym)
	st0 := bEntry.AddValue(lir.OpAtomicLoad, tyI32, lir.AtomicAcquire, "", stateAddr.ID)
	c2 := bEntry.AddValue(lir.OpConstInt, tyI32, 2, "")
	doneFast := bEntry.AddValue(lir.OpICmp, tyI1, lir.ICmpEQ, "", st0.ID, c2.ID)
	bEntry.Set(lir.BlockIf, []lir.ValueID{doneFast.ID}, []lir.BlockID{bRet.BlockID(), bTryClaim.BlockID()})

	// b1: ret void
	bRet.Set(lir.BlockRet, nil, nil)

	// b2: if cmpxchg(&initState, 0, 1, acq_rel, acquire) { goto bDoInit } else { goto bSpin }
	c0 := bTryClaim.AddValue(lir.OpConstInt, tyI32, 0, "")
	c1 := bTryClaim.AddValue(lir.OpConstInt, tyI32, 1, "")
	casOrder := lir.PackCmpXchgOrder(lir.OrderAcqRel, lir.OrderAcquire)
	won := bTryClaim.AddValue(lir.OpAtomicCmpXchg, tyI1, casOrder, "", stateAddr.ID, c0.ID, c1.ID)
	bTryClaim.Set(lir.BlockIf, []lir.ValueID{won.ID}, []lir.BlockID{bDoInit.BlockID(), bSpin.BlockID()})

	// b3: execute all initSyms in deterministic order, then publish state = 2 (release).
	for _, sym := range initSyms {
		if sym != "" {
			bDoInit.AddValue(lir.OpCall, tyVoid, 0, sym)
		}
	}
	bDoInit.AddValue(lir.OpAtomicStore, tyVoid, lir.AtomicRelease, "", stateAddr.ID, c2.ID)
	bDoInit.Set(lir.BlockPlain, nil, []lir.BlockID{bRet.BlockID()})

	// b4: spin until atomic_load_acquire(&initState) == 2.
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
	return d.objFlight.Do(key, func() (ArtifactRef, error) {
		if ref, hit, gerr := diskCache.Get(key); gerr == nil && hit {
			return ref, nil
		}
		out, cerr := d.backend.CompileCGU(cgu, backendOpts)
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
				initSyms = append(initSyms, lower.GCRootRegisterSym(pkgPath))
			}
		}
	}
	// Register compiled RTTI descriptors with runtime typelinks only when
	// IPA proves typelinks are queried (e.g. PointerTo/SliceOf/StructOf/
	// reflect.typelinks) or the type domain is open so non-typelinks binaries
	// dead-strip them completely.
	if prepared.facts != nil && (prepared.facts.ProgramCaps().NeedsTypeLinks || !prepared.facts.ClosedTypeDomain()) && slices.Contains(prepared.reachableOrder, "runtime") {
		for _, pkgPath := range prepared.reachableOrder {
			if l2 := prepared.l2ByPkg[pkgPath]; l2 != nil && l2.hasTypelinks {
				initSyms = append(initSyms, lower.TypelinkRegisterSym(pkgPath))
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
