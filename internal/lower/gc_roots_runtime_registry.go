package lower

import (
	"fmt"
	"maps"
	"sort"
	"strings"

	"github.com/xgo-dev/llgo/internal/goir"
)

// RuntimeGCRootClass classifies how a mutable pointer-bearing global compiled
// in package runtime is handled for GC root scanning.
type RuntimeGCRootClass uint8

const (
	// RuntimeGCRootUnclassified indicates a runtime global missing from
	// runtimeGCRootRegistry (fail-closed compile error in emitGlobalGCRoots).
	RuntimeGCRootUnclassified RuntimeGCRootClass = iota
	// RuntimeGCRootCompiler tracks the global in compiler-emitted runtime.$gcRoots.
	// Safety invariant: writers MUST be quiescent during STW root scanning (zero
	// atomic writes and zero writes from idle/detached Ms, sysmon, or signal
	// handlers).
	RuntimeGCRootCompiler
	// RuntimeGCRootExplicitScanner excludes the global from runtime.$gcRoots
	// because ScannerSym (reachable from runtime.gcScanAllRoots) explicitly
	// scans it.
	RuntimeGCRootExplicitScanner
	// RuntimeGCRootUnmanaged excludes the global from runtime.$gcRoots because
	// it holds only unmanaged / OS-mmap / static-rodata / code-pointer / weak /
	// non-owning addresses, never requiring strong compiler global-root scans.
	RuntimeGCRootUnmanaged
)

func (c RuntimeGCRootClass) String() string {
	switch c {
	case RuntimeGCRootCompiler:
		return "Compiler"
	case RuntimeGCRootExplicitScanner:
		return "ExplicitScanner"
	case RuntimeGCRootUnmanaged:
		return "Unmanaged"
	default:
		return "Unclassified"
	}
}

// RuntimeGCRootEntry describes the audited GC-root classification for one
// mutable pointer-bearing global compiled in package runtime.
type RuntimeGCRootEntry struct {
	Class      RuntimeGCRootClass
	ScannerSym string // Required iff Class == RuntimeGCRootExplicitScanner
	AliasOf    string // Optional: static backing storage registered into another ExplicitScanner global
	Reason     string // Required non-empty rationale
}

// RuntimeGCRootRegistry returns a fresh copy of the exhaustive runtime global
// GC-root classification table for compile-time and test audits.
func RuntimeGCRootRegistry() map[string]RuntimeGCRootEntry {
	return maps.Clone(runtimeGCRootRegistry)
}

// ValidateRuntimeGCRootRegistry checks internal invariants of
// runtimeGCRootRegistry (valid classes, non-empty reasons, scanner/alias rules).
func ValidateRuntimeGCRootRegistry() error {
	syms := make([]string, 0, len(runtimeGCRootRegistry))
	for sym := range runtimeGCRootRegistry {
		syms = append(syms, sym)
	}
	sort.Strings(syms)
	for _, sym := range syms {
		e := runtimeGCRootRegistry[sym]
		if strings.TrimSpace(e.Reason) == "" {
			return fmt.Errorf("lower: runtimeGCRootRegistry[%q] missing Reason", sym)
		}
		switch e.Class {
		case RuntimeGCRootCompiler, RuntimeGCRootUnmanaged:
			if e.ScannerSym != "" {
				return fmt.Errorf("lower: runtimeGCRootRegistry[%q] (%s) must not set ScannerSym %q", sym, e.Class, e.ScannerSym)
			}
			if e.AliasOf != "" {
				return fmt.Errorf("lower: runtimeGCRootRegistry[%q] (%s) must not set AliasOf %q", sym, e.Class, e.AliasOf)
			}
		case RuntimeGCRootExplicitScanner:
			if e.ScannerSym == "" {
				return fmt.Errorf("lower: runtimeGCRootRegistry[%q] (ExplicitScanner) missing ScannerSym", sym)
			}
			if e.AliasOf != "" {
				target, ok := runtimeGCRootRegistry[e.AliasOf]
				if !ok {
					return fmt.Errorf("lower: runtimeGCRootRegistry[%q] AliasOf unknown symbol %q", sym, e.AliasOf)
				}
				if target.Class != RuntimeGCRootExplicitScanner || target.AliasOf != "" {
					return fmt.Errorf("lower: runtimeGCRootRegistry[%q] AliasOf %q must be a direct ExplicitScanner entry", sym, e.AliasOf)
				}
			}
		default:
			return fmt.Errorf("lower: runtimeGCRootRegistry[%q] has invalid class %d", sym, e.Class)
		}
	}
	return nil
}

func isMutablePointerGlobal(pkg *goir.Package, g goir.Global) bool {
	if g.External || g.Const || g.IsTLS() || g.IsGLS() || g.Sym == "" {
		return false
	}
	if uint64(g.TypeID) >= uint64(pkg.NumTypes()) {
		return false
	}
	t := pkg.Type(g.TypeID)
	return t.IsComplete() && t.Size() > 0 && t.HasPointers()
}

func isCompilerSynthesizedRuntimeGlobal(g goir.Global) bool {
	if g.Internal && (strings.HasPrefix(g.Sym, "runtime.$") || strings.HasPrefix(g.Sym, "runtime.init$")) {
		return true
	}
	return strings.HasPrefix(g.Sym, "rtti.")
}

