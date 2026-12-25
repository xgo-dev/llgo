package overlay_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	gotypes "go/types"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/backend/llvm"
	"github.com/xgo-dev/llgo/internal/coro"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower"
	"github.com/xgo-dev/llgo/internal/opt"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/internal/runtime/overlay"
	"github.com/xgo-dev/llgo/internal/ssa"
	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/types"
)

func compileRuntimeOverlayCGU(t *testing.T, spec *target.Spec) *lir.CGU {
	t.Helper()
	ps, err := overlay.Resolve("runtime", overlay.Config{
		Target:       spec,
		GoMinor:      27,
		Freestanding: true,
	})
	if err != nil {
		t.Fatalf("Resolve(runtime): %v", err)
	}
	fset := token.NewFileSet()
	astFiles := make([]*ast.File, 0, len(ps.Sources))
	fileDirs := make([]*directive.FileDirectives, 0, len(ps.Sources))
	for _, sf := range ps.Sources {
		f, perr := parser.ParseFile(fset, sf.Name, sf.Src, parser.ParseComments)
		if perr != nil {
			t.Fatalf("parse %s: %v", sf.Name, perr)
		}
		fd := directive.ParseFile(fset, f, spec.GOOS, spec.GOARCH, directive.ScopeRuntime)
		if ds := fd.Diagnostics(); len(ds) != 0 {
			t.Fatalf("directive errors in %s: %v", sf.Name, ds)
		}
		astFiles = append(astFiles, f)
		fileDirs = append(fileDirs, fd)
	}
	info := &gotypes.Info{
		Types:      make(map[ast.Expr]gotypes.TypeAndValue),
		Defs:       make(map[*ast.Ident]gotypes.Object),
		Uses:       make(map[*ast.Ident]gotypes.Object),
		Selections: make(map[*ast.SelectorExpr]*gotypes.Selection),
		Scopes:     make(map[ast.Node]*gotypes.Scope),
		Implicits:  make(map[ast.Node]gotypes.Object),
		Instances:  make(map[*ast.Ident]gotypes.Instance),
	}
	tpkg, err := (&types.Config{Target: spec, Scope: directive.ScopeRuntime, GoVersion: "go1.27"}).Check(fset, "runtime", astFiles, fileDirs, info)
	if err != nil {
		t.Fatalf("types.Check(runtime): %v", err)
	}
	goPkg, err := goir.BuildPackage(goir.BuildConfig{
		Dirs:         fileDirs,
		GOOS:         spec.GOOS,
		GOARCH:       spec.GOARCH,
		Scope:        directive.ScopeRuntime,
		GoWordSize:   spec.WordSize(),
		PhysAddrSize: spec.PtrSize(),
	}, tpkg, fset, astFiles, info)
	if err != nil {
		t.Fatalf("goir.BuildPackage(runtime): %v", err)
	}
	facts := ipa.Analyze([]*goir.RawSummary{goPkg.Summary()}, ipa.PlanOptions{EntryID: "runtime"})
	optPkg, err := opt.Run(goPkg, facts, opt.Options{Target: spec})
	if err != nil {
		t.Fatalf("opt.Run(runtime): %v", err)
	}
	coroPkg, err := coro.Lower(optPkg, facts, coro.Options{Mode: coro.ModeStackless})
	if err != nil {
		t.Fatalf("coro.Lower(runtime): %v", err)
	}
	cgu, err := lower.Run(coroPkg, facts, lower.Options{
		Target: spec,
		GCCaps: gc.ProfilePrecise.Caps(),
	})
	if err != nil {
		t.Fatalf("lower.Run(runtime): %v", err)
	}
	return cgu
}

// TestGCNoSplitSuppressesRecursiveHooks verifies at LIR level that every
// low-level GC/allocator/barrier function emits ZERO recursive write barriers,
// shadow-stack pushes, TLS lookups, or nil/bounds checks across 64-bit, 32-bit,
// and Wasm targets.
func TestGCNoSplitSuppressesRecursiveHooks(t *testing.T) {
	checkedFuncs := []string{
		"runtime.gcAlloc", "runtime.gcAllocNoScan", "runtime.gcAllocObject",
		"runtime.gcAllocSmall", "runtime.gcAllocLarge", "runtime.gcFindSpan",
		"runtime.gcFindObject", "runtime.gcShade", "runtime.gcScanAllRoots",
		"runtime.gcDrainMarkStack", "runtime.gcSweepAll", "runtime.gcCollect",
		"runtime.rtRunGC", "runtime.rtGCWriteBarrier", "runtime.rtGCWriteBarrierRange",
		"runtime.coroAllocFrame", "runtime.coroFreeFrame",
	}
	forbidden := map[string]bool{
		"runtime.gcWriteBarrier": true, "runtime.gcWriteBarrierRange": true,
		"runtime.gcPush": true, "runtime.gcPush1": true, "runtime.gcPush2": true,
		"runtime.gcPush3": true, "runtime.gcPush4": true, "runtime.gcPushN": true,
		"runtime.gcPop": true, "runtime.tlsPtr": true, "runtime.checkNil": true,
		"runtime.checkBounds": true,
	}
	for _, tc := range []struct{ goos, goarch string }{
		{"darwin", "arm64"},
		{"linux", "386"},
		{"wasip1", "wasm"},
	} {
		t.Run(tc.goos+"_"+tc.goarch, func(t *testing.T) {
			cgu := compileRuntimeOverlayCGU(t, resolveSpec(t, tc.goos, tc.goarch))
			for _, fnSym := range checkedFuncs {
				fn := cgu.Func(fnSym)
				if fn == nil {
					t.Fatalf("missing LIR function %s", fnSym)
				}
				for bi := range fn.NumBlocks() {
					blk := fn.Block(ssa.BlockID(bi))
					for vi := range blk.NumValues() {
						v := blk.Value(vi)
						if v.Op == lir.OpCall && forbidden[v.AuxSym] {
							t.Fatalf("%s/%s: %s emitted forbidden recursive call to %s", tc.goos, tc.goarch, fnSym, v.AuxSym)
						}
					}
				}
			}
		})
	}
}

// TestNativeHostExecutionOfMarkSweepGC compiles the pure-Go size-classed
// mark-sweep GC runtime overlay to native machine code via host clang and runs
// live verification suites covering exact live/dead reclamation, shadow-stack
// mutants, coroutine-frame PtrBitmap scanning, hybrid write barriers, mark
// stack overflow + span-index growth, 500k-object bounded memory, and 100k
// cframe reuse.
func TestNativeHostExecutionOfMarkSweepGC(t *testing.T) {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("native execution harness requires darwin or linux host")
	}
	be, err := llvm.New(llvm.Config{})
	if err != nil {
		t.Fatalf("llvm.New: %v", err)
	}
	defer be.Close()
	if be.ClangPath() == "" {
		t.Skip("host clang not available")
	}

	spec := hostTarget()
	cgu := compileRuntimeOverlayCGU(t, spec)
	out, err := be.CompileCGU(cgu, backend.Options{
		Target:     spec,
		OptLevel:   backend.OptO2,
		EmitObject: true,
	})
	if err != nil {
		t.Fatalf("CompileCGU(runtime): %v", err)
	}

	tmp := t.TempDir()
	rtObj := filepath.Join(tmp, "runtime_gc.o")
	if err := os.WriteFile(rtObj, out.Object, 0o644); err != nil {
		t.Fatal(err)
	}
	symPrefix := ""
	if runtime.GOOS == "darwin" {
		symPrefix = "_"
	}
	cPath := filepath.Join(tmp, "gc_harness.c")
	binPath := filepath.Join(tmp, "gc_harness")
	if err := os.WriteFile(cPath, []byte(strings.ReplaceAll(nativeGCHarnessC, "__SYM__", symPrefix)), 0o644); err != nil {
		t.Fatal(err)
	}
	if outBytes, err := exec.Command(be.ClangPath(), "-O2", cPath, rtObj, "-o", binPath).CombinedOutput(); err != nil {
		t.Fatalf("clang link failed: %v\n%s", err, outBytes)
	}

	modes := []string{
		"live_and_reclaim",
		"shadow_mutant",
		"coro_ptrbitmap",
		"write_barrier",
		"overflow_and_grow",
		"stress_500k",
		"cframe_100k",
	}
	for _, mode := range modes {
		t.Run(mode, func(t *testing.T) {
			outBytes, err := exec.Command(binPath, mode).CombinedOutput()
			if err != nil {
				t.Fatalf("gc_harness %s failed: %v\n%s", mode, err, outBytes)
			}
			if len(outBytes) > 0 {
				t.Logf("%s: %s", mode, strings.TrimSpace(string(outBytes)))
			}
		})
	}
}