func classifyRuntimeGCRootEntry(sym string, entry RuntimeGCRootEntry) (bool, error) {
	switch entry.Class {
	case RuntimeGCRootCompiler:
		return true, nil
	case RuntimeGCRootExplicitScanner, RuntimeGCRootUnmanaged:
		return false, nil
	default:
		return false, fmt.Errorf("lower: invalid GC-root class %s (%d) for runtime global %q in runtimeGCRootRegistry", entry.Class, entry.Class, sym)
	}
}

// classifyGCTrackedGlobal determines whether g belongs in <pkg>.$gcRoots.
// For package runtime, every non-synthesized mutable pointer-bearing global
// must be explicitly classified in runtimeGCRootRegistry; an unclassified
// runtime global returns a non-nil error so emitGlobalGCRoots fails closed.
func classifyGCTrackedGlobal(pkg *goir.Package, g goir.Global) (tracked bool, err error) {
	if !isMutablePointerGlobal(pkg, g) {
		return false, nil
	}
	if pkg.PkgPath() != "runtime" {
		return true, nil
	}
	if isCompilerSynthesizedRuntimeGlobal(g) {
		if strings.HasPrefix(g.Sym, "rtti.") {
			return false, nil
		}
		return true, nil
	}
	entry, ok := runtimeGCRootRegistry[g.Sym]
	if !ok {
		return false, fmt.Errorf("lower: unclassified mutable pointer-bearing runtime global %q; classify in runtimeGCRootRegistry", g.Sym)
	}
	return classifyRuntimeGCRootEntry(g.Sym, entry)
}

func rtCompiler(reason string) RuntimeGCRootEntry {
	return RuntimeGCRootEntry{Class: RuntimeGCRootCompiler, Reason: reason}
}

func rtScanner(scannerSym, reason string) RuntimeGCRootEntry {
	return RuntimeGCRootEntry{Class: RuntimeGCRootExplicitScanner, ScannerSym: scannerSym, Reason: reason}
}

func rtScannerAlias(scannerSym, aliasOf, reason string) RuntimeGCRootEntry {
	return RuntimeGCRootEntry{Class: RuntimeGCRootExplicitScanner, ScannerSym: scannerSym, AliasOf: aliasOf, Reason: reason}
}

func rtUnmanaged(reason string) RuntimeGCRootEntry {
	return RuntimeGCRootEntry{Class: RuntimeGCRootUnmanaged, Reason: reason}
}