const nativeGCHarnessC = `
#include <stddef.h>
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <time.h>

typedef struct shadowFrame { struct shadowFrame *prev; uint32_t nslots, nranges; } shadowFrame;
typedef struct { shadowFrame hdr; void *slots[1]; } shadowFrame1;
typedef struct { shadowFrame hdr; void *slots[6]; } shadowFrame6;
typedef struct { shadowFrame *gcFrame; void *suspFrame, *m, *curG, *closureCtx; } tlsState;
typedef struct { void *child; uintptr_t resume; int32_t state; uint32_t flags; } coroFrameHeader;
typedef struct { shadowFrame *gcFrame; void *rootFrame; } gcGPrefix;

extern void   *rt_tlsPtr(void) __asm__("__SYM__runtime.tlsPtr");
extern void    rt_gcPush1(void *tls, void *frame) __asm__("__SYM__runtime.gcPush1");
extern void    rt_gcPushN(void *tls, void *frame) __asm__("__SYM__runtime.gcPushN");
extern void    rt_gcPop(void *tls, void *frame) __asm__("__SYM__runtime.gcPop");
extern void    rt_setClosureCtx(void *ctx) __asm__("__SYM__runtime.setClosureCtx");
extern void   *rt_gcAlloc(uintptr_t size, void *rtti) __asm__("__SYM__runtime.gcAlloc");
extern void   *rt_gcAllocNoScan(uintptr_t size) __asm__("__SYM__runtime.gcAllocNoScan");
extern void   *rt_coroAllocFrame(uintptr_t size) __asm__("__SYM__runtime.coroAllocFrame");
extern void    rt_coroFreeFrame(void *frame) __asm__("__SYM__runtime.coroFreeFrame");
extern void   *rt_coroPoolAlloc(uintptr_t size) __asm__("__SYM__runtime.coroPoolAlloc");
extern void    rt_coroPoolFree(void *frame) __asm__("__SYM__runtime.coroPoolFree");
extern void    rt_runGC(void) __asm__("__SYM__runtime.rtRunGC");
extern void    rt_gcBeginMark(void) __asm__("__SYM__runtime.rtGCBeginMark");
extern void    rt_gcEndMarkAndSweep(void) __asm__("__SYM__runtime.rtGCEndMarkAndSweep");
extern void    rt_gcWriteBarrier(void **slot, void *val) __asm__("__SYM__runtime.rtGCWriteBarrier");
extern void    rt_gcWriteBarrierRange(void *dst, void *src, uintptr_t size) __asm__("__SYM__runtime.rtGCWriteBarrierRange");
extern void    rt_gcRegisterRoot(void *addr, uintptr_t size, uint8_t *ptrMask) __asm__("__SYM__runtime.gcRegisterRoot");
extern void    rt_gcUnregisterRoot(void *addr) __asm__("__SYM__runtime.gcUnregisterRoot");
extern void    rt_gcRegisterCoroFrameDesc(uintptr_t pc, uintptr_t ptrData, uint8_t *bm, uintptr_t bmLen) __asm__("__SYM__runtime.gcRegisterCoroFrameDesc");
extern void    rt_readGCStats(uint64_t *live, uint64_t *tot, uint64_t *cyc, uint64_t *freed) __asm__("__SYM__runtime.rtReadGCStats");
extern void    rt_readGCExtraStats(uint64_t *osB, uint64_t *liveSp, uint64_t *freedSp, uint64_t *nxt) __asm__("__SYM__runtime.rtReadGCExtraStats");
extern int64_t rt_setGCPercent(int64_t pct) __asm__("__SYM__runtime.rtSetGCPercent");
extern void    rt_readCFrameStats(uint64_t *inUse, uint64_t *freeSl, uint64_t *reused, uint64_t *osB) __asm__("__SYM__runtime.rtReadCFrameStats");

static void die(const char *msg) { fprintf(stderr, "FAIL: %s\n", msg); exit(1); }

static uint64_t now_ms(void) {
	struct timespec ts;
	clock_gettime(CLOCK_MONOTONIC, &ts);
	return (uint64_t)ts.tv_sec * 1000ULL + (uint64_t)ts.tv_nsec / 1000000ULL;
}

static void fill_pat(void *p, size_t n, uint64_t seed) {
	uint64_t *w = (uint64_t *)p;
	for (size_t i = 0; i < n / 8; i++) w[i] = seed ^ (i * 0x9e3779b97f4a7c15ULL);
}

static int check_pat(const void *p, size_t n, uint64_t seed) {
	const uint64_t *w = (const uint64_t *)p;
	for (size_t i = 0; i < n / 8; i++) {
		if (w[i] != (seed ^ (i * 0x9e3779b97f4a7c15ULL))) return 0;
	}
	return 1;
}

static void test_live_and_reclaim(void) {
	tlsState *tls = (tlsState *)rt_tlsPtr();
	rt_setGCPercent(-1);

	uint64_t *live16   = (uint64_t *)rt_gcAlloc(16, NULL);
	uint64_t *live64   = (uint64_t *)rt_gcAlloc(64, NULL);
	uint64_t *live1k   = (uint64_t *)rt_gcAlloc(1024, NULL);
	uint64_t *live64k  = (uint64_t *)rt_gcAllocNoScan(65536);
	uint64_t *transCh  = (uint64_t *)rt_gcAlloc(64, NULL);
	uint64_t *interior = (uint64_t *)rt_gcAlloc(64, NULL);
	uint64_t *noscanB  = (uint64_t *)rt_gcAllocNoScan(64);
	uint64_t *hidden   = (uint64_t *)rt_gcAlloc(64, NULL);

	fill_pat(live16, 16, 0x1111111111111111ULL);
	fill_pat(live64, 64, 0x2222222222222222ULL);
	fill_pat(live1k, 1024, 0x3333333333333333ULL);
	fill_pat(live64k, 65536, 0x4444444444444444ULL);
	fill_pat(transCh, 64, 0x5555555555555555ULL);
	fill_pat(interior, 64, 0x6666666666666666ULL);
	fill_pat(hidden, 64, 0x7777777777777777ULL);

	((void **)live64)[0] = transCh;
	((void **)noscanB)[0] = hidden; // noscan MUST NOT scan this pointer!
	noscanB[1] = 0x8888888888888888ULL;

	shadowFrame6 sf;
	memset(&sf, 0, sizeof(sf));
	sf.hdr.nslots = 6;
	sf.slots[0] = live16;
	sf.slots[1] = live64;
	sf.slots[2] = live1k;
	sf.slots[3] = live64k;
	sf.slots[4] = (uint8_t *)interior + 24;
	sf.slots[5] = noscanB;
	rt_gcPushN(tls, &sf);

	uint64_t *globLive = (uint64_t *)rt_gcAlloc(64, NULL);
	uint64_t *globSkip = (uint64_t *)rt_gcAlloc(64, NULL);
	uint64_t *clsLive  = (uint64_t *)rt_gcAlloc(64, NULL);
	fill_pat(globLive, 64, 0x9999999999999999ULL);
	fill_pat(globSkip, 64, 0xAAAAAAAAAAAAAAAAULL);
	fill_pat(clsLive,  64, 0xBBBBBBBBBBBBBBBBULL);

	void *globalBlock[2] = { globLive, globSkip };
	uint8_t globalMask = 0x01; // word 0 marked, word 1 unmarked
	rt_gcRegisterRoot(globalBlock, sizeof(globalBlock), &globalMask);
	rt_setClosureCtx(clsLive);

	void *deadSample64 = NULL;
	for (int i = 0; i < 64; i++) {
		*(uint64_t *)rt_gcAlloc(16, NULL) = 0xDEAD0016ULL;
		void *g64 = rt_gcAlloc(64, NULL);
		*(uint64_t *)g64 = 0xDEAD0064ULL;
		*(uint64_t *)rt_gcAlloc(1024, NULL) = 0xDEAD1024ULL;
		if (i == 0) deadSample64 = g64;
	}
	void *deadL1 = rt_gcAllocNoScan(65536);
	*(uint64_t *)deadL1 = 0xDEAD64A1ULL;
	void *deadL2 = rt_gcAlloc(65536, NULL);
	*(uint64_t *)deadL2 = 0xDEAD64A2ULL;

	uint64_t osBefore = 0, spB = 0, fsB = 0, nxt = 0;
	rt_readGCExtraStats(&osBefore, &spB, &fsB, &nxt);
	rt_runGC();

	uint64_t live = 0, tot = 0, cyc = 0, freed = 0, osAfter = 0, spA = 0, fsA = 0;
	rt_readGCStats(&live, &tot, &cyc, &freed);
	rt_readGCExtraStats(&osAfter, &spA, &fsA, &nxt);

	if (!check_pat(live16, 16, 0x1111111111111111ULL)) die("live16 corrupted");
	if (((void **)live64)[0] != transCh || live64[1] != (0x2222222222222222ULL ^ 0x9e3779b97f4a7c15ULL)) die("live64 corrupted");
	if (!check_pat(live1k, 1024, 0x3333333333333333ULL)) die("live1k corrupted");
	if (!check_pat(live64k, 65536, 0x4444444444444444ULL)) die("live64k corrupted");
	if (!check_pat(transCh, 64, 0x5555555555555555ULL)) die("transCh corrupted");
	if (!check_pat(interior, 64, 0x6666666666666666ULL)) die("interior corrupted");
	if (noscanB[1] != 0x8888888888888888ULL) die("noscanB corrupted");
	if (!check_pat(globLive, 64, 0x9999999999999999ULL)) die("globLive corrupted");
	if (!check_pat(clsLive, 64, 0xBBBBBBBBBBBBBBBBULL)) die("clsLive corrupted");

	const uint64_t wantLive = 16 + 64 + 1024 + 65536 + 64 * 5;
	if (live != wantLive) die("exact live bytes mismatch");
	if (freed < 196) die("expected >= 196 dead objects reclaimed");
	if (osBefore < osAfter + 131072ULL) die("dead 64KB large spans not unmapped");
	if (fsA < fsB + 2) die("expected >= 2 freed spans");

	int reused = 0;
	for (int i = 0; i < 64; i++) {
		if (rt_gcAlloc(64, NULL) == deadSample64) { reused = 1; break; }
	}
	if (!reused) die("swept 64B slot not reused");

	rt_gcUnregisterRoot(globalBlock);
	rt_setClosureCtx(NULL);
	rt_gcPop(tls, &sf);
	rt_runGC();
	rt_readGCStats(&live, &tot, &cyc, &freed);
	if (live != 0) die("expected 0 live bytes after dropping roots");
	printf("cycles=%llu freed=%llu osAfter=%llu freedSpans=%llu",
		(unsigned long long)cyc, (unsigned long long)freed,
		(unsigned long long)osAfter, (unsigned long long)fsA);
}

static void test_shadow_mutant(void) {
	tlsState *tls = (tlsState *)rt_tlsPtr();
	uint64_t live = 0, tot = 0, cyc = 0, f0 = 0, f1 = 0, f2 = 0, f3 = 0;

	uint64_t *unrooted = (uint64_t *)rt_gcAlloc(64, NULL);
	unrooted[0] = 0xCAFEBABE11223344ULL;
	rt_readGCStats(&live, &tot, &cyc, &f0);
	if (live != 64) die("expected 64 live bytes before GC");
	rt_runGC();
	rt_readGCStats(&live, &tot, &cyc, &f1);
	if (live != 0 || f1 != f0 + 1) die("unrooted object was not reclaimed");

	uint64_t *rooted = (uint64_t *)rt_gcAlloc(64, NULL);
	rooted[0] = 0xDEADBEEF55667788ULL;
	shadowFrame1 sf1;
	memset(&sf1, 0, sizeof(sf1));
	sf1.slots[0] = rooted;
	rt_gcPush1(tls, &sf1);
	rt_runGC();
	rt_readGCStats(&live, &tot, &cyc, &f2);
	if (live != 64 || f2 != f1 || rooted[0] != 0xDEADBEEF55667788ULL) die("gcPush1-rooted object lost");

	rt_gcPop(tls, &sf1);
	rt_runGC();
	rt_readGCStats(&live, &tot, &cyc, &f3);
	if (live != 0 || f3 != f2 + 1) die("popped object was not reclaimed");
	printf("unrooted_reclaimed=1 rooted_survived=1 popped_reclaimed=1");
}

static void test_coro_ptrbitmap(void) {
	tlsState *tls = (tlsState *)rt_tlsPtr();
	typedef struct {
		coroFrameHeader hdr;
		void *liveSlot;     // word 3
		void *unmarkedSlot; // word 4
	} synthCoroFrame;

	const uintptr_t parentPC = 0x10001001ULL, childPC = 0x10002002ULL, rootGPC = 0x10003003ULL;
	uint8_t parentBM = (uint8_t)(0x01 | (1 << 3)); // bit 0 = Child, bit 3 = liveSlot, bit 4 = 0
	uint8_t childBM  = (uint8_t)(0x01 | (1 << 3));
	rt_gcRegisterCoroFrameDesc(parentPC, sizeof(synthCoroFrame), &parentBM, 1);
	rt_gcRegisterCoroFrameDesc(childPC, offsetof(synthCoroFrame, unmarkedSlot), &childBM, 1);
	rt_gcRegisterCoroFrameDesc(rootGPC, sizeof(synthCoroFrame), &parentBM, 1);

	uint64_t *parentLive  = (uint64_t *)rt_gcAlloc(64, NULL);
	uint64_t *unmarkedObj = (uint64_t *)rt_gcAlloc(64, NULL);
	uint64_t *childLive   = (uint64_t *)rt_gcAlloc(64, NULL);
	fill_pat(parentLive, 64, 0xC0C00001ULL);
	fill_pat(unmarkedObj, 64, 0xC0C00002ULL);
	fill_pat(childLive, 64, 0xC0C00003ULL);

	synthCoroFrame childFrame = {{NULL, childPC, 2, 0}, childLive, NULL};
	synthCoroFrame parentFrame = {{&childFrame, parentPC, 1, 0}, parentLive, unmarkedObj};
	tls->suspFrame = &parentFrame;
	rt_runGC();

	uint64_t live = 0, tot = 0, cyc = 0, freed = 0;
	rt_readGCStats(&live, &tot, &cyc, &freed);
	if (!check_pat(parentLive, 64, 0xC0C00001ULL) || !check_pat(childLive, 64, 0xC0C00003ULL)) die("coro live obj corrupted");
	if (live != 128) die("coro unmarkedSlot was erroneously retained");

	// Negative mutant: clear bit 0 -> stops Child traversal -> childLive reclaimed.
	parentBM = (uint8_t)(1 << 3);
	rt_runGC();
	rt_readGCStats(&live, &tot, &cyc, &freed);
	if (live != 64 || !check_pat(parentLive, 64, 0xC0C00001ULL)) die("clearing bit 0 failed to stop Child traversal");

	tls->suspFrame = NULL;
	rt_runGC();
	rt_readGCStats(&live, &tot, &cyc, &freed);
	if (live != 0) die("expected 0 live after clearing suspFrame");

	parentBM = (uint8_t)(0x01 | (1 << 3));
	uint64_t *gObj = (uint64_t *)rt_gcAlloc(64, NULL);
	fill_pat(gObj, 64, 0xC0C09999ULL);
	synthCoroFrame gFrame = {{NULL, rootGPC, 1, 0}, gObj, NULL};
	gcGPrefix curG = {NULL, &gFrame};
	tls->curG = &curG;
	rt_runGC();
	rt_readGCStats(&live, &tot, &cyc, &freed);
	if (live != 64 || !check_pat(gObj, 64, 0xC0C09999ULL)) die("curG.rootFrame obj lost");
	tls->curG = NULL;
	rt_runGC();
	printf("suspFrame_chain=ok bit0_mutant=ok unmarked_reclaimed=ok curG_rootFrame=ok");
}

static void test_write_barrier(void) {
	uint64_t *whiteOld = (uint64_t *)rt_gcAlloc(64, NULL);
	uint64_t *whiteNew = (uint64_t *)rt_gcAlloc(64, NULL);
	uint64_t *rngOld   = (uint64_t *)rt_gcAlloc(64, NULL);
	uint64_t *rngNew   = (uint64_t *)rt_gcAlloc(64, NULL);
	uint64_t *deadObj  = (uint64_t *)rt_gcAlloc(64, NULL);
	fill_pat(whiteOld, 64, 0xBA010001ULL);
	fill_pat(whiteNew, 64, 0xBA010002ULL);
	fill_pat(rngOld,   64, 0xBA010003ULL);
	fill_pat(rngNew,   64, 0xBA010004ULL);
	fill_pat(deadObj,  64, 0xBA010005ULL);

	void *slot = whiteOld, *dstArr[1] = { rngOld }, *srcArr[1] = { rngNew };
	rt_gcBeginMark();
	rt_gcWriteBarrier(&slot, whiteNew);
	rt_gcWriteBarrierRange(dstArr, srcArr, sizeof(dstArr));
	rt_gcEndMarkAndSweep();

	uint64_t live = 0, tot = 0, cyc = 0, freed = 0;
	rt_readGCStats(&live, &tot, &cyc, &freed);
	if (slot != whiteNew || dstArr[0] != rngNew) die("write barrier store failed");
	if (!check_pat(whiteOld, 64, 0xBA010001ULL) || !check_pat(whiteNew, 64, 0xBA010002ULL)) die("single wb obj lost");
	if (!check_pat(rngOld, 64, 0xBA010003ULL) || !check_pat(rngNew, 64, 0xBA010004ULL)) die("range wb obj lost");
	if (live != 256 || freed < 1) die("write barrier stats mismatch");
	printf("yuasa_dijkstra=ok range_wb=ok live=%llu freed=%llu",
		(unsigned long long)live, (unsigned long long)freed);
}

// Exercises unmanaged mark-stack chunk overflow (>508 simultaneous gray items)
// AND unmanaged span-index growth (>256 simultaneously live spans).
static void test_overflow_and_grow(void) {
	tlsState *tls = (tlsState *)rt_tlsPtr();
	rt_setGCPercent(-1);

	// 1. Wide 1,500-way fanout root -> forces 3 linked unmanaged gcMarkChunks.
	enum { FANOUT = 1500, BIGSPANS = 300 };
	void **fan = (void **)rt_gcAlloc(FANOUT * sizeof(void *), NULL);
	shadowFrame1 sf;
	memset(&sf, 0, sizeof(sf));
	sf.slots[0] = fan;
	rt_gcPush1(tls, &sf);
	for (int i = 0; i < FANOUT; i++) {
		uint64_t *c = (uint64_t *)rt_gcAlloc(32, NULL);
		c[0] = (uint64_t)i ^ 0xF00DF00D12345678ULL;
		fan[i] = c;
	}
	rt_runGC();
	for (int i = 0; i < FANOUT; i++) {
		if (((uint64_t *)fan[i])[0] != ((uint64_t)i ^ 0xF00DF00D12345678ULL)) {
			die("mark-stack overflow child corrupted");
		}
	}

	// 2. 300 simultaneously live 64KB large spans -> exceeds 256-entry boot index.
	void **bigs = (void **)rt_gcAlloc(BIGSPANS * sizeof(void *), NULL);
	sf.slots[0] = bigs;
	for (int i = 0; i < BIGSPANS; i++) {
		uint64_t *b = (uint64_t *)rt_gcAllocNoScan(65536);
		b[0] = (uint64_t)i ^ 0x13579BDF2468ACE0ULL;
		bigs[i] = b;
	}
	rt_runGC();
	uint64_t live = 0, tot = 0, cyc = 0, freed = 0, osB = 0, liveSp = 0, freedSp = 0, nxt = 0;
	rt_readGCStats(&live, &tot, &cyc, &freed);
	rt_readGCExtraStats(&osB, &liveSp, &freedSp, &nxt);
	if (liveSp < BIGSPANS) die("expected >= 300 live spans after index growth");
	for (int i = 0; i < BIGSPANS; i++) {
		if (((uint64_t *)bigs[i])[0] != ((uint64_t)i ^ 0x13579BDF2468ACE0ULL)) {
			die("large span corrupted after index growth");
		}
	}

	rt_gcPop(tls, &sf);
	rt_runGC();
	rt_readGCStats(&live, &tot, &cyc, &freed);
	rt_readGCExtraStats(&osB, &liveSp, &freedSp, &nxt);
	if (live != 0 || osB != 0 || liveSp != 0) die("expected complete reclaim after popping root");
	printf("fanout=%d bigSpans=%d freedSpans=%llu finalOS=%llu",
		FANOUT, BIGSPANS, (unsigned long long)freedSp, (unsigned long long)osB);
}

static void test_stress_500k(void) {
	enum { TOTAL = 500000, WINDOW = 1000 };
	static void *window[WINDOW];
	static uintptr_t sizes[7] = { 32, 48, 64, 96, 128, 192, 256 };
	memset(window, 0, sizeof(window));

	rt_gcRegisterRoot(window, sizeof(window), NULL);
	rt_setGCPercent(100);

	uint64_t t0 = now_ms(), peakLive = 0, peakOS = 0;
	for (uint64_t i = 0; i < TOTAL; i++) {
		uintptr_t sz = sizes[i % 7];
		uint64_t *p = ((i & 1) == 0) ? (uint64_t *)rt_gcAlloc(sz, NULL) : (uint64_t *)rt_gcAllocNoScan(sz);
		p[0] = i ^ 0xA5A55A5A12345678ULL;
		p[1] = sz;
		window[i % WINDOW] = p;
		if ((i & 1023) == 1023) {
			uint64_t lv = 0, t = 0, c = 0, f = 0, osB = 0, lSp = 0, fSp = 0, nx = 0;
			rt_readGCStats(&lv, &t, &c, &f);
			rt_readGCExtraStats(&osB, &lSp, &fSp, &nx);
			if (lv > peakLive) peakLive = lv;
			if (osB > peakOS) peakOS = osB;
		}
	}

	uint64_t lvPre = 0, totalAlloc = 0, autoCycles = 0, autoFreed = 0;
	rt_readGCStats(&lvPre, &totalAlloc, &autoCycles, &autoFreed);
	rt_runGC();
	uint64_t elapsed = now_ms() - t0;

	uint64_t finalLive = 0, finalCyc = 0, finalFreed = 0, finalOS = 0, liveSp = 0, freedSp = 0, nxt = 0;
	rt_readGCStats(&finalLive, &totalAlloc, &finalCyc, &finalFreed);
	rt_readGCExtraStats(&finalOS, &liveSp, &freedSp, &nxt);

	for (uint64_t k = TOTAL - WINDOW; k < TOTAL; k++) {
		uint64_t *p = (uint64_t *)window[k % WINDOW];
		if (!p || p[0] != (k ^ 0xA5A55A5A12345678ULL) || p[1] != sizes[k % 7]) {
			die("surviving sliding-window object corrupted");
		}
	}
	if (autoCycles < 10) die("expected >= 10 automatic GC cycles");
	if (finalFreed != TOTAL - WINDOW) die("exact reclaimed count mismatch");
	if (finalLive > 512ULL * 1024ULL) die("final live bytes exceeded 512 KiB");
	if (peakLive > 8ULL * 1024ULL * 1024ULL) die("peak live bytes exceeded 8 MiB");
	if (peakOS > 12ULL * 1024ULL * 1024ULL) die("peak OS heap bytes exceeded 12 MiB");
	if (freedSp == 0) die("expected empty spans returned via osFreePages");

	rt_gcUnregisterRoot(window);
	printf("allocs=%d totalAlloc=%llu autoCycles=%llu freed=%llu finalLive=%llu peakLive=%llu peakOS=%llu finalOS=%llu freedSpans=%llu elapsedMs=%llu",
		TOTAL, (unsigned long long)totalAlloc, (unsigned long long)autoCycles,
		(unsigned long long)finalFreed, (unsigned long long)finalLive,
		(unsigned long long)peakLive, (unsigned long long)peakOS,
		(unsigned long long)finalOS, (unsigned long long)freedSp, (unsigned long long)elapsed);
}

static void test_cframe_100k(void) {
	static uintptr_t sizes[8] = { 32, 64, 128, 256, 512, 1024, 2048, 4096 };
	for (int i = 0; i < 25000; i++) {
		void *frames[4];
		uintptr_t fsz[4];
		for (int d = 0; d < 4; d++) {
			fsz[d] = sizes[(i + d) & 7];
			frames[d] = rt_coroAllocFrame(fsz[d]);
			if (!frames[d]) die("coroAllocFrame returned NULL");
			uint64_t *w = (uint64_t *)frames[d];
			if (w[0] != 0 || w[fsz[d]/8 - 1] != 0) die("reused cframe not zeroed");
			w[0] = 0x5A5A5A5A5A5A5A5AULL;
			w[fsz[d]/8 - 1] = 0xA5A5A5A5A5A5A5A5ULL;
		}
		for (int d = 3; d >= 0; d--) rt_coroFreeFrame(frames[d]);
	}

	uint64_t inUse = 0, freeSl = 0, reused = 0, osBytes = 0;
	rt_readCFrameStats(&inUse, &freeSl, &reused, &osBytes);
	uint64_t osBeforeLarge = osBytes;
	for (int i = 0; i < 100; i++) {
		void *big = rt_coroAllocFrame(8192);
		if (!big) die("large coroAllocFrame failed");
		*(uint64_t *)big = 0x12345678ULL;
		rt_coroFreeFrame(big);
	}
	// Provenance safety: coroFreeFrame / coroPoolFree must safely ignore stack
	// pointers, GC-heap pointers, and oversized (>4096B) GC-backed coroPoolAlloc
	// frames without reading before the pointer or changing cframe OS bytes.
	uint64_t stackObj[8];
	memset(stackObj, 0xCC, sizeof(stackObj));
	rt_coroFreeFrame(&stackObj[2]);
	void *gcObj = rt_gcAlloc(64, NULL);
	if (!gcObj) die("gcAlloc failed");
	rt_coroFreeFrame(gcObj);
	void *bigLeaf = rt_coroPoolAlloc(8192);
	if (!bigLeaf) die("oversized coroPoolAlloc failed");
	uint64_t *bw = (uint64_t *)bigLeaf;
	if (bw[0] != 0 || bw[1023] != 0) die("oversized coroPoolAlloc not zeroed");
	bw[0] = 0xCAFEBABEULL;
	rt_coroPoolFree(bigLeaf);
	rt_readCFrameStats(&inUse, &freeSl, &reused, &osBytes);

	if (inUse != 0 || reused < 99000 || osBytes != osBeforeLarge || osBytes > 128ULL * 1024ULL) {
		die("cframe reuse or bound check failed");
	}
	printf("frames=100000 inUse=%llu freeSlots=%llu reused=%llu osBytes=%llu",
		(unsigned long long)inUse, (unsigned long long)freeSl,
		(unsigned long long)reused, (unsigned long long)osBytes);
}

int main(int argc, char **argv) {
	const char *mode = argc > 1 ? argv[1] : "live_and_reclaim";
	if (strcmp(mode, "live_and_reclaim") == 0) { test_live_and_reclaim(); return 0; }
	if (strcmp(mode, "shadow_mutant") == 0) { test_shadow_mutant(); return 0; }
	if (strcmp(mode, "coro_ptrbitmap") == 0) { test_coro_ptrbitmap(); return 0; }
	if (strcmp(mode, "write_barrier") == 0) { test_write_barrier(); return 0; }
	if (strcmp(mode, "overflow_and_grow") == 0) { test_overflow_and_grow(); return 0; }
	if (strcmp(mode, "stress_500k") == 0) { test_stress_500k(); return 0; }
	if (strcmp(mode, "cframe_100k") == 0) { test_cframe_100k(); return 0; }
	return 1;
}
`