// runtimeGCRootRegistry is the single-source-of-truth 3-way classification for
// every mutable pointer-bearing global compiled in package runtime across all
// targets. Unclassified runtime globals fail closed in emitGlobalGCRoots.
var runtimeGCRootRegistry = map[string]RuntimeGCRootEntry{
	// =========================================================================
	// 1. RuntimeGCRootCompiler: tracked in runtime.$gcRoots.
	//    Invariant: strictly quiescent during STW (zero atomic writes, zero
	//    idle/detached-M, sysmon, or signal-handler writes, zero unmanaged types).
	// =========================================================================
	"internal/runtime/maps.errNilAssign": rtCompiler("Go error interface initialized once at startup in mCStateGo"),
	"os.executablePath":                  rtCompiler("Go string initialized once in runtime.init before user code"),
	"runtime.divideError":                rtCompiler("Go error interface initialized once at startup"),
	"runtime.ehFallbackEx":               rtCompiler("Wasm/non-DWARF OOM fallback exception holding panicVal in mCStateGo"),
	"runtime.godebugDefault":             rtCompiler("Go string initialized once in mCStateGo"),
	"runtime.godebugEnvVal":              rtCompiler("Go string updated only from mCStateGo env/godebug hooks"),
	"runtime.godebugNewIncNonDefault":    rtCompiler("Go func callback set once during godebug init in mCStateGo"),
	"runtime.godebugUpdateFn":            rtCompiler("Go func callback set once during godebug init in mCStateGo"),
	"runtime.jsArgs":                     rtCompiler("js/wasm os.Args slice initialized once on single-M startup"),
	"runtime.jsEnvs":                     rtCompiler("js/wasm os.Environ slice initialized once on single-M startup"),
	"runtime.jsEventHandler":             rtCompiler("js/wasm syscall/js event callback set on single-M startup"),
	"runtime.overflowError":              rtCompiler("Go error interface initialized once at startup"),
	"runtime.rtArgs":                     rtCompiler("os.Args slice populated once during startup before worker Ms start"),
	"runtime.rtEnvs":                     rtCompiler("os.Environ slice populated once during startup before worker Ms start"),
	"runtime.rtErrCloseClosedChan":       rtCompiler("static channel panic interface value initialized once at startup"),
	"runtime.rtErrCloseNilChan":          rtCompiler("static channel panic interface value initialized once at startup"),
	"runtime.rtErrMakeChanSize":          rtCompiler("static channel panic interface value initialized once at startup"),
	"runtime.rtErrSendOnClosedChan":      rtCompiler("static channel panic interface value initialized once at startup"),
	"runtime.rtGodebugMetrics":           rtCompiler("Go slice mutated under rtGodebugMetricsLock strictly in mCStateGo"),
	"runtime.rtMetricZeroBuckets":        rtCompiler("Go float64 slice initialized once at startup"),
	"runtime.rtProfDrainTags":            rtCompiler("CPU profile drain scratch tags written only by rtPprofReadProfile under rtProfLock in mCStateGo"),
	"runtime.rtReflectLayoutMap":         rtCompiler("Go map mutated under rtReflectLayoutLock strictly in mCStateGo"),
	"runtime.rtSigIdleHead":              rtCompiler("Go-heap signal idle waiter list mutated under rtSigIdleLock strictly in mCStateGo"),
	"runtime.rtSynctestCondHead":         rtCompiler("Go-heap synctest cond waiter list mutated under rtSynctestCondLock strictly in mCStateGo"),
	"runtime.rtSynctestGHead":            rtCompiler("Go-heap synctest goroutine list mutated under rtSynctestGLock strictly in mCStateGo"),
	"runtime.rtSynctestSemaHead":         rtCompiler("Go-heap synctest sema waiter list mutated under rtSynctestSemaLock strictly in mCStateGo"),
	"runtime.rtTraceQueue":               rtCompiler("Go-heap trace chunk ring mutated under rtTraceLock strictly in mCStateGo"),
	"runtime.rtTraceWaitHead":            rtCompiler("Go-heap trace flush waiter list mutated under rtTraceLock strictly in mCStateGo"),
	"runtime.wasiArgs":                   rtCompiler("wasip1/wasm os.Args slice initialized once on single-M startup"),
	"runtime.wasiEnvs":                   rtCompiler("wasip1/wasm os.Environ slice initialized once on single-M startup"),

	// =========================================================================
	// 2. RuntimeGCRootExplicitScanner: excluded from runtime.$gcRoots; scanned
	//    explicitly by ScannerSym reachable from runtime.gcScanAllRoots.
	// =========================================================================
	"runtime.ehFallbackPanic":           rtScanner("runtime.ehScanRoots", "non-DWARF fallback active panic scanned via ehGetPanic in ehScanRoots"),
	"runtime.ehFreeEx":                  rtScanner("runtime.ehScanRoots", "non-DWARF exception free list explicitly shaded by ehScanRoots"),
	"runtime.ehInFlight":                rtScanner("runtime.ehScanRoots", "non-DWARF in-flight exception chain scanned by ehScanRoots"),
	"runtime.ehUnwindPtr":               rtScanner("runtime.ehScanRoots", "non-DWARF active unwind exception scanned by ehScanRoots"),
	"runtime.gInFlightPanic":            rtScanner("runtime.ehScanRoots", "native DWARF/Win64 in-flight exception chain scanned by ehScanRoots"),
	"runtime.gMainM":                    rtScannerAlias("runtime.gcScanAllRoots", "runtime.rtAllM", "static main mState linked into rtAllM and scanned via gcScanOneM"),
	"runtime.gcDStackMain":              rtScanner("runtime.gcScanDStackMain", "main goroutine dstack chunk chain scanned by gcScanDStackMain"),
	"runtime.gcExtMainCBStack":          rtScannerAlias("runtime.gcScanExtThreadRootsImpl", "runtime.rtAllM", "main M callback stack linked via gMainM.cbStack in rtAllM and scanned by gcScanExtThreadRootsImpl"),
	"runtime.gcFinBoot":                 rtScannerAlias("runtime.gcScanFinRootsImpl", "runtime.gcFinPtr", "static finalizer table backing gcFinPtr scanned by gcScanFinRootsImpl"),
	"runtime.gcFinPendBoot":             rtScannerAlias("runtime.gcScanFinRootsImpl", "runtime.gcFinPendPtr", "static pending-finalizer queue backing gcFinPendPtr scanned by gcScanFinRootsImpl"),
	"runtime.gcFinPendPtr":              rtScanner("runtime.gcScanFinRootsImpl", "pending finalizer/cleanup queue explicitly scanned by gcScanFinRootsImpl"),
	"runtime.gcFinPtr":                  rtScanner("runtime.gcScanFinRootsImpl", "registered finalizer/cleanup closures explicitly scanned by gcScanFinRootsImpl"),
	"runtime.gcPinLiveBoot":             rtScannerAlias("runtime.gcScanPinnedRootsImpl", "runtime.gcPinLivePtr", "static dense pinner live array backing gcPinLivePtr scanned by gcScanPinnedRootsImpl"),
	"runtime.gcPinLivePtr":              rtScanner("runtime.gcScanPinnedRootsImpl", "dense pinned-object pointer array explicitly scanned by gcScanPinnedRootsImpl"),
	"runtime.gcPoolCleanup":             rtScanner("runtime.gcScanAllRoots", "sync.Pool cleanup closure explicitly shaded by gcScanAllRoots"),
	"runtime.gcRootTables":              rtScanner("runtime.gcScanAllRoots", "compiler-registered package global root table list walked by gcScanAllRoots"),
	"runtime.gcRootsBoot":               rtScannerAlias("runtime.gcScanAllRoots", "runtime.gcRootsPtr", "static dynamic-root registry backing gcRootsPtr walked by gcScanAllRoots"),
	"runtime.gcRootsPtr":                rtScanner("runtime.gcScanAllRoots", "dynamic global root registry walked by gcScanAllRoots"),
	"runtime.itabCache":                 rtScanner("runtime.gcScanAllRoots", "atomically published itab cache explicitly scanned via rtAtomicLoadPtr in gcScanAllRoots"),
	"runtime.itabOverflowHead":          rtScanner("runtime.gcScanAllRoots", "atomically published itab cache overflow list explicitly shaded via rtAtomicLoadPtr in gcScanAllRoots"),
	"runtime.jsEventG":                  rtScanner("runtime.gcScanJSEventGRootsImpl", "js/wasm event-loop runtime.g explicitly scanned via gcScanOneG in gcScanJSEventGRootsImpl"),
	"runtime.reflectOffPtrs":            rtScanner("runtime.gcScanDynIfaceRootsImpl", "atomically published dynamic reflect-offset table scanned by gcScanDynIfaceRootsImpl"),
	"runtime.rtAllGBoot":                rtScannerAlias("runtime.gcScanSchedRoots", "runtime.rtAllGPtr", "static goroutine table backing rtAllGPtr walked by gcScanSchedRoots"),
	"runtime.rtAllGPtr":                 rtScanner("runtime.gcScanSchedRoots", "all-goroutines table explicitly walked via rtAllGAt -> gcScanOneG in gcScanSchedRoots"),
	"runtime.rtAllM":                    rtScanner("runtime.gcScanAllRoots", "lock-free M list head explicitly walked via rtAtomicLoadPtr -> gcScanOneM in gcScanAllRoots"),
	"runtime.rtAllP":                    rtScanner("runtime.gcScanAllRoots", "per-P unmanaged state array whose timer heap buffers are explicitly shaded by gcScanAllRoots"),
	"runtime.rtDynItabSnapPtr":          rtScanner("runtime.gcScanDynIfaceRootsImpl", "atomically published dynamic itab snapshot scanned by gcScanDynIfaceRootsImpl"),
	"runtime.rtDynMethodPtrs":           rtScanner("runtime.gcScanDynIfaceRootsImpl", "atomically published dynamic method closure table scanned by gcScanDynIfaceRootsImpl"),
	"runtime.rtDynMethodSetPtr":         rtScanner("runtime.gcScanDynIfaceRootsImpl", "atomically published dynamic method-set snapshot scanned by gcScanDynIfaceRootsImpl"),
	"runtime.rtNotifyTable":             rtScanner("runtime.gcScanAllRoots", "sync.Cond notify waiter buckets explicitly shaded by gcScanAllRoots"),
	"runtime.rtPCCache":                 rtScanner("runtime.pclnScanRoots", "PC symbol cache explicitly scanned by pclnScanRoots"),
	"runtime.rtPCLNTablePtr":            rtScanner("runtime.pclnScanSymRoots", "atomically published pclntab table explicitly scanned via rtAtomicLoadPtr in pclnScanSymRoots"),
	"runtime.rtPollAll":                 rtScanner("runtime.gcScanAllRoots", "netpoll descriptor list explicitly shaded by gcScanAllRoots"),
	"runtime.rtPollFree":                rtScanner("runtime.gcScanAllRoots", "netpoll free descriptor list explicitly shaded by gcScanAllRoots"),
	"runtime.rtProfTagsBuf":             rtScanner("runtime.gcScanProfRootsImpl", "SIGPROF/sampler-written label tag buffer explicitly scanned via rtAtomicLoadPtr in gcScanProfRootsImpl"),
	"runtime.rtReflectSigCache":         rtScanner("runtime.gcScanReflectSigCacheImpl", "atomically published reflectcall signature cache explicitly scanned by gcScanReflectSigCacheImpl"),
	"runtime.rtSched":                   rtScanner("runtime.gcScanSchedRoots", "global scheduler state whose mainG is explicitly scanned by gcScanSchedRoots"),
	"runtime.rtSelectActiveOSHead":      rtScanner("runtime.gcScanSelectRoots", "active OS-backed oversized select spill list explicitly scanned by gcScanSelectRoots"),
	"runtime.rtSelectExtraManaged":      rtScanner("runtime.gcScanSelectRoots", "fixed-heap reusable select spill pool explicitly shaded by gcScanSelectRoots"),
	"runtime.rtSelectManagedScratch":    rtScanner("runtime.gcScanSelectRoots", "fixed-heap reusable select scratch buffer explicitly shaded by gcScanSelectRoots"),
	"runtime.rtSemaTable":               rtScanner("runtime.gcScanAllRoots", "striped semaphore table with embedded rtMutex explicitly walked by gcScanAllRoots"),
	"runtime.rtSudogPool":               rtScanner("runtime.gcScanAllRoots", "global sudog pool explicitly shaded by gcScanAllRoots"),
	"runtime.rtTypelinkOffPtr":          rtScanner("runtime.gcScanTypelinkRootsImpl", "atomically published typelink offset cache scanned via rtAtomicLoadPtr in gcScanTypelinkRootsImpl"),
	"runtime.rtTypelinkSortedPtr":       rtScanner("runtime.gcScanTypelinkRootsImpl", "atomically published sorted typelink cache scanned via rtAtomicLoadPtr in gcScanTypelinkRootsImpl"),
	"runtime.rtVirtFuncs":               rtScanner("runtime.pclnScanRoots", "virtual inline-frame Func pool explicitly scanned by pclnScanRoots"),
	"runtime.rtVirtPool":                rtScanner("runtime.pclnScanRoots", "virtual inline-frame descriptor pool explicitly scanned by pclnScanRoots"),
	"runtime.rtWasmDynIfaceWrapSnapPtr": rtScanner("runtime.gcScanWasmDynIfaceWraps", "atomically published Wasm dynamic-iface wrapper snapshot scanned by gcScanWasmDynIfaceWraps"),
	"runtime.rtWasmLayoutPtr":           rtScanner("runtime.gcScanWasmDynIfaceWraps", "atomically published Wasm reflect func-layout cache scanned by gcScanWasmDynIfaceWraps"),

	// =========================================================================
	// 3. RuntimeGCRootUnmanaged: excluded from runtime.$gcRoots; holds only
	//    unmanaged / OS-mmap / static-rodata / code-pointer / weak / non-owning
	//    addresses.
	// =========================================================================
	// --- Unmanaged cframe slab allocator metadata ---
	"runtime.cframeCurSlab":   rtUnmanaged("unmanaged OS-page cframe slab allocator cursor"),
	"runtime.cframeFree":      rtUnmanaged("unmanaged OS-page cframe size-class free lists"),
	"runtime.cframeLargeHead": rtUnmanaged("unmanaged OS-page oversized cframe tracking list"),
	"runtime.cframeMaxAddr":   rtUnmanaged("unmanaged cframe address range high-water bound"),
	"runtime.cframeMinAddr":   rtUnmanaged("unmanaged cframe address range low-water bound"),
	"runtime.cframeSlabCache": rtUnmanaged("unmanaged cframe slab lookup hash cache"),
	"runtime.cframeSlabs":     rtUnmanaged("unmanaged OS-page cframe slab list"),

	// --- Unmanaged GC heap, mark-stack, WB, weak, pinner-hash, mprof, dstack-pool metadata ---
	"runtime.gcCollectorM":        rtUnmanaged("unmanaged *mState pointer identifying the active STW collector M"),
	"runtime.gcCoroDescsBoot":     rtUnmanaged("unmanaged static coroutine frame bitmap descriptor table (code PCs + rodata bitmaps)"),
	"runtime.gcCoroDescsPtr":      rtUnmanaged("unmanaged pointer to static/osAllocPages coroutine frame descriptor table"),
	"runtime.gcDStackPool":        rtUnmanaged("unmanaged OS-page pool of idle dstackChunk slabs"),
	"runtime.gcDeadSpans":         rtUnmanaged("unmanaged GC span metadata list awaiting OS unmap"),
	"runtime.gcExtMFreeHead":      rtUnmanaged("unmanaged OS-page free list of detached external-thread gcExtThreadNode records"),
	"runtime.gcFinG":              rtUnmanaged("borrowed *g alias for finalizer goroutine already owned and scanned via rtAllG in gcScanSchedRoots"),
	"runtime.gcFinGPtr":           rtUnmanaged("atomic borrowed *g alias for finalizer goroutine already owned and scanned via rtAllG in gcScanSchedRoots"),
	"runtime.gcFinIDIdx":          rtUnmanaged("unmanaged osAllocPages hash index mapping cleanup IDs to finalizer table slots"),
	"runtime.gcFinObjIdx":         rtUnmanaged("unmanaged osAllocPages hash index mapping object addresses to finalizer table slots"),
	"runtime.gcFreeSpanHdrs":      rtUnmanaged("unmanaged GC span header free list"),
	"runtime.gcIdleLarge":         rtUnmanaged("unmanaged GC large-span idle page cache"),
	"runtime.gcIdleSmall16K":      rtUnmanaged("unmanaged GC 16KiB idle span cache"),
	"runtime.gcIdleSmall64K":      rtUnmanaged("unmanaged GC 64KiB idle span cache"),
	"runtime.gcLargeSpans":        rtUnmanaged("unmanaged GC large-span metadata list"),
	"runtime.gcMProfBucketPtr":    rtUnmanaged("unmanaged static/osAllocPages memory-profile bucket table"),
	"runtime.gcMProfObjPtr":       rtUnmanaged("unmanaged static/osAllocPages weak object-base profiling table (must not strong-root)"),
	"runtime.gcMarkBoot":          rtUnmanaged("unmanaged bootstrap GC mark-stack chunk storing (*gcSpan, slot) pairs"),
	"runtime.gcMarkCur":           rtUnmanaged("unmanaged cursor into GC mark-stack chunks"),
	"runtime.gcMarkNewSpans":      rtUnmanaged("unmanaged atomic list of GC spans allocated during concurrent mark"),
	"runtime.gcPageCache":         rtUnmanaged("unmanaged GC page-to-span lookup cache"),
	"runtime.gcPartialSpans":      rtUnmanaged("unmanaged GC partial small-span lists"),
	"runtime.gcPinBoot":           rtUnmanaged("unmanaged static pinner hash table (live pinned objects are rooted by gcPinLivePtr)"),
	"runtime.gcPinPtr":            rtUnmanaged("unmanaged pointer to static/osAllocPages pinner hash table"),
	"runtime.gcSmallSpans":        rtUnmanaged("unmanaged GC small-span metadata list"),
	"runtime.gcSpanBoot":          rtUnmanaged("unmanaged static bootstrap gcSpan header array"),
	"runtime.gcSpanIdxBoot":       rtUnmanaged("unmanaged static GC span sorted-index bootstrap array"),
	"runtime.gcSpanIdxPtr":        rtUnmanaged("unmanaged pointer to static/osAllocPages GC span sorted index"),
	"runtime.gcStackObjBoot":      rtUnmanaged("unmanaged static bootstrap stack-object range table used during GC mark"),
	"runtime.gcStackObjPtr":       rtUnmanaged("unmanaged pointer to static/osAllocPages stack-object range table"),
	"runtime.gcStackObjWorkPtr":   rtUnmanaged("unmanaged pointer to osAllocPages stack-object mark worklist"),
	"runtime.gcSynctestAssocBoot": rtUnmanaged("unmanaged static weak-keyed synctest association table (swept by gcSynctestSweepImpl)"),
	"runtime.gcSynctestAssocPtr":  rtUnmanaged("unmanaged pointer to static/osAllocPages weak-keyed synctest association table"),
	"runtime.gcSynctestChanBoot":  rtUnmanaged("unmanaged static weak-keyed synctest channel table (swept by gcSynctestSweepImpl)"),
	"runtime.gcSynctestChanPtr":   rtUnmanaged("unmanaged pointer to static/osAllocPages weak-keyed synctest channel table"),
	"runtime.gcSynctestTimerBoot": rtUnmanaged("unmanaged static weak-keyed synctest timer table (swept by gcSynctestSweepImpl)"),
	"runtime.gcSynctestTimerPtr":  rtUnmanaged("unmanaged pointer to static/osAllocPages weak-keyed synctest timer table"),
	"runtime.gcWBSlabs":           rtUnmanaged("unmanaged osAllocPages write-barrier buffer slabs"),
	"runtime.gcWeakBoot":          rtUnmanaged("unmanaged static weak-pointer registry (must not strong-root; swept by weakSweepClearImpl)"),
	"runtime.gcWeakPtr":           rtUnmanaged("unmanaged pointer to static/osAllocPages weak-pointer registry"),
	"runtime.gcWorkSlabs":         rtUnmanaged("unmanaged osAllocPages concurrent-mark workbuf slabs"),

	// --- Optional demand-loaded static *funcval hook slots (all immutable static funcvals) ---
	"runtime.gcHookChainCommitMultiM":    rtUnmanaged("optional runtime hook storing immutable static *funcval"),
	"runtime.gcHookCollectMultiM":        rtUnmanaged("optional runtime hook storing immutable static *funcval"),
	"runtime.gcHookCollectOSStackObjs":   rtUnmanaged("optional runtime hook storing immutable static *funcval"),
	"runtime.gcHookDriveConcCycle":       rtUnmanaged("optional runtime hook storing immutable static *funcval"),
	"runtime.gcHookEnableMultiM":         rtUnmanaged("optional runtime hook storing immutable static *funcval"),
	"runtime.gcHookLockedMParkWaitFlag":  rtUnmanaged("optional runtime hook storing immutable static *funcval"),
	"runtime.gcHookMutatorAssist":        rtUnmanaged("optional runtime hook storing immutable static *funcval"),
	"runtime.gcHookNetpollBreak":         rtUnmanaged("optional runtime hook storing immutable static *funcval"),
	"runtime.gcHookNetpollPollDispatch":  rtUnmanaged("optional runtime hook storing immutable static *funcval"),
	"runtime.gcHookNetpollPollNonBlock":  rtUnmanaged("optional runtime hook storing immutable static *funcval"),
	"runtime.gcHookNextTimerDeadline":    rtUnmanaged("optional runtime hook storing immutable static *funcval"),
	"runtime.gcHookProcessFinalizers":    rtUnmanaged("optional runtime hook storing immutable static *funcval"),
	"runtime.gcHookProfDrain":            rtUnmanaged("optional runtime hook storing immutable static *funcval"),
	"runtime.gcHookScanDynIfaceRoots":    rtUnmanaged("optional runtime hook storing immutable static *funcval"),
	"runtime.gcHookScanExtThreadRoots":   rtUnmanaged("optional runtime hook storing immutable static *funcval"),
	"runtime.gcHookScanFinRoots":         rtUnmanaged("optional runtime hook storing immutable static *funcval"),
	"runtime.gcHookScanOSRoots":          rtUnmanaged("optional runtime hook storing immutable static *funcval"),
	"runtime.gcHookScanPinnedRoots":      rtUnmanaged("optional runtime hook storing immutable static *funcval"),
	"runtime.gcHookScanProfRoots":        rtUnmanaged("optional runtime hook storing immutable static *funcval"),
	"runtime.gcHookScanReflectRoots":     rtUnmanaged("optional runtime hook storing immutable static *funcval"),
	"runtime.gcHookScanTypelinkRoots":    rtUnmanaged("optional runtime hook storing immutable static *funcval"),
	"runtime.gcHookScheduleFinalizers":   rtUnmanaged("optional runtime hook storing immutable static *funcval"),
	"runtime.gcHookSyncProcPinSlow":      rtUnmanaged("optional runtime hook storing immutable static *funcval"),
	"runtime.gcHookSynctestChanBlock":    rtUnmanaged("optional synctest hook storing immutable static *funcval"),
	"runtime.gcHookSynctestCheckChan":    rtUnmanaged("optional synctest hook storing immutable static *funcval"),
	"runtime.gcHookSynctestIsInBubble":   rtUnmanaged("optional synctest hook storing immutable static *funcval"),
	"runtime.gcHookSynctestNewTimer":     rtUnmanaged("optional synctest hook storing immutable static *funcval"),
	"runtime.gcHookSynctestNotifyAll":    rtUnmanaged("optional synctest hook storing immutable static *funcval"),
	"runtime.gcHookSynctestNotifyOne":    rtUnmanaged("optional synctest hook storing immutable static *funcval"),
	"runtime.gcHookSynctestNotifyWait":   rtUnmanaged("optional synctest hook storing immutable static *funcval"),
	"runtime.gcHookSynctestOnExitG":      rtUnmanaged("optional synctest hook storing immutable static *funcval"),
	"runtime.gcHookSynctestOnMakeChan":   rtUnmanaged("optional synctest hook storing immutable static *funcval"),
	"runtime.gcHookSynctestOnNewG":       rtUnmanaged("optional synctest hook storing immutable static *funcval"),
	"runtime.gcHookSynctestResetTimer":   rtUnmanaged("optional synctest hook storing immutable static *funcval"),
	"runtime.gcHookSynctestSelectBlock":  rtUnmanaged("optional synctest hook storing immutable static *funcval"),
	"runtime.gcHookSynctestSemaAcquire":  rtUnmanaged("optional synctest hook storing immutable static *funcval"),
	"runtime.gcHookSynctestSemaRelease":  rtUnmanaged("optional synctest hook storing immutable static *funcval"),
	"runtime.gcHookSynctestSleepNs":      rtUnmanaged("optional synctest hook storing immutable static *funcval"),
	"runtime.gcHookSynctestStopTimer":    rtUnmanaged("optional synctest hook storing immutable static *funcval"),
	"runtime.gcHookSynctestSweep":        rtUnmanaged("optional synctest hook storing immutable static *funcval"),
	"runtime.gcHookSynctestTimeNano":     rtUnmanaged("optional synctest hook storing immutable static *funcval"),
	"runtime.gcHookSynctestTimeNow":      rtUnmanaged("optional synctest hook storing immutable static *funcval"),
	"runtime.gcHookSynctestWakeAndReady": rtUnmanaged("optional synctest hook storing immutable static *funcval"),
	"runtime.gcHookSynctestWakeOnly":     rtUnmanaged("optional synctest hook storing immutable static *funcval"),
	"runtime.gcHookTimersCleanZombies":   rtUnmanaged("optional runtime hook storing immutable static *funcval"),
	"runtime.gcHookTimersPoll":           rtUnmanaged("optional runtime hook storing immutable static *funcval"),
	"runtime.gcHookWaitForIdleP":         rtUnmanaged("optional runtime hook storing immutable static *funcval"),
	"runtime.gcHookWeakSweepClear":       rtUnmanaged("optional runtime hook storing immutable static *funcval"),
	"runtime.gcHookWorkerLoop":           rtUnmanaged("optional runtime hook storing immutable static *funcval"),

	// --- Darwin kqueue / OS-slab / scheduler / EH / Windows / Linux / Wasm unmanaged pointers ---
	"runtime.darwinBootEv":          rtUnmanaged("Darwin kqueue bootstrap kevent buffer holding opaque kernel udata"),
	"runtime.darwinBootOut":         rtUnmanaged("Darwin kqueue bootstrap output kevent buffer holding opaque kernel udata"),
	"runtime.darwinPollEvents":      rtUnmanaged("Darwin kqueue non-blocking poll event buffer holding opaque kernel udata"),
	"runtime.darwinPollEventsBlock": rtUnmanaged("Darwin kqueue blocking poll event buffer holding opaque kernel udata"),
	"runtime.ehCrashingM":           rtUnmanaged("unmanaged *mState pointer of crashing thread during fatal panic traceback"),
	"runtime.ehFallbackSlot":        rtUnmanaged("non-DWARF fallback pointer to stack-allocated llgoFSEHSlot frame (never Go-heap)"),
	"runtime.rtAllGDetachedPtr":     rtUnmanaged("unmanaged old osAllocPages rtAllG backing array awaiting post-STW osFreePages"),
	"runtime.rtCgoContext":          rtUnmanaged("C function pointer registered via runtime.SetCgoTraceback"),
	"runtime.rtCgoSetenvPtr":        rtUnmanaged("C setenv function pointer registered by runtime/cgo"),
	"runtime.rtCgoSymbolizer":       rtUnmanaged("C function pointer registered via runtime.SetCgoTraceback"),
	"runtime.rtCgoTraceback":        rtUnmanaged("C function pointer registered via runtime.SetCgoTraceback"),
	"runtime.rtCgoUnsetenvPtr":      rtUnmanaged("C unsetenv function pointer registered by runtime/cgo"),
	"runtime.rtEmptyIfaceType":      rtUnmanaged("immutable static empty-interface ABI type descriptor with zero heap pointers"),
	"runtime.rtGoexitFunc":          rtUnmanaged("immutable static runtime.goexit Func descriptor pointing only to static rodata string"),
	"runtime.rtGoexitVirt":          rtUnmanaged("immutable static runtime.goexit rtVirtFrame descriptor pointing only to static rtGoexitFunc"),
	"runtime.rtMainLockedParkG":     rtUnmanaged("atomic borrowed *g alias for synchronously parked main G already owned by rtAllG/rtSched"),
	"runtime.rtNetpollOwnerM":       rtUnmanaged("atomic unmanaged *mState pointer owning blocking netpoll"),
	"runtime.rtPCLNJoinTab":         rtUnmanaged("unmanaged osAllocPages string-join hash table whose strings point into osAllocPages slabs"),
	"runtime.rtPanicOverflowRing":   rtUnmanaged("lock-free panic-origin backtrace overflow ring holding non-owning exception key pointers"),
	"runtime.rtPanicRing":           rtUnmanaged("lock-free panic-origin backtrace ring holding non-owning exception key pointers"),
	"runtime.rtSelectScratchCache":  rtUnmanaged("unmanaged osAllocPages scratch buffer cache for large select operations"),
	"runtime.rtSysmonEntryPC":       rtUnmanaged("static code pointer for sysmon OS thread entry"),
	"runtime.rtSysmonLastRunnext":   rtUnmanaged("sysmon non-owning *g identity snapshot (never dereferenced; live Gs owned by rtAllG)"),
	"runtime.rtTraceReaderG":        rtUnmanaged("borrowed *g alias for trace reader goroutine already owned and scanned via rtAllG/rtSched"),
	"runtime.rtTypelinkHead":        rtUnmanaged("intrusive list of compiler-emitted static <pkg>.$typelinkNode descriptors (never Go-heap)"),
	"runtime.rtWasmCallMethodFn":    rtUnmanaged("static compiled Wasm function address for reflect.callMethod"),
	"runtime.rtWasmCallReflectFn":   rtUnmanaged("static compiled Wasm function address for reflect.callReflect"),
	"runtime.rtWasmFrameFunc":       rtUnmanaged("immutable static Wasm synthetic Func descriptor pointing only to static rodata string"),
	"runtime.rtWasmFrameVirt":       rtUnmanaged("immutable static Wasm synthetic rtVirtFrame descriptor pointing only to static rtWasmFrameFunc"),
	"runtime.rtWinSTWSnapPtr":       rtUnmanaged("unmanaged osAllocPages Windows STW thread-context snapshot buffer"),
	"runtime.rtWinSigWaitG":         rtUnmanaged("atomic borrowed *g alias for Windows signal waiter goroutine owned by rtAllG/rtSched"),
	"runtime.rtWinVEHHandle":        rtUnmanaged("opaque Win32 vectored exception handler handle returned by AddVectoredExceptionHandler"),
	"runtime.rtWorkerEntryPC":       rtUnmanaged("static code pointer for worker M OS thread entry"),
	"runtime.vdsoLinuxVersion":      rtUnmanaged("immutable static Linux vDSO version key pointing only to rodata string"),
	"runtime.vdsoSymbolKeys":        rtUnmanaged("immutable static Linux vDSO symbol keys pointing only to rodata strings and BSS uintptr slots"),
	"runtime.vgetrandomAlloc":       rtUnmanaged("unmanaged Linux mmap/osAllocPages vgetrandom per-M state allocator"),
	"runtime.winBootPtr":            rtUnmanaged("Windows bootstrap indirect-call scratch pointer pointing only to static BSS winBootFV"),
	"runtime.winProfEntryPC":        rtUnmanaged("static code pointer for Windows CPU profiler thread entry"),
	"syscall.__GetProcAddress":      rtUnmanaged("Win32 kernel32!GetProcAddress native DLL code pointer"),
	"syscall.__LoadLibraryExW":      rtUnmanaged("Win32 kernel32!LoadLibraryExW native DLL code pointer"),
	"syscall.cgo_libc_setegid":      rtUnmanaged("Linux weak libc setegid credential token pointing only to static BSS byte"),
	"syscall.cgo_libc_seteuid":      rtUnmanaged("Linux weak libc seteuid credential token pointing only to static BSS byte"),
	"syscall.cgo_libc_setgid":       rtUnmanaged("Linux weak libc setgid credential token pointing only to static BSS byte"),
	"syscall.cgo_libc_setgroups":    rtUnmanaged("Linux weak libc setgroups credential token pointing only to static BSS byte"),
	"syscall.cgo_libc_setregid":     rtUnmanaged("Linux weak libc setregid credential token pointing only to static BSS byte"),
	"syscall.cgo_libc_setresgid":    rtUnmanaged("Linux weak libc setresgid credential token pointing only to static BSS byte"),
	"syscall.cgo_libc_setresuid":    rtUnmanaged("Linux weak libc setresuid credential token pointing only to static BSS byte"),
	"syscall.cgo_libc_setreuid":     rtUnmanaged("Linux weak libc setreuid credential token pointing only to static BSS byte"),
	"syscall.cgo_libc_setuid":       rtUnmanaged("Linux weak libc setuid credential token pointing only to static BSS byte"),
}
